package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/host"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
	"github.com/renjiegod/godbot/internal/turns"
)

// The G2 harness starts a writable Go host (godbot serve --writable) on a
// disposable GODBOT_HOME whose official DeepSeek route points at the fake
// Messages model, and drives it over HTTP the way the frozen e2e cases drive the
// JS host: POST /api/godbot/team with {endpoint, payload}, the RPC routes and the
// SSE feed. An in-process host takes injected tools; a child process (TestMain's
// helper) can be killed with SIGKILL.

const fixtureKey = "local-fixture-key"

type seedBot struct {
	id, name, model, permission string
	main                        bool
	failover                    map[string]any
}

var lead = seedBot{id: "bot-lead", name: "Lead", model: "deepseek-official/deepseek-flash", main: true}

// seedHome writes a team the way the JS host left one: its fields and Bots, and
// the official DeepSeek route pointing at the fixture model.
func seedHome(t *testing.T, dir, modelURL string, bots ...seedBot) {
	t.Helper()
	ctx := context.Background()
	home, err := store.OpenHome(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	var mains []string
	for _, bot := range bots {
		if bot.main {
			mains = append(mains, bot.id)
		}
	}
	raw := func(value any) json.RawMessage {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	err = home.Write(ctx, func(tx *store.WriteTx) error {
		if err := tx.SetMeta("revision", "1"); err != nil {
			return err
		}
		fields := map[string]any{"workspaceId": "godbot-workspace", "mainBotIds": mains, "prefs": map[string]any{},
			"sections": []any{}, "questions": map[string]any{}, "views": map[string]any{}, "exchangeTurns": map[string]any{}}
		for name, value := range fields {
			if err := tx.SetField(name, raw(value)); err != nil {
				return err
			}
		}
		for _, bot := range bots {
			record := map[string]any{"id": bot.id, "name": bot.name, "role": "", "model": bot.model, "instructions": "",
				"createdAt": 1764633600000, "createdBy": nil, "capabilities": []any{}}
			if bot.permission != "" {
				record["permission"] = bot.permission
			}
			if bot.failover != nil {
				record["failover"] = bot.failover
			}
			if err := tx.PutEntity("bots", bot.id, raw(record)); err != nil {
				return err
			}
		}
		return tx.PutModelConfig("llm-deepseek", raw(map[string]any{"id": "llm-deepseek", "config": map[string]any{"baseURL": modelURL}}))
	})
	if err != nil {
		t.Fatal(err)
	}
}

// g2Host is one Go host over a home.
type g2Host struct {
	t     *testing.T
	home  string
	model *fakemessages.Model
	// tools builds the toolset the host offers (nil: the built-in one).
	tools func(r *host.Runtime) agent.Toolset
	// now is the in-process host's clock (nil: the wall clock).
	now func() time.Time

	keyring *secrets.MemoryKeyring
	// bin goes first on a child host's PATH and env joins its environment: the
	// fake local agent CLIs and their controls (G3).
	bin    string
	env    []string
	cancel context.CancelFunc
	done   chan error
	child  *exec.Cmd
	base   string
	client *http.Client
}

func newG2Host(t *testing.T, bots ...seedBot) *g2Host {
	t.Helper()
	if len(bots) == 0 {
		bots = []seedBot{lead}
	}
	h := &g2Host{t: t, home: t.TempDir(), model: fakemessages.Start(t), keyring: &secrets.MemoryKeyring{}}
	seedHome(t, h.home, h.model.URL, bots...)
	t.Cleanup(h.stop)
	return h
}

func (h *g2Host) configure(c *host.Config) {
	c.Keys = host.VaultKeys{Home: c.Home, Vault: &secrets.Vault{Path: filepath.Join(h.home, "vault.json"), Keyring: h.keyring},
		Env: func(name string) (string, bool) {
			if name == "DEEPSEEK_API_KEY" {
				return fixtureKey, true
			}
			return "", false
		}}
	c.ResumeDelay = 200 * time.Millisecond
	c.HeldBackDelay = 200 * time.Millisecond
	c.Tools = h.tools
	if h.now != nil {
		c.Now = h.now
	}
}

type testLog struct{ t *testing.T }

func (w testLog) Write(p []byte) (int, error) {
	w.t.Logf("host: %s", bytes.TrimSpace(p))
	return len(p), nil
}

var loginLine = regexp.MustCompile(`Godbot listening at (http://\S+)`)

// start runs the host in this process.
func (h *g2Host) start() {
	h.startWithConfig(serveConfig{listen: "127.0.0.1:0", noOpen: true, writable: true})
}

func (h *g2Host) startWithConfig(cfg serveConfig) {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stdout, writer := io.Pipe()
	cfg.home = h.home
	if cfg.configure == nil {
		cfg.configure = h.configure
	}
	h.cancel, h.done = cancel, make(chan error, 1)
	go func() {
		err := serve(ctx, cfg, "g2-test", writer, slog.New(slog.NewTextHandler(testLog{h.t}, &slog.HandlerOptions{Level: slog.LevelWarn})))
		writer.Close()
		h.done <- err
	}()
	h.login(stdout)
}

// startChild runs the host as a separate process (the test binary's helper), so
// it can be killed outright.
func (h *g2Host) startChild() {
	h.t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	path := os.Getenv("PATH")
	if h.bin != "" {
		path = h.bin + string(os.PathListSeparator) + path
	}
	cmd.Env = []string{"PATH=" + path, "HOME=" + h.home, "TMPDIR=" + os.TempDir(),
		helperEnv + "=serve", "GODBOT_HOME=" + h.home, "GODBOT_TEST=1", "GODBOT_TEST_RESUME_DELAY_MS=300",
		"GODBOT_UPDATE_CHECK=0", "DEEPSEEK_API_KEY=" + fixtureKey, secrets.VaultFileEnv + "=" + filepath.Join(h.home, "vault.json")}
	cmd.Env = append(cmd.Env, h.env...)
	cmd.Stderr = testLog{h.t}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		h.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.child = cmd
	h.login(stdout)
}

func (h *g2Host) login(stdout io.Reader) {
	h.t.Helper()
	urls := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if m := loginLine.FindStringSubmatch(scanner.Text()); m != nil {
				select {
				case urls <- m[1]:
				default:
				}
			}
		}
	}()
	var login string
	select {
	case login = <-urls:
	case err := <-h.done:
		h.t.Fatalf("the host stopped before it listened: %v", err)
	case <-time.After(30 * time.Second):
		h.t.Fatal("the host did not listen within 30 s")
	}
	u, err := url.Parse(login)
	if err != nil {
		h.t.Fatal(err)
	}
	h.base = u.Scheme + "://" + u.Host
	jar, _ := cookiejar.New(nil)
	h.client = &http.Client{Jar: jar, Timeout: 60 * time.Second}
	resp, err := h.client.Get(login)
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
}

