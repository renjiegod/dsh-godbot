// Package semspec registers the semantic test cases of the Go rewrite: every
// SEM-* case in contracts/semantics/test-cases.md, the Go package that implements
// it and the plan step that delivers it (docs/go-rewrite/turns.md).
//
// Each owning package runs its cases with Run. A case without an implementation is
// skipped with a reason naming the step. GODBOT_SEM_PENDING=1 makes the pending
// cases of the P2 steps (the G2 gate) fail instead, which lists exactly what G2
// still misses; GODBOT_SEM_PENDING=all does so for every step, P3 and P4 included:
//
//	GODBOT_SEM_PENDING=1 go test ./internal/turns
package semspec

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
)

// Case is one semantic test case.
type Case struct {
	ID    string // SEM-AREA-NNN
	Title string // as in test-cases.md
	Owner string // the Go package that implements it, e.g. internal/turns
	Step  string // P2.1–P2.7 (P2 steps), P3 (CLI drivers), P4 (team collaboration)
}

// Steps names the plan steps a case can belong to.
var Steps = map[string]string{
	"P2.1": "P2 step 1, session event store write path",
	"P2.2": "P2 step 2, turn engine",
	"P2.3": "P2 step 3, built-in agent loop",
	"P2.4": "P2 step 4, model gateway",
	"P2.5": "P2 step 5, tools and approvals",
	"P2.6": "P2 step 6, write endpoints",
	"P2.7": "P2 step 7, writable Web conversation",
	"P3":   "P3, CLI agent drivers",
	"P4":   "P4, team collaboration",
}

// Owners lists the packages cases may belong to.
var Owners = []string{"internal/session", "internal/turns", "internal/agent", "internal/llm", "internal/tools", "internal/team", "internal/cli"}

// Lookup returns a case by ID.
func Lookup(id string) (Case, bool) {
	for _, c := range Cases {
		if c.ID == id {
			return c, true
		}
	}
	return Case{}, false
}

// Owned returns the cases a package implements, in spec order.
func Owned(owner string) []Case {
	var out []Case
	for _, c := range Cases {
		if c.Owner == owner {
			out = append(out, c)
		}
	}
	return out
}

// Pending is the reason a case without an implementation gives.
func (c Case) Pending() string {
	return fmt.Sprintf("pending %s: %s %s (contracts/semantics/test-cases.md)", Steps[c.Step], c.ID, c.Title)
}

// RunPending reports whether GODBOT_SEM_PENDING asks pending work to fail rather
// than skip (1 or all).
func RunPending() bool {
	mode := os.Getenv("GODBOT_SEM_PENDING")
	return mode == "1" || mode == "all"
}

// Due reports whether this case fails rather than skips while pending:
// GODBOT_SEM_PENDING=1 for the P2 steps, GODBOT_SEM_PENDING=all for every step.
func (c Case) Due() bool {
	switch os.Getenv("GODBOT_SEM_PENDING") {
	case "all":
		return true
	case "1":
		return strings.HasPrefix(c.Step, "P2.")
	}
	return false
}

// Run runs a package's cases: those in impl run, the others skip (or fail when
// Due) with their pending reason. An impl key the package does not
// own is an error, so a case cannot silently move between packages.
func Run(t *testing.T, owner string, impl map[string]func(*testing.T)) {
	t.Helper()
	owned := map[string]bool{}
	for _, c := range Owned(owner) {
		owned[c.ID] = true
	}
	var stray []string
	for id := range impl {
		if !owned[id] {
			stray = append(stray, id)
		}
	}
	sort.Strings(stray)
	for _, id := range stray {
		if c, ok := Lookup(id); ok {
			t.Errorf("%s is owned by %s, not %s", id, c.Owner, owner)
		} else {
			t.Errorf("%s is not a case in contracts/semantics/test-cases.md", id)
		}
	}
	for _, c := range Owned(owner) {
		test, ok := impl[c.ID]
		t.Run(c.ID, func(t *testing.T) {
			if ok {
				test(t)
				return
			}
			if c.Due() {
				t.Fatal(c.Pending())
			}
			t.Skip(c.Pending())
		})
	}
}
