package app

import (
	"slices"
	"testing"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/host"
)

func TestBoardDetailDoesNotCombineCardRevisions(t *testing.T) {
	h := newG2Host(t, lead)
	runtime := make(chan *host.Runtime, 1)
	h.tools = func(r *host.Runtime) agent.Toolset {
		runtime <- r
		return host.BuiltinTools(r)
	}
	h.start()
	r := <-runtime
	var open map[string]any
	h.call("board-action", map[string]any{"op": "create", "title": "Revision fixture", "requestId": "draft-version-one"}, &open)
	var done map[string]any
	h.call("board-action", map[string]any{
		"id": open["id"], "version": open["version"], "op": "complete", "requestId": "draft-version-two",
	}, &done)
	if done["version"] == open["version"] || done["phase"] != "done" {
		t.Fatalf("expected a new completed revision: %v", done)
	}

	// Read path fields that were collected before the writer committed the
	// newer revision, then completed by the live host after the commit.
	older := map[string]any{"id": open["id"], "version": open["version"], "phase": open["phase"],
		"actions": []string{}, "canEdit": false, "readOnly": true}
	got := r.BoardDetail(older)
	actions, ok := got["actions"].([]string)
	if got["phase"] != open["phase"] || got["canEdit"] != false || got["readOnly"] != false || !ok || len(actions) != 0 {
		t.Fatalf("older detail has fields from a newer revision: %v", got)
	}

	var fresh struct {
		CanEdit bool
		Actions []string
	}
	h.call("board-item", map[string]any{"id": done["id"]}, &fresh)
	if !fresh.CanEdit || !slices.Contains(fresh.Actions, "reopen") {
		t.Fatalf("fresh detail should show the current action: %+v", fresh)
	}
}
