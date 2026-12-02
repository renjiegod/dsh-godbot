package agent

// One step's tool calls (dsh-tools batch.ts and pipeline.ts): exclusive calls form
// barriers, parallel-safe calls run in a rolling pool of at most
// MaxParallelToolCalls, each call's tool/call is logged as it starts and every
// tool/result is committed in model order. Cancellation stops new starts, lets the
// started bodies finish (their results become ABORTED), and records an
// ABORTED_BEFORE_DISPATCH result for each call never started, so the log stays a
// valid replay.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// Tool error codes (dsh-tools contracts.ts).
const (
	CodeToolAborted           = "ABORTED"
	CodeToolAbortedBeforeCall = "ABORTED_BEFORE_DISPATCH"
	CodeToolNotFound          = "TOOL_NOT_FOUND"
)

// Tool is one tool the model can call. Names and argument shapes are dsh's own
// (P2.5 provides the real ones; the golden traces compare tool names).
type Tool interface {
	// Definition is the schema sent to the model.
	Definition() llm.ToolSchema
	// Execute runs one call. ctx ends when the turn is stopped; a body that
	// returns after that has its result recorded as ABORTED.
	Execute(ctx context.Context, call ToolCall) (ToolResult, error)
}

// ParallelTool is a tool that says whether a call may run beside others
// (isConcurrencySafe). A tool without it runs alone.
type ParallelTool interface {
	Parallel(call ToolCall) bool
}

// ToolCall is one call as a tool sees it.
type ToolCall struct {
	SessionID string
	Turn      int64
	Step      int64
	CallID    string
	Name      string
	// Arguments is the raw JSON the model wrote ("{}" when it wrote nothing).
	Arguments json.RawMessage

	step *turns.Step
}

// Append records events in the calling step (a tool that writes its own
// records, such as the subagent catalog).
func (c ToolCall) Append(ctx context.Context, drafts ...session.Draft) ([]session.Event, error) {
	if c.step == nil {
		return nil, errors.New("tool call outside a step")
	}
	return c.step.Append(ctx, drafts...)
}

