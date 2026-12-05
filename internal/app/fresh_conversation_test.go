package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/renjiegod/godbot/internal/agui"
	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/host"
	"github.com/renjiegod/godbot/internal/session"
)

func TestFreshConversationWaitsForFirstMessageAcrossAgents(t *testing.T) {
	t.Run("gateway", func(t *testing.T) {
		h := newG2Host(t)
		h.start()
		checkFreshConversation(t, h, lead.id, func() []string {
			var prompts []string
			for _, call := range h.model.Calls() {
				if call.Session() != "" && len(call.Request().Tools) > 0 {
					prompts = append(prompts, call.LastUserInput())
				}
			}
			return prompts
		})
	})
	for _, def := range cli.Builtin() {
		t.Run(def.Route(), func(t *testing.T) {
			bot := seedBot{id: "bot-fresh", name: "Fixture Agent", model: def.Route() + "/default", main: true}
			h := newG2Host(t, bot)
			_, prompts := setupFreshConversationCLI(t, h, def)
			h.startChild()
			checkFreshConversation(t, h, bot.id, prompts)
		})
	}
	t.Run("automatic-custom-acp", func(t *testing.T) {
		h := newG2Host(t)
		command, prompts := setupFreshConversationCLI(t, h, cli.Definition{Command: "fixture-acp", Kind: cli.KindACP})
		h.startChild()
		var added struct{ Route string }
		h.call("local-agent-add", map[string]any{"name": "Fixture ACP", "command": command}, &added)
		h.call("update-bot", map[string]any{"id": lead.id, "agentRouting": map[string]any{
			"mode": "auto", "revision": 0, "defaultCandidates": []string{"fixture"},
			"profiles": []map[string]any{{"id": "fixture", "name": "Fixture", "model": added.Route + "/default"}},
		}}, nil)
		checkFreshConversation(t, h, lead.id, prompts)
	})
	t.Run("remote-ag-ui", func(t *testing.T) {
		var mu sync.Mutex
		var inputs []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var input agui.Input
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var text []string
			for _, m := range input.Messages {
				text = append(text, m.Content)
			}
			mu.Lock()
			inputs = append(inputs, strings.Join(text, "\n"))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"RUN_STARTED\",\"threadId\":%q,\"runId\":%q}\n\n", input.ThreadID, input.RunID)
			fmt.Fprint(w, "data: {\"type\":\"TEXT_MESSAGE_CONTENT\",\"messageId\":\"answer\",\"delta\":\"Fixture reply.\"}\n\n")
			fmt.Fprintf(w, "data: {\"type\":\"RUN_FINISHED\",\"threadId\":%q,\"runId\":%q}\n\n", input.ThreadID, input.RunID)
		}))
		t.Cleanup(server.Close)
		h := newG2Host(t)
		h.startWithConfig(serveConfig{listen: "127.0.0.1:0", noOpen: true, writable: true, configure: func(c *host.Config) {
			h.configure(c)
			c.RemotePrivateOrigins = []string{server.URL}
		}})
		var view struct{ Agents []struct{ Route string } }
		ret := h.rpc("godbot/dispatch", map[string]any{"request": map[string]string{
			"action": "remote-agents.save", "name": "Fixture AG-UI", "endpoint": server.URL + "/agent",
		}}, &view)
		if !ret.OK || len(view.Agents) != 1 {
			t.Fatalf("register fixture agent: %+v, %+v", ret.Error, view)
		}
		h.call("update-bot", map[string]any{"id": lead.id, "model": view.Agents[0].Route, "changeEngine": true}, nil)
		checkFreshConversation(t, h, lead.id, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(inputs)
		})
	})
}

