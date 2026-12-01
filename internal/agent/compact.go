package agent

// Condensing a session in place (contracts/semantics/compaction.md §1, §3):
// dsh-compaction-basic's region selection and transaction, its summarizer for
// sessions outside the team (subagents), and Godbot's checkpoint for Bot sessions
// (parts.js writeCheckpoint and summaryThrough). A Bot session never gets dsh's
// automatic pressure or overflow pass; only the custodian condenses it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

// dsh-compaction-basic defaults (config.ts).
const (
	dshThresholdRatio = 0.8
	dshHeadroomTokens = 65_536
	dshRetainRatio    = 0.16
	dshSummaryTokens  = 65_536 // maxTokens = headroomTokens
	dshRetries        = 1      // compactionRetries
)

// RefuseCompaction is what /compact answers on a Bot session (parts.js).
const RefuseCompaction = "A Bot conversation makes room on its own, and read_own_chat searches all of it."

// refusal is an error whose text is shown as it is.
type refusal string

func (r refusal) Error() string { return string(r) }

// NoSummary is the checkpoint a model switch gets when no route could write one.
const NoSummary = "(No summary was written: no model was free to write it, so the messages the earlier part sent you are carried over word for word below. Read it from them, and read_own_chat finds the rest.)"

// compactionInstruction is dsh-compaction-basic COMPACTION_INSTRUCTION.
var compactionInstruction = strings.Join([]string{
	"You are now acting as a compaction engine for this AI coding assistant. Condense the conversation ABOVE into a structured checkpoint that lets another model resume the work with no loss of essential context.",
	"",
	"Output EXACTLY the Markdown structure below: keep every section, in order. Use terse bullets, not prose paragraphs. Write \"(none)\" for an empty section — never drop a section.",
	"",
	"## Primary Request and Intent",
	"- [the user's original and evolving goals; quote verbatim where the exact wording matters]",
	"",
	"## Key Technical Concepts",
	"- [technologies, frameworks, patterns, and conventions in play]",
	"",
	"## Files and Code",
	"- [exact path: why it matters, key changes or snippets]",
	"",
	"## Errors and Fixes",
	"- [error: how it was resolved, plus any related user feedback]",
	"",
	"## Pending Jobs",
	"- [explicitly requested work not yet completed]",
	"",
	"## Current Work",
	"- [precisely what was in progress at this checkpoint]",
	"",
	"## Next Step",
	"- [the single next action, directly in line with the most recent request, or \"(none)\"]",
	"",
	"## Critical Context",
	"- [decisions and their rationale, constraints, user preferences, open questions, data needed to continue]",
	"",
	"Rules:",
	"- Write concise English engineering prose. Preserve exact file paths, commands, error strings, identifiers, numeric values, function signatures, and syntax fragments.",
	"- Capture user feedback and explicit instructions faithfully, especially corrections.",
	"- Do NOT mention this summarization request or that the context was compacted.",
	"- Output only the checkpoint text: do not call any tool or take any other action.",
	"- If the conversation already contains a <compacted-summary> block, it is a PRIOR checkpoint. Do not copy it forward verbatim: preserve still-true facts, drop stale ones, and merge newer information into a single consolidated summary under the same structure.",
}, "\n")

const checkpointPreamble = "This is an automatically generated checkpoint condensing an earlier span of the conversation to free up context. Treat the captured context as established background and build on it without restating it. Continue the task directly from the messages that follow, without acknowledging this checkpoint."

// frameSummary is dsh-compaction-basic frameSummary.
func frameSummary(summary []llm.Block) []llm.Block {
	out := []llm.Block{llm.Text(checkpointPreamble + "\n\n" + summaryTag)}
	out = append(out, summary...)
	return append(out, llm.Text("</compacted-summary>"))
}

// measure is the conversation meter (dsh-token-meter measure): the last model
// call's reported usage, when the message it priced is still on the surface and
// nothing before it was replaced since, plus an estimate of every node after it;
// otherwise an estimate of the whole surface.
func measure(log []session.Event, surface []session.Node) int {
	onSurface := map[int64]bool{}
	for _, n := range surface {
		onSurface[n.Seq] = true
	}
	baseSeq, base := int64(-1), 0
	for i := len(log) - 1; i >= 0; i-- {
		event := log[i]
		if event.Type != session.TypeAssistantMessage {
			continue
		}
		var data struct {
			Usage *llm.Usage `json:"usage"`
		}
		_ = json.Unmarshal(event.Data, &data)
		if data.Usage == nil {
			continue
		}
		replaced := slices.ContainsFunc(log[i+1:], func(e session.Event) bool { return e.SurfaceOp != nil && e.SurfaceOp.Replace })
		if onSurface[event.Seq] && !replaced {
			u := data.Usage
			base = u.InputTokens + u.OutputTokens
			if u.CacheReadTokens != nil {
				base += *u.CacheReadTokens
			}
			if u.CacheWriteTokens != nil {
				base += *u.CacheWriteTokens
			}
			baseSeq = event.Seq
		}
		break
	}
	total := base
	for _, n := range surface {
		if n.Visible && n.Seq > baseSeq {
			total += llm.EstimateMessage(n.Message)
		}
	}
	return total
}

