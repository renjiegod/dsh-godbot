package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// The default route's lines: usable 190 000, hard 180 500, check 152 000; dsh's
// threshold 124 464 and retained tail 30 400 tokens.

// fullNote is a handoff note with every section.
func fullNote(tag string) string {
	var b strings.Builder
	for _, section := range noteSections {
		fmt.Fprintf(&b, "## %s\n- %s: %s\n\n", section[0], tag, strings.ToLower(section[0]))
	}
	return strings.TrimSpace(b.String())
}

func steward(action string) reply {
	return reply{purpose: "compaction", text: `{"action":"` + action + `","reason":"test decision"}`}
}

func aux(text string) reply { return reply{purpose: "compaction", text: text} }

func auxFail() reply {
	return reply{purpose: "compaction", fail: &llm.Failure{Code: llm.CodeQuota, Message: "insufficient balance"}}
}

func (s *scripted) auxRequests() []llm.Request {
	var out []llm.Request
	for _, r := range s.seen() {
		if r.Purpose != "" {
			out = append(out, r)
		}
	}
	return out
}

func (s *scripted) requestsOf(sessionID string) []llm.Request {
	var out []llm.Request
	for _, r := range s.conversation() {
		if r.SessionID == sessionID {
			out = append(out, r)
		}
	}
	return out
}

// big is a message of about n/4 estimated tokens.
func big(label string, n int) string { return label + " " + strings.Repeat("x", n) }

// longTurn runs one turn whose reply reports the given prompt size.
func (h *harness) longTurn(chat, text string, input int) {
	h.t.Helper()
	h.model.say(reply{text: "Working on it.", usage: usage(input)})
	h.prompt(chat, text)
	h.settle()
}

// moved waits for a Bot's chat to move on from a part and returns the fresh part.
func (h *harness) moved(botID, from string) string {
	h.t.Helper()
	h.waitFor("the part to move on", func() bool { return h.parts.Chat(botID) != from })
	h.settle()
	return h.parts.Chat(botID)
}

func (h *harness) segments(botID string) []Segment { return h.parts.bot(botID).segments }

func (h *harness) firstUser(id string) (string, turns.Source) {
	h.t.Helper()
	users := userMessages(h.events(id))
	if len(users) == 0 {
		h.t.Fatalf("%s has no user message", id)
	}
	return textOf(users[0].Content), decodeSource(users[0])
}

