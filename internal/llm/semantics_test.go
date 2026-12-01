package llm_test

import (
	"testing"

	"github.com/renjiegod/godbot/internal/semspec"
)

// TestSemanticCases runs the SEM cases internal/semspec assigns to the model
// gateway. The registry assigns none today: the gateway's contract is checked by
// TestProtocolConformanceWithFixtureModel and the per-protocol tests, and the
// retry and metering cases that read the session log belong to internal/agent
// (P2.3). A case later assigned here runs (or skips as pending) through this hook.
func TestSemanticCases(t *testing.T) {
	semspec.Run(t, "internal/llm", map[string]func(*testing.T){})
}
