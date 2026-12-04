// The model fallback after a confirmed quota failure, adapted from Godbot 0.2.71
// src/host/usage-policy.js (llm/stream, modelStream). See THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/turns"
)

// quotaCodes are the failures that confirm a route's quota is spent.
var quotaCodes = map[string]bool{llm.CodeQuota: true, llm.CodeAccountQuota: true}

// budgetModels sends a Bot's conversation request to the backup route its usage
// policy names once the route it asked for answered with a quota failure before any
// output, and keeps doing so until the hold the failure set passes.
type budgetModels struct {
	r      *Runtime
	models turns.Models
}

func quotaFailure(err error) *llm.Failure {
	var failure *llm.Failure
	if errors.As(err, &failure) && quotaCodes[failure.Code] {
		return failure
	}
	return nil
}

func (m budgetModels) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	b := m.r.budgets
	if b == nil || req.SessionID == "" || req.Purpose != "" || !validRoute(req.Provider, req.Model) || m.r.automaticAgentRoute(req.SessionID) {
		return m.models.Stream(ctx, req)
	}
	owner := b.owner(req.SessionID)
	var backup object
	if owner != "" {
		if has, _ := m.r.engine.TurnFailover(req.SessionID); !has {
			if policy := b.policy(owner); policy != nil {
				backup = obj(policy["backup"])
			}
		}
	}
	provider, model := str(backup["provider"]), str(backup["model"])
	if backup == nil || (provider == req.Provider && model == req.Model) {
		b.mu.Lock()
		delete(b.selected, req.SessionID)
		b.mu.Unlock()
		return m.models.Stream(ctx, req)
	}
	current := req.Provider + "/" + req.Model
	backupRef := provider + "/" + model
	id := jsStringify([]any{owner, current})
	held := m.r.record(quotaHoldColl, id)
	until, _ := integer(held["until"])
	replacement := req
	replacement.ReasoningEffort = ""
	replacement.Provider, replacement.Model = provider, model
	switchTo := func() (llm.Stream, error) {
		b.mu.Lock()
		b.selected[req.SessionID] = [2]string{provider, model}
		b.mu.Unlock()
		return m.models.Stream(ctx, replacement)
	}
	if held != nil && until > m.r.now() && str(held["backup"]) == backupRef {
		return switchTo()
	}
	b.mu.Lock()
	delete(b.selected, req.SessionID)
	b.mu.Unlock()
	hold := func(failure *llm.Failure) {
		wait := int64(60_000)
		if failure.RetryAfter > 0 {
			wait = failure.RetryAfter.Milliseconds()
		}
		_ = m.r.transact(func(t *btx) {
			t.put(quotaHoldColl, object{"id": id, "owner": owner, "from": current, "backup": backupRef,
				"until": m.r.now() + wait, "code": failure.Code})
		})
	}
	stream, err := m.models.Stream(ctx, req)
	if err != nil {
		if failure := quotaFailure(err); failure != nil && ctx.Err() == nil {
			hold(failure)
			return switchTo()
		}
		return nil, err
	}
	return &quotaStream{m: m, ctx: ctx, inner: stream, held: held, holdID: id, hold: hold, switchTo: switchTo}, nil
}

// quotaStream watches the first answer of the asked route: a quota failure before
// any output goes on with the backup route; a full answer after a hold marks the
// route recovered.
type quotaStream struct {
	m        budgetModels
	ctx      context.Context
	inner    llm.Stream
	held     object
	holdID   string
	hold     func(*llm.Failure)
	switchTo func() (llm.Stream, error)

	mu      sync.Mutex
	yielded bool
	ended   bool
}

func (s *quotaStream) Recv() (llm.Chunk, error) {
	s.mu.Lock()
	inner := s.inner
	yielded := s.yielded
	s.mu.Unlock()
	chunk, err := inner.Recv()
	if !yielded {
		failure := quotaFailure(err)
		if failure == nil && err == nil && chunk.Type == llm.ChunkFinish && chunk.Finish != nil && chunk.Finish.Kind == llm.FinishError {
			if f := chunk.Finish.Failure; f != nil && quotaCodes[f.Code] {
				failure = f
			}
		}
		if failure != nil && s.ctx.Err() == nil {
			s.hold(failure)
			_ = inner.Close()
			next, openErr := s.switchTo()
			if openErr != nil {
				return llm.Chunk{}, openErr
			}
			s.mu.Lock()
			s.inner, s.yielded = next, true
			s.mu.Unlock()
			return next.Recv()
		}
	}
	if err == nil && chunk.Type == llm.ChunkFinish && s.held != nil && s.held["recoveredAt"] == nil && !s.ended {
		if chunk.Finish == nil || (chunk.Finish.Kind != llm.FinishError && chunk.Finish.Kind != llm.FinishAborted) {
			s.ended = true
			_ = s.m.r.transact(func(t *btx) {
				if t.get(quotaHoldColl, s.holdID) != nil {
					t.update(quotaHoldColl, s.holdID, object{"recoveredAt": s.m.r.now()})
				}
			})
		}
	}
	if err == nil || errors.Is(err, io.EOF) {
		s.mu.Lock()
		s.yielded = true
		s.mu.Unlock()
	}
	return chunk, err
}

func (s *quotaStream) Close() error {
	s.mu.Lock()
	inner := s.inner
	s.mu.Unlock()
	return inner.Close()
}
