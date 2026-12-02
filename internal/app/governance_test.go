package app

import (
	"context"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
	"github.com/renjiegod/godbot/internal/tools"
)

func TestWorkspacePolicyPersistsAndDeniesModelTool(t *testing.T) {
	h := newG2Host(t, lead)
	h.start()
	dispatch := func(req map[string]any, into any) {
		t.Helper()
		if got := h.rpc("godbot/dispatch", map[string]any{"request": req}, into); !got.OK {
			t.Fatalf("%v: %+v", req, got.Error)
		}
	}
	var saved struct {
		Rules []tools.Rule `json:"rules"`
	}
	dispatch(map[string]any{"action": "governance.save", "rule": map[string]any{
		"name": "Do not store private fixture data", "tool": "remember",
		"origin": "person", "effect": "deny", "botId": lead.id,
	}}, &saved)
	if len(saved.Rules) != 1 || saved.Rules[0].ID == "" {
		t.Fatalf("saved rules: %+v", saved.Rules)
	}

	h.restart()
	part := h.part(lead.id)
	var decision tools.Decision
	dispatch(map[string]any{"action": "governance.preview", "origin": "person", "botId": lead.id, "tool": "remember"}, &decision)
	if decision.Decision != "deny" || decision.RuleID != saved.Rules[0].ID {
		t.Fatalf("rule after restart: %+v", decision)
	}
	const input = "PRIVATE-FIXTURE-REMEMBER"
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if hasToolResult(call) {
			return "The restriction was read."
		}
		if strings.Contains(call.LastUserInput(), input) {
			return []map[string]any{fakemessages.ToolUse("", "remember", map[string]any{"text": input})}
		}
		return "Fixture answer"
	})
	h.call("send", map[string]any{"sessionId": lead.id, "text": input}, nil)
	h.answer(lead.id, "The restriction was read.")
	results := toolResults(h.events(part))
	if len(results) != 1 || results[0].Code != tools.CodePolicyDenied {
		t.Fatalf("model tool results: %+v", results)
	}

	h.restart()
	var exported struct {
		Audit []tools.AuditEntry `json:"audit"`
	}
	dispatch(map[string]any{"action": "governance.export", "decision": "deny", "origin": "person", "botId": lead.id}, &exported)
	if len(exported.Audit) != 1 || exported.Audit[0].RuleID != saved.Rules[0].ID ||
		exported.Audit[0].Name != "remember" || exported.Audit[0].SessionID != part {
		t.Fatalf("persistent audit: %+v", exported.Audit)
	}
	dispatch(map[string]any{"action": "governance.remove", "id": saved.Rules[0].ID}, &saved)
	if len(saved.Rules) != 0 {
		t.Fatalf("deleted rule is visible: %+v", saved.Rules)
	}
}
