package team

import (
	"testing"

	"github.com/renjiegod/godbot/internal/semspec"
)

// The semantic cases this package owns (group turns, the send endpoint's request
// IDs); they land with P2 step 6 and P4.
func TestSemantics(t *testing.T) {
	semspec.Run(t, "internal/team", map[string]func(*testing.T){})
}
