package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

func TestWorkspaceReviewMatchesFrozenHTTP(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	t.Setenv("GODBOT_UPDATE_CHECK", "0")
	writer := seedBot{id: "bot-writer", name: "Writer", model: lead.model, permission: "workspace-write"}
	h := newG2Host(t, lead, writer)
	workspace := filepath.Join(h.home, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), git, "init", "--quiet", "--template=")
	command.Dir = workspace
	command.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + h.home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	chart, _ := hex.DecodeString("89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000a49444154789c63000100000500010d0a2db40000000049454e44ae426082")
	for p, b := range map[string][]byte{"chart.png": chart, "report.md": []byte("# Reference report\n\nPresented to the user.\n")} {
		if err := os.WriteFile(filepath.Join(workspace, p), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if hasToolResult(call) {
			return "Reference tool step finished."
		}
		if !strings.Contains(call.LastUserInput(), "WRITE-FILE") {
			return "[PASS]"
		}
		return []map[string]any{fakemessages.ToolUse("", "write", map[string]any{"file_path": "group-notes.md", "content": "# Group notes\n\nLine one.\nLine two.\n"})}
	})
	h.start()
	unknown := map[string]any{"sessionId": "session-00000000-0000-4000-8000-000000000000", "seq": 1}
	var available bool
	h.call("changes-check", unknown, &available)
	if available {
		t.Fatal("unknown workspace review is available")
	}
	var room struct{ ID string }
	h.call("create-room", map[string]any{"name": "Reference group", "members": []string{lead.id, writer.id}}, &room)
	h.call("send", map[string]any{"sessionId": room.ID, "text": "@Writer WRITE-FILE please"}, nil)
	var changes struct {
		ID   string `json:"sessionId"`
		Turn int64  `json:"turn"`
		Seq  int64  `json:"seq"`
	}
	defer func() {
		if t.Failed() {
			_, err := os.Stat(filepath.Join(workspace, "group-notes.md"))
			t.Logf("workspace file: %v; group book %s", err, h.try("room-chat", map[string]any{"roomId": room.ID}).Value)
			for _, call := range h.model.Calls() {
				t.Logf("loopback model: %s: %.260s", call.Session(), call.LastUserInput())
			}
		}
	}()
	untilFor(t, "the final group row carries its review coordinates", 4*time.Second, func() bool {
		var windows []struct {
			Rows []struct {
				Changes json.RawMessage `json:"changes"`
			} `json:"rows"`
		}
		h.call("group-rows-many", map[string]any{"roomId": room.ID, "ranges": []map[string]any{{"from": 0}, {"from": 1}, {"from": 2}, {"from": 0, "to": 2}}}, &windows)
		for _, window := range windows {
			for _, row := range window.Rows {
				if len(row.Changes) != 0 && json.Unmarshal(row.Changes, &changes) == nil && changes.ID != "" {
					return true
				}
			}
		}
		return false
	})
	coords := map[string]any{"sessionId": changes.ID, "seq": changes.Seq, "index": 0}
	h.call("changes-check", coords, &available)
	if !available {
		t.Fatal("changes-check.available: expected true")
	}
	body := func(endpoint, expected string) {
		t.Helper()
		response := h.try(endpoint, coords)
		if !response.OK {
			t.Fatalf("%s: %+v", endpoint, response.Error)
		}
		var want, have any
		if json.Unmarshal([]byte(expected), &want) != nil || json.Unmarshal(response.Value, &have) != nil || !reflect.DeepEqual(have, want) {
			t.Fatalf("%s\ngot %s\nexpected %s", endpoint, response.Value, expected)
		}
	}
	cwd, _ := json.Marshal(workspace)
	body("changes-summary", `{"turn":1,"cwd":`+string(cwd)+`,"files":[{"path":"group-notes.md","display":"group-notes.md","added":4,"deleted":0}],"total":1,"added":4,"deleted":0,"snapshot":{"before":"9e94b7ccd06c73389d1c9fcba31da4b3f400649f","after":"90e5a0bbe735cdec6c5d56c6b39fd1a6b333e1c3"}}`)
	body("changes-diff", `{"kind":"text","path":"group-notes.md","display":"group-notes.md","before":false,"after":true,"hunks":[{"oldStart":1,"oldLines":0,"newStart":1,"newLines":4,"lines":["+# Group notes","+","+Line one.","+Line two."]}],"coarse":false}`)
	coords["index"] = 7
	if refusal := h.try("changes-diff", coords); refusal.OK || refusal.Error == nil || refusal.Error.Message != "No such file" {
		t.Fatalf("out-of-range diff: %+v", refusal)
	}
	h.restart()
	h.call("changes-check", coords, &available)
	if available {
		t.Fatal("a disposed host restored ephemeral file content")
	}
	if response := h.try("changes-summary", coords); response.OK || response.Error == nil || response.Error.Message != "These changes are no longer available" {
		t.Fatalf("summary after restart: %+v", response)
	}
}
