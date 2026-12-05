package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/host"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
	"github.com/renjiegod/godbot/internal/turns"
)

func TestServeModes(t *testing.T) {
	t.Setenv("GODBOT_HOME", t.TempDir())
	for _, c := range []struct {
		args     []string
		writable bool
		fails    bool
	}{
		{nil, false, false},
		{[]string{"--read-only"}, false, false},
		{[]string{"--writable"}, true, false},
		{[]string{"--read-only=false"}, true, false},
		{[]string{"--read-only", "--writable"}, false, true},
		{[]string{"extra"}, false, true},
	} {
		cfg, err := parseServe(c.args, io.Discard)
		if (err != nil) != c.fails || (err == nil && cfg.writable != c.writable) {
			t.Errorf("serve %v: writable %v, error %v", c.args, cfg.writable, err)
		}
	}
}

var changedFiles []string

// fingerprint hashes every file of a home except the lock and SQLite's WAL
// index; an empty WAL counts as none (a reader opens both on a WAL database).
func fingerprint(t *testing.T, dir string) string {
	t.Helper()
	sum := sha256.New()
	changedFiles = nil
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Name() == "godbot.lock" || strings.HasSuffix(path, "-shm") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil || (len(data) == 0 && strings.HasSuffix(path, "-wal")) {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		sum.Write([]byte(rel + "\x00"))
		sum.Write(data)
		one := sha256.Sum256(data)
		changedFiles = append(changedFiles, rel+" "+hex.EncodeToString(one[:4]))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// TestReadOnlyHostRefusesWrites: without --writable the host keeps refusing every
// write with bot/read-only and leaves the home as it was.
func TestReadOnlyHostRefusesWrites(t *testing.T) {
	// seedHome closes its SQLite connections before returning. Starting a writable
	// host here can leave a WAL checkpoint pending when the baseline is captured.
	h := newG2Host(t)
	before := fingerprint(t, h.home)
	beforeFiles := changedFiles
	ctx, cancel := context.WithCancel(context.Background())
	stdout, writer := io.Pipe()
	h.cancel, h.done = cancel, make(chan error, 1)
	go func() {
		err := serve(ctx, serveConfig{home: h.home, listen: "127.0.0.1:0", noOpen: true}, "read-only", writer, slog.New(slog.NewTextHandler(io.Discard, nil)))
		writer.Close()
		h.done <- err
	}()
	h.login(stdout)
	for _, endpoint := range []string{"send", "stop-chat", "answer-question", "set-prefs", "set-main", "set-flags", "section-save",
		"provider-key", "provider-add", "provider-models-save", "provider-remove", "stage-image", "create-bot"} {
		if r := h.try(endpoint, map[string]any{"sessionId": lead.id, "text": "hi", "botId": lead.id, "id": lead.id}); r.OK || r.Error.Code != "bot/read-only" {
			t.Errorf("%s answered %+v", endpoint, r)
		}
	}
	if r := h.try("approval-answer", map[string]any{"id": "x", "choice": "allow"}); r.OK || r.Error.Code != "bot/stale" {
		t.Errorf("approval-answer answered %+v", r)
	}
	st := h.state()
	if st.ReadOnly != "This Godbot workspace is open read-only." {
		t.Fatalf("readOnly is %v", st.ReadOnly)
	}
	mustEqual(t, "seeded Main Bot", st.MainBotIDs, []string{lead.id})
	if r := h.rpc("session/prompt", map[string]any{"request": map[string]any{"requestId": "r", "sessionId": lead.id, "mode": "queue",
		"content": []any{map[string]any{"type": "text", "text": "hi"}}}}, nil); r.OK || r.Error.Code != "bot/not-found" {
		t.Errorf("session/prompt answered %+v", r)
	}
	h.stop()
	if after := fingerprint(t, h.home); after != before {
		t.Fatalf("the read-only host changed the home:\n%s\n---\n%s", strings.Join(beforeFiles, "\n"), strings.Join(changedFiles, "\n"))
	}
	if n := len(h.model.Calls()); n != 0 {
		t.Fatalf("the read-only host called the model %d times", n)
	}
}

// TestWritableEndpoints covers the write endpoints outside the turn: question
// cards, preferences, Main Bots, flags, sections and providers.
func TestWritableEndpoints(t *testing.T) {
	second := seedBot{id: "bot-second", name: "Second", model: "deepseek-official/deepseek-flash"}
	h := newG2Host(t, lead, second)
	h.tools = func(r *host.Runtime) agent.Toolset { return host.BuiltinTools(r) }
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		switch {
		case strings.Contains(input, "answer_to_pending_question"):
			return "Thanks for choosing."
		case hasToolResult(call):
			return ""
		case strings.Contains(input, "Ask me"):
			return []map[string]any{fakemessages.Text("One question first."), fakemessages.ToolUse("", "ask_user", map[string]any{
				"question": "Which color?", "options": []any{map[string]any{"label": "Red"}, map[string]any{"label": "Blue"}}})}
		}
		return fakemessages.DefaultReply
	})
	h.start()
	part := h.part(lead.id)
	revision := h.state().Revision

	// ask_user and answer-question.
	h.call("send", map[string]any{"sessionId": lead.id, "text": "Ask me something"}, nil)
	var question struct {
		ID       string `json:"id"`
		Question string `json:"question"`
	}
	until(t, "the question card", func() bool {
		q, ok := h.state().Questions[part]
		question.ID, question.Question = q.ID, q.Question
		return ok
	})
	h.idle(part)
	if question.Question != "Which color?" {
		t.Fatalf("the card asks %q", question.Question)
	}
	if r := h.try("answer-question", map[string]any{"sessionId": part, "questionId": "other", "answer": map[string]any{"selected": []string{"Red"}}}); r.OK || r.Error.Code != "bot/stale" {
		t.Fatalf("a stale answer answered %+v", r)
	}
	if r := h.try("answer-question", map[string]any{"sessionId": part, "questionId": question.ID, "answer": map[string]any{"selected": []string{"Green"}}}); r.OK || r.Error.Code != "bot/invalid" {
		t.Fatalf("an answer with no option answered %+v", r)
	}
	h.call("answer-question", map[string]any{"sessionId": lead.id, "questionId": question.ID, "answer": map[string]any{"selected": []string{"Blue"}}}, nil)
	h.answer(lead.id, "Thanks for choosing.")
	if _, ok := h.state().Questions[part]; ok {
		t.Fatal("the answered card stayed")
	}
	answered := calls(h.model, inputHas("answer_to_pending_question"))
	if len(answered) != 1 || !strings.Contains(answered[0].LastUserInput(), `\"selected\":[\"Blue\"]`) {
		t.Fatalf("the answer reached the model as %v", answered)
	}
	var sources []string
	for _, e := range ofType(h.events(part), "user/message") {
		var data struct {
			Source struct {
				Kind string `json:"kind"`
			} `json:"source"`
		}
		_ = json.Unmarshal(e.Data, &data)
		sources = append(sources, data.Source.Kind)
	}
	mustEqual(t, "message sources", sources, []string{turns.KindRuntimeContext, "user", "user-question-reply"})
	if r := h.try("answer-question", map[string]any{"questionId": question.ID}); r.OK || r.Error.Code != "bot/invalid" {
		t.Fatalf("an answer without a session answered %+v", r)
	}
	// A message for no conversation of the team starts nothing.
	if r := h.try("send", map[string]any{"sessionId": "no-such-session", "text": "hello"}); r.OK || r.Error.Code != "bot/not-found" {
		t.Fatalf("a send to an unknown conversation answered %+v", r)
	}

	// set-prefs: values are checked, defaults are stored as their absence.
	var prefs map[string]any
	h.call("set-prefs", map[string]any{"theme": "dark", "accent": "#112233", "width": 80, "flatWidth": 90, "layout": "flat",
		"thinking": true, "enterToSend": false, "memoryLimits": map[string]any{"bot": 5000, "team": 10}}, &prefs)
	mustEqual(t, "prefs", prefs, map[string]any{"theme": "dark", "accent": "#112233", "flatWidth": 90.0, "layout": "flat",
		"thinking": true, "enterToSend": false, "memoryLimits": map[string]any{"bot": 5000.0}})
	if r := h.try("set-prefs", map[string]any{"width": 30}); r.OK || r.Error.Code != "bot/invalid" {
		t.Fatalf("a bad width answered %+v", r)
	}
	prefs = nil
	h.call("set-prefs", map[string]any{"defaultBotModel": "deepseek-flash", "layout": nil}, &prefs)
	if prefs["defaultBotModel"] != "deepseek-official/deepseek-flash" || prefs["layout"] != nil {
		t.Fatalf("prefs after resolving a model: %v", prefs)
	}
	if r := h.try("set-prefs", map[string]any{"defaultBotModel": "no-such-model"}); r.OK || r.Error.Code != "bot/refused" {
		t.Fatalf("an unknown model answered %+v", r)
	}

	// section-save and set-flags.
	var section map[string]any
	h.call("section-save", map[string]any{"name": "Research", "color": "green", "items": []string{second.id}}, &section)
	sectionID, _ := section["id"].(string)
	if !strings.HasPrefix(sectionID, "sec-") || section["name"] != "Research" || section["color"] != "green" {
		t.Fatalf("section %v", section)
	}
	if r := h.try("section-save", map[string]any{"name": "research"}); r.OK || r.Error.Code != "bot/refused" {
		t.Fatalf("a duplicate section answered %+v", r)
	}
	var fresh map[string]any
	h.call("section-save", map[string]any{}, &fresh)
	if fresh["name"] != "New section" {
		t.Fatalf("an unnamed section is %v", fresh["name"])
	}
	var flags map[string]any
	h.call("set-flags", map[string]any{"id": second.id, "pinned": true, "sectionId": nil}, &flags)
	if flags["pinned"] != true || flags["sectionId"] != nil {
		t.Fatalf("flags %v", flags)
	}
	if r := h.try("set-flags", map[string]any{"id": second.id, "sectionId": "sec-missing"}); r.OK || r.Error.Code != "bot/refused" {
		t.Fatalf("an unknown section answered %+v", r)
	}

	// set-main: the team keeps at least one Main Bot; its answer is the team view.
	var view teamState
	h.call("set-main", map[string]any{"id": second.id, "primary": true}, &view)
	mustEqual(t, "Main Bots", view.MainBotIDs, []string{second.id, lead.id})
	if view.LiveKey != "" || view.Bots == nil {
		t.Fatal("set-main did not answer the team view")
	}
	h.call("set-main", map[string]any{"id": lead.id, "main": false}, &view)
	if r := h.try("set-main", map[string]any{"id": second.id, "main": false}); r.OK || r.Error.Code != "bot/refused" {
		t.Fatalf("removing the last Main Bot answered %+v", r)
	}
	st := h.state()
	mustEqual(t, "Main Bots", st.MainBotIDs, []string{second.id})
	if st.Revision <= revision {
		t.Fatalf("the revision did not advance: %d → %d", revision, st.Revision)
	}

	// Providers: a custom route, its key (in the vault, never read back), its models, its removal.
	type providers struct {
		Providers []struct {
			ID        string `json:"id"`
			Removable bool   `json:"removable"`
			Key       *struct {
				Configured bool `json:"configured"`
			} `json:"key"`
			Models []struct {
				Ref string `json:"ref"`
			} `json:"models"`
		} `json:"providers"`
		Revision int `json:"revision"`
	}
	var view1 providers
	h.call("provider-add", map[string]any{"provider": "acme", "custom": true, "api": "openai-completions", "baseURL": "http://127.0.0.1:9/v1",
		"key": "sk-acme-1", "name": "Acme", "models": []any{"acme-1", map[string]any{"id": "acme-2", "contextWindow": 32000}}}, &view1)
	acme := -1
	for i, p := range view1.Providers {
		if p.ID == "acme" {
			acme = i
		}
	}
	if acme < 0 || !view1.Providers[acme].Removable || view1.Providers[acme].Key == nil || !view1.Providers[acme].Key.Configured || len(view1.Providers[acme].Models) != 2 {
		t.Fatalf("providers after adding acme: %+v", view1)
	}
	if data, _ := os.ReadFile(filepath.Join(h.home, "vault.json")); len(data) == 0 || strings.Contains(string(data), "sk-acme-1") {
		t.Fatal("the key is not in the encrypted vault")
	}
	if r := h.try("provider-add", map[string]any{"provider": "acme", "custom": true}); r.OK || r.Error.Code != "bot/invalid" {
		t.Fatalf("adding acme twice answered %+v", r)
	}
	if r := h.try("provider-key", map[string]any{"provider": "acme", "value": "sk with space"}); r.OK || r.Error.Code != "bot/invalid" {
		t.Fatalf("a bad key answered %+v", r)
	}
	var view2 providers
	h.call("provider-models-save", map[string]any{"provider": "acme", "models": []any{"acme-2"}, "revision": view1.Revision}, &view2)
	if r := h.try("provider-models-save", map[string]any{"provider": "acme", "models": []any{"acme-1"}, "revision": view1.Revision}); r.OK || r.Error.Code != "bot/stale" {
		t.Fatalf("a stale model list answered %+v", r)
	}
	var view3 providers
	h.call("provider-key", map[string]any{"provider": "acme", "value": nil}, &view3)
	for _, p := range view3.Providers {
		if p.ID == "acme" && (p.Key == nil || p.Key.Configured || len(p.Models) != 1) {
			t.Fatalf("acme after clearing its key: %+v", p)
		}
	}
	var view4 providers
	h.call("provider-remove", map[string]any{"provider": "acme"}, &view4)
	if slices.ContainsFunc(view4.Providers, func(p struct {
		ID        string `json:"id"`
		Removable bool   `json:"removable"`
		Key       *struct {
			Configured bool `json:"configured"`
		} `json:"key"`
		Models []struct {
			Ref string `json:"ref"`
		} `json:"models"`
	}) bool {
		return p.ID == "acme"
	}) {
		t.Fatal("acme stayed after its removal")
	}
	var models struct {
		ModelsKey string `json:"modelsKey"`
	}
	h.call("models", nil, &models)
	if !strings.Contains(models.ModelsKey, "deepseek-official/deepseek-flash") {
		t.Fatalf("models key %q", models.ModelsKey)
	}
	// What was set survives a restart.
	h.restart()
	st = h.state()
	if st.Prefs["theme"] != "dark" || len(st.Sections) != 2 {
		t.Fatalf("after a restart: prefs %v, sections %v", st.Prefs, st.Sections)
	}
}
