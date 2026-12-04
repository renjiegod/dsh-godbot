package agent

// One step of a turn (dsh-agent-loop agent.ts step): the system prompt and the
// claimed input join the surface, the request header is logged when it changes,
// the model is called through the engine (failover), and the attempt is recorded
// as an assistant/message or an assistant/attempt. A failed request goes through
// the request-error chain (custodian switch, image offload, dsh's overflow
// compaction, dsh-llm-retry); a retry repeats the step without appending its
// input again. A completed message's tool calls run before the step ends, except
// at the output limit.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

var errEOF = io.EOF

// retryState is dsh-llm-retry's projection for one step: per provider and policy,
// the retries so far and the id they share.
type retryState struct {
	retry int
	id    string
}

// Step runs one step (turns.Executor).
func (x *Executor) Step(ctx context.Context, step *turns.Step) (turns.StepEnd, error) {
	sid := step.SessionID
	images := x.takeToolImages(step)
	defer images.discard()
	route, err := x.route(ctx, sid)
	if err != nil {
		return 0, err
	}
	tools, err := x.toolsFor(ctx, sid)
	if err != nil {
		return 0, err
	}
	pinModel := false
	if x.cfg.ImageTools != nil && acceptsImages(route.Info) {
		if extra := x.cfg.ImageTools(step); len(extra) != 0 {
			tools = append(slices.Clone(tools), extra...)
			pinModel = true
		}
	}
	schemas := make([]llm.ToolSchema, 0, len(tools))
	byName := map[string]Tool{}
	for _, tool := range tools {
		schema := tool.Definition()
		schemas = append(schemas, schema)
		byName[schema.Name] = tool
	}
	if err := x.switchModel(ctx, step, route); err != nil {
		return 0, err
	}
	retries := map[string]*retryState{}
	first := true
	for {
		history, err := step.History(ctx, x.cfg.Log.Read)
		if err != nil {
			return 0, err
		}
		surface, err := history.Surface()
		if err != nil {
			return 0, err
		}
		x.mu.Lock()
		startsSeries := !x.logged[sid]
		x.mu.Unlock()
		inHistory := route.Info.SystemPromptUpdate == "in-history"
		if commits := systemCommits(surface, x.systemPrompt(sid), inHistory, startsSeries, step.Turn, step.Number, x.cfg.NewID); len(commits) > 0 {
			if _, err := step.Append(ctx, commits...); err != nil {
				return 0, err
			}
		}
		if first {
			if err := step.AppendInput(ctx); err != nil {
				return 0, err
			}
			first = false
		}
		if err := x.logHeader(ctx, step, route, schemas); err != nil {
			return 0, err
		}
		if err := ctx.Err(); err != nil {
			return 0, context.Cause(ctx)
		}
		if history, err = step.History(ctx, x.cfg.Log.Read); err != nil {
			return 0, err
		}
		view, err := history.ModelView()
		if err != nil {
			return 0, err
		}
		messages := x.project(view, acceptsImages(route.Info))
		req := llm.Request{Provider: route.Provider, Model: route.Model, ReasoningEffort: route.ReasoningEffort,
			Messages: messages, Tools: schemas, MaxTokens: route.reserve(), SessionID: sid, ResolveImage: x.resolveImage, PinModel: pinModel}
		privateReply := len(step.Messages) == 0 && acceptsImages(route.Info) && images.apply(&req)
		a, failure, err := x.attempt(ctx, step, req, nil, privateReply)
		if err != nil {
			return 0, err
		}
		if privateReply {
			if !images.allowed() {
				return turns.StepCompleted, nil
			}
			if failure != nil {
				return 0, &llm.Failure{Code: failure.Code, Message: "The model did not complete the private window response."}
			}
			return turns.StepCompleted, x.writePrivateReply(ctx, step, a)
		}
		if failure != nil {
			if _, err := step.Append(ctx, session.Draft{Type: session.TypeAssistantAttempt, Data: map[string]any{
				"turn": step.Turn, "step": step.Number, "stream": a.stream()}}); err != nil {
				return 0, err
			}
			retry, err := x.requestError(ctx, step, route, failure, retries)
			if err != nil {
				return 0, err
			}
			if ctx.Err() != nil {
				return 0, context.Cause(ctx)
			}
			if !retry {
				return 0, failure
			}
			continue
		}
		content := a.content()
		message := llm.Message{ID: x.cfg.NewID(), Role: llm.RoleAssistant, Content: content, Source: modelSource(req, a.replay)}
		data := map[string]any{"turn": step.Turn, "step": step.Number, "message": message, "stream": a.stream()}
		if a.usage != nil {
			data["usage"] = a.usage
		}
		if _, err := step.Append(ctx, session.Draft{Type: session.TypeAssistantMessage, Data: data, SurfaceOp: session.Append}); err != nil {
			return 0, err
		}
		x.mu.Lock()
		delete(x.overflowed, sid)
		x.mu.Unlock()
		if a.finished().Kind == llm.FinishMaxTokens {
			return turns.StepMaxTokens, nil
		}
		calls := toolCalls(content)
		if len(calls) == 0 {
			return turns.StepCompleted, nil
		}
		b := &batch{x: x, step: step, tools: byName, calls: calls, limit: x.cfg.MaxParallelToolCalls}
		concluded, err := b.run(ctx)
		for _, context := range b.others {
			if injectErr := x.engine.Inject(ctx, sid, context); injectErr != nil {
				x.warn("godbot: a tool's context for %s was not queued: %s", sid, injectErr)
			}
		}
		if err != nil || concluded {
			b.images.discard()
		}
		if err != nil {
			return 0, err
		}
		if concluded {
			return turns.StepCompleted, nil
		}
		x.keepToolImages(ctx, step, route, b.images)
		return turns.StepContinue, nil
	}
}

