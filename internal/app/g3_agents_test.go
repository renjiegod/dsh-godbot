package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Custom local agents (local-agents.js local-agent-add, -update, -remove) and the
// usage page's catalog (local-agent-usage): a custom ACP agent the user types in
// gets a route that keeps its id through a rename, the usage page lists it beside
// every built-in CLI, a Bot runs on it, and removing it takes it off both lists
// (calls it made stay on the usage page as an archived agent's).
func TestG3CustomLocalAgents(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("the fake ACP agent needs Node: " + err.Error())
	}
	fixture, _ := filepath.Abs(filepath.Join("..", "..", "test", "external", "fixtures", "fake-acp.mjs"))
	h := newG2Host(t)
	bin := t.TempDir()
	command := filepath.Join(bin, "synthetic-acp")
	script := "#!/bin/sh\n[ \"$1\" = --version ] && { echo 'synthetic 1.0'; exit 0; }\nexec " + node + " " + fixture + " \"$@\"\n"
	if err := os.WriteFile(command, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	h.start()

	if r := h.try("local-agent-add", map[string]any{"name": "Nowhere", "command": "no-such-agent-" + uniqueID("x")}); r.OK ||
		!strings.HasPrefix(r.Error.Message, "No program named ") {
		t.Fatalf("an unknown program is refused: %+v", r)
	}
	if r := h.try("local-agent-add", map[string]any{"name": " ", "command": command}); r.OK || r.Error.Message != "Name is required" {
		t.Fatalf("a nameless agent is refused: %+v", r)
	}
	type custom struct {
		ID, Name, Command, Route string
		Args                     []string
	}
	var added custom
	h.call("local-agent-add", map[string]any{"name": "Synthetic ACP", "command": command, "args": []string{"acp"}}, &added)
	if !strings.HasPrefix(added.ID, "agent-") || added.Route != "local-acp-"+added.ID || len(added.Args) != 1 || added.Args[0] != "acp" {
		t.Fatalf("added: %+v", added)
	}
	var view struct{ Custom []custom }
	h.call("local-agents", nil, &view)
	if len(view.Custom) != 1 || view.Custom[0].Route != added.Route || view.Custom[0].Command != command {
		t.Fatalf("listed: %+v", view.Custom)
	}
	var renamed custom
	h.call("local-agent-update", map[string]any{"id": added.ID, "name": "Synthetic ACP renamed", "command": command, "args": []string{"acp"}}, &renamed)
	if renamed.ID != added.ID || renamed.Route != added.Route || renamed.Name != "Synthetic ACP renamed" {
		t.Fatalf("renamed: %+v", renamed)
	}
	type usageRow struct {
		Route, Name string
		Installed   bool
		Archived    bool
	}
	usage := func() map[string]usageRow {
		var answer struct{ Providers []usageRow }
		h.call("local-agent-usage", map[string]any{}, &answer)
		rows := map[string]usageRow{}
		for _, row := range answer.Providers {
			rows[row.Route] = row
		}
		return rows
	}
	rows := usage()
	if row := rows[added.Route]; row.Name != "Synthetic ACP renamed" || !row.Installed {
		t.Fatalf("the usage page lists the custom agent: %+v", row)
	}
	if _, ok := rows["local-goose"]; !ok || len(rows) < 25 {
		t.Fatalf("the usage page lists every built-in CLI: %d rows", len(rows))
	}

	// A Bot on the custom route runs its turns there.
	var bot struct{ ID, SessionID string }
	h.call("create-bot", map[string]any{"name": "Custom Agent Bot", "model": added.Route + "/default"}, &bot)
	h.call("send", map[string]any{"sessionId": h.part(bot.ID), "text": "hello custom agent"}, nil)
	until(t, "the custom agent's reply", func() bool {
		for _, item := range h.chat(bot.ID, nil) {
			if item.Kind == "bot" && strings.Contains(item.Text, "ok") {
				return true
			}
		}
		return false
	})

	var left []custom
	h.call("local-agent-remove", map[string]any{"id": added.ID}, &left)
	if len(left) != 0 {
		t.Fatalf("removed: %+v", left)
	}
	if r := h.try("local-agent-remove", map[string]any{"id": added.ID}); r.OK || r.Error.Message != "Unknown agent" {
		t.Fatalf("a second removal: %+v", r)
	}
	// Its recorded calls stay, as an archived agent's.
	if row, ok := usage()[added.Route]; ok && (!row.Archived || row.Name != added.Route) {
		t.Fatalf("a removed custom agent leaves the page's list: %+v", row)
	}
}