// dshSpec is dsh-compaction-basic's threshold and retained tail for a route;
// ok is false for a model without a declared window.
func dshSpec(route Route) (threshold, retain int, ok bool) {
	window := route.Info.ContextWindow
	if window <= 0 {
		return 0, 0, false
	}
	budget := window - route.reserve()
	pressure := budget - dshHeadroomTokens
	threshold = int(math.Floor(math.Min(float64(window)*dshThresholdRatio, float64(pressure))))
	retain = int(math.Floor(float64(budget) * dshRetainRatio))
	return threshold, retain, true
}

// selectRegion is dsh selectCompactableRange: the range from the first
// non-system node that leaves a tail of at least retain tokens, never splitting a
// tool call from its result.
func selectRegion(surface []session.Node, retain int) (start, end int64, ok bool) {
	if len(surface) == 0 {
		return 0, 0, false
	}
	first := 0
	if surface[0].Type == session.TypeSystemMessage {
		first = 1
	}
	accumulated, keep := 0, len(surface)
	for i := len(surface) - 1; i >= 0; i-- {
		if surface[i].Visible {
			accumulated += llm.EstimateMessage(surface[i].Message)
		}
		keep = i
		if accumulated >= retain {
			break
		}
	}
	if keep <= first {
		return 0, 0, false
	}
	// balanced[i]: no tool call is open before node i.
	balanced := make([]bool, len(surface)+1)
	open := 0
	balanced[0] = true
	for i, n := range surface {
		switch n.Type {
		case session.TypeAssistantMessage:
			open += len(toolCalls(n.Message.Content))
		case session.TypeToolResult:
			open--
		}
		balanced[i+1] = open == 0
	}
	for keep > first && !balanced[keep] {
		keep--
	}
	if keep <= first {
		return 0, 0, false
	}
	return surface[first].Seq, surface[keep-1].Seq, true
}

// summary is what a summarizer returns for the compaction/summary record.
type summary struct {
	content   []llm.Block // the replacement message's text
	raw       []llm.Block
	llmCall   bool
	provider  string
	model     string
	maxTokens int
	usage     *llm.Usage
}

// summarizer writes the summary of one region: region is the surface from its
// first node through end, head the system node before it.
type summarizer func(ctx context.Context, head []llm.Message, region []session.Node, surface []session.Node, tools []llm.ToolSchema) (summary, error)

// appender appends to a session: through the running step when there is one.
type appender func(ctx context.Context, drafts ...session.Draft) ([]session.Event, error)

// compactRegion is dsh's compaction transaction (region.ts compactSurfaceRegion):
// compaction/start, the summary, compaction/summary, the checkpoint user message
// replacing the region, compaction/end; a failure closes with an error.
func (x *Executor) compactRegion(ctx context.Context, sessionID string, write appender, turn *int64, start, end int64, summarize summarizer, tools []llm.ToolSchema) error {
	log, err := x.read(ctx, sessionID)
	if err != nil {
		return err
	}
	surface, err := session.Surface(log)
	if err != nil {
		return err
	}
	var head []llm.Message
	var region []session.Node
	in := false
	for _, n := range surface {
		if n.Seq == start {
			in = true
		}
		if in {
			region = append(region, n)
		} else if n.Type == session.TypeSystemMessage && n.Visible {
			head = append(head, n.Message)
		}
		if n.Seq == end {
			break
		}
	}
	if len(region) == 0 {
		return errors.New("compaction: the region is not on the surface")
	}
	id := x.cfg.NewID()
	lifecycle := map[string]any{"compactionId": id, "turn": nil}
	if turn != nil {
		lifecycle["turn"] = *turn
	}
	started, err := write(ctx, session.Draft{Type: "compaction/start", Data: lifecycle})
	if err != nil {
		return err
	}
	fail := func(cause error) error {
		closing := map[string]any{"compactionId": id, "turn": lifecycle["turn"], "error": cause.Error()}
		if _, err := write(context.WithoutCancel(ctx), session.Draft{Type: "compaction/end", Data: closing}); err != nil {
			return errors.Join(cause, err)
		}
		return cause
	}
	written, err := summarize(ctx, head, region, surface, tools)
	if err != nil {
		return fail(err)
	}
	var shadowed []int64
	shadowedTokens := 0
	for _, n := range region {
		shadowed = append(shadowed, n.Seq)
		if n.Visible {
			shadowedTokens += llm.EstimateMessage(n.Message)
		}
	}
	checkpoint := llm.Message{ID: x.cfg.NewID(), Role: llm.RoleUser, Content: frameSummary(written.content),
		Source: mustJSON(map[string]string{"kind": "compact-checkpoint", "compactionId": id})}
	if llm.EstimateMessage(checkpoint) >= shadowedTokens {
		return fail(fmt.Errorf("the checkpoint (%d tokens) is not smaller than the messages it replaces (%d tokens)", llm.EstimateMessage(checkpoint), shadowedTokens))
	}
	record := map[string]any{
		"compactionId": id, "summary": written.content,
		"shadowedRange": map[string]int64{"start": start, "end": end}, "shadowedSeqs": shadowed,
		"shadowedTokenCount": shadowedTokens, "provider": written.provider, "model": written.model,
	}
	if written.raw != nil {
		record["rawOutput"] = written.raw
	}
	if written.llmCall {
		record["llmStreamCall"] = true
	}
	if written.maxTokens > 0 {
		record["maxTokens"] = written.maxTokens
	}
	if written.usage != nil {
		record["usage"] = written.usage
	}
	events, err := write(ctx, session.Draft{Type: "compaction/summary", Data: record})
	if err != nil {
		return fail(err)
	}
	sources := append([]int64{started[0].Seq, events[0].Seq}, shadowed...)
	if _, err := write(ctx, session.Draft{Type: session.TypeUserMessage, Data: checkpoint, SurfaceOp: session.Replace(start, end), SourceEventSeqs: sources}); err != nil {
		return fail(err)
	}
	_, err = write(ctx, session.Draft{Type: "compaction/end", Data: lifecycle})
	return err
}

