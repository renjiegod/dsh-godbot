package app

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// shiftedClock is the wall clock plus an offset the test moves, so a host that
// was down for hours can be started without waiting for them.
type shiftedClock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *shiftedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.offset)
}

func (c *shiftedClock) skip(d time.Duration) {
	c.mu.Lock()
	c.offset += d
	c.mu.Unlock()
}

func reminderCalls(calls []fakemessages.Call, marker string) int {
	n := 0
	for _, call := range calls {
		if input := call.LastUserInput(); strings.Contains(input, "SCHEDULE REMINDER") && strings.Contains(input, marker) {
			n++
		}
	}
	return n
}

// TestP44ConversationScheduleOnTheWritableHost runs a conversation schedule on
// the writable host (plan step P4.4): created from the Automation page, listed
// with the Bot it speaks for, delivered into the Bot's chat as a "schedule"
// message the model reads, caught up once after hours of downtime, run on demand
// and read back in the run history.
func TestP44ConversationScheduleOnTheWritableHost(t *testing.T) {
	h := newG2Host(t)
	clock := &shiftedClock{}
	h.now = clock.Now
	h.start()
	part := h.part(lead.id)
	marker := uniqueID("P44")

	var created struct {
		Mode string `json:"mode"`
		ID   string `json:"id"`
	}
	request := map[string]any{"action": "automation.setup.create", "requestId": uniqueID("create"),
		"target": map[string]any{"kind": "message", "id": lead.id}, "title": "Hourly check",
		"trigger":      map[string]any{"kind": "schedule", "when": map[string]any{"kind": "interval", "minutes": 60}},
		"instructions": "Read the build " + marker, "checkOnly": true}
	if r := h.rpc("dispatch", map[string]any{"request": request}, &created); !r.OK || created.Mode != "messages" {
		t.Fatalf("create: %+v %+v", r, created)
	}
	var replay map[string]any
	if r := h.rpc("dispatch", map[string]any{"request": request}, &replay); !r.OK || replay["id"] != created.ID || replay["replayed"] != true {
		t.Fatalf("a repeated create: %+v %v", r, replay)
	}

	var view struct {
		Tasks []struct {
			ID          string `json:"id"`
			BotID       string `json:"botId"`
			SessionID   string `json:"sessionId"`
			Prompt      string `json:"prompt"`
			State       string `json:"state"`
			ScheduledAt string `json:"scheduledAt"`
		} `json:"tasks"`
	}
	h.call("schedules", nil, &view)
	if len(view.Tasks) != 1 || view.Tasks[0].ID != created.ID || view.Tasks[0].BotID != lead.id || view.Tasks[0].SessionID != part ||
		view.Tasks[0].State != "scheduled" || !strings.HasPrefix(view.Tasks[0].Prompt, "[GODBOT CHECK-ONLY]\n") {
		t.Fatalf("schedules: %+v", view.Tasks)
	}
	first := view.Tasks[0].ScheduledAt

	// Three hours and a half down: one reminder, for the latest missed hour.
	h.stop()
	clock.skip(3*time.Hour + 30*time.Minute)
	h.start()
	h.model.Wait(t, "the reminder reaches the model", func(calls []fakemessages.Call) bool { return reminderCalls(calls, marker) == 1 })
	h.idle(part)
	time.Sleep(300 * time.Millisecond)
	if n := reminderCalls(h.model.Calls(), marker); n != 1 {
		t.Fatalf("%d reminders after downtime, want 1", n)
	}
	var kinds []string
	for _, event := range ofType(h.events(part), session.TypeUserMessage) {
		if strings.Contains(string(event.Data), "SCHEDULE REMINDER") {
			kinds = append(kinds, string(event.Data))
		}
	}
	if len(kinds) != 1 || !strings.Contains(kinds[0], `"kind":"schedule"`) {
		t.Fatalf("the reminder in the Bot's chat: %v", kinds)
	}
	h.call("schedules", nil, &view)
	next, _ := time.Parse(time.RFC3339Nano, view.Tasks[0].ScheduledAt)
	if view.Tasks[0].ScheduledAt == first || !next.After(clock.Now()) || next.Sub(clock.Now()) > time.Hour {
		t.Fatalf("the next occurrence after catch-up: %s (first %s)", view.Tasks[0].ScheduledAt, first)
	}

	// Run now delivers once more without moving the occurrence; the history has both.
	change := map[string]any{"action": "automation.setup.change", "source": "message", "operation": "run",
		"id": created.ID, "sessionId": part}
	if r := h.rpc("dispatch", map[string]any{"request": change}, nil); !r.OK {
		t.Fatalf("run now: %+v", r)
	}
	h.model.Wait(t, "the run reaches the model", func(calls []fakemessages.Call) bool { return reminderCalls(calls, marker) == 2 })
	h.idle(part)
	var history struct {
		Items []struct {
			State  string `json:"state"`
			Prompt string `json:"prompt"`
		} `json:"items"`
	}
	until(t, "both runs in the history", func() bool {
		r := h.rpc("dispatch", map[string]any{"request": map[string]any{"action": "automation.setup.history", "source": "message",
			"id": created.ID, "sessionId": part}}, &history)
		return r.OK && len(history.Items) == 2
	})
	if history.Items[0].State != "delivered" || strings.HasPrefix(history.Items[0].Prompt, "[GODBOT") ||
		!strings.Contains(history.Items[0].Prompt, marker) {
		t.Fatalf("history %+v", history.Items)
	}
	h.call("schedules", nil, &view)
	if view.Tasks[0].ScheduledAt != next.UTC().Format("2006-01-02T15:04:05.000Z") {
		t.Fatalf("run now moved the occurrence: %s", view.Tasks[0].ScheduledAt)
	}
}

