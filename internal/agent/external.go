package agent

// A step whose response comes from outside the model gateway: a local agent CLI
// (internal/cli) runs the turn itself, and Godbot only shows what it does. The
// step keeps everything else a model step does, so the session log reads the same
// for both (plan decision 4: the CLI is a turn executor of its own, and the log,
// the tool calls it makes over the team server and its approvals still go through
// Godbot): the claimed input joins the log, the request header names the route,
// the response is folded into an assistant/message with dsh's stream records and
// live frames, and the tool calls in it run through the session's toolset as one
// batch, approvals included.

import (
	"context"
	"encoding/json"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// External describes one external step.
type External struct {
	// Provider, Model and Effort name the route in the request header and the
	// message source (a local agent route such as local-codex-cli).
	Provider, Model, Effort string
	// Open opens the step's response over the conversation as a model would read
	// it: the model view of the session, ending with this step's input.
	Open func(ctx context.Context, messages []llm.Message) (llm.Stream, error)
	// Results receives the step's tool results, by call id, once they are logged:
	// a CLI that made the calls takes their answers from here.
	Results func(results map[string]ToolResult)
}

// ExternalStep runs one step of a turn an external executor answers. A stopped
// turn keeps the visible prefix, as a model step does; a failed response ends the
// turn with its failure (an external executor retries on its own, if at all).
func (x *Executor) ExternalStep(ctx context.Context, step *turns.Step, ext External) (turns.StepEnd, error) {
	sid := step.SessionID
	tools, err := x.toolsFor(ctx, sid)
	if err != nil {
		return 0, err
	}
	schemas := make([]llm.ToolSchema, 0, len(tools))
	byName := map[string]Tool{}
	for _, tool := range tools {
		schema := tool.Definition()
		schemas = append(schemas, schema)
		byName[schema.Name] = tool
	}
	if err := step.AppendInput(ctx); err != nil {
		return 0, err
	}
	route := Route{Provider: ext.Provider, Model: ext.Model, ReasoningEffort: ext.Effort}
	if err := x.logHeader(ctx, step, route, schemas); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, context.Cause(ctx)
	}
	history, err := step.History(ctx, x.cfg.Log.Read)
	if err != nil {
		return 0, err
	}
	view, err := history.ModelView()
	if err != nil {
		return 0, err
	}
	messages := x.project(view, true)
	req := llm.Request{Provider: ext.Provider, Model: ext.Model, ReasoningEffort: ext.Effort, Messages: messages,
		System: x.renderSystemPrompt(sid, true), Tools: schemas, SessionID: sid, ResolveImage: x.resolveImage}
	a, failure, err := x.attempt(ctx, step, req, func(ctx context.Context) (llm.Stream, error) {
		return step.External(ctx, req, func(ctx context.Context, req llm.Request) (llm.Stream, error) { return ext.Open(ctx, req.Messages) })
	}, false)
	if err != nil {
		return 0, err
	}
	if failure != nil {
		if _, err := step.Append(ctx, session.Draft{Type: session.TypeAssistantAttempt, Data: map[string]any{
			"turn": step.Turn, "step": step.Number, "stream": a.stream()}}); err != nil {
			return 0, err
		}
		return 0, failure
	}
	content := a.content()
	if len(content) > 0 {
		message := llm.Message{ID: x.cfg.NewID(), Role: llm.RoleAssistant, Content: content, Source: modelSource(req, a.replay)}
		data := map[string]any{"turn": step.Turn, "step": step.Number, "message": message, "stream": a.stream()}
		if a.usage != nil {
			data["usage"] = a.usage
		}
		if _, err := step.Append(ctx, session.Draft{Type: session.TypeAssistantMessage, Data: data, SurfaceOp: session.Append}); err != nil {
			return 0, err
		}
	}
	calls := toolCalls(content)
	if len(calls) == 0 {
		return turns.StepCompleted, nil
	}
	b := &batch{x: x, step: step, tools: byName, calls: calls, limit: x.cfg.MaxParallelToolCalls, results: map[string]ToolResult{}}
	concluded, err := b.run(ctx)
	if ext.Results != nil {
		ext.Results(b.results)
	}
	for _, context := range b.others {
		if injectErr := x.engine.Inject(ctx, sid, context); injectErr != nil {
			x.warn("godbot: a tool's context for %s was not queued: %s", sid, injectErr)
		}
	}
	if err != nil {
		return 0, err
	}
	if concluded {
		return turns.StepCompleted, nil
	}
	return turns.StepContinue, nil
}

// ResultText is a tool result's text, the way a CLI that made the call reads it.
func ResultText(result ToolResult) string {
	text := textOf(result.Content)
	if text == "" && result.IsError && result.Error != nil {
		text = result.Error.Message
	}
	return text
}

// MarshalToolResult is a result in the shape the log keeps it, for callers that
// hand it on.
func MarshalToolResult(result ToolResult) json.RawMessage {
	return mustJSON(map[string]any{"content": result.Content, "isError": result.IsError})
}
