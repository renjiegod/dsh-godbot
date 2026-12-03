package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// Exercise the operator's join, serve flags and owner RPCs against an actual relay,
// including a restart of both hosts and replay of the same queue request.
func TestHostedClusterBotOverRelay(t *testing.T) {
	relay := testRelayEndpoint(t)
	c, w := newG2Host(t), newG2Host(t)
	cfg := serveConfig{listen: "127.0.0.1:0", noOpen: true, writable: true}
	c.startWithConfig(cfg)
	manage := func(request map[string]any, out any) {
		t.Helper()
		resp := c.post("/api/godbot/clusterManage", map[string]any{"request": request})
		if !resp.OK {
			t.Fatalf("cluster %s: %+v", request["action"], resp.Error)
		}
		if out != nil {
			if err := json.Unmarshal(resp.Value, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var invite struct{ URI string }
	manage(map[string]any{"action": "invite", "relay": relay}, &invite)
	var output, diagnostic bytes.Buffer
	if status := clusterMain([]string{"join", "--home", w.home, "--name", "Worker B"}, strings.NewReader(invite.URI+"\n"), &output, &diagnostic); status != 0 {
		t.Fatalf("join exited with %d: %s", status, diagnostic.String())
	}
	id := strings.TrimSpace(output.String())
	manage(map[string]any{"action": "enroll", "workerId": id, "name": "Worker B", "capabilities": []string{"review", "system.info"}}, nil)
	profile := filepath.Join(w.home, "profiles.json")
	raw, err := json.Marshal(map[string]any{"review": map[string]string{"botId": lead.id}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(profile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	workerCfg, err := parseServe([]string{"--listen", "127.0.0.1:0", "--no-open", "--writable", "--cluster-worker-profiles", profile}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	const expected = "Both inputs agree on arm64."
	isBotJob := func(call fakemessages.Call) bool { return strings.HasPrefix(call.Session(), "cluster-job-") }
	w.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if !isBotJob(call) {
			return fakemessages.DefaultReply
		}
		if len(call.Request().Tools) != 0 || !strings.Contains(call.LastUserInput(), "aarch64 and arm64") {
			t.Error("wrong prompt or toolset on the worker model")
		}
		return expected
	})
	w.startWithConfig(workerCfg)
	type job struct{ ID, CardID, State, Summary, WorkerID string }
	queue := map[string]any{"action": "queue", "requestId": "remote-review-receipt", "workerId": id, "capability": "review",
		"title": "Compare targets", "criteria": "Report agreement", "description": "Compare aarch64 and arm64."}
	var first job
	manage(queue, &first)
	waitForJob := func(id string) job {
		t.Helper()
		var result job
		until(t, "completion of a hosted worker job", func() bool {
			var board struct{ Jobs []job }
			manage(map[string]any{"action": "list"}, &board)
			for _, j := range board.Jobs {
				if j.ID == id {
					if j.State == "failed" || j.State == "cancelled" || j.State == "superseded" {
						t.Fatalf("job ended %s: %s", j.State, j.Summary)
					}
					result = j
					return j.State == "completed"
				}
			}
			return false
		})
		return result
	}
	if got := waitForJob(first.ID); got.Summary != expected || got.WorkerID != id {
		t.Fatal(got)
	}
	w.stop()
	c.stop()
	c.startWithConfig(cfg)
	w.startWithConfig(workerCfg)
	var duplicate, probe job
	manage(queue, &duplicate)
	if duplicate.ID != first.ID || duplicate.State != "completed" || duplicate.Summary != expected {
		t.Fatal("durable queue replay did not return the same completed receipt")
	}
	manage(map[string]any{"action": "queue", "requestId": "worker-reconnect-probe", "workerId": id, "capability": "system.info", "title": "Verify worker reconnection", "criteria": "Return OS and architecture"}, &probe)
	waitForJob(probe.ID)
	if n := len(fakemessages.Matching(w.model.Calls(), isBotJob)); n != 1 {
		t.Fatalf("worker Bot called %d times", n)
	}
	if n := len(fakemessages.Matching(c.model.Calls(), isBotJob)); n != 0 {
		t.Fatalf("coordinator's local Bot received %d calls", n)
	}
	for _, host := range []*g2Host{c, w} {
		var board struct {
			Columns []struct{ Items []struct{ ID, Title string } }
		}
		host.call("board-view", nil, &board)
		matches := 0
		for _, col := range board.Columns {
			for _, item := range col.Items {
				if item.Title == "Compare targets" {
					matches++
					var detail json.RawMessage
					host.call("board-item", map[string]any{"id": item.ID}, &detail)
					if !strings.Contains(string(detail), expected) {
						t.Fatal("Bot evidence missing on card", item.ID)
					}
				}
			}
		}
		if matches != 1 {
			t.Fatalf("expected one review card for the Bot job, found %d", matches)
		}
	}
}
