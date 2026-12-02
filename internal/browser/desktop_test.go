package browser

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDesktopFrameRetriesAFocusChangeWithoutReturningAStaleFrame(t *testing.T) {
	root := t.TempDir()
	xdotool := `#!/bin/sh
if [ "$1" = getwindowname ]; then
  printf 'Window %s\n' "$2"
  exit 0
fi
count=0
if [ -f "$DESKTOP_FIXTURE_COUNTER" ]; then read -r count < "$DESKTOP_FIXTURE_COUNTER"; fi
count=$((count+1))
printf '%s\n' "$count" > "$DESKTOP_FIXTURE_COUNTER"
if [ "$DESKTOP_FIXTURE_MODE" = alternating ]; then
  printf '%s\n' "$((40+count))"
elif [ "$count" = 1 ]; then
  printf '41\n'
else
  printf '42\n'
fi
`
	scrot := `#!/bin/sh
printf '\377\330\377' > "$3"
`
	for name, program := range map[string]string{"xdotool": xdotool, "scrot": scrot} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(program), 0700); err != nil {
			t.Fatal(err)
		}
	}
	run := func(t *testing.T, mode string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", desktopFrameScript)
		cmd.Env = []string{"PATH=" + root + ":/usr/bin:/bin",
			"DESKTOP_FIXTURE_COUNTER=" + filepath.Join(t.TempDir(), "calls"),
			"DESKTOP_FIXTURE_MODE=" + mode}
		output, err := cmd.Output()
		return string(output), err
	}
	t.Run("one focus change", func(t *testing.T) {
		output, err := run(t, "settles")
		if err != nil || !strings.HasPrefix(output, "42\nWindow 42\n/9j/") {
			t.Fatalf("capture after focus settled = %q, %v", output, err)
		}
	})
	t.Run("continuing focus changes", func(t *testing.T) {
		output, err := run(t, "alternating")
		var status *exec.ExitError
		if output != "" || !errors.As(err, &status) || status.ExitCode() != 3 {
			t.Fatalf("capture while focus changed = %q, %v", output, err)
		}
	})
}
