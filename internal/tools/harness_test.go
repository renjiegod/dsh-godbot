package tools

// A live loop for the tool tests: the session store, the turn engine and the
// built-in agent loop of P2.1–P2.3 over a scripted model, with this package's
// Set as the toolset.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

// --- the scripted model -------------------------------------------------------

type reply struct {
	text  string
	calls []llm.Block
}

func say(text string) reply { return reply{text: text} }

func calls(blocks ...llm.Block) reply { return reply{calls: blocks} }

func call(id, name string, args any) llm.Block {
	raw, _ := json.Marshal(args)
	return llm.ToolCall(id, name, string(raw))
}

type scripted struct {
	mu       sync.Mutex
	queue    []reply
	requests []llm.Request
}

func (s *scripted) say(replies ...reply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, replies...)
}

func (s *scripted) seen() []llm.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *scripted) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	r := reply{text: "ok"}
	if req.Purpose == "" && len(s.queue) > 0 {
		r, s.queue = s.queue[0], s.queue[1:]
	}
	s.mu.Unlock()
	var chunks []llm.Chunk
	index := 0
	if r.text != "" {
		block := llm.Text(r.text)
		chunks = append(chunks, llm.Chunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText},
			llm.Chunk{Type: llm.ChunkTextDelta, Index: 0, Text: r.text}, llm.Chunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &block})
		index++
	}
	for _, c := range r.calls {
		block := c
		chunks = append(chunks, llm.Chunk{Type: llm.ChunkBlockStart, Index: index, BlockType: llm.BlockToolCall},
			llm.Chunk{Type: llm.ChunkToolCallDelta, Index: index, ID: c.ID, Name: c.Name, ArgumentsDelta: c.Arguments},
			llm.Chunk{Type: llm.ChunkBlockEnd, Index: index, Block: &block})
		index++
	}
	finish := llm.FinishStop
	if len(r.calls) > 0 {
		finish = llm.FinishToolCalls
	}
	return &scriptStream{chunks: append(chunks, llm.Chunk{Type: llm.ChunkFinish, Finish: &llm.Finish{Kind: finish}})}, nil
}

type scriptStream struct{ chunks []llm.Chunk }

func (s *scriptStream) Recv() (llm.Chunk, error) {
	if len(s.chunks) == 0 {
		return llm.Chunk{}, io.EOF
	}
	c := s.chunks[0]
	s.chunks = s.chunks[1:]
	return c, nil
}

func (s *scriptStream) Close() error { return nil }

// --- the engine's collaborators -------------------------------------------------

type routes struct{}

var testRoute = agent.Route{Provider: "test", Model: "model",
	Info: llm.ModelInfo{ContextWindow: 1_000_000, DefaultMaxTokens: 8192, InputModalities: []string{"text"}}}

func (routes) Route(context.Context, string) (agent.Route, error)               { return testRoute, nil }
func (routes) Resolve(context.Context, string, string) (agent.Route, error)     { return testRoute, nil }
func (nopTeam) Owner(string) turns.Owner                                        { return turns.Owner{} }
func (nopTeam) Bot(string) (turns.Bot, bool)                                    { return turns.Bot{}, false }
func (nopTeam) Bots() []turns.Bot                                               { return nil }
func (nopTeam) FindBot(string) (turns.Bot, bool)                                { return turns.Bot{}, false }
func (nopTeam) ChatOf(string) string                                            { return "" }
func (nopTeam) SessionsOf(string) []string                                      { return nil }
func (nopTeam) RoomSession(string, string) string                               { return "" }
func (nopTeam) ConversationFor(context.Context, string, string) (string, error) { return "", nil }
func (nopTeam) LaterTarget(string) string                                       { return "" }
func (nopTeam) NewConversation(context.Context, string, string) (string, error) { return "", nil }
func (nopTeam) PermissionPreset(string) string                                  { return "" }
func (nopTeam) ReadOnly() bool                                                  { return false }
func (nopTeam) BotState(string) turns.BotState                                  { return turns.BotState{} }
func (nopTeam) SaveBotState(string, turns.BotState) error                       { return nil }
func (nopTeam) MarkExchangeTurn(string, int64)                                  {}
func (nopTeam) UnmarkExchangeTurn(string, int64)                                {}

type nopTeam struct{}

// sessions is the Sessions fake: what each session is to the tools.
type sessions struct {
	mu    sync.Mutex
	infos map[string]SessionInfo
}

func (s *sessions) Session(_ context.Context, id string) (SessionInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infos[id], nil
}