// call runs one auxiliary model request to its end.
func (x *Executor) call(ctx context.Context, open func(context.Context, llm.Request) (llm.Stream, error), req llm.Request) (*assembly, error) {
	stream, err := open(ctx, req)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	a := newAssembly()
	for {
		chunk, err := stream.Recv()
		if err != nil {
			if errors.Is(err, errEOF) {
				break
			}
			return nil, err
		}
		a.push(chunk, x.now())
	}
	finish := a.finished()
	if finish.Kind == llm.FinishError || finish.Kind == llm.FinishAborted {
		if finish.Failure != nil {
			return nil, finish.Failure
		}
		return nil, fmt.Errorf("the model request ended %s", finish.Kind)
	}
	return a, nil
}

// dshSummarizer is dsh's summarizeWithLlm: the region after the system head,
// then the compaction instruction, on the session's last route.
func (x *Executor) dshSummarizer(sessionID string, route Route, open func(context.Context, llm.Request) (llm.Stream, error)) summarizer {
	return func(ctx context.Context, head []llm.Message, region []session.Node, _ []session.Node, tools []llm.ToolSchema) (summary, error) {
		messages := append([]llm.Message(nil), head...)
		for _, n := range region {
			if n.Visible {
				messages = append(messages, n.Message)
			}
		}
		messages = x.project(messages, acceptsImages(route.Info))
		messages = append(messages, llm.Message{Role: llm.RoleUser, Content: []llm.Block{llm.Text(compactionInstruction)}})
		req := llm.Request{Provider: route.Provider, Model: route.Model, Messages: messages, Tools: tools, MaxTokens: dshSummaryTokens,
			SessionID: sessionID, Purpose: "compaction", ResolveImage: x.resolveImage}
		a, err := x.call(ctx, open, req)
		if err != nil {
			return summary{}, err
		}
		if a.finished().Kind == llm.FinishMaxTokens {
			return summary{}, errors.New("summarization truncated at the token cap (incomplete checkpoint)")
		}
		raw := a.content()
		var text []llm.Block
		for _, block := range raw {
			if block.Type == llm.BlockText {
				text = append(text, block)
			}
		}
		if strings.TrimSpace(textOf(text)) == "" {
			return summary{}, errors.New("summarization produced no text summary content")
		}
		return summary{content: text, raw: raw, llmCall: true, provider: route.Provider, model: route.Model, maxTokens: dshSummaryTokens, usage: a.usage}, nil
	}
}

// lastRoute is the route of the session's last request header.
func lastRoute(log []session.Event) (provider, model string, maxTokens int, effort string, tools []llm.ToolSchema, ok bool) {
	for i := len(log) - 1; i >= 0; i-- {
		if log[i].Type != session.TypeRequestHeader {
			continue
		}
		var data struct {
			Header struct {
				Config struct {
					Provider        string `json:"provider"`
					Model           string `json:"model"`
					MaxTokens       int    `json:"maxTokens"`
					ReasoningEffort string `json:"reasoningEffort"`
				} `json:"config"`
				Tools []llm.ToolSchema `json:"tools"`
			} `json:"header"`
		}
		if json.Unmarshal(log[i].Data, &data) != nil || data.Header.Config.Provider == "" {
			return "", "", 0, "", nil, false
		}
		c := data.Header.Config
		return c.Provider, c.Model, c.MaxTokens, c.ReasoningEffort, data.Header.Tools, true
	}
	return "", "", 0, "", nil, false
}

