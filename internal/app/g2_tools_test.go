package app

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/host"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// fakeTools are the tools the G2 tests give the host in place of P2.5's: probe
// (parallel-safe, waits on a gate), slow (exclusive, runs until stopped) and note
// (exclusive, counts its runs).
type fakeTools struct {
	mu        sync.Mutex
	active    int
	maxActive int
	gate      chan struct{}
	started   chan struct{}
	notes     atomic.Int32
}

func newFakeTools() *fakeTools {
	return &fakeTools{gate: make(chan struct{}), started: make(chan struct{}, 16)}
}

func schema(name string) llm.ToolSchema {
	return llm.ToolSchema{Name: name, Description: "A G2 fixture tool.", Parameters: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`)}
}

func (f *fakeTools) probe() agent.Tool {
	return agent.ToolFunc{Schema: schema("probe"), Safe: true, Run: func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
		f.mu.Lock()
		f.active++
		f.maxActive = max(f.maxActive, f.active)
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.active--
			f.mu.Unlock()
		}()
		select {
		case <-f.gate:
		case <-ctx.Done():
		}
		return agent.TextResult("probe " + string(call.Arguments)), nil
	}}
}

func (f *fakeTools) slow() agent.Tool {
	return agent.ToolFunc{Schema: schema("slow"), Run: func(ctx context.Context, _ agent.ToolCall) (agent.ToolResult, error) {
		f.started <- struct{}{}
		<-ctx.Done()
		return agent.TextResult("slow finished"), nil
	}}
}

func (f *fakeTools) note() agent.Tool {
	return agent.ToolFunc{Schema: schema("note"), Run: func(context.Context, agent.ToolCall) (agent.ToolResult, error) {
		f.notes.Add(1)
		return agent.TextResult("noted"), nil
	}}
}

func (f *fakeTools) counts() (active, maxActive int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active, f.maxActive
}

// hasToolResult reports a request that answers tool calls: its last user
// message ends with a tool result (a new prompt can follow a cut turn's results
// in the same message).
func hasToolResult(call fakemessages.Call) bool {
	var content []struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal([]byte(call.LastUserInput()), &content)
	return len(content) > 0 && content[len(content)-1].Type == "tool_result"
}

// TestG2ToolCalls is G2's tool calls (WORKSPACE-CAPABILITIES,
// DELEGATED-TOOL-DETAILS, BOT-DELIVERY-INBOX on the Go host) with the parts no
// frozen case covers: at most ten parallel calls with results in model order,
// no tools at max-tokens, ABORTED / ABORTED_BEFORE_DISPATCH when stopped, one
// retry for a call written as text, and the tool timeline read back.
func TestG2ToolCalls(t *testing.T) {
	tools := newFakeTools()
	cutter := seedBot{id: "bot-cutter", name: "Cutter", model: "deepseek-official/deepseek-flash"}
	h := newG2Host(t, lead, cutter)
	h.tools = func(r *host.Runtime) agent.Toolset {
		return host.NewToolset(r.AskUserTool(), tools.probe(), tools.slow(), tools.note())
	}
	h.start()
	part := h.part(lead.id)

	// SEM-TURN-006: twelve parallel-safe calls run ten at a time; results are
	// committed in the model's order.
	var ids []string
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if hasToolResult(call) {
			return "PARALLEL done."
		}
		var blocks []map[string]any
		for i := range 12 {
			block := fakemessages.ToolUse("", "probe", map[string]any{"n": i})
			ids = append(ids, block["id"].(string))
			blocks = append(blocks, block)
		}
		return blocks
	})
	h.call("send", map[string]any{"sessionId": lead.id, "text": "PARALLEL"}, nil)
	until(t, "ten probes run", func() bool { active, _ := tools.counts(); return active == 10 })
	time.Sleep(150 * time.Millisecond)
	if active, most := tools.counts(); active != 10 || most != 10 {
		t.Fatalf("%d probes run at once (at most %d), want 10", active, most)
	}
	st := h.state()
	if st.Activity[lead.id] != "working" {
		t.Fatalf("a Bot running tools shows %v", st.Activity[lead.id])
	}
	close(tools.gate)
	h.answer(lead.id, "PARALLEL done.")
	var order []string
	for _, result := range toolResults(h.events(part)) {
		order = append(order, result.CallID)
	}
	mustEqual(t, "results in model order", order, ids)
	final := calls(h.model, hasToolResult)
	if len(final) != 1 {
		t.Fatalf("%d requests carried tool results", len(final))
	}
	var sent []string
	for _, raw := range final[0].Request().Messages[len(final[0].Request().Messages)-1].Content {
		var block struct {
			Type      string `json:"type"`
			ToolUseID string `json:"tool_use_id"`
		}
		_ = json.Unmarshal(raw, &block)
		if block.Type == "tool_result" {
			sent = append(sent, block.ToolUseID)
		}
	}
	mustEqual(t, "results sent in model order", sent, ids)
	// SEM-LOG-002: each tool/result follows its tool/call.
	seen := map[string]bool{}
	for _, e := range h.events(part) {
		var data struct {
			CallID  string `json:"callId"`
			Message struct {
				ToolCallID string `json:"toolCallId"`
			} `json:"message"`
		}
		_ = json.Unmarshal(e.Data, &data)
		switch e.Type {
		case session.TypeToolCall:
			seen[data.CallID] = true
		case session.TypeToolResult:
			if !seen[data.Message.ToolCallID] {
				t.Fatalf("a result came before its call: %s", data.Message.ToolCallID)
			}
		}
	}

	// SEM-TURN-007: a reply cut at max tokens does not run its tool calls. (Its
	// calls stay unanswered in the log, as dsh leaves them, so it runs in a
	// conversation of its own: the DeepSeek wire refuses a later request over
	// them, on the JS host as on this one.)
	h.model.Respond(func(context.Context, fakemessages.Call) any {
		return fakemessages.Response{Blocks: []map[string]any{fakemessages.Text("Cut off while "), fakemessages.ToolUse("", "note", map[string]any{})}, StopReason: "max_tokens"}
	})
	cut := h.part(cutter.id)
	h.call("send", map[string]any{"sessionId": cutter.id, "text": "MAXTOKENS"}, nil)
	until(t, "the cut turn ends", func() bool { ends := endKinds(h.events(cut)); return len(ends) == 1 && ends[0] == "max-tokens" })
	if n := tools.notes.Load(); n != 0 || len(ofType(h.events(cut), session.TypeToolCall)) != 0 {
		t.Fatalf("a max-tokens step ran its tool %d times", n)
	}

	// SEM-CANCEL-004: a stopped turn's running call is ABORTED, the one it never
	// started ABORTED_BEFORE_DISPATCH.
	var slowID, noteID string
	h.model.Respond(func(context.Context, fakemessages.Call) any {
		slow, note := fakemessages.ToolUse("", "slow", map[string]any{}), fakemessages.ToolUse("", "note", map[string]any{})
		slowID, noteID = slow["id"].(string), note["id"].(string)
		return []map[string]any{slow, note}
	})
	h.call("send", map[string]any{"sessionId": lead.id, "text": "CANCEL"}, nil)
	select {
	case <-tools.started:
	case <-time.After(20 * time.Second):
		for _, e := range h.events(part) {
			t.Logf("%d %s %s", e.Seq, e.Type, clipText(string(e.Data), 300))
		}
		for _, c := range h.model.Calls() {
			t.Logf("call %s", clipText(c.LastUserInput(), 300))
		}
		t.Fatal("the slow tool did not start")
	}
	var stopped bool
	h.call("stop-chat", map[string]any{"botId": lead.id, "sessionId": part}, &stopped)
	if !stopped {
		t.Fatal("stop-chat stopped nothing")
	}
	h.idle(part)
	codes := map[string]string{}
	for _, result := range toolResults(h.events(part)) {
		codes[result.CallID] = result.Code
	}
	if codes[slowID] != agent.CodeToolAborted || codes[noteID] != agent.CodeToolAbortedBeforeCall || tools.notes.Load() != 0 {
		t.Fatalf("stopped calls: %v (notes %d)", codes, tools.notes.Load())
	}
	if ends := endKinds(h.events(part)); ends[len(ends)-1] != "aborted" {
		t.Fatalf("the stopped turn ended %v", ends)
	}

	// SEM-ROUTE-010: a tool call written as text gets one more turn, once.
	written := "<tool_call><function=note>\n</function></tool_call>"
	h.model.Respond(func(context.Context, fakemessages.Call) any { return written })
	h.call("send", map[string]any{"sessionId": lead.id, "text": "WRITTEN"}, nil)
	retried := func(c fakemessages.Call) bool {
		return strings.Contains(c.LastUserInput(), "Your last reply wrote a tool call as plain text")
	}
	h.model.Wait(t, "the retry", func(c []fakemessages.Call) bool { return len(fakemessages.Matching(c, retried)) == 1 })
	h.idle(part)
	time.Sleep(300 * time.Millisecond)
	h.idle(part)
	if n := len(calls(h.model, retried)); n != 1 {
		t.Fatalf("a written call was retried %d times", n)
	}

	// The tool timeline reads back (DELEGATED-TOOL-DETAILS, WORKSPACE-CAPABILITIES).
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if hasToolResult(call) {
			return "NOTE done."
		}
		return []map[string]any{fakemessages.Text("Taking a note."), fakemessages.ToolUse("", "note", map[string]any{"n": 7})}
	})
	h.call("send", map[string]any{"sessionId": lead.id, "text": "NOTE"}, nil)
	h.answer(lead.id, "NOTE done.")
	var tool chatItem
	for _, item := range h.chat(lead.id, map[string]any{"inlineTools": true}) {
		if item.Kind == "tool" && item.Name == "note" && item.Status == "completed" {
			tool = item
		}
	}
	if tool.Turn == 0 {
		t.Fatalf("the chat shows no tool row: %+v", h.chat(lead.id, map[string]any{"inlineTools": true}))
	}
	// The Go host keeps no execution history receipts yet (P4), so the call is
	// named by its id in the session log.
	for _, e := range ofType(h.events(part), session.TypeToolCall) {
		var data struct {
			CallID string `json:"callId"`
			Name   string `json:"name"`
			Turn   int64  `json:"turn"`
		}
		_ = json.Unmarshal(e.Data, &data)
		if data.Name == "note" && data.Turn == tool.Turn {
			tool.ToolID = data.CallID
		}
	}
	var detail struct {
		Input  string `json:"input"`
		Output string `json:"output"`
	}
	h.call("chat-tool", map[string]any{"botId": lead.id, "sessionId": part, "turn": tool.Turn, "toolId": tool.ToolID}, &detail)
	if !strings.Contains(detail.Output, "noted") || !strings.Contains(detail.Input, "7") {
		t.Fatalf("chat-tool read %+v", detail)
	}
	var process struct {
		Rows []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"events"`
	}
	h.call("turn-process", map[string]any{"botId": lead.id, "sessionId": part, "turn": tool.Turn}, &process)
	found := false
	for _, row := range process.Rows {
		found = found || (row.Type == "tool" && row.Name == "note")
	}
	if !found {
		t.Fatalf("turn-process read %+v", process)
	}
}

func clipText(text string, n int) string {
	if len(text) > n {
		return text[:n]
	}
	return text
}