func (h *harness) pending(id string) []string {
	nextStep, nextTurn, err := h.e.Pending(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, m := range append(nextStep, nextTurn...) {
		out = append(out, textOf(m.Content))
	}
	return out
}

func hasText(texts []string, sub string) bool {
	return slices.ContainsFunc(texts, func(t string) bool { return strings.Contains(t, sub) })
}

func checkpointOf(t *testing.T, events []session.Event) string {
	t.Helper()
	for _, e := range ofType(events, session.TypeUserMessage) {
		if e.SurfaceOp != nil && e.SurfaceOp.Replace {
			var m llm.Message
			_ = json.Unmarshal(e.Data, &m)
			return textOfBlocks(m.Content, "\n")
		}
	}
	t.Fatalf("no checkpoint in %v", types(events))
	return ""
}

// SEM-CMP-002: dsh's automatic compaction leaves Bot sessions alone and /compact
// is refused there; a session outside the team is condensed as dsh does it.
func testBotSessionsSkipDshCompaction(t *testing.T) {
	h := newHarness(t)
	plain := h.plain("helper")
	chat := h.bot("ada")
	turnsOf := func(id string) {
		h.model.say(reply{text: "ok"}, reply{text: "ok", usage: usage(130_000)}, reply{text: "ok"})
		h.prompt(id, big("A", 400_000))
		h.settle()
		h.prompt(id, big("B", 160_000))
		h.settle()
		h.prompt(id, "next")
		h.settle()
	}
	h.model.say(aux("## Primary Request and Intent\n- read A and B"))
	turnsOf(plain)
	events := h.events(plain)
	mustEqual(t, "compaction records", types(ofType(events, "compaction/start")), []string{"compaction/start"})
	if end := ofType(events, "compaction/end"); len(end) != 1 || strings.Contains(string(end[0].Data), "error") {
		t.Fatalf("compaction ended %v", end)
	}
	if text := checkpointOf(t, events); !strings.Contains(text, "<compacted-summary>") || !strings.Contains(text, "read A and B") {
		t.Fatalf("checkpoint %q", text)
	}
	turnsOf(chat)
	events = h.events(chat)
	for _, kind := range types(events) {
		if strings.HasPrefix(kind, "compaction/") {
			t.Fatalf("a Bot session was condensed by dsh: %v", types(events))
		}
	}
	for _, trigger := range []string{"pressure", "context-overflow"} {
		if landed, err := h.x.CompactIfNeeded(context.Background(), chat, trigger); landed || err != nil {
			t.Fatalf("%s on a Bot session: %v %v", trigger, landed, err)
		}
	}
	if err := h.x.Compact(context.Background(), chat); err == nil || err.Error() != RefuseCompaction {
		t.Fatalf("/compact on a Bot session: %v", err)
	}
	if len(h.events(chat)) != len(events) {
		t.Fatal("a refused compaction wrote to the log")
	}
}

// SEM-CMP-003: moving a Bot session to a smaller model condenses the range dsh
// needs; with no route able to summarize, the checkpoint carries the messages
// and the switch goes ahead.
func testModelSwitchCheckpoint(t *testing.T) {
	h := newHarness(t)
	chat := h.bot("ada")
	h.model.say(reply{text: "Read A."}, reply{text: "Read B."})
	h.prompt(chat, big("A", 50_000))
	h.settle()
	h.prompt(chat, big("B", 30_000))
	h.settle()
	small := Route{Provider: "fake", Model: "small", Info: llm.ModelInfo{ContextWindow: 40_000, DefaultMaxTokens: 10_000, InputModalities: []string{"text"}}}
	h.routes.set(chat, small)
	h.routes.infos["fake/small"] = small.Info
	h.parts.set(func(p *memParts) { p.bots["ada"].desired = [2]string{"fake", "small"} })
	h.model.say(auxFail(), auxFail(), reply{text: "On the small model now."})
	h.prompt(chat, "Carry on.")
	h.settle()
	events := h.events(chat)
	if end := lastEnd(t, events); end.Kind != turns.EndCompleted {
		t.Fatalf("turn ended %+v", end)
	}
	var routes []string
	for _, r := range h.model.auxRequests() {
		routes = append(routes, r.Provider+"/"+r.Model)
	}
	mustEqual(t, "summary routes", routes, []string{"fake/m", "fake/small"})
	text := checkpointOf(t, events)
	if !strings.Contains(text, "[Checkpoint 1]") || !strings.Contains(text, NoSummary) || !strings.Contains(text, "## Messages to you, word for word (oldest first)") {
		t.Fatalf("checkpoint %q", text)
	}
	if summary := ofType(events, "compaction/summary"); len(summary) != 1 || strings.Contains(string(summary[0].Data), "llmStreamCall") {
		t.Fatalf("summary record %v", summary)
	}
	if last := h.model.requestsOf(chat); last[len(last)-1].Model != "small" {
		t.Fatalf("the turn ran on %s", last[len(last)-1].Model)
	}
}

// SEM-CMP-004: a checkpoint is numbered after the highest one in the messages.
func testCheckpointNumber(t *testing.T) {
	h := newHarness(t)
	chat := h.bot("ada")
	h.model.say(steward("compact"), aux("Summary of the work so far."))
	h.longTurn(chat, summaryTag+"\n[Checkpoint 2]\nAn earlier summary.\n"+big("notes", 80_000), 160_000)
	text := checkpointOf(t, h.events(chat))
	for _, want := range []string{"[Checkpoint 3]\nSummary of the work so far.", "Your own replies up to here are condensed above; read_own_chat finds them word for word.",
		"## Messages to you, word for word (oldest first)", "[part 1 #"} {
		if !strings.Contains(text, want) {
			t.Fatalf("checkpoint lacks %q:\n%s", want, text)
		}
	}
	if h.parts.Chat("ada") != chat {
		t.Fatal("a checkpoint moved the part")
	}
	tokens, _, _, _ := h.x.cust.size(context.Background(), chat)
	if h.x.cust.baseOf(chat) != tokens || tokens >= 152_000 {
		t.Fatalf("part base %d after a checkpoint of %d tokens", h.x.cust.baseOf(chat), tokens)
	}
}

// SEM-CMP-005: at a turn's end past the check line the steward decides; compact
// writes a checkpoint, switch moves on, and both are in the diagnostics log.
func testEndOfTurnCheck(t *testing.T) {
	t.Run("compact", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.model.say(steward("compact"), aux("Halfway through."))
		h.longTurn(chat, big("task", 80_000), 160_000)
		checkpointOf(t, h.events(chat))
		if !hasText(h.diag.texts("context"), "The context steward decided") || !hasText(h.diag.texts("context"), "The conversation was condensed in place") {
			t.Fatalf("diagnostics %v", h.diag.texts("context"))
		}
	})
	t.Run("switch", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		note := fullNote("done")
		h.model.say(steward("switch"), aux(note))
		h.longTurn(chat, big("task", 80_000), 160_000)
		fresh := h.moved("ada", chat)
		mustEqual(t, "segments", h.segments("ada"), []Segment{{SessionID: chat, EndedAt: h.clock.now().UnixMilli(), Tokens: 160_010, Note: note}})
		if !slices.Contains(h.parts.archivedList(), chat) {
			t.Fatal("the earlier part was not archived")
		}
		if text, _ := h.firstUser(fresh); !strings.HasPrefix(text, "[Handoff · part 2]") {
			t.Fatalf("fresh part opens with %q", text)
		}
		texts := h.diag.texts("context")
		if !hasText(texts, "The context steward decided") || !hasText(texts, "The conversation moved on to a fresh part") {
			t.Fatalf("diagnostics %v", texts)
		}
	})
	t.Run("below the line", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.longTurn(chat, "short", 100_000)
		if len(h.model.auxRequests()) != 0 {
			t.Fatal("the steward was asked below the check line")
		}
	})
}

