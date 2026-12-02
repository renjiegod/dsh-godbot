package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

func TestTeamWorkspaceFolderContract(t *testing.T) {
	h := newG2Host(t)
	h.start()
	known := func() (string, string, []map[string]any) {
		var result struct {
			Team, Picker string
			Folders      []map[string]any
		}
		h.call("folders", nil, &result)
		return result.Team, result.Picker, result.Folders
	}
	original, picker, _ := known()
	if picker != "browse" {
		t.Fatalf("picker = %q", picker)
	}
	before := h.part(lead.id)
	h.call("send", map[string]any{"sessionId": before, "text": "before moving the workspace"}, nil)
	h.answer(lead.id, fakemessages.DefaultReply)
	h.idle(before)

	top := t.TempDir()
	top, err := filepath.EvalSymlinks(top)
	if err != nil {
		t.Fatal(err)
	}
	protected := filepath.Join(h.home, "protected-entirely")
	alias := filepath.Join(top, "dangling-protected-link")
	if err := os.Symlink(h.home, alias); err != nil {
		t.Fatal(err)
	}
	r := h.try("team-workspace", map[string]any{"path": filepath.Join(alias, filepath.Base(protected))})
	if r.OK || r.Error.Code != "bot/refused" {
		t.Fatalf("protected path was not refused: %+v", r)
	}
	if _, err := os.Stat(protected); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused change created a protected folder: %v", err)
	}

	destination := filepath.Join(top, "projects", "new")
	var changed struct{ Team string }
	h.call("team-workspace", map[string]any{"path": destination}, &changed)
	if changed.Team != destination {
		t.Fatalf("team-workspace = %q, want %q", changed.Team, destination)
	}
	if current, _, folders := known(); current != destination || len(folders) != 1 {
		t.Fatalf("folders = %q %+v", current, folders)
	}
	if err := os.Mkdir(filepath.Join(destination, ".samples"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "not-a-folder.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var listing struct {
		Path      string
		Home      string
		Crumbs    []map[string]any
		Entries   []map[string]any
		Truncated bool
	}
	h.call("folder-list", map[string]any{"path": destination}, &listing)
	if listing.Path != destination || listing.Home == "" || listing.Truncated ||
		len(listing.Crumbs) == 0 || listing.Crumbs[len(listing.Crumbs)-1]["path"] != destination ||
		len(listing.Entries) != 1 || listing.Entries[0]["name"] != ".samples" || listing.Entries[0]["hidden"] != true {
		t.Fatalf("folder-list = %+v", listing)
	}
	identity := func() string {
		var result struct{ WorkspaceID string }
		if err := json.Unmarshal(h.try("state", nil).Value, &result); err != nil {
			t.Fatal(err)
		}
		return result.WorkspaceID
	}
	newID := identity()
	if newID == "" || newID == "godbot-workspace" {
		t.Fatalf("workspace id did not follow the directory: %q", newID)
	}
	h.restart()
	if current, _, _ := known(); current != destination || identity() != newID {
		t.Fatalf("restart forgot workspace: %q %q", current, identity())
	}
	h.call("send", map[string]any{"sessionId": before, "text": "after moving the workspace"}, nil)
	var after string
	until(t, "the Bot follows its new workspace", func() bool {
		after = h.part(lead.id)
		return after != before
	})
	h.idle(after)
	home, err := store.OpenHome(context.Background(), h.home)
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	for id, want := range map[string]string{before: original, after: destination} {
		var cwd string
		if err := home.Main.QueryRow("SELECT cwd FROM sessions WHERE id = ?", id).Scan(&cwd); err != nil || cwd != want {
			t.Fatalf("cwd of %s = %q, want %q (%v)", id, cwd, want, err)
		}
	}
	h.call("team-workspace", map[string]any{"path": original}, &changed)
	if identity() != "godbot-workspace" {
		t.Fatalf("returning to the original path created a second id: %q", identity())
	}
}