// ToolError is a failed call's error info (dsh ToolExecutionResult.error.info).
type ToolError struct {
	Name    string `json:"name,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// ToolResult is a call's outcome.
type ToolResult struct {
	Content []llm.Block
	IsError bool
	Error   *ToolError
	Meta    json.RawMessage
	// Events are tool-owned journal entries committed with a successful receipt.
	Events []session.Draft
	// ConcludesTurn ends the turn after this step (ask_user and the like).
	ConcludesTurn bool
	// AdditionalContexts join the next step's input (next-step inbox).
	AdditionalContexts []llm.Message
	// NextImage is returned to this call in the next model request, in memory only.
	NextImage *ToolImage
}

type ToolImage struct {
	llm.Image
	Allowed func() bool
}

// Toolset lists the tools a session's step offers.
type Toolset interface {
	Tools(ctx context.Context, sessionID string) ([]Tool, error)
}

// ToolFunc adapts a function to Tool for tests and simple tools.
type ToolFunc struct {
	Schema llm.ToolSchema
	Run    func(ctx context.Context, call ToolCall) (ToolResult, error)
	// Safe marks the tool parallel-safe.
	Safe bool
}

func (f ToolFunc) Definition() llm.ToolSchema { return f.Schema }
func (f ToolFunc) Execute(ctx context.Context, call ToolCall) (ToolResult, error) {
	return f.Run(ctx, call)
}
func (f ToolFunc) Parallel(ToolCall) bool { return f.Safe }

// TextResult is a successful text result.
func TextResult(text string) ToolResult { return ToolResult{Content: []llm.Block{llm.Text(text)}} }

func errorResult(err error, info *ToolError) ToolResult {
	message := err.Error()
	if info == nil {
		var te *ToolError
		if errors.As(err, &te) {
			info = te
		}
	}
	if info != nil && info.Message == "" {
		copied := *info
		copied.Message = message
		info = &copied
	}
	if info == nil {
		info = &ToolError{Name: "Error", Message: message}
	}
	return ToolResult{Content: []llm.Block{llm.Text("Error: " + message)}, IsError: true, Error: info}
}

func (e *ToolError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

func abortedResult() ToolResult {
	return ToolResult{Content: []llm.Block{llm.Text("Error: tool call aborted")}, IsError: true,
		Error: &ToolError{Name: "AbortError", Code: CodeToolAborted, Message: "tool call aborted"}}
}

func abortedBeforeDispatch() ToolResult {
	return ToolResult{Content: []llm.Block{llm.Text("Error: tool call aborted before dispatch")}, IsError: true,
		Error: &ToolError{Name: "AbortError", Code: CodeToolAbortedBeforeCall, Message: "tool call aborted before dispatch"}}
}

// batch runs one step's calls.
type batch struct {
	x      *Executor
	step   *turns.Step
	tools  map[string]Tool
	calls  []llm.Block
	limit  int
	others []llm.Message // additional contexts, in model order
	images *nextToolImages
	// results keeps each committed result by call id when not nil (ExternalStep).
	results map[string]ToolResult
}

// result data of a tool/result event (dsh BatchSettlement.commit).
func toolResultDraft(step *turns.Step, messageID, callID string, result ToolResult, callSeq int64) session.Draft {
	content := result.Content
	if content == nil {
		content = []llm.Block{}
	}
	message := llm.Message{ID: messageID, Role: llm.RoleTool, Content: content, Source: mustJSON(map[string]string{"kind": "tool", "callId": callID}),
		ToolCallID: callID, IsError: result.IsError}
	data := map[string]any{"turn": step.Turn, "step": step.Number, "message": message}
	if result.Error != nil && (result.Error.Name != "" || result.Error.Code != "") {
		info := map[string]string{}
		if result.Error.Name != "" {
			info["name"] = result.Error.Name
		}
		if result.Error.Code != "" {
			info["code"] = result.Error.Code
		}
		data["error"] = info
	}
	if len(result.Meta) > 0 {
		data["meta"] = result.Meta
	}
	return session.Draft{Type: session.TypeToolResult, Data: data, SurfaceOp: session.Append, SourceEventSeqs: []int64{callSeq}}
}

func (b *batch) parallel(call ToolCall) bool {
	tool := b.tools[call.Name]
	if p, ok := tool.(ParallelTool); ok {
		return p.Parallel(call)
	}
	return false
}

func (b *batch) toolCall(block llm.Block) ToolCall {
	args := json.RawMessage(block.Arguments)
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	return ToolCall{SessionID: b.step.SessionID, Turn: b.step.Turn, Step: b.step.Number, CallID: block.ID, Name: block.Name, Arguments: args, step: b.step}
}

// start logs a call's tool/call and returns its seq.
func (b *batch) start(ctx context.Context, block llm.Block) (int64, error) {
	events, err := b.step.Append(ctx, session.Draft{Type: session.TypeToolCall, Data: map[string]any{
		"turn": b.step.Turn, "step": b.step.Number, "callId": block.ID, "name": block.Name, "arguments": block.Arguments,
	}})
	if err != nil {
		return 0, err
	}
	return events[0].Seq, nil
}

func (b *batch) commit(ctx context.Context, block llm.Block, result ToolResult, callSeq int64) error {
	messageID := b.x.cfg.NewID()
	receipt := toolResultDraft(b.step, messageID, block.ID, result, callSeq)
	var drafts []session.Draft
	if !result.IsError {
		drafts = append(drafts, result.Events...)
	}
	_, err := b.step.Append(ctx, append(drafts, receipt)...)
	if result.NextImage != nil {
		if err == nil && !result.IsError && b.results == nil {
			if b.images == nil {
				b.images = &nextToolImages{byMessage: map[string]*ToolImage{}}
			}
			b.images.byMessage[messageID] = result.NextImage
		} else {
			clear(result.NextImage.Data)
		}
	}
	b.others = append(b.others, result.AdditionalContexts...)
	if b.results != nil {
		b.results[block.ID] = result
	}
	return err
}

// skip records a call cancellation kept from starting.
func (b *batch) skip(ctx context.Context, block llm.Block) error {
	seq, err := b.start(ctx, block)
	if err != nil {
		return err
	}
	return b.commit(ctx, block, abortedBeforeDispatch(), seq)
}

// dispatch runs one call's body.
func (b *batch) dispatch(ctx context.Context, call ToolCall) ToolResult {
	tool := b.tools[call.Name]
	if tool == nil {
		return errorResult(fmt.Errorf("tool %q not found", call.Name), &ToolError{Name: "ToolNotFoundError", Code: CodeToolNotFound})
	}
	if ctx.Err() != nil {
		return abortedBeforeDispatch()
	}
	if observe := b.x.cfg.BeforeTool; observe != nil {
		observe(ctx, call)
		if ctx.Err() != nil {
			return abortedBeforeDispatch()
		}
	}
	result, err := tool.Execute(ctx, call)
	if ctx.Err() != nil {
		if result.NextImage != nil {
			clear(result.NextImage.Data)
		}
		// A tool that never started its body (one still waiting for the user's
		// approval) says so; any other body cut short is ABORTED.
		if err == nil && result.Error != nil && result.Error.Code == CodeToolAbortedBeforeCall {
			return result
		}
		return abortedResult()
	}
	if err != nil {
		if result.NextImage != nil {
			clear(result.NextImage.Data)
		}
		return errorResult(err, nil)
	}
	return result
}

// run executes the batch. It returns whether a result concluded the turn; a
// stopped turn returns ctx's cause after every call has a result.
func (b *batch) run(ctx context.Context) (bool, error) {
	concluded := false
	next := 0
	for next < len(b.calls) {
		first := b.toolCall(b.calls[next])
		var group []llm.Block
		if b.parallel(first) {
			group = b.calls[next:]
		} else {
			group = b.calls[next : next+1]
		}
		consumed, groupConcluded, aborted, err := b.runGroup(ctx, group)
		next += consumed
		concluded = concluded || groupConcluded
		if err != nil {
			return concluded, err
		}
		if aborted {
			for _, block := range b.calls[next:] {
				if err := b.skip(ctx, block); err != nil {
					return concluded, err
				}
			}
			return concluded, context.Cause(ctx)
		}
	}
	return concluded, nil
}

type settled struct {
	index  int
	result ToolResult
}

// runGroup runs an exclusive call alone or a run of parallel-safe calls in a
// rolling pool; results commit in model order as they become contiguous.
func (b *batch) runGroup(ctx context.Context, group []llm.Block) (consumed int, concluded, aborted bool, err error) {
	results := make([]*ToolResult, len(group))
	seqs := make([]int64, len(group))
	done := make(chan settled, len(group))
	var wg sync.WaitGroup
	defer wg.Wait()
	inFlight, started, committed := 0, 0, 0
	aborted = ctx.Err() != nil
	commitReady := func() error {
		for committed < started && results[committed] != nil {
			if err := b.commit(ctx, group[committed], *results[committed], seqs[committed]); err != nil {
				return err
			}
			concluded = concluded || results[committed].ConcludesTurn
			committed++
		}
		return nil
	}
	fill := func() error {
		for !aborted && started < len(group) && inFlight < b.limit {
			call := b.toolCall(group[started])
			if started > 0 && !b.parallel(call) {
				break
			}
			seq, err := b.start(ctx, group[started])
			if err != nil {
				return err
			}
			seqs[started] = seq
			index := started
			started++
			inFlight++
			wg.Add(1)
			go func() {
				defer wg.Done()
				done <- settled{index, b.dispatch(ctx, call)}
			}()
			if ctx.Err() != nil {
				aborted = true
			}
		}
		return nil
	}
	if err := fill(); err != nil {
		return started, concluded, aborted, err
	}
	for inFlight > 0 {
		s := <-done
		inFlight--
		result := s.result
		results[s.index] = &result
		if err := commitReady(); err != nil {
			for ; inFlight > 0; inFlight-- {
				<-done
			}
			return started, concluded, aborted, err
		}
		if ctx.Err() != nil {
			aborted = true
		}
		if err := fill(); err != nil {
			for ; inFlight > 0; inFlight-- {
				<-done
			}
			return started, concluded, aborted, err
		}
	}
	if aborted {
		for _, block := range group[started:] {
			if err := b.skip(ctx, block); err != nil {
				return len(group), concluded, true, err
			}
		}
		return len(group), concluded, true, nil
	}
	return started, concluded, false, nil
}