// SEM-CMP-006: a steward that fails waits 60 s, 300 s, 900 s below the hard line;
// past it the part moves on.
func testStewardFailure(t *testing.T) {
	t.Run("below the hard line", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.model.say(auxFail())
		h.longTurn(chat, big("task", 80_000), 160_000)
		h.longTurn(chat, "more", 161_000) // within the cooldown: not asked
		if n := len(h.model.auxRequests()); n != 1 {
			t.Fatalf("the steward was asked %d times", n)
		}
		for i, wait := range []string{"300s", "900s", "900s"} {
			h.clock.advance(time.Duration([]int{61, 301, 901}[i]) * time.Second)
			h.model.say(auxFail())
			h.longTurn(chat, "more", 162_000+i)
			if !hasText(h.diag.texts("godbot"), "next try in "+wait) {
				t.Fatalf("after %d failures: %v", i+2, h.diag.texts("godbot"))
			}
		}
		if !hasText(h.diag.texts("godbot"), "next try in 60s") || h.parts.Chat("ada") != chat {
			t.Fatalf("diagnostics %v", h.diag.texts("godbot"))
		}
	})
	t.Run("past the hard line", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.model.say(auxFail(), auxFail())
		h.longTurn(chat, big("task", 80_000), 185_000)
		h.moved("ada", chat)
		if segments := h.segments("ada"); len(segments) != 1 || segments[0].Fallback != "failed" {
			t.Fatalf("segments %+v", segments)
		}
	})
}

// SEM-CMP-008: past the hard line before a step the steward decides: compact
// lets the step go on; switch takes the step over and the turn goes on in the
// fresh part, still answering whoever asked.
func testHardLineBeforeStep(t *testing.T) {
	t.Run("switch", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		bob := h.bot("bob")
		h.tools.add(echoTool("echo", true))
		h.model.respond = func(req llm.Request) (reply, bool) {
			if req.SessionID == bob {
				return reply{text: "Thanks."}, true
			}
			return reply{}, false
		}
		h.model.say(reply{text: "Looking.", calls: []llm.Block{call("c1", "echo", "{}")}, usage: usage(185_000)},
			steward("switch"), aux(fullNote("mid-turn")), reply{text: "Continuing the work."})
		exchange, err := h.e.Deliver(context.Background(), turns.Delivery{From: "bob", To: "ada", Text: big("Please do X", 80_000), Role: "request"})
		if err != nil {
			t.Fatal(err)
		}
		fresh := h.moved("ada", chat)
		events := h.events(chat)
		if end := lastEnd(t, events); end.Kind != turns.EndBlocked {
			t.Fatalf("the taken-over turn ended %+v", end)
		}
		text, source := h.firstUser(fresh)
		if !strings.HasSuffix(text, "You were in the middle of a turn. Go on with it now from where you stopped.") || !source.Resume || !source.Handoff ||
			source.ExchangeID != exchange || source.Role != "request" {
			t.Fatalf("handoff %q from %+v", text, source)
		}
		h.waitFor("the reply to reach the asker", func() bool { return hasText(userTexts(h.events(bob)), "Continuing the work.") })
	})
	t.Run("compact", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.tools.add(echoTool("echo", true))
		h.model.say(reply{text: "Looking.", calls: []llm.Block{call("c1", "echo", "{}")}, usage: usage(185_000)},
			steward("compact"), aux("Halfway."), reply{text: "Done."})
		h.prompt(chat, big("task", 80_000))
		h.settle()
		events := h.events(chat)
		if h.parts.Chat("ada") != chat || lastEnd(t, events).Kind != turns.EndCompleted || len(turnEnds(events)) != 1 {
			t.Fatalf("events %v", types(events))
		}
		if start := ofType(events, "compaction/start"); len(start) != 1 || field(start[0], "turn") != "1" {
			t.Fatalf("compaction %v", start)
		}
		checkpointOf(t, events)
	})
}

// SEM-CMP-009: an overflow moves on without a note, and the fresh part goes on
// with the turn.
func testOverflowSwitch(t *testing.T) {
	h := newHarness(t)
	chat := h.bot("ada")
	h.model.say(reply{text: "Read it."}, reply{fail: &llm.Failure{Code: llm.CodeContextWindowExceeded, Message: "context length exceeded"}}, reply{text: "Going on."})
	h.prompt(chat, big("task", 20_000))
	h.settle()
	h.prompt(chat, "And now?")
	fresh := h.moved("ada", chat)
	if end := lastEnd(t, h.events(chat)); end.Kind != turns.EndError {
		t.Fatalf("turn ended %+v", end)
	}
	if len(h.model.auxRequests()) != 0 {
		t.Fatal("an overflow asked for a note")
	}
	if segments := h.segments("ada"); len(segments) != 1 || segments[0].Fallback != "overflow" {
		t.Fatalf("segments %+v", segments)
	}
	text, source := h.firstUser(fresh)
	if !strings.Contains(text, "because the previous part overflowed the model's window") || !strings.Contains(text, "the part overflowed the model's window") ||
		!strings.HasSuffix(text, "You were in the middle of a turn. Go on with it now from where you stopped.") || !source.Resume {
		t.Fatalf("handoff %q", text)
	}
}

