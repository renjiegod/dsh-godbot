package app

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/semspec"
)

// g2Gate is gate G2 as Go test entry points (docs/go-rewrite/g2-e2e-map.md): each
// entry starts a Go host on a disposable GODBOT_HOME against the fixture model
// (internal/testutil/fakemodel) and drives the team channel the way the frozen e2e
// cases do. They are pending until the P2 steps they need land.
var g2Gate = []struct {
	test   string   // the Go test function
	frozen []string // release cases (test/e2e/suites.mjs) G2 runs on the Go host
	cases  []string // semantic cases the entry exercises
	steps  string   // plan steps it waits for
}{
	{"TestG2PrivateChatTurn", []string{"E0", "CONVERSATION-TOOLS", "DRAFT-ATTACHMENTS", "NEW-SESSION"},
		[]string{"SEM-TURN-001", "SEM-TURN-002", "SEM-TURN-012", "SEM-TURN-013", "SEM-TURN-018", "SEM-ROUTE-004", "SEM-LOG-001", "SEM-LOG-004", "SEM-LOG-005", "SEM-LOG-008"},
		"P2.1, P2.2, P2.3, P2.4, P2.6, P2.7"},
	{"TestG2ToolCalls", []string{"WORKSPACE-CAPABILITIES", "DELEGATED-TOOL-DETAILS", "BOT-DELIVERY-INBOX"},
		[]string{"SEM-TURN-006", "SEM-TURN-007", "SEM-TURN-010", "SEM-CANCEL-004", "SEM-ROUTE-010", "SEM-LOG-002"},
		"P2.3, P2.5"},
	{"TestG2Approval", []string{"E4"},
		[]string{"SEM-APR-001", "SEM-APR-002", "SEM-APR-004", "SEM-APR-005", "SEM-APR-006", "SEM-APR-007", "SEM-APR-011", "SEM-RES-008"},
		"P2.5, P2.6"},
	{"TestG2Steer", []string{"BOT-USER-FOLLOWUP"},
		[]string{"SEM-TURN-003", "SEM-TURN-004", "SEM-TURN-014", "SEM-TURN-017", "SEM-CANCEL-008", "SEM-CANCEL-009", "SEM-CANCEL-010"},
		"P2.2, P2.3, P2.7"},
	{"TestG2RestartResume", []string{"BOT-RESTART-RESUME", "E0", "E5"},
		[]string{"SEM-TURN-016", "SEM-TURN-018", "SEM-RES-001", "SEM-RES-002", "SEM-RES-003", "SEM-RES-004", "SEM-RES-005", "SEM-RES-006", "SEM-RES-007", "SEM-RES-011", "SEM-RES-014", "SEM-RES-015", "SEM-LOG-007"},
		"P2.1, P2.2"},
	{"TestG2ModelRequestParity", []string{"E0", "CONVERSATION-TOOLS", "BOT-RESTART-RESUME"},
		nil, "P2.3, P2.4"},
}

func g2Pending(t *testing.T, name string) {
	t.Helper()
	for _, entry := range g2Gate {
		if entry.test != name {
			continue
		}
		reason := "pending " + entry.steps + ": G2 entry for frozen " + strings.Join(entry.frozen, ", ") +
			" (docs/go-rewrite/g2-e2e-map.md)"
		if semspec.RunPending() {
			t.Fatal(reason)
		}
		t.Skip(reason)
	}
	t.Fatalf("%s is not a G2 entry", name)
}

func TestG2PrivateChatTurn(t *testing.T)    { g2Pending(t, "TestG2PrivateChatTurn") }
func TestG2ToolCalls(t *testing.T)          { g2Pending(t, "TestG2ToolCalls") }
func TestG2Approval(t *testing.T)           { g2Pending(t, "TestG2Approval") }
func TestG2Steer(t *testing.T)              { g2Pending(t, "TestG2Steer") }
func TestG2RestartResume(t *testing.T)      { g2Pending(t, "TestG2RestartResume") }
func TestG2ModelRequestParity(t *testing.T) { g2Pending(t, "TestG2ModelRequestParity") }

// The gate table, the release suite, the semantic registry and the written map
// must agree.
func TestG2GateMatchesTheMap(t *testing.T) {
	root := filepath.Join("..", "..")
	suites, err := os.ReadFile(filepath.Join(root, "test", "e2e", "suites.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	release := regexp.MustCompile(`(?s)export const release = \[(.*?)\]`).FindSubmatch(suites)
	if release == nil {
		t.Fatal("test/e2e/suites.mjs has no release list")
	}
	doc, err := os.ReadFile(filepath.Join(root, "docs", "go-rewrite", "g2-e2e-map.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range g2Gate {
		if !strings.Contains(string(doc), entry.test) {
			t.Errorf("g2-e2e-map.md does not mention %s", entry.test)
		}
		for _, id := range entry.frozen {
			if !strings.Contains(string(release[1]), "'"+id+"'") {
				t.Errorf("%s: %s is not in the release suite", entry.test, id)
			}
			if !strings.Contains(string(doc), id) {
				t.Errorf("g2-e2e-map.md does not mention %s", id)
			}
		}
		for _, id := range entry.cases {
			if _, ok := semspec.Lookup(id); !ok {
				t.Errorf("%s: %s is not a semantic case", entry.test, id)
			}
		}
	}
}
