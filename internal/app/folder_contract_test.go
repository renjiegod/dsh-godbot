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

func TestPrivateArchiveReleaseContract(t *testing.T) {
	first := seedBot{id: "bot-private", name: "Private", model: lead.model}
	second := seedBot{id: "bot-kept-private", name: "Still private", model: lead.model}
	h := newG2Host(t, lead, first, second)
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(folder, "retained.txt")
	const content = "This archived file stays in place."
	if err := os.WriteFile(sentinel, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	for id, dir := range map[string]string{first.id: folder, second.id: t.TempDir()} {
		h.call("update-bot", map[string]any{"id": id, "workDir": dir}, nil)
		h.call("update-bot", map[string]any{"id": id, "private": true}, nil)
	}
	h.call("delete-bot", map[string]any{"id": first.id}, nil)
	h.call("delete-bot", map[string]any{"id": second.id}, nil)

	type roster struct{ PrivateArchives []map[string]any }
	var before roster
	h.call("state", nil, &before)
	if len(before.PrivateArchives) != 2 || before.PrivateArchives[0]["id"] != first.id ||
		before.PrivateArchives[0]["workDir"] != folder {
		t.Fatalf("private archives before release: %+v", before.PrivateArchives)
	}
	for _, archive := range before.PrivateArchives {
		if _, exists := archive["sessionIds"]; exists {
			t.Fatalf("the roster exposed private archive session IDs: %+v", archive)
		}
	}
	body := map[string]any{"path": folder}
	if r := h.try("team-workspace", body); r.OK || r.Error.Code != "bot/refused" {
		t.Fatalf("the archive did not protect the workspace: %+v", r)
	}
	var after roster
	release := map[string]any{"id": first.id}
	h.call("private-release", release, &after)
	if len(after.PrivateArchives) != 1 || after.PrivateArchives[0]["id"] != second.id {
		t.Fatalf("private archives after release: %+v", after.PrivateArchives)
	}
	if r := h.try("private-release", release); r.OK || r.Error.Code != "bot/refused" {
		t.Fatalf("release of an unknown archive was accepted: %+v", r)
	}
	h.call("team-workspace", body, nil)
	h.restart()
	h.call("state", nil, &after)
	if len(after.PrivateArchives) != 1 || after.PrivateArchives[0]["id"] != second.id {
		t.Fatalf("restart forgot the release: %+v", after.PrivateArchives)
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != content {
		t.Fatalf("released archive file: %q (%v)", got, err)
	}
}