// SEM-CMP-010: images that cannot be offloaded move the part on with its latest
// messages, a rescue that fails again moves on bare, and then no more.
func testImageRescue(t *testing.T) {
	h := newHarness(t)
	chat := h.bot("ada")
	stuck := func() reply {
		return reply{fail: &llm.Failure{Code: llm.CodeImageOffloadRequired, Message: "too many images", OffloadImages: 0}}
	}
	h.model.say(stuck(), stuck(), stuck())
	h.prompt(chat, "Look at these.")
	h.waitFor("two moves", func() bool { return len(h.segments("ada")) == 2 })
	h.settle()
	segments := h.segments("ada")
	second, third := segments[1].SessionID, h.parts.Chat("ada")
	if len(segments) != 2 || segments[0].SessionID != chat {
		t.Fatalf("a bare rescue moved on again: %+v", segments)
	}
	mustEqual(t, "fallbacks", []string{segments[0].Fallback, segments[1].Fallback}, []string{"failure", "failure"})
	text, _ := h.firstUser(second)
	if !strings.Contains(text, "kept failing (IMAGE_OFFLOAD_REQUIRED)") || !strings.Contains(text, "Images from the previous part are not in this conversation") ||
		!strings.Contains(text, "Look at these.") {
		t.Fatalf("carried rescue %q", text)
	}
	text, _ = h.firstUser(third)
	if !strings.Contains(text, "so they are left out this time") || !strings.Contains(text, "## Latest messages (oldest first)\n(none)") {
		t.Fatalf("bare rescue %q", text)
	}
	if end := lastEnd(t, h.events(third)); end.Kind != turns.EndError {
		t.Fatalf("the bare rescue ended %+v", end)
	}
}

// SEM-CMP-011: a note that fails below the hard line keeps the part (60 s cooldown,
// no new base); past it the part moves on with the earlier note.
func testNoteFailure(t *testing.T) {
	t.Run("below the hard line", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.model.say(steward("switch"), aux("## Goals\n- something"), aux("## Goals\n- something"))
		h.longTurn(chat, big("task", 80_000), 160_000)
		if h.parts.Chat("ada") != chat || len(h.segments("ada")) != 0 {
			t.Fatal("a part moved on without a note")
		}
		if !hasText(h.diag.texts("godbot"), "next try in 60s") {
			t.Fatalf("diagnostics %v", h.diag.texts("godbot"))
		}
		if requests := h.model.auxRequests(); len(requests) != 3 || !strings.Contains(textOf(requests[2].Messages[len(requests[2].Messages)-1].Content), "Your last note lacked these headings") {
			t.Fatalf("note requests %d", len(requests))
		}
		if h.x.cust.baseOf(chat) != 0 {
			t.Fatalf("part base %d", h.x.cust.baseOf(chat))
		}
		h.longTurn(chat, "more", 161_000) // the cooldown holds the next try
		if len(h.model.auxRequests()) != 3 {
			t.Fatal("the note was asked for again within its cooldown")
		}
	})
	t.Run("past the hard line", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.parts.set(func(p *memParts) {
			p.bots["ada"].segments = []Segment{{SessionID: "old-part", Note: "Earlier note text."}}
		})
		h.model.say(steward("switch"), aux("no headings"), aux("still none"))
		h.longTurn(chat, big("task", 80_000), 185_000)
		fresh := h.moved("ada", chat)
		segment := h.segments("ada")[1]
		if segment.Fallback != "failed" || segment.Note != "Earlier note text." || segment.NoteFrom != 1 {
			t.Fatalf("segment %+v", segment)
		}
		text, _ := h.firstUser(fresh)
		if !strings.HasPrefix(text, "[Handoff · part 3]") || !strings.Contains(text, "It is the note written at the end of part 1, carried over unchanged") ||
			!strings.Contains(text, "Earlier note text.") {
			t.Fatalf("handoff %q", text)
		}
	})
}

// SEM-CMP-012: the handoff package.
func testHandoffPackage(t *testing.T) {
	h := newHarness(t)
	h.routes.set("", Route{Provider: "fake", Model: "m", Info: llm.ModelInfo{ContextWindow: 20_000, DefaultMaxTokens: 2_000, InputModalities: []string{"text"}}})
	chat := h.bot("ada")
	h.model.say(reply{text: "Sure."}, reply{text: "Got one."}, reply{text: "Got two."})
	for _, text := range []string{"first request: plan the trip", big("detail one", 5_000), big("detail two", 5_000)} {
		h.prompt(chat, text)
		h.settle()
	}
	note := fullNote("trip")
	h.model.say(steward("switch"), aux(note))
	h.longTurn(chat, big("detail three", 5_000), 15_000)
	fresh := h.moved("ada", chat)
	text, source := h.firstUser(fresh)
	for _, want := range []string{
		"[Handoff · part 2]\nGodbot moved your own chat with the user on to a fresh conversation, part 2, because the previous part grew long. This message is not from the user.",
		"## Handoff note\n" + note,
		"## Messages to you in part 1, before the latest ones (oldest first)",
		"first request: plan the trip",
		"## Latest messages (oldest first)\n[part 1 #",
		"Everything earlier stays saved: read_own_chat searches every part",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("package lacks %q:\n%s", want, text)
		}
	}
	if !strings.HasSuffix(text, "Every message above has had its answer. Nothing needs an answer now; wait for the next message.") {
		t.Fatalf("package ends %q", text[len(text)-120:])
	}
	if !source.Handoff || source.Role != "handoff" || source.SenderName != "Godbot" || source.Resume {
		t.Fatalf("source %+v", source)
	}
}