func (s *sessions) set(id string, info SessionInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.infos[id] = info
}

// lateNotifier hands job notices to the engine once it exists.
type lateNotifier struct{ e atomic.Pointer[turns.Engine] }

func (n *lateNotifier) JobSettled(ctx context.Context, id string, notice turns.Message) error {
	return n.e.Load().JobSettled(ctx, id, notice)
}

// lateInbox reads the engine's inbox once it exists.
type lateInbox struct{ h *harness }

func (i lateInbox) Pending(ctx context.Context, id string) ([]turns.Message, []turns.Message, error) {
	return i.h.e.Pending(ctx, id)
}

// spy records what each tool's own Execute returned, before the loop's batch
// sees it.
type spy struct {
	set   *Set
	mu    sync.Mutex
	got   map[string][]agent.ToolResult // by call id
	extra []agent.Tool
}

func (s *spy) Tools(ctx context.Context, id string) ([]agent.Tool, error) {
	tools, err := s.set.Tools(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]agent.Tool, 0, len(tools)+len(s.extra))
	for _, tool := range append(tools, s.extra...) {
		out = append(out, spied{tool, s})
	}
	return out, nil
}

func (s *spy) results(callID string) []agent.ToolResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got[callID])
}

type spied struct {
	agent.Tool
	s *spy
}

func (t spied) Parallel(call agent.ToolCall) bool {
	if p, ok := t.Tool.(agent.ParallelTool); ok {
		return p.Parallel(call)
	}
	return false
}

func (t spied) Execute(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	result, err := t.Tool.Execute(ctx, call)
	if err != nil {
		var te *agent.ToolError
		if !errors.As(err, &te) {
			te = &agent.ToolError{Message: err.Error()}
		}
		result = agent.ToolResult{IsError: true, Error: te}
	}
	t.s.mu.Lock()
	t.s.got[call.CallID] = append(t.s.got[call.CallID], result)
	t.s.mu.Unlock()
	return result, err
}

// --- the harness ---------------------------------------------------------------------

type harness struct {
	t        *testing.T
	db       *session.DB
	e        *turns.Engine
	x        *agent.Executor
	set      *Set
	spy      *spy
	model    *scripted
	sessions *sessions
	ids      atomic.Int64

	notesMu sync.Mutex
	notes   []*turns.Approval // what approvals noted for inflight, in order
}

type harnessOption func(*harness, *Config)