func modelSource(req llm.Request, replay json.RawMessage) json.RawMessage {
	source := map[string]any{"kind": "model", "provider": req.Provider, "model": req.Model}
	if len(replay) > 0 {
		source["replayState"] = replay
	}
	return mustJSON(source)
}

// toolsFor lists the session's tools.
func (x *Executor) toolsFor(ctx context.Context, sessionID string) ([]Tool, error) {
	if x.cfg.Tools == nil {
		return nil, nil
	}
	return x.cfg.Tools.Tools(ctx, sessionID)
}

func (x *Executor) writePrivateReply(ctx context.Context, step *turns.Step, a *assembly) error {
	var content []llm.Block
	for _, block := range a.content() {
		if block.Type == llm.BlockText {
			content = append(content, block)
		}
	}
	data := map[string]any{"turn": step.Turn, "step": step.Number,
		"message": llm.Message{ID: x.cfg.NewID(), Role: llm.RoleAssistant, Content: content}}
	if a.usage != nil {
		data["usage"] = a.usage
	}
	_, err := step.Append(ctx, session.Draft{Type: session.TypePrivateAssistantReply, Data: data, Ignorable: true})
	return err
}

// attempt runs one model call. A stopped turn records the visible prefix (or an
// attempt) and returns ctx's cause; a failed request returns its failure with the
// assembly for the attempt record.
// open, when set, opens the response instead of the gateway (ExternalStep).
func (x *Executor) attempt(ctx context.Context, step *turns.Step, req llm.Request, open func(context.Context) (llm.Stream, error), privateReply bool) (a *assembly, failure *llm.Failure, err error) {
	a = newAssembly()
	frame := Frame{SessionID: step.SessionID, AttemptID: fmt.Sprintf("%s:%d", step.SessionID, x.attempts.Add(1)), Turn: step.Turn, Step: step.Number}
	live := func(kind string, chunk *llm.Chunk, outcome string) {
		if x.cfg.Live != nil && !privateReply {
			f := frame
			f.Type, f.Chunk, f.Outcome = kind, chunk, outcome
			x.cfg.Live(f)
		}
	}
	if !privateReply {
		ctx = context.WithValue(ctx, reportRetryKey{}, func() { live("retry", nil, "") })
	}
	live("start", nil, "")
	stoppedAs := ""
	defer func() {
		switch {
		case stoppedAs != "":
			live("end", nil, stoppedAs)
		case err != nil:
			live("end", nil, "abandoned")
		case failure != nil:
			live("end", nil, session.TypeAssistantAttempt) // the caller records it
		default:
			live("end", nil, session.TypeAssistantMessage)
		}
	}()
	var stream llm.Stream
	switch {
	case open != nil:
		stream, err = open(ctx)
	case turns.BareHandoff(req.Messages):
		stream = ackStream()
	default:
		stream, err = step.Stream(ctx, req)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, context.Cause(ctx)
		}
		return a, asFailure(err), nil
	}
	defer stream.Close()
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() == nil {
				failure = asFailure(err)
			}
			break
		}
		a.push(chunk, x.now())
		live("chunk", &chunk, "")
	}
	if ctx.Err() != nil {
		if privateReply {
			return nil, nil, context.Cause(ctx)
		}
		data := map[string]any{"turn": step.Turn, "step": step.Number, "stream": a.stream()}
		draft := session.Draft{Type: session.TypeAssistantAttempt, Data: data}
		stoppedAs = session.TypeAssistantAttempt
		if content := a.interrupted(); len(content) > 0 {
			stoppedAs = session.TypeAssistantMessage
			data["message"] = llm.Message{ID: x.cfg.NewID(), Role: llm.RoleAssistant, Content: content, Source: modelSource(req, a.replay)}
			data["interrupted"] = true
			if a.usage != nil {
				data["usage"] = a.usage
			}
			draft = session.Draft{Type: session.TypeAssistantMessage, Data: data, SurfaceOp: session.Append}
		}
		if _, err := step.Append(ctx, draft); err != nil {
			stoppedAs = "abandoned"
			return nil, nil, errors.Join(context.Cause(ctx), err)
		}
		return nil, nil, context.Cause(ctx)
	}
	if failure == nil {
		if finish := a.finished(); finish.Kind == llm.FinishError || finish.Kind == llm.FinishAborted {
			failure = finish.Failure
			if failure == nil {
				failure = &llm.Failure{Code: llm.CodeUnknown, Message: "the model request ended " + string(finish.Kind)}
			}
		}
	}
	return a, failure, nil
}