// SEM-CMP-013: a turn whose new input is only a handoff package is acknowledged
// without a model call.
func testHandoffAck(t *testing.T) {
	h, m := fixtureHarness(t)
	chat := h.bot("ada")
	handoff := turns.Message{Role: llm.RoleUser, Content: []llm.Block{llm.Text("[Handoff · part 2]\nNothing needs an answer now; wait for the next message.")},
		Source: json.RawMessage(`{"kind":"bot","form":"relay","role":"handoff","senderName":"Godbot","exchangeId":"x1","handoff":true}`)}
	if err := h.e.Followup(context.Background(), chat, handoff); err != nil {
		t.Fatal(err)
	}
	h.settle()
	events := h.events(chat)
	message, _ := assistantOf(ofType(events, session.TypeAssistantMessage)[0])
	if textOf(message.Content) != turns.HandoffAck || len(m.Calls()) != 0 {
		t.Fatalf("the handoff turn answered %q with %d model calls", textOf(message.Content), len(m.Calls()))
	}
	m.Reply(t, "Hello again.")
	h.prompt(chat, "hello")
	h.settle()
	if calls := m.WaitCalls(t, 1); len(calls) != 1 || !strings.Contains(string(calls[0].Body), turns.HandoffAck) {
		t.Fatalf("the next turn's request %v", calls)
	}
}

// SEM-CMP-014: input the old part held moves on in order, the stopped turn's
// first; a failed hand-on puts it back and keeps the part marked.
func testForwardAndRollback(t *testing.T) {
	t.Run("in order", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		entered, release := make(chan struct{}), make(chan struct{})
		h.tools.add(ToolFunc{Schema: llm.ToolSchema{Name: "hold", Description: "Hold.", Parameters: json.RawMessage(`{"type":"object"}`)},
			Run: func(context.Context, ToolCall) (ToolResult, error) {
				close(entered)
				<-release
				return TextResult("held"), nil
			}})
		h.model.say(reply{calls: []llm.Block{call("c1", "hold", "{}")}}, aux(fullNote("folder")))
		h.prompt(chat, "start")
		h.wait(entered)
		user := func(text string) turns.Message {
			return turns.Message{Role: llm.RoleUser, Content: []llm.Block{llm.Text(text)}, Source: json.RawMessage(`{"kind":"user"}`)}
		}
		if err := h.e.Steer(context.Background(), chat, user("steered input")); err != nil {
			t.Fatal(err)
		}
		if err := h.e.Followup(context.Background(), chat, user("queued input")); err != nil {
			t.Fatal(err)
		}
		h.parts.set(func(p *memParts) { p.bots["ada"].workDir = "/new" })
		close(release)
		fresh := h.moved("ada", chat)
		texts := userTexts(h.events(fresh))
		if len(texts) != 3 || !strings.Contains(texts[0], "You now work in /new") || texts[1] != "steered input" || texts[2] != "queued input" {
			t.Fatalf("fresh part read %q", texts)
		}
		if p := h.pending(chat); len(p) != 0 || len(h.parts.Switching()) != 0 {
			t.Fatalf("left behind %v, marks %v", p, h.parts.Switching())
		}
	})
	t.Run("rollback", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.prompt(chat, "hello")
		h.settle()
		if err := h.e.Queue(context.Background(), chat, turns.NextTurn, turns.Message{Role: llm.RoleUser, Content: []llm.Block{llm.Text("queued input")},
			Source: json.RawMessage(`{"kind":"user"}`)}); err != nil {
			t.Fatal(err)
		}
		broken := ""
		h.parts.set(func(p *memParts) {
			p.bots["ada"].workDir = "/new"
			p.createHook = func(id string) bool { broken = id; return false } // the fresh session never lands
		})
		h.x.FollowFolder(context.Background(), chat)
		h.settle()
		if p := h.pending(chat); !slices.Equal(p, []string{"queued input"}) {
			t.Fatalf("old part holds %q", p)
		}
		if _, marked := h.parts.Switching()[chat]; !marked {
			t.Fatal("the switch mark was dropped")
		}
		// The restart pass hands the kept input on once the fresh part exists.
		if err := h.db.Create(context.Background(), session.Header{ID: broken, Cwd: "/new"}); err != nil {
			t.Fatal(err)
		}
		h.x.Start()
		h.timers.fire(3 * time.Second)
		h.settle()
		if texts := userTexts(h.events(broken)); !slices.Contains(texts, "queued input") || len(h.pending(chat)) != 0 {
			t.Fatalf("fresh part read %q", texts)
		}
	})
}

