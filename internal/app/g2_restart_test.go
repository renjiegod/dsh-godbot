package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// The texts of the frozen BOT-RESTART-RESUME case.
const (
	recoveryText    = "DeepSeek Harness restarted while you were working on this"
	interruptedText = "RESUME-FIXTURE resume the outstanding review"
	queuedText      = "QUEUED-FIXTURE process the next review"
	stoppedText     = "STOPPED-FIXTURE this review has been cancelled"
	discardedText   = "DISCARDED-FIXTURE this prompt was removed from the queue"
	resumedText     = "Finished the interrupted review."
	doneText        = "Finished the next review."
)

// gate is a channel a fixture reply waits on, closed once.
type gate struct {
	once sync.Once
	ch   chan struct{}
}

func newGate() *gate  { return &gate{ch: make(chan struct{})} }
func (g *gate) open() { g.once.Do(func() { close(g.ch) }) }
func (g *gate) wait(ctx context.Context) {
	select {
	case <-g.ch:
	case <-ctx.Done():
	}
}

// restartResume is the frozen BOT-RESTART-RESUME case on a Go host run as a child
// process: an explicitly stopped turn is not resumed and its discarded queue
// message never runs; a running turn resumes exactly once after a clean restart
// and once more after SIGKILL; the durable queued prompt runs once, after the
// continuation; a stale inflight record is reconciled against the log. It
// returns the host (stopped) and the Bot's part.
func restartResume(t *testing.T) (*g2Host, string) {
	h := newG2Host(t)
	running, restarting := newGate(), newGate()
	t.Cleanup(func() { running.open(); restarting.open() })
	var resumeCalls atomic.Int32
	h.model.Respond(func(ctx context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		if strings.Contains(input, recoveryText) {
			if resumeCalls.Add(1) == 1 {
				restarting.wait(ctx)
			}
			return resumedText
		}
		if strings.Contains(input, interruptedText) || strings.Contains(input, stoppedText) {
			running.wait(ctx)
		}
		if strings.Contains(input, queuedText) {
			return doneText
		}
		return "Fixture ready."
	})
	h.startChild()
	part := h.part(lead.id)
	send := func(text string) { h.call("send", map[string]any{"sessionId": part, "text": text}, nil) }
	sent := func(text string) []fakemessages.Call {
		return calls(h.model, func(c fakemessages.Call) bool {
			return c.Session() == part && strings.Contains(c.LastUserInput(), text)
		})
	}
	waitSent := func(what, text string, n int) {
		until(t, what, func() bool { return len(sent(text)) == n })
	}
	durablePrompts := func() []string {
		var out []string
		for _, e := range ofType(h.events(part), session.TypeUserMessage) {
			var data struct {
				Content json.RawMessage `json:"content"`
				Source  struct {
					Kind string `json:"kind"`
				} `json:"source"`
			}
			_ = json.Unmarshal(e.Data, &data)
			if data.Source.Kind == "user" {
				out = append(out, string(data.Content))
			}
		}
		return out
	}

	h.idle(part)
	send(stoppedText)
	waitSent("the explicitly stopped turn reached the provider", stoppedText, 1)
	send(discardedText)
	var stopped bool
	h.call("stop-chat", map[string]any{"botId": lead.id}, &stopped)
	if !stopped {
		t.Fatal("stop-chat stopped nothing")
	}
	h.idle(part)
	send(interruptedText)
	waitSent("the turn to resume reached the provider", interruptedText, 1)
	send(queuedText)
	var saved = h.journal()
	until(t, "the queued user prompt is durable", func() bool {
		saved = h.journal()
		_, turn := saved.Turns[part]
		return len(saved.Inputs[part]) == 1 && turn
	})
	if n := len(sent(queuedText)); n != 0 {
		t.Fatalf("the queued prompt ran %d times before the restart", n)
	}
	h.restart()
	waitSent("the clean restart resumes without another user message", recoveryText, 1)
	if n := len(sent(queuedText)); n != 0 {
		t.Fatalf("the queued prompt ran %d times before the continuation", n)
	}
	h.kill()
	h.startChild()
	h.answer(lead.id, resumedText)
	h.answer(lead.id, doneText)
	h.idle(part)
	if n := len(sent(recoveryText)); n != 2 {
		t.Fatalf("%d continuations, want one per interrupted turn", n)
	}
	if n := len(sent(queuedText)); n != 1 {
		t.Fatalf("the queued prompt ran %d times", n)
	}
	prompts := durablePrompts()
	for _, text := range []string{interruptedText, queuedText, stoppedText} {
		if n := count(prompts, text); n != 1 {
			t.Fatalf("%q is in the log %d times: %v", text, n, prompts)
		}
	}
	if n := count(prompts, discardedText); n != 0 {
		t.Fatal("the discarded prompt was kept")
	}
	if !strings.Contains(string(sent(queuedText)[0].Body), resumedText) {
		t.Fatal("the queued prompt ran before the continuation's answer")
	}
	h.stop()
	h.saveJournal(saved)
	h.startChild()
	until(t, "the stale journal is reconciled against the durable log", func() bool {
		doc := h.journal()
		_, turn := doc.Turns[part]
		return !turn && len(doc.Inputs[part]) == 0
	})
	h.idle(part)
	if n := len(sent(recoveryText)); n != 2 {
		t.Fatalf("the stale journal resumed again: %d continuations", n)
	}
	mustEqual(t, "durable prompts", durablePrompts(), prompts)
	h.stop()
	return h, part
}

// TestG2RestartResume is G2's restart recovery (BOT-RESTART-RESUME whole, E0's
// restart, E5's continuation) on a Go host process: clean stop and SIGKILL.
func TestG2RestartResume(t *testing.T) {
	h, part := restartResume(t)
	// SEM-LOG-007: every turn the restarts cut is closed in the log.
	log := h.model.Calls()
	if len(log) == 0 {
		t.Fatal("no model calls")
	}
	db := h.reopenEvents(part)
	ends := endKinds(db)
	starts := len(ofType(db, session.TypeTurnStart))
	if len(ends) != starts {
		t.Fatalf("%d turns started, %d ended", starts, len(ends))
	}
	if !slices.Contains(ends, "aborted") || !slices.Contains(ends, "interrupted") {
		t.Fatalf("the stopped and cut turns are not recorded: %v", ends)
	}
}
