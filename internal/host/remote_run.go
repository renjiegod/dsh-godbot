package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/agui"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
)

func remoteBook(sessionID string) string { return "remote-agent-" + sessionID }

const remoteRunTimeout = 3 * time.Minute

func (r *Runtime) remoteEvents(ctx context.Context, req object) (object, error) {
	seq, valid := integer(req["after"])
	after := valid && seq >= 0 && seq <= 1<<53-1
	if !after {
		seq = 0
	}
	query := "SELECT data FROM records WHERE collection = ?"
	args := []any{remoteBook(str(req["sessionId"]))}
	if after {
		query += " AND CAST(json_extract(data, '$.seq') AS INTEGER) > ? ORDER BY seq LIMIT 80"
		args = append(args, seq)
	} else {
		query += " ORDER BY seq DESC LIMIT 80"
	}
	rows, err := r.home.Main.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []json.RawMessage{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		events = append(events, json.RawMessage(raw))
	}
	if !after {
		slices.Reverse(events)
	}
	if len(events) > 0 {
		var last struct {
			Seq int64 `json:"seq"`
		}
		if err := json.Unmarshal(events[len(events)-1], &last); err != nil {
			return nil, err
		}
		seq = last.Seq
	}
	return object{"version": 1, "cursor": seq, "events": events}, rows.Err()
}

func remoteFailure(text string) error {
	return &llm.Failure{Code: "GODBOT_REMOTE_ERROR", Message: text}
}

func (r *Runtime) remoteStep(ctx context.Context, step *turns.Step, botID, ref string) (turns.StepEnd, error) {
	provider, model := splitRef(ref)
	entry, ok := r.remoteEntry(provider)
	if !ok || model != remoteModel {
		return 0, remoteFailure("远程 Agent 已移除或模型不存在")
	}
	if r.sandboxConversation(step.SessionID) {
		return 0, remoteFailure("Sandbox conversation content cannot be sent to another Agent")
	}
	return r.loop.ExternalStep(ctx, step, agent.External{
		Provider: provider, Model: model,
		Open: func(ctx context.Context, messages []llm.Message) (llm.Stream, error) {
			endpoint, err := agui.ParseEndpoint(entry.Endpoint, r.cfg.RemotePrivateOrigins)
			if err != nil {
				return nil, remoteFailure(err.Error())
			}
			action := tools.Action{SessionID: step.SessionID, BotID: botID,
				Origin: r.engine.CurrentOrigin(step.SessionID), Name: "remote_agent", Target: endpoint.Origin()}
			approve := func(ctx context.Context, reason string) (tools.Outcome, error) {
				return r.toolApprovals.Request(ctx, tools.ApprovalRequest{
					SessionID: step.SessionID, ToolName: action.Name, Reason: reason, Append: step.Append,
				})
			}
			var stream llm.Stream
			err = r.toolGovernance().AuthorizeAction(ctx, action, approve, func() (bool, error) {
				current, ok := r.remoteEntry(provider)
				if !ok || current != entry {
					return false, remoteFailure("远程 Agent 配置已改变，请重试")
				}
				stream, err = r.openRemote(ctx, step.SessionID, entry, endpoint, messages)
				return false, err
			})
			return stream, err
		},
	})
}

const remoteMaxHistory = 64000
const remoteMaxText = 256000

func trimRemoteText(text string, maximum int) string {
	if len(text) <= maximum {
		return text
	}
	for !utf8.RuneStart(text[maximum]) {
		maximum--
	}
	return text[:maximum]
}

func (r *Runtime) remoteMessages(messages []llm.Message) []agui.Message {
	messages = messages[max(0, len(messages)-100):]
	out := make([]agui.Message, 0, len(messages))
	size := 0
	for i := len(messages) - 1; i >= 0 && size < remoteMaxHistory; i-- {
		message := messages[i]
		if message.Role != llm.RoleUser && message.Role != llm.RoleAssistant {
			continue
		}
		var source struct{ Kind string }
		_ = json.Unmarshal(message.Source, &source)
		if source.Kind == "runtime-context" {
			continue
		}
		var parts []string
		for _, block := range message.Content {
			if block.Type == llm.BlockText && block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		text := trimRemoteText(r.redactStored(strings.Join(parts, "\n")), remoteMaxHistory-size)
		if text == "" {
			continue
		}
		id := message.ID
		if id == "" {
			id = r.cfg.NewID()
		}
		out = append(out, agui.Message{ID: id, Role: string(message.Role), Content: text})
		size += len(text)
	}
	slices.Reverse(out)
	return out
}

func (r *Runtime) openRemote(ctx context.Context, sessionID string, entry remoteAgent, endpoint agui.Endpoint, messages []llm.Message) (llm.Stream, error) {
	history := r.remoteMessages(messages)
	if !slices.ContainsFunc(history, func(message agui.Message) bool { return message.Role == "user" }) {
		return nil, remoteFailure("远程 Agent 需要文字消息")
	}
	var token string
	if entry.UsesToken {
		token, _ = r.secretValue(entry.secret())
		if token == "" {
			return nil, remoteFailure("请先解锁或更新远程 Agent 凭据")
		}
	}
	book := remoteBook(sessionID)
	var seq int64
	if err := r.home.Main.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(CAST(json_extract(data, '$.seq') AS INTEGER)), 0) FROM records WHERE collection = ?",
		book).Scan(&seq); err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithTimeout(ctx, remoteRunTimeout)
	stream := &remoteStream{
		r: r, ctx: ctx, runCtx: runCtx, cancel: cancel, seq: seq, book: book, entryID: entry.ID, runID: r.cfg.NewID(), token: token,
		byID: map[string]int{},
	}
	if err := stream.record("submitted", "", ""); err != nil {
		cancel()
		return nil, err
	}
	events, err := endpoint.Open(runCtx, agui.Input{ThreadID: sessionID, RunID: stream.runID, Messages: history}, token)
	if err != nil {
		cancel()
		return nil, stream.fail(err)
	}
	stream.events = events
	return stream, nil
}

