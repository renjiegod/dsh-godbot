package tools

// The GODBOT_TEST=1 approval-policy file: the Go host has no dsh plugins, so the
// e2e fixture that made a tool ask (test/e2e/fixtures/ticket-policy.mjs, a
// tools/pre-execute listener) becomes a file the Go driver writes. It is read on
// every call, so a test can install it while the host runs, and it is ignored
// unless GODBOT_TEST=1.
//
//	{"rules": [
//	  {"tool": "mcp__tickets__write", "reason": "Confirm the test ticket update"},
//	  {"tool": "godbot_report_result", "argPrefix": {"evidence": "E4-initial-"}, "reason": "…"},
//	  {"tool": "bash", "decision": "deny", "reason": "no shell here"}
//	]}

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
)

// TestPolicyFile is the policy file's name under GODBOT_HOME.
const TestPolicyFile = "test-approval-policy.json"

// TestPolicyPath is where the seam reads its file, or "" outside GODBOT_TEST=1:
// GODBOT_TEST_APPROVAL_POLICY when set, else TestPolicyFile under home.
func TestPolicyPath(home string) string {
	if os.Getenv("GODBOT_TEST") != "1" {
		return ""
	}
	if path := os.Getenv("GODBOT_TEST_APPROVAL_POLICY"); path != "" {
		return path
	}
	return filepath.Join(home, TestPolicyFile)
}

// TestRule is one rule of the file.
type TestRule struct {
	Tool string `json:"tool"`
	// ArgPrefix requires each named string argument to start with its value.
	ArgPrefix map[string]string `json:"argPrefix,omitempty"`
	// Decision is "ask" (the default) or "deny".
	Decision string `json:"decision,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// TestPolicy is the file.
type TestPolicy struct {
	Rules []TestRule `json:"rules"`
}

// Verdict is a pre-execute decision: allow, ask or deny.
type Verdict struct {
	Kind   string
	Reason string
}

func (r TestRule) matches(call agent.ToolCall) bool {
	if r.Tool != call.Name {
		return false
	}
	if len(r.ArgPrefix) == 0 {
		return true
	}
	var args map[string]any
	if json.Unmarshal(call.Arguments, &args) != nil {
		return false
	}
	for key, prefix := range r.ArgPrefix {
		value, ok := args[key].(string)
		if !ok || !strings.HasPrefix(value, prefix) {
			return false
		}
	}
	return true
}

// Decide is the file's verdict for one call; the first matching rule wins.
func (p TestPolicy) Decide(call agent.ToolCall) Verdict {
	for _, rule := range p.Rules {
		if !rule.matches(call) {
			continue
		}
		reason := rule.Reason
		if rule.Decision == "deny" {
			if reason == "" {
				reason = "the test approval policy denies " + call.Name
			}
			return Verdict{Kind: "deny", Reason: reason}
		}
		return Verdict{Kind: "ask", Reason: reason}
	}
	return Verdict{Kind: "allow"}
}

// preExecute runs the tools/pre-execute stage.
func (s *Set) preExecute(call agent.ToolCall) (Verdict, error) {
	if s.cfg.TestPolicy == "" || os.Getenv("GODBOT_TEST") != "1" {
		return Verdict{Kind: "allow"}, nil
	}
	raw, err := os.ReadFile(s.cfg.TestPolicy)
	if errors.Is(err, fs.ErrNotExist) {
		return Verdict{Kind: "allow"}, nil
	}
	if err != nil {
		return Verdict{}, err
	}
	var policy TestPolicy
	if err := json.Unmarshal(raw, &policy); err != nil {
		return Verdict{}, err
	}
	return policy.Decide(call), nil
}