// stop shuts the host down cleanly (SIGTERM for a child).
func (h *g2Host) stop() {
	if h.cancel != nil {
		h.cancel()
		select {
		case err := <-h.done:
			if err != nil {
				h.t.Errorf("the host stopped with %v", err)
			}
		case <-time.After(30 * time.Second):
			h.t.Error("the host did not stop within 30 s")
		}
		h.cancel = nil
	}
	if h.child != nil {
		_ = h.child.Process.Signal(syscall.SIGTERM)
		h.waitChild()
	}
}

// kill ends a child host with SIGKILL: it writes nothing more.
func (h *g2Host) kill() {
	h.t.Helper()
	if h.child == nil {
		h.t.Fatal("only a child host can be killed")
	}
	_ = h.child.Process.Kill()
	h.waitChild()
}

func (h *g2Host) waitChild() {
	done := make(chan struct{})
	go func() {
		_ = h.child.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		_ = h.child.Process.Kill()
		<-done
	}
	h.child = nil
}

func (h *g2Host) restart() {
	h.t.Helper()
	child := h.child != nil
	h.stop()
	if child {
		h.startChild()
	} else {
		h.start()
	}
}

// reply is a team channel answer.
type reply struct {
	OK    bool            `json:"ok"`
	Value json.RawMessage `json:"value"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (h *g2Host) post(path string, body any) reply {
	h.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		h.t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, h.base+path, bytes.NewReader(data))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", h.base)
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out reply
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		h.t.Fatalf("%s: %v", path, err)
	}
	return out
}

// try calls a team endpoint and returns its answer, failed or not.
func (h *g2Host) try(endpoint string, payload any) reply {
	h.t.Helper()
	if payload == nil {
		payload = map[string]any{}
	}
	return h.post("/api/godbot/team", map[string]any{"endpoint": endpoint, "payload": payload})
}

// call calls a team endpoint that must succeed and decodes its value into out.
func (h *g2Host) call(endpoint string, payload any, out any) {
	h.t.Helper()
	r := h.try(endpoint, payload)
	if !r.OK {
		h.t.Fatalf("%s failed: %+v", endpoint, r.Error)
	}
	if out != nil {
		if err := json.Unmarshal(r.Value, out); err != nil {
			h.t.Fatalf("%s: %v", endpoint, err)
		}
	}
}

func (h *g2Host) rpc(method string, args any, out any) reply {
	h.t.Helper()
	r := h.post("/api/godbot/rpc/"+method, args)
	if r.OK && out != nil {
		if err := json.Unmarshal(r.Value, out); err != nil {
			h.t.Fatalf("%s: %v", method, err)
		}
	}
	return r
}

type teamState struct {
	Revision     int64           `json:"revision"`
	LiveKey      string          `json:"liveKey"`
	Unchanged    bool            `json:"unchanged"`
	ReadOnly     any             `json:"readOnly"`
	PartsRunning map[string]bool `json:"partsRunning"`
	Activity     map[string]any  `json:"activity"`
	Questions    map[string]struct {
		ID       string `json:"id"`
		Question string `json:"question"`
		CallID   string `json:"callId"`
	} `json:"questions"`
	Bots []struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		SessionID string `json:"sessionId"`
	} `json:"bots"`
	Work struct {
		Approvals []struct {
			ID         string            `json:"id"`
			SessionID  string            `json:"sessionId"`
			BotID      string            `json:"botId"`
			Tool       string            `json:"tool"`
			Reason     string            `json:"reason"`
			Detail     map[string]string `json:"detail"`
			At         int64             `json:"at"`
			Answerable bool              `json:"answerable"`
		} `json:"approvals"`
		Turns map[string]int64 `json:"turns"`
	} `json:"work"`
	MainBotIDs []string         `json:"mainBotIds"`
	Prefs      map[string]any   `json:"prefs"`
	Sections   []map[string]any `json:"sections"`
}

func (h *g2Host) state() teamState {
	h.t.Helper()
	var st teamState
	h.call("state", nil, &st)
	return st
}

func (h *g2Host) part(botID string) string {
	h.t.Helper()
	for _, bot := range h.state().Bots {
		if bot.ID == botID {
			return bot.SessionID
		}
	}
	h.t.Fatalf("no Bot %s", botID)
	return ""
}

// until polls cond until it holds.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	untilFor(t, what, 30*time.Second, cond)
}

func untilFor(t *testing.T, what string, limit time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (h *g2Host) idle(part string) {
	h.t.Helper()
	until(h.t, "the Bot is idle", func() bool { return !h.state().PartsRunning[part] })
}

type chatItem struct {
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Turn   int64  `json:"turn"`
	Name   string `json:"name"`
	ToolID string `json:"toolId"`
	Status string `json:"status"`
}

func (h *g2Host) chat(botID string, extra map[string]any) []chatItem {
	h.t.Helper()
	payload := map[string]any{"botId": botID}
	for k, v := range extra {
		payload[k] = v
	}
	var page struct {
		Items []chatItem `json:"items"`
	}
	h.call("chat", payload, &page)
	return page.Items
}

func (h *g2Host) answer(botID, text string) {
	h.t.Helper()
	until(h.t, "the conversation shows "+text, func() bool {
		for _, item := range h.chat(botID, nil) {
			if item.Kind == "bot" && item.Text == text {
				return true
			}
		}
		return false
	})
}

// events reads a session's committed events through session/events.
func (h *g2Host) events(sessionID string) []session.Event {
	h.t.Helper()
	var out struct {
		Records []struct {
			Event session.Event `json:"event"`
		} `json:"records"`
	}
	r := h.rpc("session/events", map[string]any{"request": map[string]any{"address": map[string]any{"kind": "session", "sessionId": sessionID}}}, &out)
	if !r.OK {
		h.t.Fatalf("session/events: %+v", r.Error)
	}
	events := make([]session.Event, 0, len(out.Records))
	for _, record := range out.Records {
		events = append(events, record.Event)
	}
	return events
}

// journal reads the inflight document straight from godbot.db.
func (h *g2Host) journal() turns.Inflight {
	h.t.Helper()
	db, err := store.OpenReadOnly(filepath.Join(h.home, store.MainDB))
	if err != nil {
		h.t.Fatal(err)
	}
	defer db.Close()
	doc, err := turns.SettingsJournal{Home: &store.Home{Main: db}}.Load(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return doc
}

// saveJournal writes the inflight document of a stopped host.
func (h *g2Host) saveJournal(doc turns.Inflight) {
	h.t.Helper()
	home, err := store.OpenHome(context.Background(), h.home)
	if err != nil {
		h.t.Fatal(err)
	}
	defer home.Close()
	if err := (turns.SettingsJournal{Home: home}).Save(context.Background(), doc); err != nil {
		h.t.Fatal(err)
	}
}

// feed collects the SSE events the host publishes.
type feed struct {
	mu     sync.Mutex
	events []string
	cancel context.CancelFunc
}

func (h *g2Host) feed() *feed {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.base+"/api/godbot/team/feed", nil)
	if err != nil {
		h.t.Fatal(err)
	}
	client := &http.Client{Jar: h.client.Jar}
	resp, err := client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	f := &feed{cancel: cancel}
	h.t.Cleanup(cancel)
	go func() {
		defer resp.Body.Close()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
		var name string
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				f.mu.Lock()
				f.events = append(f.events, name+" "+strings.TrimPrefix(line, "data: "))
				f.mu.Unlock()
			}
		}
	}()
	return f
}

func (f *feed) seen(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, event := range f.events {
		if strings.HasPrefix(event, prefix) {
			return true
		}
	}
	return false
}

func (f *feed) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

// --- reading the log ------------------------------------------------------------------

func ofType(events []session.Event, kind string) []session.Event {
	var out []session.Event
	for _, e := range events {
		if e.Type == kind {
			out = append(out, e)
		}
	}
	return out
}

func userTexts(events []session.Event) []string {
	var out []string
	for _, e := range ofType(events, session.TypeUserMessage) {
		var m struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		_ = json.Unmarshal(e.Data, &m)
		var parts []string
		for _, block := range m.Content {
			if block.Type == "text" {
				parts = append(parts, block.Text)
			}
		}
		out = append(out, strings.Join(parts, "\n"))
	}
	return out
}

func endKinds(events []session.Event) []string {
	var out []string
	for _, e := range ofType(events, session.TypeTurnEnd) {
		var data struct {
			Reason struct {
				Kind string `json:"kind"`
			} `json:"reason"`
		}
		_ = json.Unmarshal(e.Data, &data)
		out = append(out, data.Reason.Kind)
	}
	return out
}

type toolResult struct {
	CallID  string
	Code    string
	Text    string
	IsError bool
}

func toolResults(events []session.Event) []toolResult {
	var out []toolResult
	for _, e := range ofType(events, session.TypeToolResult) {
		var data struct {
			Message struct {
				ToolCallID string `json:"toolCallId"`
				IsError    bool   `json:"isError"`
				Content    []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(e.Data, &data)
		text := ""
		if len(data.Message.Content) > 0 {
			text = data.Message.Content[0].Text
		}
		out = append(out, toolResult{CallID: data.Message.ToolCallID, Code: data.Error.Code, Text: text, IsError: data.Message.IsError})
	}
	return out
}

func count(texts []string, needle string) int {
	n := 0
	for _, text := range texts {
		if strings.Contains(text, needle) {
			n++
		}
	}
	return n
}

func calls(m *fakemessages.Model, keep func(fakemessages.Call) bool) []fakemessages.Call {
	return fakemessages.Matching(m.Calls(), keep)
}

func inputHas(text string) func(fakemessages.Call) bool {
	return func(c fakemessages.Call) bool { return strings.Contains(c.LastUserInput(), text) }
}

func mustEqual[T any](t *testing.T, what string, got, want T) {
	t.Helper()
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s:\n got %s\nwant %s", what, gotJSON, wantJSON)
	}
}

func uniqueID(prefix string) string { return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()) }

// reopenEvents reads a stopped host's session log straight from godbot.db.
func (h *g2Host) reopenEvents(sessionID string) []session.Event {
	h.t.Helper()
	home, err := store.OpenHome(context.Background(), h.home)
	if err != nil {
		h.t.Fatal(err)
	}
	defer home.Close()
	events, err := session.NewStore(home).Read(context.Background(), sessionID, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	return events
}
