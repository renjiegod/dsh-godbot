package turns

import (
	"regexp"
	"testing"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/semspec"
)

func TestSemantics(t *testing.T) {
	semspec.Run(t, "internal/turns", map[string]func(*testing.T){
		"SEM-TURN-001":   testEventOrder,
		"SEM-TURN-002":   testQueuedNotMerged,
		"SEM-TURN-003":   testSteerJoinsNextStep,
		"SEM-TURN-004":   testIdleSteerTakesOldestQueued,
		"SEM-TURN-005":   testWakeAfterCancel,
		"SEM-TURN-008":   testPreStepReject,
		"SEM-TURN-009":   testErrorStopsDriver,
		"SEM-TURN-011":   testEmptyContinuation,
		"SEM-TURN-012":   testPromptModes,
		"SEM-TURN-013":   testPromptRequestID,
		"SEM-TURN-014":   testUpdateQueueSteer,
		"SEM-TURN-015":   testOutcomeOf,
		"SEM-TURN-016":   testRestartInterrupted,
		"SEM-TURN-017":   testInjectDoesNotWake,
		"SEM-CANCEL-001": testStopKeepsInbox,
		"SEM-CANCEL-002": testStopChatDropsQueued,
		"SEM-CANCEL-003": testStopChatResult,
		"SEM-CANCEL-006": testStopBotTool,
		"SEM-CANCEL-008": testSteerCut,
		"SEM-CANCEL-009": testNoSteerCut,
		"SEM-ROUTE-001":  testReplyToSender,
		"SEM-ROUTE-002":  testFailureNotice,
		"SEM-ROUTE-003":  testStoppedWithoutText,
		"SEM-ROUTE-004":  testCompletedWithoutText,
		"SEM-ROUTE-005":  testAudienceUser,
		"SEM-ROUTE-006":  testJoinedRedelivered,
		"SEM-ROUTE-007":  testJoinedOnFailure,
		"SEM-ROUTE-008":  testLaterResults,
		"SEM-ROUTE-009":  testPendingRelay,
		"SEM-ROUTE-010":  testWrittenToolCall,
		"SEM-ROUTE-012":  testCutOffNote,
		"SEM-ROUTE-013":  testFailureNormalization,
		"SEM-ROUTE-014":  testBlockingFailure,
		"SEM-ROUTE-015":  testGoOn,
		"SEM-ROUTE-017":  testRestartCutNotRouted,
		"SEM-ROUTE-018":  testBareHandoff,
		"SEM-ROUTE-023":  testPromptRejectionReason,
		// P4.1: group calls and Bot-to-Bot delivery.
		"SEM-CANCEL-007": testStopRoomTurn,
		"SEM-ROUTE-011":  testPromiseOnlyRetry,
		"SEM-ROUTE-016":  testRoomWaiter,
		"SEM-ROUTE-019":  testAnswerWithSubWork,
		"SEM-ROUTE-020":  testReplyDeliveryFailed,
		"SEM-ROUTE-021":  testLateAnswer,
		"SEM-ROUTE-022":  testDeletedBotTells,
		"SEM-WORK-001":   testWorkReadEndsWait,
		"SEM-WORK-002":   testWorkUpstreamRefused,
		"SEM-WORK-003":   testWorkGoneAtStart,
		"SEM-WORK-004":   testWorkLongResult,
		"SEM-REQ-001":    testRequestReplay,
		"SEM-REQ-002":    testRequestConflict,
		"SEM-REQ-003":    testRequestUncertain,
		"SEM-REQ-004":    testRequestUnsent,
		"SEM-REQ-005":    testRequestReceiptFirst,
		"SEM-RES-010":    testRoomResume,
		"SEM-INBOX-001":  testInboxAdmissionSaved,
		"SEM-INBOX-002":  testInboxOrdered,
		"SEM-INBOX-003":  testInboxUnreadMerge,
		"SEM-INBOX-004":  testInboxWaitsForIdle,
		"SEM-INBOX-006":  testInboxRefusedBackoff,
		"SEM-INBOX-007":  testInboxStaleAttemptFiltered,
		"SEM-INBOX-008":  testInboxAcceptOnContent,
		"SEM-INBOX-009":  testInboxTurnEnd,
		"SEM-INBOX-010":  testInboxStopScoped,
		"SEM-INBOX-011":  testInboxReplyOnce,
		"SEM-INBOX-012":  testInboxReplyRetry,
		"SEM-INBOX-013":  testInboxLegacy,
		"SEM-INBOX-014":  testInboxLoggedIsNotAccepted,
		"SEM-INBOX-015":  testInboxProgress,
		"SEM-INBOX-016":  testInboxAcceptedResume,
		"SEM-SUB-004":    testSubagentSubWork,
		"SEM-FAIL-001": classify([]classification{
			{llm.Failure{Code: "TIMEOUT"}, TriggerTimeout},
			{llm.Failure{Code: "HTTP_429"}, TriggerQuota},
			{llm.Failure{Code: "HTTP_503", Status: 503}, TriggerNetwork},
			{llm.Failure{Code: "ABORTED"}, ""},
			{llm.Failure{Code: "CONTENT_POLICY"}, ""},
			{llm.Failure{Code: "UNKNOWN", Message: "The request timed out"}, TriggerTimeout},
			{llm.Failure{Code: "LOCAL_AGENT_ERROR", Message: "OAuth token expired"}, TriggerAuthentication},
		}),
		"SEM-FAIL-002": testBackupAgent,
		"SEM-FAIL-003": testResponseDeadline,
		"SEM-FAIL-004": testBackupBot,
		"SEM-FAIL-005": testStopCancelsBackup,
		"SEM-FAIL-006": testBackupWithoutTargetAtStart,
		"SEM-FAIL-007": testValidateFailover,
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
		"SEM-RES-001": testDeliveryNotedFirst,
		"SEM-RES-002": testClaimingTurnSettles,
		"SEM-RES-003": testResumeAfterRestart,
		"SEM-RES-004": testResumeOnce,
		"SEM-RES-005": testStaleNudge,
		"SEM-RES-006": testResendParkedAndUnparked,
		"SEM-RES-007": testUnseenEnd,
		"SEM-RES-008": testResumeNamesApproval,
		"SEM-RES-009": testResumeNamesQuestionReply,
		"SEM-RES-011": testStopDropsRecovery,
		"SEM-RES-013": testAdoptRunningTurn,
		"SEM-RES-014": testUnreadableHistory,
		"SEM-RES-015": testImportedInflight,
		"SEM-SUB-001": testBackgroundWork,
		"SEM-SUB-003": testStoppedSubagents,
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

var keyShape = regexp.MustCompile(`\bsk-[A-Za-z0-9_*.-]{6,}`)
