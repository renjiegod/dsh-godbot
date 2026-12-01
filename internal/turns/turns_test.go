package turns

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/semspec"
)

func TestSemantics(t *testing.T) {
	semspec.Run(t, "internal/turns", map[string]func(*testing.T){
		"SEM-FAIL-001": classify([]classification{
			{llm.Failure{Code: "TIMEOUT"}, TriggerTimeout},
			{llm.Failure{Code: "HTTP_429"}, TriggerQuota},
			{llm.Failure{Code: "HTTP_503", Status: 503}, TriggerNetwork},
			{llm.Failure{Code: "ABORTED"}, ""},
			{llm.Failure{Code: "CONTENT_POLICY"}, ""},
			{llm.Failure{Code: "UNKNOWN", Message: "The request timed out"}, TriggerTimeout},
			{llm.Failure{Code: "LOCAL_AGENT_ERROR", Message: "OAuth token expired"}, TriggerAuthentication},
		}),
		"SEM-FAIL-008": classify(append(codes(TriggerTimeout, "TIMEOUT", "ETIMEDOUT", "HTTP_408", "HTTP_504"),
			classification{llm.Failure{Code: "GATEWAY", Status: 408}, TriggerTimeout},
			classification{llm.Failure{Code: "GATEWAY", Status: 504}, TriggerTimeout},
			classification{llm.Failure{Code: "UNKNOWN", Message: "socket timeout"}, TriggerTimeout},
			classification{llm.Failure{Code: "LOCAL_AGENT_ERROR", Message: "The CLI timed out after 900 s"}, TriggerTimeout},
			classification{llm.Failure{Code: "TRANSPORT", Message: "context deadline exceeded"}, TriggerTimeout},
			classification{llm.Failure{Code: "TIMEOUT", Message: "The configured Agent response deadline expired."}, TriggerTimeout},
			classification{llm.Failure{Code: "SERVER", Message: "upstream timed out"}, TriggerNetwork},
		)),
		"SEM-FAIL-009": classify(append(codes(TriggerAuthentication, "AUTH", "MISSING_CREDENTIAL", "INVALID_CREDENTIAL",
			"ACCOUNT_SIGN_IN_REQUIRED", "ACCOUNT_SIGNED_OUT", "ACCOUNT_TOKEN_INVALID", "LOCAL_AGENT_SIGNIN", "HTTP_401", "HTTP_403"),
			classification{llm.Failure{Code: "GATEWAY", Status: 401}, TriggerAuthentication},
			classification{llm.Failure{Code: "GATEWAY", Status: 403}, TriggerAuthentication},
			classification{llm.Failure{Code: "LOCAL_AGENT_ERROR", Message: "Failed to authenticate. API Error: 401"}, TriggerAuthentication},
			classification{llm.Failure{Code: "LOCAL_AGENT_ERROR", Message: "Please run claude login"}, TriggerAuthentication},
			classification{llm.Failure{Code: "UNKNOWN", Message: "token expired"}, TriggerAuthentication},
			classification{llm.Failure{Code: "TRANSPORT", Message: "Your session has expired"}, TriggerAuthentication},
			classification{llm.Failure{Code: "AUTH", Status: 403, Message: "Request rejected by content policy (request-id: abc123)"}, ""},
			classification{llm.Failure{Code: "AUTH", Status: 403, Message: "触发风险规则"}, ""},
		)),
		"SEM-FAIL-010": classify(append(codes(TriggerQuota, "QUOTA", "RATE_LIMIT", "ACCOUNT_QUOTA", "LOCAL_AGENT_QUOTA", "HTTP_429"),
			classification{llm.Failure{Code: "GATEWAY", Status: 429}, TriggerQuota},
		)),
		"SEM-FAIL-011": classify(append(codes(TriggerNetwork, "TRANSPORT", "SERVER", "STREAM_CLOSED", "MALFORMED_RESPONSE",
			"EMPTY_RESPONSE", "INVALID_RESPONSE", "PI_AI_ERROR", "ECONNRESET", "ECONNREFUSED", "EAI_AGAIN", "ENETUNREACH",
			"HTTP_500", "HTTP_502", "HTTP_599"),
			classification{llm.Failure{Code: "GATEWAY", Status: 500}, TriggerNetwork},
			classification{llm.Failure{Code: "GATEWAY", Status: 503}, TriggerNetwork},
			classification{llm.Failure{Code: "STREAM_CLOSED", Message: "The Agent stream ended without a result."}, TriggerNetwork},
			classification{llm.Failure{Code: "GATEWAY", Status: 504}, TriggerTimeout},
		)),
		"SEM-FAIL-012": classify(append(codes(TriggerAgent, "LOCAL_AGENT_MISSING", "LOCAL_AGENT_EXIT", "LOCAL_AGENT_ERROR",
			"NO_ADAPTER", "REGISTRATION_DISPOSED", "UNKNOWN_MODEL", "HOSTED_ENGINE_ROUTE"),
			classification{llm.Failure{Code: "LOCAL_AGENT_ERROR", Message: "codex timed out"}, TriggerTimeout},
			classification{llm.Failure{Code: "LOCAL_AGENT_ERROR", Message: "Not logged in · Please run /login"}, TriggerAuthentication},
			classification{llm.Failure{Code: "LOCAL_AGENT_EXIT", Message: "timed out"}, TriggerAgent},
		)),
		"SEM-FAIL-013": classify([]classification{
			{llm.Failure{Code: "ABORTED", Status: 429}, ""},
			{llm.Failure{Code: "CONTENT_POLICY", Status: 500}, ""},
			{llm.Failure{Code: "CONTENT_REFUSED"}, ""},
			{llm.Failure{Code: "SERVER", Status: 503, Message: "blocked by the content filter"}, ""},
			{llm.Failure{Code: "RATE_LIMIT", Message: "内容审计未通过"}, ""},
			{llm.Failure{Code: "QUOTA", Message: "内容安全"}, ""},
			{llm.Failure{Code: "INVALID_REQUEST", Status: 400}, ""},
			{llm.Failure{Code: "CONTEXT_WINDOW_EXCEEDED", Status: 400}, ""},
			{llm.Failure{Code: "UNKNOWN"}, ""},
			{llm.Failure{Code: "HTTP_404", Status: 404}, ""},
			{llm.Failure{}, ""},
			{llm.Failure{Code: "AUTH", Message: "the request timed out"}, TriggerAuthentication},
		}),
	})
}