// TestP44AutomationTool is the Bots' automation tool on the writable host: a Bot
// makes an automation of its own chat, which the Automation page lists with the
// Bot as its target and the conversation it was made in.
func TestP44AutomationTool(t *testing.T) {
	h := newG2Host(t)
	h.start()
	part := h.part(lead.id)
	marker := uniqueID("P44-tool")
	var mu sync.Mutex
	var result string
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		switch {
		case strings.Contains(input, marker) && !strings.Contains(input, "tool_result"):
			return []map[string]any{fakemessages.ToolUse("", "automation", map[string]any{"action": "create",
				"title": "Daily digest", "instructions": "Summarize the day " + marker, "time": "09:30", "time_zone": "Asia/Taipei"})}
		case strings.Contains(input, "tool_result"):
			mu.Lock()
			result = input
			mu.Unlock()
			return "Scheduled."
		}
		return fakemessages.DefaultReply
	})
	h.call("send", map[string]any{"sessionId": lead.id, "text": "Remind me daily " + marker}, nil)
	until(t, "the tool result", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return result != ""
	})
	h.idle(part)
	if !strings.Contains(result, "Created: schedule-") || !strings.Contains(result, `daily at 09:30:00.000 Asia/Taipei`) ||
		!strings.Contains(result, "It runs in this conversation") {
		t.Fatalf("tool result %s", result)
	}
	var view struct {
		Items []struct {
			Source  string                    `json:"source"`
			Target  struct{ Kind, ID string } `json:"target"`
			Trigger struct {
				When map[string]any `json:"when"`
			} `json:"trigger"`
			SessionID string `json:"sessionId"`
		} `json:"items"`
	}
	if r := h.rpc("dispatch", map[string]any{"request": map[string]any{"action": "automation.setup.view"}}, &view); !r.OK || len(view.Items) != 1 {
		t.Fatalf("view %+v %+v", r, view)
	}
	item := view.Items[0]
	if item.Source != "message" || item.Target.ID != lead.id || item.SessionID != part || item.Trigger.When["time"] != "09:30:00.000" {
		t.Fatalf("the Bot's automation: %+v", item)
	}
}