// sessionRoute is the session's last route, resolved; ok is false before the
// session called a model.
func (x *Executor) sessionRoute(ctx context.Context, log []session.Event) (Route, []llm.ToolSchema, bool) {
	provider, model, maxTokens, effort, tools, ok := lastRoute(log)
	if !ok {
		return Route{}, nil, false
	}
	route, err := x.cfg.Routes.Resolve(ctx, provider, model)
	if err != nil {
		route = Route{Provider: provider, Model: model}
	}
	route.MaxTokens, route.ReasoningEffort = maxTokens, effort
	return route, tools, true
}

// compactPressure is dsh's automatic pass for a session outside the team: before
// a step, past the route's threshold, the oldest messages are condensed until the
// session is below it. It does nothing for a session that never called a model.
func (x *Executor) compactPressure(ctx context.Context, sessionID string, write appender, turn int64, open func(context.Context, llm.Request) (llm.Stream, error)) error {
	return x.compactPressureAt(ctx, sessionID, write, &turn, open)
}

func (x *Executor) compactPressureAt(ctx context.Context, sessionID string, write appender, turn *int64, open func(context.Context, llm.Request) (llm.Stream, error)) error {
	log, err := x.read(ctx, sessionID)
	if err != nil {
		return err
	}
	route, tools, ok := x.sessionRoute(ctx, log)
	if !ok {
		return nil
	}
	threshold, retain, ok := dshSpec(route)
	if !ok {
		return nil
	}
	for attempt := 0; attempt <= dshRetries; attempt++ {
		log, err = x.read(ctx, sessionID)
		if err != nil {
			return err
		}
		surface, err := session.Surface(log)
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
		if err := x.compactRegion(ctx, sessionID, write, turn, start, end, x.dshSummarizer(sessionID, route, open), tools); err != nil {
			return err
		}
	}
	return nil
}

// compactOverflow is dsh's context-overflow pass: everything but the system head,
// retaining nothing. It reports whether a checkpoint landed.
func (x *Executor) compactOverflow(ctx context.Context, sessionID string, write appender, turn *int64, summarize func(Route) summarizer) (bool, error) {
	log, err := x.read(ctx, sessionID)
	if err != nil {
		return false, err
	}
	route, tools, ok := x.sessionRoute(ctx, log)
	if !ok {
		return false, nil
	}
	surface, err := session.Surface(log)
	if err != nil {
		return false, err
	}
	start, end, found := selectRegion(surface, 0)
	if !found {
		return false, nil
	}
	if err := x.compactRegion(ctx, sessionID, write, turn, start, end, summarize(route), tools); err != nil {
		return false, err
	}
	return true, nil
}

// Compact is /compact (compactNow): a Bot session refuses it, since only the
// custodian condenses one; any other session is condensed whole while idle.
func (x *Executor) Compact(ctx context.Context, sessionID string) error {
	if _, ok := x.cust.place(sessionID); ok {
		return refusal(RefuseCompaction)
	}
	if x.engine.Running(sessionID) {
		return errors.New("manual compaction: the session already has an open turn")
	}
	write := func(ctx context.Context, drafts ...session.Draft) ([]session.Event, error) {
		return x.cfg.Log.Append(ctx, sessionID, drafts...)
	}
	_, err := x.compactOverflow(ctx, sessionID, write, nil, func(r Route) summarizer {
		return x.dshSummarizer(sessionID, r, x.models())
	})
	return err
}

// CompactIfNeeded is dsh's automatic entry (compactIfNeeded with trigger pressure
// or context-overflow): it does nothing on a team session and reports whether a
// checkpoint landed on any other.
func (x *Executor) CompactIfNeeded(ctx context.Context, sessionID, trigger string) (bool, error) {
	if _, ok := x.cust.place(sessionID); ok {
		return false, nil
	}
	write := func(ctx context.Context, drafts ...session.Draft) ([]session.Event, error) {
		return x.cfg.Log.Append(ctx, sessionID, drafts...)
	}
	if trigger == "context-overflow" {
		return x.compactOverflow(ctx, sessionID, write, nil, func(r Route) summarizer {
			return x.dshSummarizer(sessionID, r, x.models())
		})
	}
	before, err := x.read(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if err := x.compactPressureAt(ctx, sessionID, write, nil, x.models()); err != nil {
		return false, err
	}
	after, err := x.read(ctx, sessionID)
	return len(after) > len(before), err
}
