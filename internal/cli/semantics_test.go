package cli

import (
	"testing"

	"github.com/renjiegod/godbot/internal/semspec"
)

// The cases contracts/semantics/test-cases.md assigns to internal/cli. Each runs
// against the fake CLIs as real child processes. A case whose expectation lives in
// the turn engine (P2.2) or the compaction steward is pending with the exact part
// still missing; the driver half it needs is tested on its own (named below).
func TestSemantics(t *testing.T) {
	semspec.Run(t, "internal/cli", map[string]func(*testing.T){
		"SEM-RES-012": pending("the recovery note lives in the turn engine's inflight store (turns.md §13.4, P2.2 Engine.Recover); " +
			"the driver half, a record of the CLI's own turn kept until it ends or is stopped (Runner.BackgroundTurn), " +
			"is TestRunnerBackgroundReplies"),
		"SEM-INBOX-005": codexNativeSteer,
		"SEM-SUB-006":   backgroundTaskOutputAndStop,
		"SEM-SUB-007": pending("opening the role=background turn and queueing it behind a running turn is the turn engine's delivery " +
			"(core/delivery.js deliverBackground, P2.2); the driver half, the CLI's own reply kept whole without prompting the CLI " +
			"and dropped after a stop (Runner.TakeBackground), is TestRunnerBackgroundReplies"),
		"SEM-APR-008": approvalsFromThePresetFirst,
		"SEM-APR-009": codexThreadApprovalPolicy,
		"SEM-APR-010": closesASessionWhosePermissionsNarrow,
		"SEM-CMP-018": pending("keeping the part, moving partBase and the diagnostic are the compaction steward's (core/parts.js checkLocal, " +
			"P2.2/P2.3); the driver half, the CLI's own compactions counted with its context use (Runner.Context), " +
			"is TestRunnerCountsTheCLIsOwnCompaction"),
	})
}

// pending skips a case with its reason, or fails it under GODBOT_SEM_PENDING=1.
func pending(reason string) func(*testing.T) {
	return func(t *testing.T) {
		t.Helper()
		reason := "pending P2.2: " + reason
		if semspec.RunPending() {
			t.Fatal(reason)
		}
		t.Skip(reason)
	}
}
