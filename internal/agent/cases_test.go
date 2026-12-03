package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/semspec"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/testutil/fakemodel"
	"github.com/renjiegod/godbot/internal/turns"
)

type countingHistory struct {
	Log
	fullReads atomic.Int64
	rows      atomic.Int64
	end       atomic.Int64
}

func (log *countingHistory) Read(ctx context.Context, id string, from int64) ([]session.Event, error) {
	events, err := log.Log.Read(ctx, id, from)
	if from == 0 {
		log.fullReads.Add(1)
	}
	log.rows.Add(int64(len(events)))
	if len(events) > 0 {
		log.end.Store(events[len(events)-1].Seq + 1)
	}
	return events, err
}

func TestModelStepReadsHistoricalPrefixOnce(t *testing.T) {
	var log countingHistory
	h := newHarness(t, withConfig(func(cfg *Config) {
		log.Log = cfg.Log
		cfg.Log = &log
	}))
	id := h.bot("worker")
	drafts := make([]session.Draft, 1000)
	for i := range drafts {
		drafts[i] = session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append,
			Data: llm.Message{ID: fmt.Sprintf("prior-%d", i), Role: llm.RoleUser, Content: []llm.Block{llm.Text("prior")}}}
	}
	if _, err := h.db.Append(t.Context(), id, drafts...); err != nil {
		t.Fatal(err)
	}
	sampled := make(chan [3]int64, 1)
	h.model.say(reply{text: "ok", before: func() {
		sampled <- [3]int64{log.fullReads.Load(), log.rows.Load(), log.end.Load()}
	}})
	h.prompt(id, "next")
	h.settle()
	select {
	case counts := <-sampled:
		if counts[0] != 1 || counts[1] < int64(len(drafts)) || counts[1] != counts[2] {
			t.Fatalf("before the model call: %d full reads, %d rows read for a log of %d events", counts[0], counts[1], counts[2])
		}
		t.Logf("before the model call: %d full read, %d event rows", counts[0], counts[1])
	default:
		t.Fatal("model did not receive the next step")
	}
}

// TestSemanticCases runs the internal/agent cases of contracts/semantics/test-cases.md.
func TestSemanticCases(t *testing.T) {
	semspec.Run(t, "internal/agent", map[string]func(*testing.T){
		"SEM-TURN-006":   testNoStepCapParallelTen,
		"SEM-TURN-007":   testMaxTokensSticky,
		"SEM-TURN-010":   testRetryKeepsInput,
		"SEM-CANCEL-004": testCancelToolResults,
		"SEM-CANCEL-005": testCancelKeepsPrefix,
		"SEM-SUB-002":    testSettlementWakesParent,
		"SEM-CMP-001":    testLines,
		"SEM-CMP-002":    testBotSessionsSkipDshCompaction,
		"SEM-CMP-003":    testModelSwitchCheckpoint,
		"SEM-CMP-004":    testCheckpointNumber,
		"SEM-CMP-005":    testEndOfTurnCheck,
		"SEM-CMP-006":    testStewardFailure,
		"SEM-CMP-007":    testReadDecision,
		"SEM-CMP-008":    testHardLineBeforeStep,
		"SEM-CMP-009":    testOverflowSwitch,
		"SEM-CMP-010":    testImageRescue,
		"SEM-CMP-011":    testNoteFailure,
		"SEM-CMP-012":    testHandoffPackage,
		"SEM-CMP-013":    testHandoffAck,
		"SEM-CMP-014":    testForwardAndRollback,
		"SEM-CMP-015":    testHeldInputAfterRestart,
		"SEM-CMP-016":    testConversationID,
		"SEM-CMP-017":    testNewSession,
		"SEM-CMP-019":    testCutOffSwitch,
		"SEM-CMP-020":    testGrowthGate,
		"SEM-CMP-021":    testFolderAndEngine,
		"SEM-CMP-022":    testTakenOverStep,
	})
}