func newHarness(t *testing.T, options ...harnessOption) *harness {
	t.Helper()
	home, err := store.OpenHome(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	h := &harness{t: t, model: &scripted{}, sessions: &sessions{infos: map[string]SessionInfo{}}}
	h.db = session.NewStore(home)
	newID := func() string { return fmt.Sprintf("id-%d", h.ids.Add(1)) }
	notifier := &lateNotifier{}
	cfg := Config{Sessions: h.sessions, Log: h.db, Jobs: NewJobs(JobsConfig{Notifier: notifier}), SteerGrace: 50 * time.Millisecond,
		Inbox: lateInbox{h}}
	for _, option := range options {
		option(h, &cfg)
	}
	h.set = New(cfg)
	h.spy = &spy{set: h.set, got: map[string][]agent.ToolResult{}}
	h.x = agent.New(agent.Config{Log: h.db, Routes: routes{}, Models: h.model, Tools: h.spy, NewID: newID})
	h.e = turns.New(turns.Config{Log: h.db, Journal: turns.SettingsJournal{Home: home}, Team: nopTeam{}, Executor: h.x, Models: h.model,
		Notify: h.x.Notify, Observe: h.set.Observe, NewID: newID})
	h.x.Attach(h.e)
	notifier.e.Store(h.e)
	t.Cleanup(func() {
		h.set.jobs.Close()
		h.settle()
		h.e.Close()
	})
	return h
}

// session creates a session the tools see as info.
func (h *harness) session(id string, info SessionInfo) string {
	h.t.Helper()
	if info.Cwd == "" {
		info.Cwd = h.t.TempDir()
	}
	if err := h.db.Create(h.t.Context(), session.Header{ID: id, Cwd: info.Cwd}); err != nil {
		h.t.Fatal(err)
	}
	h.sessions.set(id, info)
	return id
}

func (h *harness) prompt(id, text string) {
	h.t.Helper()
	if err := h.e.Prompt(h.t.Context(), turns.PromptRequest{SessionID: id, Mode: turns.ModeQueue, Content: []llm.Block{llm.Text(text)}}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) steer(id, text string) {
	h.t.Helper()
	m := turns.Message{ID: fmt.Sprintf("steer-%d", h.ids.Add(1)), Role: llm.RoleUser, Content: []llm.Block{llm.Text(text)},
		Source: json.RawMessage(`{"kind":"user"}`)}
	if err := h.e.Steer(h.t.Context(), id, m); err != nil {
		h.t.Fatal(err)
	}
}

// settle waits until every session is idle.
func (h *harness) settle() {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	quiet := 0
	for quiet < 3 {
		if time.Now().After(deadline) {
			h.t.Fatal("the loop did not settle")
		}
		busy := false
		h.sessions.mu.Lock()
		for id := range h.sessions.infos {
			busy = busy || h.e.Running(id)
		}
		h.sessions.mu.Unlock()
		if busy {
			quiet = 0
		} else {
			quiet++
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// eventually polls cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *harness) events(id string) []session.Event {
	h.t.Helper()
	events, err := h.db.Read(context.Background(), id, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	return events
}

func ofType(events []session.Event, kind string) []session.Event {
	var out []session.Event
	for _, event := range events {
		if event.Type == kind {
			out = append(out, event)
		}
	}
	return out
}

// toolResult decodes the tool/result event of a call.
type loggedResult struct {
	Message llm.Message `json:"message"`
	Error   *struct {
		Name string `json:"name"`
		Code string `json:"code"`
	} `json:"error"`
	Meta json.RawMessage `json:"meta"`
}

func (h *harness) result(id, callID string) (loggedResult, bool) {
	for _, event := range ofType(h.events(id), session.TypeToolResult) {
		var data loggedResult
		if json.Unmarshal(event.Data, &data) == nil && data.Message.ToolCallID == callID {
			return data, true
		}
	}
	return loggedResult{}, false
}

func (h *harness) waitResult(id, callID string) loggedResult {
	h.t.Helper()
	var out loggedResult
	eventually(h.t, "the result of "+callID, func() bool {
		var ok bool
		out, ok = h.result(id, callID)
		return ok
	})
	return out
}

func (r loggedResult) text() string {
	var parts []string
	for _, block := range r.Message.Content {
		parts = append(parts, block.Text)
	}
	return strings.Join(parts, "\n")
}

func (r loggedResult) code() string {
	if r.Error == nil {
		return ""
	}
	return r.Error.Code
}

// userSources lists the source kinds of the session's user messages.
func (h *harness) userSources(id string) []string {
	var out []string
	for _, event := range ofType(h.events(id), session.TypeUserMessage) {
		var data struct {
			Source struct {
				Kind string `json:"kind"`
			} `json:"source"`
		}
		_ = json.Unmarshal(event.Data, &data)
		out = append(out, data.Source.Kind)
	}
	return out
}

// withApprovals gives the Set an approval service that reads the harness's
// sessions and presets and notes waiting turns in the engine.
func withApprovals(answerer Answerer) harnessOption {
	return func(h *harness, cfg *Config) {
		if cfg.Presets == nil {
			cfg.Presets = NewPresets(h.db, PresetOptions{})
		}
		presets := cfg.Presets
		cfg.Approvals = NewApprovals(ApprovalConfig{
			Owner: func(id string) (Owner, bool) {
				info, _ := h.sessions.Session(context.Background(), id)
				return Owner{BotID: info.BotID, RoomID: info.RoomID}, info.BotID != "" && info.Kind == Bot
			},
			Policy:   presets.PolicyOf,
			Answerer: answerer,
			Note: func(id string, a *turns.Approval) {
				h.notesMu.Lock()
				h.notes = append(h.notes, a)
				h.notesMu.Unlock()
				h.e.NoteApproval(id, a)
			},
		})
	}
}

// withTestPolicy installs a GODBOT_TEST=1 approval-policy file.
func withTestPolicy(t *testing.T, rules ...TestRule) harnessOption {
	t.Setenv("GODBOT_TEST", "1")
	path := t.TempDir() + "/" + TestPolicyFile
	raw, _ := json.Marshal(TestPolicy{Rules: rules})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return func(_ *harness, cfg *Config) { cfg.TestPolicy = path }
}

// card waits for the one open card.
func (h *harness) card() Card {
	h.t.Helper()
	var card Card
	eventually(h.t, "an approval card", func() bool {
		cards := h.set.Approvals().View()
		if len(cards) == 1 {
			card = cards[0]
			return true
		}
		return false
	})
	return card
}
