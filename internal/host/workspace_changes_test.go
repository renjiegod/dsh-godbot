package host

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

func TestWorkspaceReviewDoesNotReplaceAnEstablishedBaseline(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	command := exec.CommandContext(t.Context(), git, "init", "--quiet", "--template=")
	command.Dir = dir
	command.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	if raw, err := command.CombinedOutput(); err != nil {
		t.Fatalf("initialize fixture: %s: %s", err, raw)
	}
	records := newChangeReviews()
	t.Cleanup(records.close)
	records.gitOnce.Do(func() { records.git = git })
	var group sync.WaitGroup
	group.Go(func() { records.begin(t.Context(), "session", 1, dir) })
	group.Go(func() { records.begin(t.Context(), "session", 1, dir) })
	group.Wait()
	original := records.pending["session"]
	if original.base == nil {
		t.Fatal("concurrent tools did not establish one baseline")
	}
	if err := os.WriteFile(filepath.Join(dir, "note.md"), []byte("written later\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	records.begin(t.Context(), "session", 1, dir)
	settled := records.startFinishing("session", 1)
	if settled.base != original.base || settled.ready != original.ready {
		t.Fatal("another begin replaced the established baseline")
	}
	review := settled.base.Finish(t.Context(), 1)
	if review == nil {
		t.Fatal("the retry hid the real newly written file")
	}
	records.forget("session")
	records.keep(reviewKey{"session", 2}, settled.ready, review)
	if _, found := records.Summary(t.Context(), "session", 2); found {
		t.Fatal("a finishing snapshot restored a disposed session's review")
	}
}
