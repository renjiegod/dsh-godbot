package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

func anyInput(calls []fakemessages.Call, marker string) bool {
	for _, call := range calls {
		if len(call.Request().Tools) > 0 && strings.Contains(call.LastUserInput(), marker) {
			return true
		}
	}
	return false
}

type budgetView struct {
	Subject string `json:"subject"`
	Daily   struct {
		Tokens int64 `json:"tokens"`
		Calls  int64 `json:"calls"`
	} `json:"daily"`
	Monthly struct {
		Tokens int64 `json:"tokens"`
	} `json:"monthly"`
	Deferred []struct {
		ID        string `json:"id"`
		Owner     string `json:"owner"`
		SessionID string `json:"sessionId"`
		Origin    string `json:"origin"`
		Status    string `json:"status"`
		Limit     string `json:"limit"`
		ResetsAt  int64  `json:"resetsAt"`
	} `json:"deferred"`
	Settings map[string]any `json:"settings"`
}

func (h *g2Host) budget(action, subject string, settings map[string]any) budgetView {
	h.t.Helper()
	request := map[string]any{"action": action, "subject": subject}
	if settings != nil {
		request["settings"] = settings
	}
	var view budgetView
	r := h.rpc("dispatch", map[string]any{"request": request}, &view)
	if !r.OK {
		h.t.Fatalf("%s %s: %+v", action, subject, r.Error)
	}
	return view
}

// TestP46BudgetHoldsUnattendedWork meters a Bot's calls into usage receipts, holds
// a scheduled reminder past the Bot's daily token limit while the owner's own
// message still runs, keeps the hold across a restart and releases it into the
// conversation once the limit is lifted (plan step P4.6, usage-policy.js and
// bot-budget.js).
func TestP46BudgetHoldsUnattendedWork(t *testing.T) {
	h := newG2Host(t)
	h.start()
	part := h.part(lead.id)
	h.call("send", map[string]any{"sessionId": lead.id, "text": "prime the meter"}, nil)
	until(t, "the receipt of the first answer", func() bool { return h.budget("budget.view", lead.id, nil).Daily.Tokens > 0 })
	h.idle(part)
	if view := h.budget("budget.configure", lead.id, map[string]any{"dailyTokens": 1, "stops": "unattended"}); view.Settings["dailyTokens"] != float64(1) {
		t.Fatalf("settings = %v", view.Settings)
	}
	if r := h.rpc("dispatch", map[string]any{"request": map[string]any{"action": "budget.configure", "subject": lead.id,
		"settings": map[string]any{"dailyTokens": -1}}}, nil); r.OK {
		t.Fatal("a negative limit was saved")
	}
	// The owner's own message is attended: it runs under an unattended-only limit.
	marker := uniqueID("manual")
	h.call("send", map[string]any{"sessionId": lead.id, "text": marker}, nil)
	h.model.Wait(t, "the owner's message reaches the model", func(calls []fakemessages.Call) bool { return anyInput(calls, marker) })
	h.idle(part)
	held := uniqueID("held")
	when := time.Now().Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	h.call("schedule-create", map[string]any{"target": lead.id, "title": "do " + held, "prompt": held,
		"when": map[string]any{"kind": "at", "at": when}}, nil)
	var hold string
	untilFor(t, "the reminder held at the limit", 20*time.Second, func() bool {
		for _, row := range h.budget("budget.view", lead.id, nil).Deferred {
			if row.Origin == "schedule" && row.Status == "held" && row.Limit == "dailyTokens" {
				hold = row.ID
				return true
			}
		}
		return false
	})
	time.Sleep(500 * time.Millisecond)
	if reminderCalls(h.model.Calls(), held) != 0 {
		t.Fatal("the held reminder reached the model")
	}
	h.restart()
	found := false
	for _, row := range h.budget("budget.view", "profile", nil).Deferred {
		found = found || row.ID == hold
	}
	if !found {
		t.Fatal("the hold did not survive the restart")
	}
	h.budget("budget.configure", lead.id, map[string]any{})
	h.model.Wait(t, "the released reminder reaches the model", func(calls []fakemessages.Call) bool { return reminderCalls(calls, held) > 0 })
	until(t, "the hold is settled", func() bool { return len(h.budget("budget.view", "profile", nil).Deferred) == 0 })
	h.idle(part)
	h.restart()
	time.Sleep(time.Second)
	// The schedule's passive change notice carries the same marker in its title
	// and can enter a separate model step when it releases during the turn.
	if n := reminderCalls(h.model.Calls(), held); n != 1 {
		t.Fatalf("the held reminder reached the model %d times", n)
	}
	persisted := 0
	for _, text := range userTexts(h.events(part)) {
		if strings.HasPrefix(text, "[SCHEDULE REMINDER]\n") && strings.Contains(text, held) {
			persisted++
		}
	}
	if persisted != 1 {
		t.Fatalf("the restored session contains %d copies of the reminder", persisted)
	}
	raw, _ := json.Marshal(h.budget("budget.view", "profile", nil))
	t.Logf("profile view: %s", raw)
}