type classification struct {
	failure llm.Failure
	want    Trigger // "" when no failover may follow
}

func codes(trigger Trigger, codes ...string) []classification {
	out := make([]classification, len(codes))
	for i, code := range codes {
		out[i] = classification{llm.Failure{Code: code}, trigger}
	}
	return out
}

func classify(table []classification) func(*testing.T) {
	return func(t *testing.T) {
		for _, row := range table {
			got, ok := FailoverTrigger(row.failure)
			if ok != (row.want != "") || got != row.want {
				t.Errorf("FailoverTrigger(%+v) = %q, %v; want %q", row.failure, got, ok, row.want)
			}
		}
	}
}

// Each code belongs to one trigger only, and every trigger has codes.
func TestTriggerCodesAreDisjoint(t *testing.T) {
	owner := map[string]Trigger{}
	for _, trigger := range Triggers {
		if len(triggerCodes[trigger]) == 0 {
			t.Errorf("%s has no codes", trigger)
		}
		for _, code := range triggerCodes[trigger] {
			if other, seen := owner[code]; seen {
				t.Errorf("%s is in both %s and %s", code, other, trigger)
			}
			owner[code] = trigger
		}
	}
	if len(triggerCodes) != len(Triggers) {
		t.Errorf("%d code sets for %d triggers", len(triggerCodes), len(Triggers))
	}
}

func TestPendingPartsFailClearly(t *testing.T) {
	ctx := context.Background()
	engine := New()
	for _, test := range []struct {
		name, cases string
		call        func() error
	}{
		{"Engine.Prompt", "SEM-TURN-012", func() error { return engine.Prompt(ctx, PromptRequest{SessionID: "s", Mode: ModeQueue}) }},
		{"Engine.UpdateQueue", "SEM-TURN-014", func() error { return engine.UpdateQueue(ctx, "s", "i", QueueSteer, nil) }},
		{"Engine.Cancel", "SEM-CANCEL-001", func() error { return engine.Cancel(ctx, "s", Cause{Kind: CauseUser}, true) }},
		{"Engine.StopChat", "SEM-CANCEL-002", func() error { _, err := engine.StopChat(ctx, "b", ""); return err }},
		{"Engine.Deliver", "SEM-RES-001", func() error { _, err := engine.Deliver(ctx, Delivery{To: "b"}); return err }},
		{"Engine.Recover", "SEM-RES-003", func() error { return engine.Recover(ctx) }},
		{"OutcomeOf", "SEM-TURN-015", func() error { _, err := OutcomeOf(EndReason{Kind: EndCompleted}); return err }},
		{"RestartInterrupted", "SEM-TURN-016", func() error { _, err := RestartInterrupted(EndReason{Kind: EndInterrupted}); return err }},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := test.call()
			if !errors.Is(err, ErrNotImplemented) || !strings.Contains(err.Error(), test.name) || !strings.Contains(err.Error(), test.cases) {
				t.Fatalf("err %v", err)
			}
		})
	}
}