func checkFreshConversation(t *testing.T, h *g2Host, bot string, prompts func() []string) {
	t.Helper()
	send := func(part, text, requestID string) {
		t.Helper()
		r := h.rpc("session/prompt", map[string]any{"request": map[string]any{
			"sessionId": part, "requestId": requestID, "mode": "queue",
			"content": []map[string]string{{"type": "text", "text": text}},
		}}, nil)
		if !r.OK {
			t.Fatalf("send to %s: %+v", part, r.Error)
		}
	}
	previous := h.part(bot)
	const oldText = "Previous conversation message."
	send(previous, oldText, "previous-message")
	until(t, "the previous prompt to finish", func() bool { return len(endKinds(h.events(previous))) > 0 })
	h.idle(previous)
	mustEqual(t, "previous turn outcome", endKinds(h.events(previous)), []string{"completed"})
	before := prompts()
	if len(before) != 1 || !strings.Contains(before[0], oldText) {
		t.Fatalf("the previous prompt did not reach the fixture: %v", before)
	}
	var opened bool
	h.call("bot-new-part", map[string]string{"botId": bot}, &opened)
	if !opened {
		t.Fatal("the host refused to open a conversation after a real exchange")
	}
	var fresh string
	until(t, "the fresh conversation ID", func() bool {
		fresh = h.part(bot)
		return fresh != "" && fresh != previous
	})
	if h.state().PartsRunning[fresh] || len(ofType(h.events(fresh), session.TypeTurnStart)) != 0 {
		t.Fatal("the fresh conversation started running before any input")
	}
	var page struct{ PartStart struct{ Time int64 } }
	h.call("chat", map[string]any{"botId": bot, "partId": fresh, "includePartStart": true}, &page)
	if page.PartStart.Time <= 0 {
		t.Fatal("the new conversation divider is missing before the first message")
	}
	baseline := len(before)
	mustEqual(t, "fixture prompts on opening", len(prompts()), baseline)
	const text = "First actual message."
	send(fresh, text, "fresh-message")
	send(fresh, text, "fresh-message")
	until(t, "the first prompt to finish", func() bool { return len(endKinds(h.events(fresh))) > 0 })
	h.idle(fresh)
	mustEqual(t, "fresh turn outcome", endKinds(h.events(fresh)), []string{"completed"})
	mustEqual(t, "fresh turn starts", len(ofType(h.events(fresh), session.TypeTurnStart)), 1)
	after := prompts()
	if len(after) != baseline+1 || !strings.Contains(after[baseline], text) || strings.Contains(after[baseline], oldText) {
		t.Fatalf("expected exactly one fresh prompt containing only the new exchange, got %v", after)
	}
	items := h.chat(bot, map[string]any{"partId": fresh})
	if !slices.ContainsFunc(items, func(item chatItem) bool { return item.Kind == "user" && item.Text == text }) {
		t.Fatalf("the new conversation lost the user message: %v", items)
	}
}

func setupFreshConversationCLI(t *testing.T, h *g2Host, def cli.Definition) (string, func() []string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("the CLI protocol fixtures need Node: " + err.Error())
	}
	h.bin = t.TempDir()
	if err := os.Symlink(node, filepath.Join(h.bin, "node")); err != nil {
		t.Fatal(err)
	}
	if def.SignedIn != nil && len(def.SignedIn.File) > 0 {
		// Presence is all the preflight checks. The fixture never reads credentials.
		marker := filepath.Join(append([]string{h.home}, def.SignedIn.File...)...)
		if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(h.bin, "prompts.jsonl")
	fixture, args := "fake-acp.mjs", []string{"--prompt-log=" + log}
	switch def.Kind {
	case cli.KindCodex:
		fixture, args = "fake-codex.mjs", []string{"--record", log, "--text-only"}
	case cli.KindClaude:
		fixture, args = "fake-claude-record.mjs", []string{"--record", log}
	}
	switch def.ID {
	case "antigravity":
		args = append(args, "--agy-modes")
	case "cursor-cli":
		args = append(args, "--cursor-modes")
	}
	path, err := filepath.Abs(filepath.Join("../../test/external/fixtures", fixture))
	if err != nil {
		t.Fatal(err)
	}
	encodedArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	launcher := "#!/usr/bin/env node\n" +
		"if (process.argv.includes('--version')) console.log('fixture 3000.0.0');\n" +
		"else if (process.argv.includes('status')) console.log('{\"loggedIn\":true}');\n" +
		"else { process.argv.push(..." + string(encodedArgs) + "); import(" + strconv.Quote(path) + "); }\n"
	command := filepath.Join(h.bin, def.Command)
	if err := os.WriteFile(command, []byte(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	return command, func() []string {
		data, err := os.ReadFile(log)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		var prompts []string
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			var entry struct {
				Method, User, Text string
				Params             struct{ Input []struct{ Text string } }
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatal(err)
			}
			switch {
			case entry.Method == "turn/start":
				var blocks []string
				for _, block := range entry.Params.Input {
					blocks = append(blocks, block.Text)
				}
				prompts = append(prompts, strings.Join(blocks, "\n"))
			case entry.User != "":
				prompts = append(prompts, entry.User)
			case entry.Text != "":
				prompts = append(prompts, entry.Text)
			}
		}
		return prompts
	}
}
