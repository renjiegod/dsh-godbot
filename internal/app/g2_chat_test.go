package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// A 1×1 PNG.
const pixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

// TestG2PrivateChatTurn is G2's private chat turn (E0, CONVERSATION-TOOLS,
// DRAFT-ATTACHMENTS on the Go host): a message sent through the team channel runs
// one turn of the Bot's model, the reply reads back through chat, the work shows
// in the live state and the feed, and the conversation survives a restart.
func TestG2PrivateChatTurn(t *testing.T) {
	h := newG2Host(t)
	h.start()
	st := h.state()
	if st.ReadOnly != nil || len(st.Bots) != 1 || st.Bots[0].ID != lead.id {
		t.Fatalf("the writable host reads %+v", st)
	}
	part := st.Bots[0].SessionID
	var hello struct {
		ReadOnly any `json:"readOnly"`
	}
	h.call("hello", map[string]any{"api": []int{1}}, &hello)
	var snapshot struct {
		ReadOnly any `json:"readOnly"`
	}
	if r := h.rpc("snapshot", map[string]any{}, &snapshot); !r.OK || hello.ReadOnly != nil || snapshot.ReadOnly != false {
		t.Fatalf("readOnly: hello %v, snapshot %v", hello.ReadOnly, snapshot.ReadOnly)
	}
	events := h.feed()

	// E0: a message reaches the model with the Bot's part as its session, and the
	// running turn shows in the live state.
	release := make(chan struct{})
	h.model.Respond(func(ctx context.Context, call fakemessages.Call) any {
		if strings.Contains(call.LastUserInput(), "E0-") {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return "E0 answered."
		}
		return fakemessages.DefaultReply
	})
	text := uniqueID("E0")
	h.call("send", map[string]any{"sessionId": lead.id, "text": text}, nil)
	h.model.Wait(t, "the message reaches the model", func(c []fakemessages.Call) bool { return len(c) == 1 })
	before := h.state()
	if !before.PartsRunning[part] || before.Activity[lead.id] != "thinking" || before.Work.Turns[part] == 0 {
		t.Fatalf("the running turn is not in the live state: %+v %+v %+v", before.PartsRunning, before.Activity, before.Work.Turns)
	}
	close(release)
	h.idle(part)
	h.answer(lead.id, "E0 answered.")
	call := h.model.Calls()[0]
	if call.Session() != part || call.Request().Model != "deepseek-flash" || call.Header.Get("x-api-key") != fixtureKey {
		t.Fatalf("the model call names session %q, model %q", call.Session(), call.Request().Model)
	}
	if len(call.Header.Values("x-deepseek-harness-session-id")) != 0 {
		t.Fatal("the legacy session header was sent")
	}
	after := h.state()
	if after.LiveKey == before.LiveKey || after.PartsRunning[part] {
		t.Fatalf("the live state did not move on: %q → %q", before.LiveKey, after.LiveKey)
	}
	// An unchanged answer names only the key (SEM: revision, liveKey semantics).
	var unchanged teamState
	h.call("state", map[string]any{"since": after.Revision, "live": after.LiveKey}, &unchanged)
	if !unchanged.Unchanged || unchanged.LiveKey != after.LiveKey || unchanged.Bots != nil {
		t.Fatalf("an unchanged poll answered %+v", unchanged)
	}
	until(t, "the feed announces the turn", func() bool {
		return events.seen("live ") && events.seen("stream {") && events.seen("chat-timeline ")
	})
	for _, phase := range []string{`"phase":"start"`, `"text":"E0 answered."`, `"phase":"end"`} {
		if !slices.ContainsFunc(events.all(), func(e string) bool { return strings.HasPrefix(e, "stream ") && strings.Contains(e, phase) }) {
			t.Fatalf("the reply did not stream %s: %v", phase, events.all())
		}
	}
	log := h.events(part)
	mustEqual(t, "turn ends", endKinds(log), []string{"completed"})
	persisted := userTexts(log)
	if len(persisted) != 2 || !strings.Contains(persisted[0], "`office-tools`") {
		t.Fatalf("expected one bundled skill context followed by the typed message, got %v", persisted)
	}
	mustEqual(t, "user messages after the bundled skill context", persisted[1:], []string{text})

	// SEM-TURN-013: a send repeated with its request id runs once.
	h.call("send", map[string]any{"sessionId": part, "text": "once", "requestId": "dup_1"}, nil)
	h.call("send", map[string]any{"sessionId": part, "text": "once", "requestId": "dup_1"}, nil)
	h.idle(part)
	if n := count(userTexts(h.events(part)), "once"); n != 1 {
		t.Fatalf("a repeated request ran %d times", n)
	}

	// SEM-TURN-002: messages queued behind a running turn run as turns of their own.
	hold := make(chan struct{})
	h.model.Respond(func(ctx context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		switch {
		case strings.Contains(input, "Q1"):
			select {
			case <-hold:
			case <-ctx.Done():
			}
			return "A1"
		case strings.Contains(input, "Q2"):
			return "A2"
		case strings.Contains(input, "Q3"):
			return "A3"
		}
		return fakemessages.DefaultReply
	})
	h.call("send", map[string]any{"sessionId": lead.id, "text": "Q1"}, nil)
	h.model.Wait(t, "Q1", func(c []fakemessages.Call) bool { return len(fakemessages.Matching(c, inputHas("Q1"))) == 1 })
	h.call("send", map[string]any{"sessionId": lead.id, "text": "Q2"}, nil)
	h.call("send", map[string]any{"sessionId": lead.id, "text": "Q3"}, nil)
	close(hold)
	h.answer(lead.id, "A3")
	h.idle(part)
	q3 := calls(h.model, inputHas("Q3"))
	if len(q3) != 1 || strings.Contains(q3[0].LastUserInput(), "Q2") || !strings.Contains(string(q3[0].Body), "A2") {
		t.Fatalf("queued messages merged or ran out of order: %d calls", len(q3))
	}

	// CONVERSATION-TOOLS: a long reply reads back whole.
	long := strings.Repeat("A long answer line. ", 400)
	h.model.Respond(func(context.Context, fakemessages.Call) any { return long })
	h.call("send", map[string]any{"sessionId": lead.id, "text": "Write a lot"}, nil)
	h.answer(lead.id, long)

	// DRAFT-ATTACHMENTS: a staged photo goes with the message and the model reads it.
	h.model.Respond(nil)
	var staged struct {
		ID string `json:"id"`
	}
	h.call("stage-image", map[string]any{"mediaType": "image/png", "data": pixelPNG}, &staged)
	h.call("send", map[string]any{"sessionId": lead.id, "text": "What is in this picture?", "images": []string{staged.ID}}, nil)
	withImage := h.model.Wait(t, "the picture reaches the model", func(c []fakemessages.Call) bool {
		return len(fakemessages.Matching(c, inputHas("What is in this picture?"))) == 1
	})
	picture := fakemessages.Matching(withImage, inputHas("What is in this picture?"))[0]
	if !strings.Contains(picture.LastUserInput(), `"type":"image"`) {
		t.Fatalf("the model did not receive the image: %s", picture.LastUserInput())
	}
	h.idle(part)
	if r := h.try("send", map[string]any{"sessionId": lead.id, "images": []string{staged.ID}}); r.OK || r.Error.Code != "bot/stale" {
		t.Fatalf("a photo sent twice answered %+v", r)
	}
	if r := h.try("send", map[string]any{"sessionId": lead.id, "text": "  "}); r.OK || r.Error.Code != "bot/invalid" {
		t.Fatalf("an empty send answered %+v", r)
	}

	// E0: after a restart the Bot keeps its part and its history.
	history := h.chat(lead.id, nil)
	h.restart()
	if got := h.part(lead.id); got != part {
		t.Fatalf("the part changed across a restart: %s → %s", part, got)
	}
	mustEqual(t, "history after the restart", h.chat(lead.id, nil), history)
	var turnStarts []session.Event
	for _, e := range h.events(part) {
		if e.Type == session.TypeTurnStart {
			turnStarts = append(turnStarts, e)
		}
	}
	// SEM-TURN-018: turn numbers come from the log and keep counting.
	var last struct {
		Turn int64 `json:"turn"`
	}
	_ = json.Unmarshal(turnStarts[len(turnStarts)-1].Data, &last)
	h.call("send", map[string]any{"sessionId": lead.id, "text": "after the restart"}, nil)
	h.idle(part)
	var next struct {
		Turn int64 `json:"turn"`
	}
	starts := ofType(h.events(part), session.TypeTurnStart)
	_ = json.Unmarshal(starts[len(starts)-1].Data, &next)
	if next.Turn != last.Turn+1 {
		t.Fatalf("turn %d followed turn %d", next.Turn, last.Turn)
	}
}