type reportRetryKey struct{}

// ReportRetry lets an external agent report its own retry without adding text
// to the transcript or treating the retry as a completed model attempt.
func ReportRetry(ctx context.Context) {
	if report, ok := ctx.Value(reportRetryKey{}).(func()); ok {
		report()
	}
}

func asFailure(err error) *llm.Failure {
	var failure *llm.Failure
	if errors.As(err, &failure) {
		return failure
	}
	return &llm.Failure{Code: llm.CodeUnknown, Message: err.Error()}
}

// ackStream answers a request whose new input is only a handoff package with the
// fixed acknowledgment, without a model call (parts.js llm/stream).
func ackStream() llm.Stream {
	block := llm.Text(turns.HandoffAck)
	return &chunkStream{chunks: []llm.Chunk{
		{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText},
		{Type: llm.ChunkTextDelta, Index: 0, Text: turns.HandoffAck},
		{Type: llm.ChunkBlockEnd, Index: 0, Block: &block},
		{Type: llm.ChunkFinish, Finish: &llm.Finish{Kind: llm.FinishStop}},
	}}
}

type chunkStream struct {
	chunks []llm.Chunk
}

func (s *chunkStream) Recv() (llm.Chunk, error) {
	if len(s.chunks) == 0 {
		return llm.Chunk{}, io.EOF
	}
	c := s.chunks[0]
	s.chunks = s.chunks[1:]
	return c, nil
}

func (s *chunkStream) Close() error { return nil }

// requestHeader is the canonical request envelope (dsh canonicalHeader).
type requestHeader struct {
	Config struct {
		Provider        string `json:"provider"`
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoningEffort,omitempty"`
		MaxTokens       int    `json:"maxTokens,omitempty"`
	} `json:"config"`
	Tools []llm.ToolSchema `json:"tools,omitempty"`
}