// SEM-CMP-015: after a restart, input an earlier part kept goes to the part that
// replaced it; a part that stayed is woken.
func testHeldInputAfterRestart(t *testing.T) {
	h := newHarness(t)
	chat := h.bot("ada")
	stayed := h.bot("bea")
	fresh, err := h.parts.Create(context.Background(), Place{BotID: "ada"}, "ada")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.parts.Move(context.Background(), chat, fresh, Segment{SessionID: chat}); err != nil {
		t.Fatal(err)
	}
	for id, text := range map[string]string{chat: "kept input", stayed: "kept input 2"} {
		place := Place{BotID: strings.TrimPrefix(id, "chat-")}
		_ = h.parts.Mark(id, &place)
		if err := h.e.Queue(context.Background(), id, turns.NextTurn, turns.Message{Role: llm.RoleUser, Content: []llm.Block{llm.Text(text)},
			Source: json.RawMessage(`{"kind":"user"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	h.x.Start()
	h.settle()
	if len(h.events(fresh)) != 0 {
		t.Fatal("kept input moved before the delay")
	}
	h.timers.fire(3 * time.Second)
	h.settle()
	if texts := userTexts(h.events(fresh)); !slices.Equal(texts, []string{"kept input"}) || len(h.pending(chat)) != 0 || !slices.Contains(h.parts.archivedList(), chat) {
		t.Fatalf("moved part: fresh read %q, old holds %q", texts, h.pending(chat))
	}
	if texts := userTexts(h.events(stayed)); !slices.Equal(texts, []string{"kept input 2"}) {
		t.Fatalf("the part that stayed read %q", texts)
	}
	if len(h.parts.Switching()) != 0 {
		t.Fatalf("marks %v", h.parts.Switching())
	}
}

// SEM-CMP-016: a conversation keeps its first part's ID across switches; a New
// session starts a new one.
func testConversationID(t *testing.T) {
	h := newHarness(t)
	chat := h.bot("ada")
	h.prompt(chat, "hello")
	h.settle()
	part := chat
	for _, dir := range []string{"/a", "/b"} {
		h.parts.set(func(p *memParts) { p.bots["ada"].workDir = dir })
		h.x.FollowFolder(context.Background(), part)
		part = h.moved("ada", part)
	}
	conversations := func() []Conversation {
		bot := h.parts.bot("ada")
		return Conversations("ada", Thread{SessionID: bot.chat, Segments: bot.segments}, bot.open)
	}
	got := conversations()
	if got[0].ID != chat || got[0].SessionID != part || len(got[0].Parts) != 3 || !got[0].Current {
		t.Fatalf("after two switches %+v", got)
	}
	if ok, err := h.x.NewSession(context.Background(), part); !ok || err != nil {
		t.Fatalf("New session %v %v", ok, err)
	}
	next := h.moved("ada", part)
	got = conversations()
	if len(got) != 2 || got[0].ID != next || got[1].ID != chat || got[1].SessionID != part {
		t.Fatalf("after a New session %+v", got)
	}
	if fresh := Conversations("zed", Thread{}, nil); fresh[0].ID != "zed" {
		t.Fatalf("a Bot that never ran %+v", fresh)
	}
}

// SEM-CMP-017: making a conversation is passive, even when a turn in the old
// one is still running. The first actual input starts the first turn.
func testNewSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		busy       bool
		ownContext bool
	}{
		{name: "idle gateway"},
		{name: "busy gateway", busy: true},
		{name: "agent-owned context", ownContext: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, withConfig(func(c *Config) {
				c.AgentOwnsContext = func(string) bool { return tc.ownContext }
			}))
			old := h.bot("ada")
			if ok, err := h.x.NewSession(t.Context(), old); ok || err != nil {
				t.Fatalf("New session on an empty conversation: %v %v", ok, err)
			}
			release := make(chan struct{})
			finishOldTurn := sync.OnceFunc(func() { close(release) })
			defer finishOldTurn()
			if tc.busy {
				h.model.say(reply{text: "Still going.", hold: release})
			}
			const oldText = "a message in the old conversation"
			h.prompt(old, oldText)
			if tc.busy {
				h.waitFor("the old conversation to call the model", func() bool { return len(h.model.requestsOf(old)) == 1 })
			} else {
				h.settle()
			}
			if ok, err := h.x.NewSession(t.Context(), old); !ok || err != nil {
				t.Fatalf("New session: %v %v", ok, err)
			}
			archiveOld := !tc.busy && !tc.ownContext
			fresh := h.parts.Chat("ada")
			if archiveOld {
				fresh = h.moved("ada", old)
				if segments := h.segments("ada"); len(segments) != 1 || !segments[0].Manual || segments[0].Fallback != "manual" {
					t.Fatalf("manual boundary: %+v", segments)
				}
			} else if parts := h.parts.bot("ada").open; fresh == old || len(parts) != 1 || parts[0].SessionID != old {
				t.Fatalf("new front conversation %q, background threads %+v", fresh, parts)
			}
			if events := h.events(fresh); h.e.Running(fresh) || len(ofType(events, session.TypeTurnStart)) != 0 || len(h.model.requestsOf(fresh)) != 0 {
				t.Fatalf("opening the conversation started execution: %v", types(events))
			}
			if next := h.pending(fresh); len(next) != 0 {
				t.Fatalf("opening the conversation queued %q", next)
			}
			if ok, err := h.x.NewSession(t.Context(), fresh); ok || err != nil || h.parts.Chat("ada") != fresh {
				t.Fatalf("opening another empty conversation: %v %v", ok, err)
			}
			const first = "the first message in the new conversation"
			prompt := turns.PromptRequest{RequestID: "new-conversation-first-prompt", SessionID: fresh, Mode: turns.ModeQueue,
				Content: []llm.Block{llm.Text(first)}}
			for range 2 {
				if err := h.e.Prompt(t.Context(), prompt); err != nil {
					t.Fatal(err)
				}
			}
			h.waitFor("the first reply in the new conversation", func() bool { return !h.e.Running(fresh) })
			events := h.events(fresh)
			requests := h.model.requestsOf(fresh)
			if len(requests) != 1 || len(ofType(events, session.TypeTurnStart)) != 1 || lastEnd(t, events).Kind != turns.EndCompleted {
				t.Fatalf("first message used %d model requests and produced %v", len(requests), types(events))
			}
			var realInput []string
			for _, msg := range requests[0].Messages {
				if msg.Role == llm.RoleUser && decodeSource(msg).Kind == turns.KindUser {
					realInput = append(realInput, textOf(msg.Content))
				}
				if msg.Role == llm.RoleUser && strings.Contains(textOf(msg.Content), oldText) {
					t.Fatalf("the new conversation received input from the old one: %q", textOf(msg.Content))
				}
			}
			mustEqual(t, "the model's first real input", realInput, []string{first})
			if tc.busy && !h.e.Running(old) {
				t.Fatal("the old conversation stopped before the new conversation's first reply")
			}
			finishOldTurn()
			h.settle()
			if end := lastEnd(t, h.events(old)); end.Kind != turns.EndCompleted || slices.Contains(h.parts.archivedList(), old) != archiveOld {
				t.Fatalf("old conversation end %+v, archived parts %v", end, h.parts.archivedList())
			}
			if len(h.model.auxRequests()) != 0 {
				t.Fatal("New session asked the model for a handoff note")
			}
		})
	}
}

// SEM-CMP-019: two turns in a row cut off without text move the part on.
func testCutOffSwitch(t *testing.T) {
	h := newHarness(t)
	chat := h.bot("ada")
	h.model.say(reply{finish: llm.FinishMaxTokens}, reply{finish: llm.FinishMaxTokens})
	h.prompt(chat, "first")
	h.settle()
	if h.parts.Chat("ada") != chat {
		t.Fatal("one cut-off turn moved the part")
	}
	h.prompt(chat, "second")
	fresh := h.moved("ada", chat)
	if segments := h.segments("ada"); len(segments) != 1 || segments[0].Fallback != "cutoff" {
		t.Fatalf("segments %+v", segments)
	}
	if text, _ := h.firstUser(fresh); !strings.Contains(text, "because the previous part kept being cut off at the output limit") {
		t.Fatalf("handoff %q", text)
	}
	if len(h.model.auxRequests()) != 0 {
		t.Fatal("a cut-off switch asked for a note")
	}
}

// SEM-CMP-020: a part acts again only once it grew by a quarter of the check line
// past where it started or was last condensed.
func testGrowthGate(t *testing.T) {
	h := newHarness(t)
	chat := h.bot("ada")
	h.x.cust.setBase(chat, 150_000)
	h.longTurn(chat, big("task", 80_000), 160_000)
	if len(h.model.auxRequests()) != 0 {
		t.Fatal("the steward was asked before the part grew by a quarter of the check line")
	}
	h.model.say(steward("compact"), aux("Condensed."))
	h.longTurn(chat, "more", 188_000)
	if len(h.model.auxRequests()) != 2 {
		t.Fatalf("the steward was not asked once the part grew: %d", len(h.model.auxRequests()))
	}
	tokens, _, _, _ := h.x.cust.size(context.Background(), chat)
	if h.x.cust.baseOf(chat) != tokens {
		t.Fatalf("base %d after condensing to %d", h.x.cust.baseOf(chat), tokens)
	}
}

// SEM-CMP-021: a new working folder or engine moves an idle part on now and a
// running one at its next step; a move that fails waits 300 s with its input kept.
func testFolderAndEngine(t *testing.T) {
	t.Run("folder, idle", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.prompt(chat, "hello")
		h.settle()
		h.parts.set(func(p *memParts) { p.bots["ada"].workDir = "/new" })
		h.x.FollowFolder(context.Background(), chat)
		fresh := h.moved("ada", chat)
		text, _ := h.firstUser(fresh)
		if h.parts.Cwd(fresh) != "/new" || !strings.Contains(text, "because your working folder changed to /new") ||
			!strings.Contains(text, "You now work in /new: commands and file tools start there.") {
			t.Fatalf("handoff %q", text)
		}
	})
	t.Run("folder, running", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		entered, release := make(chan struct{}), make(chan struct{})
		h.tools.add(ToolFunc{Schema: llm.ToolSchema{Name: "hold", Description: "Hold.", Parameters: json.RawMessage(`{"type":"object"}`)},
			Run: func(context.Context, ToolCall) (ToolResult, error) {
				close(entered)
				<-release
				return TextResult("held"), nil
			}})
		h.model.say(reply{calls: []llm.Block{call("c1", "hold", "{}")}}, aux(fullNote("folder")))
		h.prompt(chat, "start")
		h.wait(entered)
		h.parts.set(func(p *memParts) { p.bots["ada"].workDir = "/new" })
		h.x.FollowFolder(context.Background(), chat) // running: waits for the next step
		if h.x.cust.switching(chat) {
			t.Fatal("a running part moved before its next step")
		}
		close(release)
		h.moved("ada", chat)
		if n := len(ofType(h.events(chat), session.TypeStepStart)); n != 1 {
			t.Fatalf("the old part took %d steps", n)
		}
	})
	t.Run("engine", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.prompt(chat, "hello")
		h.settle()
		h.parts.set(func(p *memParts) {
			p.routeEngines["codex-cli"] = "codex"
			p.bots["ada"].engine = "codex"
		})
		h.routes.set(chat, defaultRoute)
		cli := defaultRoute
		cli.Provider = "codex-cli"
		h.routes.set("", cli)
		h.x.FollowEngine(context.Background(), chat)
		fresh := h.moved("ada", chat)
		text, _ := h.firstUser(fresh)
		if segments := h.segments("ada"); segments[0].Fallback != "engine" || !strings.Contains(text, "the user changed what you run on, to codex") ||
			!strings.Contains(text, "You now run on codex.") {
			t.Fatalf("handoff %q, segments %+v", text, segments)
		}
	})
	t.Run("engine move fails", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		h.parts.set(func(p *memParts) {
			p.routeEngines["codex-cli"] = "codex"
			p.bots["ada"].engine = "codex"
			p.createErr = errors.New("disk full")
		})
		h.routes.set(chat, defaultRoute)
		cli := defaultRoute
		cli.Provider = "codex-cli"
		h.routes.set("", cli)
		// The first step finds the part on the old engine and moves it on, which fails.
		h.prompt(chat, "keep me")
		h.settle()
		h.x.cust.mu.Lock()
		until := h.x.cust.engineAt[chat]
		h.x.cust.mu.Unlock()
		if h.parts.Chat("ada") != chat || until != h.clock.now().UnixMilli()+300_000 {
			t.Fatalf("cooldown %d", until)
		}
		if p := h.pending(chat); !slices.Equal(p, []string{"keep me"}) {
			t.Fatalf("held input %q", p)
		}
		if events := h.events(chat); len(ofType(events, session.TypeStepStart)) != 0 || lastEnd(t, events).Kind != turns.EndCompleted {
			t.Fatalf("a held part took a step: %v", types(events))
		}
		h.parts.set(func(p *memParts) { p.createErr = nil })
		h.clock.advance(301 * time.Second)
		h.timers.fireAll()
		fresh := h.moved("ada", chat)
		if texts := userTexts(h.events(fresh)); !slices.Contains(texts, "keep me") {
			t.Fatalf("fresh part read %q", texts)
		}
		if len(h.segments("ada")) != 1 || h.segments("ada")[0].Fallback != "engine" {
			t.Fatalf("segments %+v", h.segments("ada"))
		}
	})
}

// SEM-CMP-022: a step taken over during a switch: a turn's first step ends the
// turn completed without a step; a later one ends it blocked; the input moves on.
func testTakenOverStep(t *testing.T) {
	t.Run("first step", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		hold := make(chan struct{})
		note := aux(fullNote("held"))
		note.hold = hold
		h.model.say(steward("switch"), note)
		h.model.say(reply{text: "Working on it.", usage: usage(160_000)})
		h.prompt(chat, big("task", 80_000))
		h.waitFor("the note request", func() bool { return len(h.model.auxRequests()) == 2 })
		h.prompt(chat, "late message")
		h.waitFor("the late turn to end", func() bool { return len(turnEnds(h.events(chat))) == 2 })
		close(hold)
		fresh := h.moved("ada", chat)
		events := h.events(chat)
		var last []string
		for _, e := range events {
			if e.Type == session.TypeTurnStart {
				last = nil
			}
			last = append(last, e.Type)
		}
		if slices.Contains(last, session.TypeStepStart) || lastEnd(t, events).Kind != turns.EndCompleted {
			t.Fatalf("the taken-over turn %v ended %+v", last, lastEnd(t, events))
		}
		if texts := userTexts(h.events(fresh)); !slices.Contains(texts, "late message") {
			t.Fatalf("fresh part read %q", texts)
		}
	})
	t.Run("later step", func(t *testing.T) {
		h := newHarness(t)
		chat := h.bot("ada")
		entered, release := make(chan struct{}), make(chan struct{})
		h.tools.add(ToolFunc{Schema: llm.ToolSchema{Name: "hold", Description: "Hold.", Parameters: json.RawMessage(`{"type":"object"}`)},
			Run: func(context.Context, ToolCall) (ToolResult, error) {
				close(entered)
				<-release
				return TextResult("held"), nil
			}})
		h.model.say(reply{calls: []llm.Block{call("c1", "hold", "{}")}}, aux(fullNote("later")))
		h.prompt(chat, "start")
		h.wait(entered)
		h.x.cust.startSwitch(context.Background(), chat, &job{folder: true})
		close(release)
		h.moved("ada", chat)
		if end := lastEnd(t, h.events(chat)); end.Kind != turns.EndBlocked {
			t.Fatalf("the taken-over turn ended %+v", end)
		}
	})
}