// fixtureRoute routes a session to the frozen Messages fixture as the DeepSeek
// provider the e2e host uses.
func fixtureHarness(t *testing.T, options ...option) (*harness, *fakemodel.Model) {
	t.Helper()
	m := fakemodel.Start(t)
	catalog := llm.NewCatalog(llm.Provider{ID: "deepseek-official", Protocol: llm.DeepSeek, Config: llm.Config{BaseURL: m.URL, APIKey: "fixture-key"}})
	h := newHarness(t, append([]option{withModels(&Gateway{Catalog: catalog})}, options...)...)
	h.routes.set("", Route{Provider: "deepseek-official", Model: "deepseek-flash",
		Info: llm.ModelInfo{ContextWindow: 1_000_000, DefaultMaxTokens: 8192, InputModalities: []string{"text"}}})
	return h, m
}

// SEM-TURN-006: no step limit; at most ten parallel tool calls at once; results
// in model order.
func testNoStepCapParallelTen(t *testing.T) {
	h, m := fixtureHarness(t)
	chat := h.bot("ada")
	var inflight, peak atomic.Int64
	reached := make(chan struct{})
	var once sync.Once
	h.tools.add(echoTool("probe", true), ToolFunc{Safe: true,
		Schema: llm.ToolSchema{Name: "slow", Description: "Slow.", Parameters: json.RawMessage(`{"type":"object"}`)},
		Run: func(ctx context.Context, call ToolCall) (ToolResult, error) {
			n := inflight.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			if n >= DefaultMaxParallelToolCalls {
				once.Do(func() { close(reached) })
			}
			select {
			case <-reached:
			case <-time.After(5 * time.Second):
			}
			var args struct{ N int }
			_ = json.Unmarshal(call.Arguments, &args)
			time.Sleep(time.Duration(12-args.N) * time.Millisecond)
			inflight.Add(-1)
			return TextResult(fmt.Sprint("slow ", args.N)), nil
		}})
	const steps = 55
	for i := range steps {
		m.Reply(t, []map[string]any{{"type": "tool_use", "id": fmt.Sprintf("toolu_p%d", i), "name": "probe", "input": map[string]any{"n": i}}})
	}
	var slow []map[string]any
	for i := range 12 {
		slow = append(slow, map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_s%d", i), "name": "slow", "input": map[string]any{"n": i}})
	}
	m.Reply(t, slow)
	m.Reply(t, "All done.")
	h.prompt(chat, "Run the probes.")
	h.settle()
	events := h.events(chat)
	if end := lastEnd(t, events); end.Kind != turns.EndCompleted {
		t.Fatalf("turn ended %+v", end)
	}
	if n := len(ofType(events, session.TypeStepStart)); n != steps+2 {
		t.Fatalf("%d steps, want %d", n, steps+2)
	}
	if got := peak.Load(); got != DefaultMaxParallelToolCalls {
		t.Fatalf("%d tool calls ran at once, want %d", got, DefaultMaxParallelToolCalls)
	}
	var order []string
	for _, e := range ofType(events, session.TypeToolResult) {
		message, _ := resultOf(e)
		if strings.HasPrefix(message.ToolCallID, "toolu_s") {
			order = append(order, message.ToolCallID)
		}
	}
	var want []string
	for i := range 12 {
		want = append(want, fmt.Sprintf("toolu_s%d", i))
	}
	mustEqual(t, "slow results in model order", order, want)
	if calls := m.Calls(); len(calls) != steps+2 {
		t.Fatalf("the fixture saw %d requests", len(calls))
	}
}

// SEM-TURN-007: a step cut at the output limit keeps its message, runs none of
// its tool calls, and the turn ends max-tokens even when a later step finishes.
func testMaxTokensSticky(t *testing.T) {
	h := newHarness(t)
	chat := h.bot("ada")
	h.tools.add(echoTool("echo", true))
	h.model.say(reply{text: "I will call", calls: []llm.Block{call("c1", "echo", `{"x":1}`)}, finish: llm.FinishMaxTokens,
		before: func() {
			// A job notice joins the next step (a user steer would cut the stream).
			_ = h.e.Inject(context.Background(), chat, turns.Message{Role: llm.RoleUser, Content: []llm.Block{llm.Text("job finished")}, Source: json.RawMessage(`{"kind":"tool-jobs","form":"notice"}`)})
		}},
		reply{text: "Finished the rest."})
	h.prompt(chat, "Go.")
	h.settle()
	events := h.events(chat)
	if n := len(ofType(events, session.TypeToolCall)); n != 0 {
		t.Fatalf("%d tool calls ran", n)
	}
	messages := ofType(events, session.TypeAssistantMessage)
	if len(messages) != 2 {
		t.Fatalf("assistant messages %v", types(events))
	}
	first, _ := assistantOf(messages[0])
	if len(toolCalls(first.Content)) != 1 {
		t.Fatalf("the cut message lost its call: %+v", first.Content)
	}
	if n := len(ofType(events, session.TypeStepStart)); n != 2 {
		t.Fatalf("%d steps", n)
	}
	if end := lastEnd(t, events); end.Kind != turns.EndMaxTokens {
		t.Fatalf("turn ended %+v, want max-tokens", end)
	}
}

// SEM-TURN-010: a retried request repeats the step without its input again, with
// llm/retry records around the wait.
func testRetryKeepsInput(t *testing.T) {
	h, m := fixtureHarness(t)
	policy := llm.DefaultRetryPolicy()
	route := Route{Provider: "deepseek-official", Model: "deepseek-flash", Retry: &policy,
		Info: llm.ModelInfo{ContextWindow: 1_000_000, DefaultMaxTokens: 8192, InputModalities: []string{"text"}}}
	h.routes.set("", route)
	chat := h.bot("ada")
	m.Fail(t, 503, "Service unavailable", 0)
	m.Reply(t, "Recovered.")
	h.prompt(chat, "Hello there.")
	h.settle()
	events := h.events(chat)
	var seen []string
	for _, kind := range types(events) {
		switch kind {
		case session.TypeUserMessage, session.TypeAssistantAttempt, session.TypeAssistantMessage, "llm/retry", "llm/retry-started":
			seen = append(seen, kind)
		}
	}
	mustEqual(t, "step events", seen, []string{session.TypeUserMessage, session.TypeAssistantAttempt, "llm/retry", "llm/retry-started", session.TypeAssistantMessage})
	retry := ofType(events, "llm/retry")[0]
	if field(retry, "mode") != "normal" || field(retry, "retry") != "1" || !strings.Contains(field(retry, "failure"), `"SERVER"`) {
		t.Fatalf("llm/retry %s", retry.Data)
	}
	if field(ofType(events, "llm/retry-started")[0], "retryId") != field(retry, "retryId") {
		t.Fatal("the retry records do not share their id")
	}
	if end := lastEnd(t, events); end.Kind != turns.EndCompleted {
		t.Fatalf("turn ended %+v", end)
	}
	calls := m.Calls()
	if len(calls) != 2 {
		t.Fatalf("the fixture saw %d requests", len(calls))
	}
	for _, c := range calls {
		if strings.Count(string(c.Body), "Hello there.") != 1 {
			t.Fatalf("request carries the input %d times: %s", strings.Count(string(c.Body), "Hello there."), c.Body)
		}
	}
	if len(h.sleeps) != 1 {
		t.Fatalf("waited %v", h.sleeps)
	}
}

// SEM-CANCEL-004: a stopped step's started call ends ABORTED after its body ran;
// the call never started gets a synthetic call and an ABORTED_BEFORE_DISPATCH result.
func testCancelToolResults(t *testing.T) {
	h := newHarness(t)
	chat := h.bot("ada")
	entered := make(chan struct{})
	var finished atomic.Bool
	h.tools.add(ToolFunc{Schema: llm.ToolSchema{Name: "wait", Description: "Wait.", Parameters: json.RawMessage(`{"type":"object"}`)},
		Run: func(ctx context.Context, _ ToolCall) (ToolResult, error) {
			close(entered)
			<-ctx.Done()
			finished.Store(true)
			return TextResult("finished anyway"), nil
		}}, echoTool("echo", false))
	h.model.say(reply{calls: []llm.Block{call("c1", "wait", "{}"), call("c2", "echo", "{}")}})
	h.prompt(chat, "Do both.")
	h.wait(entered)
	if err := h.e.Cancel(context.Background(), chat, turns.Cause{Kind: turns.CauseUser}, true); err != nil {
		t.Fatal(err)
	}
	h.settle()
	events := h.events(chat)
	if !finished.Load() {
		t.Fatal("the started body did not run to its end")
	}
	calls := ofType(events, session.TypeToolCall)
	results := ofType(events, session.TypeToolResult)
	if len(calls) != 2 || len(results) != 2 {
		t.Fatalf("events %v", types(events))
	}
	for i, want := range []string{CodeToolAborted, CodeToolAbortedBeforeCall} {
		message, info := resultOf(results[i])
		if !message.IsError || info["code"] != want || message.ToolCallID != fmt.Sprint("c", i+1) {
			t.Fatalf("result %d: %s", i, results[i].Data)
		}
	}
	if end := lastEnd(t, events); end.Kind != turns.EndAborted {
		t.Fatalf("turn ended %+v", end)
	}
}

// SEM-CANCEL-005: a cut stream keeps its visible prefix without tool calls; with
// nothing visible it is an attempt.
func testCancelKeepsPrefix(t *testing.T) {
	var mu sync.Mutex
	var frames []Frame
	h := newHarness(t, withConfig(func(c *Config) {
		c.Live = func(f Frame) {
			mu.Lock()
			defer mu.Unlock()
			frames = append(frames, f)
		}
	}))
	chat := h.bot("ada")
	entered := make(chan struct{})
	h.model.say(reply{text: "Half an answer", calls: []llm.Block{call("c1", "echo", "{}")}, block: true, entered: entered})
	h.prompt(chat, "Answer slowly.")
	h.wait(entered)
	_ = h.e.Cancel(context.Background(), chat, turns.Cause{Kind: turns.CauseUser}, true)
	h.settle()
	events := h.events(chat)
	messages := ofType(events, session.TypeAssistantMessage)
	if len(messages) != 1 {
		t.Fatalf("events %v", types(events))
	}
	message, data := assistantOf(messages[0])
	if string(data["interrupted"]) != "true" || textOf(message.Content) != "Half an answer" || len(toolCalls(message.Content)) != 0 {
		t.Fatalf("interrupted message %s", messages[0].Data)
	}
	mu.Lock()
	var kinds []string
	for _, f := range frames {
		kinds = append(kinds, f.Type+f.Outcome)
	}
	mu.Unlock()
	if len(kinds) < 3 || kinds[0] != "start" || kinds[len(kinds)-1] != "end"+session.TypeAssistantMessage {
		t.Fatalf("live frames %v", kinds)
	}
	empty := make(chan struct{})
	h.model.say(reply{block: true, entered: empty})
	h.prompt(chat, "Again.")
	h.wait(empty)
	_ = h.e.Cancel(context.Background(), chat, turns.Cause{Kind: turns.CauseUser}, true)
	h.settle()
	events = h.events(chat)
	if n := len(ofType(events, session.TypeAssistantMessage)); n != 1 {
		t.Fatalf("a cut stream with nothing visible wrote a message: %v", types(events))
	}
	if n := len(ofType(events, session.TypeAssistantAttempt)); n != 1 {
		t.Fatalf("attempts %v", types(events))
	}
}

// SEM-SUB-002: a subagent's settlement starts a turn of an idle parent, joins a
// running parent's turn, and is dropped for a parent that is gone.
func testSettlementWakesParent(t *testing.T) {
	setup := func(t *testing.T) (*harness, string) {
		h := newHarness(t)
		h.tools.add(h.x.SubagentTool())
		chat := h.bot("ada")
		return h, chat
	}
	delegate := reply{calls: []llm.Block{call("s1", "subagent", `{"description":"Count files","prompt":"child task: count the files"}`)}}
	childAnswer := func(req llm.Request) (reply, bool) {
		for _, m := range req.Messages {
			if m.Role == llm.RoleUser && strings.Contains(textOf(m.Content), "child task") && !strings.HasPrefix(req.SessionID, "chat-") {
				return reply{text: "There are 3 files."}, true
			}
		}
		return reply{}, false
	}
	settled := func(m llm.Message) bool { return decodeSource(m).Kind == turns.KindSubagentSettled }

	t.Run("idle parent", func(t *testing.T) {
		h, chat := setup(t)
		hold := make(chan struct{})
		h.model.respond = func(req llm.Request) (reply, bool) {
			r, ok := childAnswer(req)
			r.hold = hold
			return r, ok
		}
		h.model.say(delegate, reply{text: "Delegated."}, reply{text: "The helper counted 3 files."})
		h.prompt(chat, "Count my files.")
		h.waitFor("the parent's turn to end", func() bool { return len(turnEnds(h.events(chat))) == 1 && !h.e.Running(chat) })
		close(hold)
		h.settle()
		events := h.events(chat)
		if n := len(ofType(events, session.TypeTurnStart)); n != 2 {
			t.Fatalf("parent turns %d: %v", n, types(events))
		}
		notice := userMessages(events)[1]
		if !settled(notice) || !strings.Contains(textOf(notice.Content), "Background subagent agent-1 finished") || !strings.Contains(textOf(notice.Content), "There are 3 files.") {
			t.Fatalf("notice %+v", notice)
		}
		if catalog := ofType(events, "subagent/catalog"); len(catalog) != 1 || field(catalog[0], "label") != "Count files" {
			t.Fatalf("catalog %v", types(events))
		}
	})

	t.Run("running parent", func(t *testing.T) {
		h, chat := setup(t)
		h.model.respond = childAnswer
		release := make(chan struct{})
		h.model.say(delegate, reply{text: "Still working.", hold: release}, reply{text: "Got the count."})
		h.prompt(chat, "Count my files.")
		h.waitFor("the notice to wait in the running turn", func() bool {
			nextStep, _, _ := h.e.Pending(context.Background(), chat)
			return len(nextStep) == 1 && settled(nextStep[0])
		})
		close(release)
		h.settle()
		events := h.events(chat)
		if n := len(ofType(events, session.TypeTurnStart)); n != 1 {
			t.Fatalf("parent turns %d", n)
		}
		if users := userMessages(events); len(users) != 2 || !settled(users[1]) {
			t.Fatalf("user messages %v", userTexts(events))
		}
	})

	t.Run("parent gone", func(t *testing.T) {
		h, chat := setup(t)
		hold := make(chan struct{})
		h.model.respond = func(req llm.Request) (reply, bool) {
			r, ok := childAnswer(req)
			r.hold = hold
			return r, ok
		}
		h.model.say(delegate, reply{text: "Delegated."})
		h.prompt(chat, "Count my files.")
		h.waitFor("the child to start", func() bool { return len(h.x.Children(chat)) == 1 })
		h.x.Detach(chat)
		close(hold)
		h.settle()
		events := h.events(chat)
		if n := len(ofType(events, session.TypeTurnStart)); n != 1 {
			t.Fatalf("a parent that is gone got a turn: %v", userTexts(events))
		}
		if len(h.x.Children(chat)) != 0 {
			t.Fatal("the child did not settle")
		}
	})
}

// SEM-CMP-001: the check and hard lines.
func testLines(t *testing.T) {
	mustEqual(t, "200k window, 32k reserve", LinesFor(200_000, 32_000, 0, 0), Lines{Window: 200_000, Usable: 168_000, Hard: 159_600, Check: 134_400})
	mustEqual(t, "undeclared window", LinesFor(0, 0, 0, 0), Lines{Window: 500_000, Usable: 500_000, Hard: 475_000, Check: 380_000})
	if got := LinesFor(1_000_000, 0, 0, 0).Check; got != 380_000 {
		t.Fatalf("1M window check %d, want the 380 000 cap", got)
	}
	if got := LinesFor(100_000, 90_000, 0, 0).Usable; got != 50_000 {
		t.Fatalf("a reserve past half the window leaves %d", got)
	}
	if got := LinesFor(100_000, 0, 0.5, 0).Check; got != 50_000 {
		t.Fatalf("ratio 0.5 check %d", got)
	}
}

// SEM-CMP-007: the steward's answer.
func testReadDecision(t *testing.T) {
	cases := []struct {
		text string
		want *Decision
	}{
		{`I saw {"action":"compact","reason":"quoted"} in the chat. Answer: {"action":"switch","reason":"the work is done"}`, &Decision{"switch", "the work is done"}},
		{`{"action":"switch"} and then {"note":1}`, &Decision{Action: "switch"}},
		{`{"action":"stop","reason":"x"}`, nil},
		{`{"action":"compact","reason":"a"} {"action":null}`, nil},
		{"no json here", nil},
		{`{"action":"compact","reason":"` + strings.Repeat("r", 400) + `"}`, &Decision{"compact", strings.Repeat("r", 300)}},
	}
	for _, c := range cases {
		got, ok := ReadDecision(c.text)
		if (c.want == nil) != !ok || (ok && got != *c.want) {
			t.Fatalf("ReadDecision(%.60q) = %+v %v, want %+v", c.text, got, ok, c.want)
		}
	}
}
