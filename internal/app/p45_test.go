package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// An ACP agent without Streamable HTTP MCP reaches its team tools through
// `godbot mcp --bridge`, which the host starts from its own program: the fake
// Devin CLI (fake-acp --no-http-mcp) runs only the stdio server it is given, and
// its team tool call comes back with the host's answer.
func TestACPBotTeamToolsThroughTheBridge(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("the fake CLI needs Node: " + err.Error())
	}
	fixture, _ := filepath.Abs(filepath.Join("..", "..", "test", "external", "fixtures", "fake-acp.mjs"))
	agent := seedBot{id: "bot-devin", name: "Devin", model: "local-devin-cli/default"}
	h := newG2Host(t, lead, agent)
	h.bin = t.TempDir()
	script := `#!/bin/sh
case "$1" in
  --version) echo "devin 3000.12.43"; exit 0 ;;
  auth) echo '{"loggedIn":true}'; exit 0 ;;
esac
exec ` + node + ` ` + fixture + ` --no-http-mcp "$@"
`
	if err := os.WriteFile(filepath.Join(h.bin, "devin"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	h.startChild()
	part := h.part(agent.id)
	h.call("send", map[string]any{"sessionId": part, "text": "call-tool"}, nil)
	var reply string
	until(t, "the agent's reply", func() bool {
		for _, item := range h.chat(agent.id, nil) {
			if item.Kind == "bot" && strings.HasPrefix(item.Text, "tool ") {
				reply = item.Text
				return true
			}
		}
		return false
	})
	// The host's own answer came back: the fake CLI messages "GodBot", a name this
	// team does not have, and message_bot (the Bot inbox, P4.1) says so.
	if !strings.HasPrefix(reply, "tool said: ") || !strings.Contains(reply, "No Bot named GodBot") {
		t.Fatalf("the team tool did not come back through the bridge: %q", reply)
	}
}