type remotePart struct{ text, pending string }

type remoteStream struct {
	r                           *Runtime
	ctx                         context.Context
	runCtx                      context.Context
	cancel                      context.CancelFunc
	events                      *agui.Events
	seq                         int64
	book, entryID, runID, token string
	byID                        map[string]int
	parts                       []remotePart
	queue                       []llm.Chunk
	size, auditRows             int
	ended, closed               bool
}

func (s *remoteStream) record(kind, tool, detail string) error {
	s.seq++
	row := object{"seq": s.seq, "time": s.r.now(), "kind": kind, "runId": s.runID, "agentId": s.entryID}
	if tool != "" {
		row["tool"] = s.clean(tool)
	}
	if detail != "" {
		row["detail"] = trimRemoteText(s.clean(detail), 400)
	}
	return s.r.home.Write(s.r.ctx, func(w *store.WriteTx) error {
		return w.PutRecord(s.book, s.r.cfg.NewID(), mustJSON(row))
	})
}

func (s *remoteStream) clean(text string) string {
	if s.token != "" {
		text = strings.ReplaceAll(text, s.token, "[redacted]")
	}
	return s.r.redactStored(text)
}

func (s *remoteStream) fail(err error) error {
	s.ended = true
	if s.ctx.Err() != nil {
		_ = s.record("disconnected", "", "已停止读取，远端结果待核对")
		return context.Cause(s.ctx)
	}
	if errors.Is(s.runCtx.Err(), context.DeadlineExceeded) {
		_ = s.record("disconnected", "", "本机等待超时，远端结果待核对")
		return &llm.Failure{Code: llm.CodeTimeout, Message: "Godbot timed out waiting for the remote agent. Its result is still unknown."}
	}
	detail := trimRemoteText(s.clean(err.Error()), 400)
	_ = s.record("failed", "", detail)
	return remoteFailure(detail)
}

func (s *remoteStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.cancel()
	if !s.ended {
		s.ended = true
		_ = s.record("disconnected", "", "已停止读取，远端结果待核对")
	}
	return s.events.Close()
}

func (s *remoteStream) pushText(event agui.Event) error {
	s.size += len(event.Text)
	if s.size > remoteMaxText {
		return errors.New("远程 Agent 输出超过限制")
	}
	index, found := s.byID[event.MessageID]
	if !found {
		if len(s.parts) >= 100 {
			return errors.New("远程 Agent 消息数超过限制")
		}
		index = len(s.parts)
		s.byID[event.MessageID] = index
		s.parts = append(s.parts, remotePart{})
		s.queue = append(s.queue, llm.Chunk{Type: llm.ChunkBlockStart, Index: index, BlockType: llm.BlockText})
	}
	part := &s.parts[index]
	text := part.pending + event.Text
	part.pending = ""
	if s.token != "" {
		text = strings.ReplaceAll(text, s.token, "[redacted]")
		// Do not send a split bearer value as successive browser deltas.
		for n := min(len(s.token)-1, len(text)); n > 0; n-- {
			if suffix := text[len(text)-n:]; strings.HasPrefix(s.token, suffix) {
				part.pending = suffix
				text = text[:len(text)-n]
				break
			}
		}
	}
	if text = s.r.redactStored(text); text != "" {
		part.text += text
		s.queue = append(s.queue, llm.Chunk{Type: llm.ChunkTextDelta, Index: index, Text: text})
	}
	return nil
}

func (s *remoteStream) finish() {
	for index, part := range s.parts {
		pending := s.clean(part.pending)
		if pending != "" {
			s.queue = append(s.queue, llm.Chunk{Type: llm.ChunkTextDelta, Index: index, Text: pending})
		}
		block := llm.Text(s.clean(part.text + pending))
		s.queue = append(s.queue, llm.Chunk{Type: llm.ChunkBlockEnd, Index: index, Block: &block})
	}
	s.queue = append(s.queue, llm.Chunk{Type: llm.ChunkFinish, Finish: &llm.Finish{Kind: llm.FinishStop}})
	s.ended = true
}

func (s *remoteStream) Recv() (llm.Chunk, error) {
	for len(s.queue) == 0 {
		if s.ended {
			return llm.Chunk{}, io.EOF
		}
		event, err := s.events.Next()
		if err != nil {
			return llm.Chunk{}, s.fail(err)
		}
		switch {
		case event.Kind == "text":
			if err := s.pushText(event); err != nil {
				return llm.Chunk{}, s.fail(err)
			}
		case event.Kind == "finished" || s.auditRows < 240:
			if err := s.record(event.Kind, event.Tool, ""); err != nil {
				return llm.Chunk{}, s.fail(err)
			}
			s.auditRows++
			if event.Kind == "finished" {
				s.finish()
			}
		}
	}
	next := s.queue[0]
	s.queue = s.queue[1:]
	return next, nil
}