// logHeader records the request envelope (dsh buildRequest): once per process
// for each session, then whenever it changes, with a developer message naming
// the tools added or removed since the last one.
func (x *Executor) logHeader(ctx context.Context, step *turns.Step, route Route, tools []llm.ToolSchema) error {
	var header requestHeader
	header.Config.Provider, header.Config.Model = route.Provider, route.Model
	header.Config.ReasoningEffort, header.Config.MaxTokens = route.ReasoningEffort, route.reserve()
	if len(tools) > 0 {
		header.Tools = tools
	}
	history, err := step.History(ctx, x.cfg.Log.Read)
	if err != nil {
		return err
	}
	var baseline *requestHeader
	log := history.Events()
	for i := len(log) - 1; i >= 0; i-- {
		if log[i].Type == session.TypeRequestHeader {
			var data struct {
				Header requestHeader `json:"header"`
			}
			if json.Unmarshal(log[i].Data, &data) == nil {
				baseline = &data.Header
			}
			break
		}
	}
	x.mu.Lock()
	logged := x.logged[step.SessionID]
	x.logged[step.SessionID] = true
	x.mu.Unlock()
	data := map[string]any{"header": header}
	switch {
	case !logged:
		data["reason"] = "resume"
		if baseline == nil {
			data["reason"] = "initial"
		}
		data["startsSeries"] = true
	case baseline == nil || string(mustJSON(baseline)) != string(mustJSON(header)):
		data["reason"] = "change"
	default:
		return nil
	}
	events, err := step.Append(ctx, session.Draft{Type: session.TypeRequestHeader, Data: data})
	if err != nil || baseline == nil {
		return err
	}
	var changes []llm.Block
	additions := false
	for _, tool := range tools {
		if !slices.ContainsFunc(baseline.Tools, func(t llm.ToolSchema) bool { return t.Name == tool.Name }) {
			changes = append(changes, llm.Block{Type: llm.BlockToolAddition, ToolName: tool.Name})
			additions = true
		}
	}
	for _, tool := range baseline.Tools {
		if !slices.ContainsFunc(tools, func(t llm.ToolSchema) bool { return t.Name == tool.Name }) {
			changes = append(changes, llm.Block{Type: llm.BlockToolRemoval, ToolName: tool.Name})
		}
	}
	if len(changes) == 0 {
		return nil
	}
	developer := map[string]any{"turn": step.Turn, "step": step.Number, "message": llm.Message{ID: x.cfg.NewID(), Role: llm.RoleDeveloper,
		Content: changes, Source: json.RawMessage(`{"kind":"tool-registry"}`)}}
	if additions {
		developer["headerSeq"] = events[0].Seq
	}
	_, err = step.Append(ctx, session.Draft{Type: session.TypeDeveloperMessage, Data: developer, SurfaceOp: session.Append})
	return err
}

// requestError is the agent/request-error chain. It reports whether the step
// retries its request.
func (x *Executor) requestError(ctx context.Context, step *turns.Step, route Route, failure *llm.Failure, retries map[string]*retryState) (bool, error) {
	sid := step.SessionID
	if failure.Code == llm.CodeContextWindowExceeded && x.cust.overflow(ctx, step) {
		return false, nil
	}
	if failure.Code == llm.CodeImageOffloadRequired {
		offloaded, err := x.offloadImages(ctx, step, failure.OffloadImages)
		if err != nil {
			return false, err
		}
		if offloaded {
			return true, nil
		}
		if x.cust.stuck(ctx, step, failure) {
			return false, nil
		}
	}
	if failure.Code == llm.CodeContextWindowExceeded && !x.cust.botSession(sid) {
		x.mu.Lock()
		tried := x.overflowed[sid]
		x.overflowed[sid] = tried + 1
		x.mu.Unlock()
		if tried < 1 {
			turn := step.Turn
			landed, err := x.compactOverflow(ctx, sid, step.Append, &turn, func(r Route) summarizer {
				return x.dshSummarizer(sid, r, step.Stream)
			})
			if err != nil {
				x.warn("godbot: condensing %s after a context overflow failed: %s", sid, err)
			}
			if landed {
				return true, nil
			}
		}
	}
	if route.Retry == nil {
		return false, nil
	}
	policy := *route.Retry
	key := route.Provider + "\x00" + policy.Key()
	state := retries[key]
	if state == nil {
		state = &retryState{id: x.cfg.NewID()}
		retries[key] = state
	}
	decision := policy.Decide(failure, state.retry, x.cfg.Random)
	if !decision.Retry {
		return false, nil
	}
	state.retry = decision.Attempt
	recorded := map[string]any{"message": failure.Message, "code": failure.Code}
	if failure.Status != 0 {
		recorded["status"] = failure.Status
	}
	if failure.RetryAfter > 0 {
		recorded["providerRetryAfterMs"] = failure.RetryAfter.Milliseconds()
	}
	if failure.RequestID != "" {
		recorded["requestId"] = failure.RequestID
	}
	data := map[string]any{"retryId": state.id, "turn": step.Turn, "step": step.Number, "provider": route.Provider,
		"mode": string(policy.Mode), "policyKey": policy.Key(), "retry": decision.Attempt}
	if policy.Mode == llm.RetryNormal {
		data["maxRetries"] = policy.MaxRetries
	}
	data["delayMs"] = decision.Delay.Milliseconds()
	data["failure"] = recorded
	if _, err := step.Append(ctx, session.Draft{Type: "llm/retry", Data: data}); err != nil {
		return false, err
	}
	if !x.cfg.Sleep(ctx, decision.Delay) {
		return false, context.Cause(ctx)
	}
	if _, err := step.Append(ctx, session.Draft{Type: "llm/retry-started", Data: map[string]any{
		"retryId": state.id, "turn": step.Turn, "step": step.Number, "retry": decision.Attempt}}); err != nil {
		return false, err
	}
	return true, nil
}

