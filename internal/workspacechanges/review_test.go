package workspacechanges

import (
	"context"
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestWorkspaceReviewMatchesFrozenChangeShape(t *testing.T) {
	work, git, run := testWorkspace(t)
	if err := os.WriteFile(filepath.Join(work, "seed.md"), []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "seed.md")
	expectedBefore := run("write-tree")
	index, err := os.ReadFile(filepath.Join(work, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	sourceIndex := sha256.Sum256(index)
	baseline := Open(t.Context(), work, func(context.Context) string { return git })
	if baseline == nil || baseline.before != expectedBefore {
		t.Fatal("could not record the repository before any changes")
	}
	if err := os.WriteFile(filepath.Join(work, "group-notes.md"), []byte("# Group notes\n\nLine one.\nLine two.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	review := baseline.Finish(t.Context(), 1)
	if review == nil {
		t.Fatal("no workspace review was recorded")
	}
	defer review.Close()
	want := map[string]any{"turn": int64(1), "cwd": work, "total": 1, "added": 4, "deleted": 0,
		"files":    []any{map[string]any{"path": "group-notes.md", "display": "group-notes.md", "added": 4, "deleted": 0}},
		"snapshot": map[string]string{"before": expectedBefore, "after": review.after}}
	if got := review.Summary(); !reflect.DeepEqual(want, got) {
		t.Fatalf("summary mismatch: %#v", got)
	}
	if err := os.Remove(filepath.Join(work, "group-notes.md")); err != nil {
		t.Fatal(err)
	}
	wantDiff := map[string]any{"kind": "text", "path": "group-notes.md", "display": "group-notes.md", "before": false, "after": true, "coarse": false,
		"hunks": []hunk{{OldStart: 1, OldLines: 0, NewStart: 1, NewLines: 4, Lines: []string{"+# Group notes", "+", "+Line one.", "+Line two."}}}}
	if got, ok := review.Diff(t.Context(), 0); !ok || !reflect.DeepEqual(wantDiff, got) {
		t.Fatalf("comparison mismatch: %#v", got)
	}
	objectPath := filepath.Join(work, ".git", "objects", review.after[:2], review.after[2:])
	if _, err := os.Stat(objectPath); !os.IsNotExist(err) {
		t.Fatalf("review objects entered the source repository: %v", err)
	}
	if _, ok := review.Diff(t.Context(), 7); ok {
		t.Fatal("absent file unexpectedly had a comparison")
	}
	index, err = os.ReadFile(filepath.Join(work, ".git", "index"))
	if err != nil || sha256.Sum256(index) != sourceIndex {
		t.Fatal("source index changed during private snapshots or review")
	}
}

func TestWorkspaceReviewRejectsConfiguredRootOutsideTheGitMarker(t *testing.T) {
	work, git, run := testWorkspace(t)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run("config", "core.worktree", outside)
	if got := run("rev-parse", "--show-toplevel"); got != outside {
		t.Fatalf("redirected git fixture resolved %q, expected %q", got, outside)
	}
	baseline := Open(t.Context(), work, func(context.Context) string { return git })
	if baseline != nil {
		baseline.Close()
		t.Fatal("source git configuration could expand the snapshot outside its worktree marker")
	}
}

func testWorkspace(t *testing.T) (string, string, func(...string) string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	work := t.TempDir()
	base := workspace{git: git, temp: t.TempDir()}
	run := func(args ...string) string {
		t.Helper()
		raw, err := base.run(t.Context(), work, base.local(), maxOutput, args...)
		if err != nil {
			t.Fatalf("initialize fixture git %v: %s", args, err)
		}
		return string(raw[:max(0, len(raw)-1)])
	}
	run("init", "--quiet", "--template=")
	return work, git, run
}
