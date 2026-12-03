package app

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

func testRelayEndpoint(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("GODBOT_RELAY_BIN")
	if binary == "" {
		t.Skip("set GODBOT_RELAY_BIN to test the two hosts with the relay executable")
	}
	bin, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	proc := exec.CommandContext(t.Context(), bin)
	proc.Dir = t.TempDir()
	proc.Env = []string{"GODBOT_RELAY_HOST=127.0.0.1", "GODBOT_RELAY_PORT=0", "GODBOT_RELAY_DATA=" + filepath.Join(proc.Dir, "relay.json")}
	stdout, err := proc.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proc.Process.Kill(); _ = proc.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	endpoint := strings.TrimSpace(strings.TrimPrefix(line, "godbot-relay listening on "))
	if !strings.HasPrefix(endpoint, "ws://127.0.0.1:") {
		t.Fatal("relay did not bind loopback")
	}
	return endpoint
}

// The actual relay and two owner HTTP sessions exercise the UI's exact requests,
// including the room's canonical session and replay of writes after a lost reply.
func TestWorkbenchRelayChatsAndBoard(t *testing.T) {
	endpoint := testRelayEndpoint(t)
	a := newG2Host(t)
	b := newG2Host(t, lead, seedBot{id: "second", name: "Second", model: lead.model})
	cfg := serveConfig{listen: "127.0.0.1:0", noOpen: true, writable: true, phoneRelay: endpoint}
	a.startWithConfig(cfg)
	b.startWithConfig(cfg)
	b.call("phone-set", map[string]any{"on": true}, nil)
	var invite struct{ Pairing struct{ URI string } }
	b.call("phone-pair", map[string]string{"scope": "workbench"}, &invite)
	const route = "/api/godbot/rpc/workbench"
	paired := a.post(route, map[string]string{"action": "pair", "offer": invite.Pairing.URI})
	if !paired.OK {
		t.Fatalf("pair failed: %+v", paired.Error)
	}
	var peer struct{ ID string }
	if err := json.Unmarshal(paired.Value, &peer); err != nil {
		t.Fatal(err)
	}
	remote := func(ep string, fields map[string]any) json.RawMessage {
		t.Helper()
		resp := a.post(route, map[string]any{"action": "call", "id": peer.ID, "endpoint": ep, "payload": fields})
		if !resp.OK {
			t.Fatalf("%s: %+v", ep, resp.Error)
		}
		return resp.Value
	}
	var room struct{ ID string }
	b.call("create-room", map[string]any{"name": "Remote group", "members": []string{lead.id, "second"}}, &room)
	chat := func(id, text string) {
		t.Helper()
		r := map[string]any{"sessionId": id, "text": text, "requestId": "req-" + id}
		remote("send", r)
		remote("send", r)
	}
	chat(b.part(lead.id), "remote-only private greeting")
	b.answer(lead.id, fakemessages.DefaultReply)
	if count := strings.Count(string(remote("chat", map[string]any{"botId": lead.id})), "remote-only private greeting"); count != 1 {
		t.Fatalf("remote conversation contains %d copies", count)
	}
	chat(room.ID, "@Second remote-only group greeting")
	until(t, "the remote group answer", func() bool { return hasRow(b.groupRows(room.ID), "second", fakemessages.DefaultReply) })
	if count := strings.Count(string(remote("room-chat", map[string]any{"roomId": room.ID})), "remote-only group greeting"); count != 1 {
		t.Fatalf("remote room contains %d copies", count)
	}
	create := map[string]any{"op": "create", "title": "Remote board fixture", "requestId": "create-remote-fixture"}
	remote("board-action", create)
	remote("board-action", create)
	var board struct {
		Columns []struct{ Items []struct{ ID, Title string } }
	}
	if err := json.Unmarshal(remote("board-view", nil), &board); err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, col := range board.Columns {
		for _, item := range col.Items {
			if item.Title == "Remote board fixture" {
				ids = append(ids, item.ID)
			}
		}
	}
	if len(ids) != 1 {
		t.Fatalf("created %d cards", len(ids))
	}
	comment := map[string]any{"op": "post", "id": ids[0], "body": "Single remote comment", "requestId": "remote-comment-fixture"}
	remote("board-comment", comment)
	remote("board-comment", comment)
	if count := strings.Count(string(remote("board-discussion", map[string]any{"id": ids[0]})), "Single remote comment"); count != 1 {
		t.Fatalf("remote thread contains %d copies", count)
	}
	a.assertNoLocalWorkbenchWrites(t)
}

func (h *g2Host) assertNoLocalWorkbenchWrites(t *testing.T) {
	t.Helper()
	for _, ep := range []string{"chat", "board-view"} {
		var answer json.RawMessage
		h.call(ep, map[string]any{"botId": lead.id}, &answer)
		if strings.Contains(string(answer), "remote-only") || strings.Contains(string(answer), "Remote board fixture") {
			t.Fatal("remote write appeared on the local host")
		}
	}
}