// offloadImages is dsh-compaction-image-offload: the oldest images still on the
// surface leave the request, as many as the route asked for.
func (x *Executor) offloadImages(ctx context.Context, step *turns.Step, count int) (bool, error) {
	if count <= 0 {
		return false, nil
	}
	log, err := x.read(ctx, step.SessionID)
	if err != nil {
		return false, err
	}
	surface, err := session.Surface(log)
	if err != nil {
		return false, err
	}
	type target struct {
		Seq          int64   `json:"seq"`
		ImageIndexes []int64 `json:"imageIndexes"`
	}
	var targets []target
	for _, n := range surface {
		if count == 0 {
			break
		}
		if n.Type != session.TypeUserMessage && n.Type != session.TypeToolResult {
			continue
		}
		var indexes []int64
		image := int64(0)
		for _, block := range n.Message.Content {
			if block.Type != llm.BlockImage {
				continue
			}
			if !block.Offloaded && count > 0 {
				indexes = append(indexes, image)
				count--
			}
			image++
		}
		if len(indexes) > 0 {
			targets = append(targets, target{n.Seq, indexes})
		}
	}
	if len(targets) == 0 {
		return false, nil
	}
	_, err = step.Append(ctx, session.Draft{Type: session.TypeImageOffload, Data: map[string]any{"targets": targets}})
	return err == nil, err
}

// switchModel condenses a session that moves to a model whose threshold its
// history passes (dsh compaction on agent/request): a Bot session through
// Godbot's checkpoint, which never fails the switch; any other through dsh's
// summarizer, whose failure keeps the step from running.
func (x *Executor) switchModel(ctx context.Context, step *turns.Step, route Route) error {
	history, err := step.History(ctx, x.cfg.Log.Read)
	if err != nil {
		return err
	}
	log := history.Events()
	provider, model, _, _, tools, ok := lastRoute(log)
	if !ok || (provider == route.Provider && model == route.Model) {
		return nil
	}
	threshold, retain, ok := dshSpec(route)
	if !ok {
		return nil
	}
	surface, err := history.Surface()
	if err != nil {
		return err
	}
	if measure(log, surface) < threshold {
		return nil
	}
	start, end, found := selectRegion(surface, retain)
	if !found {
		return nil
	}
	turn := step.Turn
	var summarize summarizer
	if x.cust.botSession(step.SessionID) {
		summarize = x.cust.checkpointWriter(step.SessionID, true, step.Stream)
	} else {
		old, _, _ := x.sessionRoute(ctx, log)
		summarize = x.dshSummarizer(step.SessionID, old, step.Stream)
	}
	if err := x.compactRegion(ctx, step.SessionID, step.Append, &turn, start, end, summarize, tools); err != nil {
		return &llm.Failure{Code: "MODEL_SWITCH_COMPACTION_FAILED", Message: "switching to " + route.Ref() + " needs a compaction that failed: " + err.Error()}
	}
	return nil
}

// PreStep is agent/pre-step: the custodian may take the step over (a part
// switch) or make room first; a session outside the team gets dsh's pressure
// compaction.
func (x *Executor) PreStep(ctx context.Context, step *turns.Step) (turns.PreStepDecision, error) {
	return x.cust.preStep(ctx, step)
}
