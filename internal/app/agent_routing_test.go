package app

import (
	"encoding/json"

	"github.com/renjiegod/godbot/internal/session"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type recordedACPPrompt struct {
	SessionID string
	Text      string
}

func acpPrompts(t *testing.T, file string) []recordedACPPrompt {
	t.Helper()
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var prompts []recordedACPPrompt
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var prompt recordedACPPrompt
		if json.Unmarshal([]byte(line), &prompt) == nil {
			prompts = append(prompts, prompt)
		}
	}
	return prompts
}

func TestAutomaticACPAdmissionAndRecovery(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("the ACP fixture needs Node: " + err.Error())
	}
	fixture, err := filepath.Abs("../../test/external/fixtures/fake-acp.mjs")
	if err != nil {
		t.Fatal(err)
	}
	bot := seedBot{id: "bot-routed", name: "Router", model: lead.model, permission: "workspace-write"}
	h := newG2Host(t, lead, bot)
	dir := t.TempDir()
	launcher := filepath.Join(dir, "fixture-acp")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexec \""+node+"\" \""+fixture+"\" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.startChild()
	ref := func(name string, args ...string) string {
		var added struct{ Route string }
		h.call("local-agent-add", map[string]any{"name": name, "command": launcher, "args": args}, &added)
		return added.Route + "/default"
	}
	rejectedLog, selectedLog, laterLog := filepath.Join(dir, "rejected"), filepath.Join(dir, "selected"), filepath.Join(dir, "later")
	rejected := ref("Unavailable ACP", "--auth-required", "--prompt-log="+rejectedLog)
	selected := ref("Eligible ACP", "--prompt-log="+selectedLog, "--state-file="+filepath.Join(dir, "native.json"), "--load-modes", "--disconnect-on=ROUTE-WRITE-BEFORE-DISCONNECT")
	later := ref("Next ACP", "--prompt-log="+laterLog)
	config := map[string]any{
		"mode": "auto", "revision": 0,
		"profiles": []map[string]any{
			{"id": "rejected", "name": "Unavailable", "model": rejected},
			{"id": "selected", "name": "Eligible", "model": selected},
			{"id": "later", "name": "Next", "model": later},
		},
		"rules":             []map[string]any{{"source": "chat", "candidates": []string{"rejected", "selected", "later"}}},
		"defaultCandidates": []string{"later"},
	}
	h.call("update-bot", map[string]any{"id": bot.id, "agentRouting": config}, nil)
	if again := h.try("update-bot", map[string]any{"id": bot.id, "agentRouting": config}); again.OK || again.Error.Code != "bot/stale" {
		t.Fatalf("concurrent config write was accepted: %+v", again)
	}
	part := h.part(bot.id)
	send := func(text, id string) {
		r := h.rpc("session/prompt", map[string]any{"request": map[string]any{
			"sessionId": part, "requestId": id, "mode": "queue", "content": []map[string]any{{"type": "text", "text": text}},
		}}, nil)
		if !r.OK {
			t.Fatalf("send %s: %+v", id, r.Error)
		}
	}
	type routeView struct {
		ProfileID, Status string
		Attempted         []struct{ ProfileID, Status string }
	}
	status := func() routeView {
		var chat struct{ AgentRoute routeView }
		h.call("chat", map[string]any{"botId": bot.id, "sessionId": part, "agentRouting": true}, &chat)
		return chat.AgentRoute
	}
	waitStatus := func(want string) {
		t.Helper()
		untilFor(t, "route status "+want, 12*time.Second, func() bool { return status().Status == want })
		h.idle(part)
	}
	send("ROUTE-FIRST call-tool", "test-acp-first")
	waitStatus("completed")
	first := status()
	if first.ProfileID != "selected" || len(first.Attempted) != 2 ||
		first.Attempted[0].ProfileID != "rejected" || first.Attempted[0].Status != "unavailable" {
		t.Fatalf("unexpected candidate order: %+v", first)
	}
	if calls := ofType(h.events(part), session.TypeToolCall); len(calls) != 1 {
		t.Fatalf("the ACP tool step did not route through Godbot: %v", calls)
	}
	send("ROUTE-FIRST call-tool", "test-acp-first")
	send("ROUTE-SECOND", "test-acp-second")
	until(t, "two selected ACP prompts", func() bool { return len(acpPrompts(t, selectedLog)) == 2 })
	waitStatus("completed")
	prompts := acpPrompts(t, selectedLog)
	if prompts[0].SessionID != prompts[1].SessionID || strings.Contains(prompts[1].Text, "ROUTE-FIRST") {
		t.Fatalf("affinity did not preserve the native session and delta: %+v", prompts)
	}
	if len(acpPrompts(t, rejectedLog)) != 0 || len(acpPrompts(t, laterLog)) != 0 {
		t.Fatal("other candidates received the task")
	}
	h.kill()
	h.startChild()
	send("ROUTE-AFTER-RESTART", "test-acp-resume")
	until(t, "the selected ACP session resumes", func() bool { return len(acpPrompts(t, selectedLog)) == 3 })
	waitStatus("completed")
	if after := acpPrompts(t, selectedLog); after[2].SessionID != prompts[0].SessionID {
		t.Fatalf("a restart silently opened a fresh native session: %+v", after)
	}
	send("ROUTE-WRITE-BEFORE-DISCONNECT", "test-acp-unknown")
	waitStatus("needs-recovery")
	h.kill()
	h.startChild()
	waitStatus("needs-recovery")
	send("ROUTE-WRITE-BEFORE-DISCONNECT", "test-acp-unknown")
	h.idle(part)
	if got := acpPrompts(t, selectedLog); len(got) != 4 || !strings.Contains(got[3].Text, "ROUTE-WRITE-BEFORE-DISCONNECT") {
		t.Fatalf("the disconnected task did not stay single-dispatch: %+v", got)
	}
	if len(acpPrompts(t, laterLog)) != 0 {
		t.Fatal("the uncertain prompt was sent to a later candidate")
	}
	h.call("set-agent-route", map[string]any{"id": bot.id, "sessionId": part, "profileId": "later"}, nil)
	send("ROUTE-EXPLICIT", "test-acp-pin")
	waitStatus("completed")
	after := acpPrompts(t, laterLog)
	if len(after) != 1 || !strings.Contains(after[0].Text, "ROUTE-EXPLICIT") || strings.Contains(after[0].Text, "ROUTE-WRITE-BEFORE-DISCONNECT") {
		t.Fatalf("the newly pinned binding received an old task: %+v", after)
	}

	send("ROUTE-CRASH hang", "test-acp-crash")
	until(t, "the ACP agent received the held prompt", func() bool {
		return len(acpPrompts(t, laterLog)) == 2 && status().Status == "running"
	})
	if changed := h.try("update-bot", map[string]any{"id": bot.id, "agentRouting": map[string]any{"mode": "fixed", "revision": 1}}); changed.OK {
		t.Fatal("the routing mode changed during an active ACP turn")
	}
	h.kill()
	h.startChild()
	waitStatus("needs-recovery")
	send("ROUTE-CRASH hang", "test-acp-crash")
	h.idle(part)
	if len(acpPrompts(t, laterLog)) != 2 || len(acpPrompts(t, selectedLog)) != 4 {
		t.Fatal("recovery replayed an already dispatched prompt")
	}
}
