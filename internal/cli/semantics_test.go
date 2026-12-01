package cli

import (
	"testing"

	"github.com/renjiegod/godbot/internal/semspec"
)

// The cases contracts/semantics/test-cases.md assigns to internal/cli. Each runs
// against the fake CLIs as real child processes; the three whose expectation is
// the turn engine's or the compaction steward's run the executor inside a turn
// engine and the agent loop (engine_test.go).
func TestSemantics(t *testing.T) {
	semspec.Run(t, "internal/cli", map[string]func(*testing.T){
		"SEM-RES-012":   nativeBackgroundTurnKeepsItsNote,
		"SEM-INBOX-005": codexNativeSteer,
		"SEM-SUB-006":   backgroundTaskOutputAndStop,
		"SEM-SUB-007":   cliBackgroundRepliesAreTurns,
		"SEM-APR-008":   approvalsFromThePresetFirst,
		"SEM-APR-009":   codexThreadApprovalPolicy,
		"SEM-APR-010":   closesASessionWhosePermissionsNarrow,
		"SEM-CMP-018":   cliCompactionKeepsThePart,
	})
}
