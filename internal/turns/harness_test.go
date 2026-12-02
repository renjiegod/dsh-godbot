package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
)

// --- clock and timers -----------------------------------------------------

type fakeClock struct{ ms atomic.Int64 }

func (c *fakeClock) now() time.Time   { return time.UnixMilli(c.ms.Load()) }
func (c *fakeClock) advance(ms int64) { c.ms.Add(ms) }
func newClock() *fakeClock            { c := &fakeClock{}; c.ms.Store(1_700_000_000_000); return c }
func (c *fakeClock) millis() int64    { return c.ms.Load() }

type fakeTimer struct {
	d       time.Duration
	f       func()
	stopped atomic.Bool
	fired   atomic.Bool
}

func (t *fakeTimer) Stop() bool { return !t.stopped.Swap(true) }

type timers struct {
	mu   sync.Mutex
	list []*fakeTimer
}

func (ts *timers) afterFunc(d time.Duration, f func()) Timer {
	t := &fakeTimer{d: d, f: f}
	ts.mu.Lock()
	ts.list = append(ts.list, t)
	ts.mu.Unlock()
	return t
}

// fire runs the pending timers of one duration.
func (ts *timers) fire(d time.Duration) int {
	ts.mu.Lock()
	var due []*fakeTimer
	for _, t := range ts.list {
		if t.d == d && !t.stopped.Load() && !t.fired.Swap(true) {
			due = append(due, t)
		}
	}
	ts.mu.Unlock()
	for _, t := range due {
		t.f()
	}
	return len(due)
}

func (ts *timers) delays() []time.Duration {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	var out []time.Duration
	for _, t := range ts.list {
		out = append(out, t.d)
	}
	return out
}

func (ts *timers) pending(d time.Duration) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return slices.ContainsFunc(ts.list, func(t *fakeTimer) bool { return t.d == d && !t.stopped.Load() && !t.fired.Load() })
}

// --- team ------------------------------------------------------------------

type fakeTeam struct {
	mu            sync.Mutex
	bots          map[string]Bot
	order         []string
	owners        map[string]Owner
	chats         map[string]string
	states        map[string]BotState
	exchangeTurns map[string][]int64
	later         map[string]string
	presets       map[string]string
	readOnly      bool
	newSession    func(botID, title string) (string, error)
	opened        []string
}

func newTeam() *fakeTeam {
	return &fakeTeam{bots: map[string]Bot{}, owners: map[string]Owner{}, chats: map[string]string{}, states: map[string]BotState{},
		exchangeTurns: map[string][]int64{}, later: map[string]string{}, presets: map[string]string{}}
}

func (t *fakeTeam) addBot(bot Bot, chat string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.bots[bot.ID]; !ok {
		t.order = append(t.order, bot.ID)
	}
	t.bots[bot.ID] = bot
	if chat != "" {
		t.chats[bot.ID] = chat
		t.owners[chat] = Owner{Kind: PrivateChat, BotID: bot.ID}
	}
}

func (t *fakeTeam) setBot(bot Bot) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.bots[bot.ID] = bot
}

func (t *fakeTeam) setOwner(id string, owner Owner) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.owners[id] = owner
}

func (t *fakeTeam) setLater(id, target string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.later[id] = target
}

func (t *fakeTeam) Owner(id string) Owner {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.owners[id]
}

func (t *fakeTeam) Bot(id string) (Bot, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	bot, ok := t.bots[id]
	return bot, ok
}

func (t *fakeTeam) Bots() []Bot {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []Bot
	for _, id := range t.order {
		if bot, ok := t.bots[id]; ok {
			out = append(out, bot)
		}
	}
	return out
}

func (t *fakeTeam) FindBot(name string) (Bot, bool) {
	for _, bot := range t.Bots() {
		if bot.Name == name {
			return bot, true
		}
	}
	return Bot{}, false
}

func (t *fakeTeam) ChatOf(botID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.chats[botID]
}

func (t *fakeTeam) SessionsOf(botID string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for _, id := range sortedKeys(t.owners) {
		if o := t.owners[id]; o.BotID == botID && (o.Kind == PrivateChat || o.Kind == GroupMember) {
			out = append(out, id)
		}
	}
	return out
}

func (t *fakeTeam) RoomSession(roomID, botID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range sortedKeys(t.owners) {
		if o := t.owners[id]; o.Kind == GroupMember && o.RoomID == roomID && o.BotID == botID {
			return id
		}
	}
	return ""
}

func (t *fakeTeam) ConversationFor(_ context.Context, botID, part string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if o, ok := t.owners[part]; part != "" && ok && o.BotID == botID && o.Kind == PrivateChat {
		return part, nil
	}
	return t.chats[botID], nil
}

func (t *fakeTeam) LaterTarget(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if target, ok := t.later[id]; ok {
		return target
	}
	if t.owners[id].Kind == PrivateChat {
		return id
	}
	return ""
}

func (t *fakeTeam) NewConversation(_ context.Context, botID, title string) (string, error) {
	if t.newSession == nil {
		return "", errors.New("no new conversations")
	}
	id, err := t.newSession(botID, title)
	if err == nil {
		t.mu.Lock()
		t.owners[id] = Owner{Kind: PrivateChat, BotID: botID, Background: true}
		t.opened = append(t.opened, title)
		t.mu.Unlock()
	}
	return id, err
}

func (t *fakeTeam) PermissionPreset(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.presets[id]
}

func (t *fakeTeam) ReadOnly() bool { return t.readOnly }

func (t *fakeTeam) BotState(botID string) BotState {
	t.mu.Lock()
	defer t.mu.Unlock()
	raw, _ := json.Marshal(t.states[botID])
	var state BotState
	_ = json.Unmarshal(raw, &state)
	return state
}

func (t *fakeTeam) SaveBotState(botID string, state BotState) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.states[botID] = state
	return nil
}

func (t *fakeTeam) MarkExchangeTurn(id string, turn int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !slices.Contains(t.exchangeTurns[id], turn) {
		t.exchangeTurns[id] = append(t.exchangeTurns[id], turn)
	}
}

func (t *fakeTeam) UnmarkExchangeTurn(id string, turn int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.exchangeTurns[id] = slices.DeleteFunc(t.exchangeTurns[id], func(n int64) bool { return n == turn })
}

func (t *fakeTeam) hidden(id string) []int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.exchangeTurns[id])
}

// --- hooks -------------------------------------------------------------------

type fakeHooks struct {
	NopHooks
	mu    sync.Mutex
	calls []string
	// P4: long messages go as files; room waiters that still wait; members a
	// reply calls; a failing reply preparation.
	long      bool
	waiters   map[string]bool
	callsPeer bool
	finishErr error
	inboxHas  map[string]bool
	stopped   bool
	waits     map[string]bool
	switch_   map[string]bool
	tasks     map[string][]BackgroundTask
	release   map[string]bool
	children  map[string][]string
}

func newHooks() *fakeHooks {
	return &fakeHooks{inboxHas: map[string]bool{}, waits: map[string]bool{}, switch_: map[string]bool{},
		tasks: map[string][]BackgroundTask{}, release: map[string]bool{}, children: map[string][]string{}}
}

func (h *fakeHooks) record(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, fmt.Sprintf(format, args...))
}

func (h *fakeHooks) called(prefix string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, c := range h.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (h *fakeHooks) UserWrote(botID string)    { h.record("UserWrote %s", botID) }
func (h *fakeHooks) UserAnswered(botID string) { h.record("UserAnswered %s", botID) }
func (h *fakeHooks) MarkRestartNeedsRetry(id string, turn int64) {
	h.record("MarkRestartNeedsRetry %s %d", id, turn)
}
func (h *fakeHooks) InboxHas(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.inboxHas[id]
}
func (h *fakeHooks) InboxCanAnswer(string) bool   { return true }
func (h *fakeHooks) InboxFinishVisible(id string) { h.record("InboxFinishVisible %s", id) }
func (h *fakeHooks) StopBotInbox(botID, id string) bool {
	h.record("StopBotInbox %s %s", botID, id)
	return h.stopped
}
func (h *fakeHooks) WakeBotInbox(botID string) { h.record("WakeBotInbox %s", botID) }
func (h *fakeHooks) LateRoomFailure(id string, info Source, f Failure) {
	h.record("LateRoomFailure %s %s %s", id, info.ExchangeID, f.Code)
}
func (h *fakeHooks) LateRoomReply(id string, info Source, text string, _ bool, _ int) {
	h.record("LateRoomReply %s %s %s", id, info.ExchangeID, text)
}
func (h *fakeHooks) WaitsForApproval(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.waits[id]
}
func (h *fakeHooks) Switching(botID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.switch_[botID]
}
func (h *fakeHooks) ReleaseKickoff(botID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.release[botID]
}
func (h *fakeHooks) LocalAgentBackground(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.tasks[id]) > 0
}
func (h *fakeHooks) LocalAgentBackgroundTasks(id string) ([]BackgroundTask, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.tasks[id]), nil
}
func (h *fakeHooks) SubagentChildren(id string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.children[id])
}
func (h *fakeHooks) InterruptSubagent(child, parent string) {
	h.record("InterruptSubagent %s %s", child, parent)
}

// --- diagnostics ---------------------------------------------------------------

type fakeDiag struct {
	mu      sync.Mutex
	entries []Diagnostic
	home    string
}

func (d *fakeDiag) Note(entry Diagnostic) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries = append(d.entries, entry)
}

// Clean hides the home folder and key-shaped strings, the way the host's
// diagnostics cleaner does.
func (d *fakeDiag) Clean(text string) string {
	if d.home != "" {
		text = strings.ReplaceAll(text, d.home, "~")
	}
	return keyShape.ReplaceAllString(text, "sk-[hidden]")
}

func (d *fakeDiag) find(match func(Diagnostic) bool) []Diagnostic {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []Diagnostic
	for _, entry := range d.entries {
		if match(entry) {
			out = append(out, entry)
		}
	}
	return out
}

// --- log and journal ------------------------------------------------------------

// recordingLog wraps the session store: it can refuse writes (a killed host) or
// reads, and it records the order of appends and journal saves.
type recordingLog struct {
	*session.DB
	killed   *atomic.Bool
	failRead atomic.Bool
	failWith func(sessionID string, drafts []session.Draft) error
	ops      *opLog
}

type opLog struct {
	mu  sync.Mutex
	ops []string
}

func (o *opLog) add(op string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ops = append(o.ops, op)
}

func (o *opLog) list() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.ops)
}

func (l *recordingLog) Append(ctx context.Context, id string, drafts ...session.Draft) ([]session.Event, error) {
	if l.killed.Load() {
		return nil, errors.New("the host was killed")
	}
	if l.failWith != nil {
		if err := l.failWith(id, drafts); err != nil {
			return nil, err
		}
	}
	events, err := l.DB.Append(ctx, id, drafts...)
	for _, event := range events {
		l.ops.add("append " + id + " " + event.Type + " " + string(event.Data))
	}
	return events, err
}

func (l *recordingLog) Open(ctx context.Context, id string) ([]session.Event, error) {
	if l.killed.Load() {
		return nil, errors.New("the host was killed")
	}
	return l.DB.Open(ctx, id)
}

func (l *recordingLog) Read(ctx context.Context, id string, from int64) ([]session.Event, error) {
	if l.failRead.Load() {
		return nil, errors.New("history read timed out")
	}
	return l.DB.Read(ctx, id, from)
}

type recordingJournal struct {
	SettingsJournal
	killed *atomic.Bool
	ops    *opLog
}

func (j recordingJournal) Save(ctx context.Context, doc Inflight) error {
	if j.killed.Load() {
		return errors.New("the host was killed")
	}
	raw, _ := json.Marshal(doc)
	j.ops.add("journal " + string(raw))
	return j.SettingsJournal.Save(ctx, doc)
}

// --- models ------------------------------------------------------------------------

// fakeStream replays chunks; before is called before each Recv.
type fakeStream struct {
	ctx    context.Context
	chunks []llm.Chunk
	err    error
	block  bool
	before func(i int)
	i      int
	closed atomic.Bool
}

func (s *fakeStream) Recv() (llm.Chunk, error) {
	if s.before != nil {
		s.before(s.i)
	}
	if s.i < len(s.chunks) {
		c := s.chunks[s.i]
		s.i++
		return c, nil
	}
	if s.block {
		<-s.ctx.Done()
		return llm.Chunk{}, &llm.Failure{Code: llm.CodeAborted, Message: "aborted"}
	}
	if s.err != nil {
		return llm.Chunk{}, s.err
	}
	return llm.Chunk{}, io.EOF
}

func (s *fakeStream) Close() error { s.closed.Store(true); return nil }

type fakeModels struct {
	mu       sync.Mutex
	routes   map[string]func(ctx context.Context) *fakeStream
	calls    []string
	requests []llm.Request
	// refuse fails a call before it streams anything.
	refuse func(req llm.Request) error
}

func (m *fakeModels) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	ref := req.Provider + "/" + req.Model
	m.mu.Lock()
	m.calls = append(m.calls, ref)
	m.requests = append(m.requests, req)
	open := m.routes[ref]
	refuse := m.refuse
	m.mu.Unlock()
	if refuse != nil {
		if err := refuse(req); err != nil {
			return nil, err
		}
	}
	if open == nil {
		return nil, &llm.Failure{Code: "UNKNOWN_MODEL", Message: "no route " + ref}
	}
	s := open(ctx)
	s.ctx = ctx
	return s, nil
}

func textChunks(text string) []llm.Chunk {
	return []llm.Chunk{
		{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText},
		{Type: llm.ChunkTextDelta, Index: 0, Text: text},
		{Type: llm.ChunkBlockEnd, Index: 0, Block: &llm.Block{Type: llm.BlockText, Text: text}},
		{Type: llm.ChunkFinish, Finish: &llm.Finish{Kind: llm.FinishStop}},
	}
}

// --- executor --------------------------------------------------------------------------

type stepFunc func(ctx context.Context, step *Step) (StepEnd, error)

type fakeExec struct {
	mu       sync.Mutex
	scripts  map[string][]stepFunc
	reject   func(step *Step) (PreStepDecision, error)
	steps    map[string]int
	fallback stepFunc
}

func (x *fakeExec) script(id string, fns ...stepFunc) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.scripts[id] = append(x.scripts[id], fns...)
}

func (x *fakeExec) Step(ctx context.Context, step *Step) (StepEnd, error) {
	x.mu.Lock()
	x.steps[step.SessionID]++
	var fn stepFunc
	if list := x.scripts[step.SessionID]; len(list) > 0 {
		fn, x.scripts[step.SessionID] = list[0], list[1:]
	}
	x.mu.Unlock()
	if fn == nil {
		fn = x.fallback
	}
	if fn == nil {
		fn = say("ok")
	}
	return fn(ctx, step)
}

func (x *fakeExec) PreStep(_ context.Context, step *Step) (PreStepDecision, error) {
	x.mu.Lock()
	reject := x.reject
	x.mu.Unlock()
	if reject != nil {
		return reject(step)
	}
	return PreStepDecision{}, nil
}

func header(step *Step) session.Draft {
	return session.Draft{Type: session.TypeRequestHeader, Data: map[string]any{
		"header": map[string]any{"config": map[string]any{"provider": "fake", "model": "m", "maxTokens": 1000}}, "reason": "turn"}}
}

func assistant(step *Step, content ...llm.Block) session.Draft {
	return session.Draft{Type: session.TypeAssistantMessage, SurfaceOp: session.Append, Data: map[string]any{
		"turn": step.Turn, "step": step.Number,
		"message": llm.Message{ID: "a-" + fmt.Sprint(step.Turn, "-", step.Number, "-", time.Now().UnixNano()), Role: llm.RoleAssistant,
			Content: content, Source: json.RawMessage(`{"provider":"fake","model":"m"}`)},
	}}
}

// say is a step that answers with text and ends the turn.
func say(text string) stepFunc {
	return func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		var content []llm.Block
		if text != "" {
			content = append(content, llm.Text(text))
		}
		if content == nil {
			content = []llm.Block{}
		}
		if _, err := step.Append(ctx, header(step), assistant(step, content...)); err != nil {
			return 0, err
		}
		return StepCompleted, nil
	}
}

// sayMax answers with text cut at the output limit.
func sayMax(text string) stepFunc {
	return func(ctx context.Context, step *Step) (StepEnd, error) {
		if _, err := say(text)(ctx, step); err != nil {
			return 0, err
		}
		return StepMaxTokens, nil
	}
}

// fail is a step whose model call fails.
func fail(f llm.Failure) stepFunc {
	return func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		failure := f
		return 0, &failure
	}
}

// hold is a step in its model call until released or stopped.
func hold(entered chan<- struct{}, release <-chan struct{}) stepFunc {
	return func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		if entered != nil {
			entered <- struct{}{}
		}
		select {
		case <-release:
			if _, err := step.Append(ctx, header(step), assistant(step, llm.Text("released"))); err != nil {
				return 0, err
			}
			return StepCompleted, nil
		case <-ctx.Done():
			return 0, context.Cause(ctx)
		}
	}
}

// holdIgnoringStop is a step that only ends when released.
func holdIgnoringStop(entered chan<- struct{}, release <-chan struct{}, then stepFunc) stepFunc {
	return func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		entered <- struct{}{}
		<-release
		return then(ctx, step)
	}
}

// tool is a step that calls a tool, which runs until released.
func tool(entered chan<- struct{}, release <-chan struct{}) stepFunc {
	return func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		callID := fmt.Sprint("call-", step.Turn, "-", step.Number)
		if _, err := step.Append(ctx, header(step), assistant(step, llm.ToolCall(callID, "bash", `{"command":"sleep 1"}`)),
			session.Draft{Type: session.TypeToolCall, Data: map[string]any{"turn": step.Turn, "step": step.Number, "callId": callID, "name": "bash", "arguments": `{"command":"sleep 1"}`}}); err != nil {
			return 0, err
		}
		if entered != nil {
			entered <- struct{}{}
		}
		if release != nil {
			<-release
		}
		if _, err := step.Append(ctx, session.Draft{Type: session.TypeToolResult, SurfaceOp: session.Append, Data: map[string]any{
			"turn": step.Turn, "step": step.Number,
			"message": map[string]any{"id": "r-" + callID, "role": "tool", "toolCallId": callID, "content": []llm.Block{llm.Text("done")},
				"source": map[string]any{"kind": "tool", "callId": callID}},
		}}); err != nil {
			return 0, err
		}
		return StepContinue, nil
	}
}

// --- harness ----------------------------------------------------------------------------

type harness struct {
	t       *testing.T
	home    *store.Home
	db      *session.DB
	clock   *fakeClock
	timers  *timers
	team    *fakeTeam
	hooks   *fakeHooks
	exec    *fakeExec
	models  *fakeModels
	diag    *fakeDiag
	store   Store
	results string
	p4team  Team
	// executor replaces exec as the engine's executor when set (it wraps exec).
	executor Executor
	log      *recordingLog
	journal  recordingJournal
	killed   *atomic.Bool
	ops      *opLog
	e        *Engine

	mu      sync.Mutex
	notices []Notice
	ids     atomic.Int64
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	home, err := store.OpenHome(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	h := &harness{t: t, home: home, clock: newClock(), timers: &timers{}, team: newTeam(), hooks: newHooks(),
		exec: &fakeExec{scripts: map[string][]stepFunc{}, steps: map[string]int{}}, models: &fakeModels{routes: map[string]func(context.Context) *fakeStream{}},
		diag: &fakeDiag{home: "/Users/someone"}, killed: &atomic.Bool{}, ops: &opLog{}}
	h.db = session.NewStore(home, session.WithClock(h.clock.now))
	h.restart()
	return h
}

// restart starts a new engine over the same store, as a host restart does. The
// previous engine is left as it is (a killed host writes nothing more).
func (h *harness) restart() *Engine {
	h.killed = &atomic.Bool{}
	h.log = &recordingLog{DB: h.db, killed: h.killed, ops: h.ops}
	h.journal = recordingJournal{SettingsJournal: SettingsJournal{Home: h.home}, killed: h.killed, ops: h.ops}
	var team Team = h.team
	if h.p4team != nil {
		team = h.p4team
	}
	var exec Executor = h.exec
	if h.executor != nil {
		exec = h.executor
	}
	h.e = New(Config{
		Log: h.log, Journal: h.journal, Team: team, Executor: exec, Models: h.models, Hooks: h.hooks, Diag: h.diag,
		Now: h.clock.now, AfterFunc: h.timers.afterFunc, CloseGrace: time.Second, Store: h.store, ResultsDir: h.results,
		NewID: func() string { return fmt.Sprintf("id-%d", h.ids.Add(1)) },
		Notify: func(n Notice) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.notices = append(h.notices, n)
		},
	})
	return h.e
}

// kill stops the current engine as SIGKILL would: it writes nothing more.
func (h *harness) kill() { h.killed.Store(true) }

func (h *harness) start() {
	h.t.Helper()
	if err := h.e.Start(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) session(id string) {
	h.t.Helper()
	if err := h.db.Create(h.t.Context(), session.Header{ID: id, CreatedAt: h.clock.millis(), Cwd: "/work"}); err != nil {
		h.t.Fatal(err)
	}
}

// bot adds a Bot with its private chat.
func (h *harness) bot(id, name string, opts ...func(*Bot)) string {
	h.t.Helper()
	bot := Bot{ID: id, Name: name, Model: "fake/m"}
	for _, opt := range opts {
		opt(&bot)
	}
	chat := "chat-" + id
	h.session(chat)
	h.team.addBot(bot, chat)
	return chat
}

func (h *harness) statuses(id string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, n := range h.notices {
		if n.SessionID == id && n.Kind == "status" {
			out = append(out, n.Status)
		}
	}
	return out
}

func (h *harness) noticesOf(id, kind string) []Notice {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Notice
	for _, n := range h.notices {
		if n.SessionID == id && n.Kind == kind {
			out = append(out, n)
		}
	}
	return out
}

func (h *harness) prompt(id, text string) {
	h.t.Helper()
	if err := h.e.Prompt(h.t.Context(), PromptRequest{SessionID: id, Mode: ModeQueue, Content: []llm.Block{llm.Text(text)}}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) steer(id, text string) {
	h.t.Helper()
	if err := h.e.Prompt(h.t.Context(), PromptRequest{SessionID: id, Mode: ModeSteer, Content: []llm.Block{llm.Text(text)}}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) deliver(d Delivery) string {
	h.t.Helper()
	id, err := h.e.Deliver(h.t.Context(), d)
	if err != nil {
		h.t.Fatal(err)
	}
	return id
}

// settle waits until no session runs a turn.
func (h *harness) settle() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), 10*time.Second)
	defer cancel()
	e := h.e
	stop := context.AfterFunc(ctx, func() {
		e.mu.Lock()
		e.changed.Broadcast()
		e.mu.Unlock()
	})
	defer stop()
	e.mu.Lock()
	defer e.mu.Unlock()
	for {
		busy := false
		for _, a := range e.agents {
			busy = busy || a.running
		}
		if !busy {
			return
		}
		if ctx.Err() != nil {
			h.t.Fatal("sessions did not settle")
		}
		e.changed.Wait()
	}
}

func (h *harness) wait(ch <-chan struct{}) {
	h.t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		h.t.Fatal("timed out")
	}
}

func (h *harness) events(id string) []session.Event {
	h.t.Helper()
	events, err := h.db.Read(h.t.Context(), id, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	return events
}

// turn returns the events of one turn, turn/start through turn/end.
func (h *harness) turn(id string, n int64) []session.Event {
	var out []session.Event
	in := false
	for _, event := range h.events(id) {
		if event.Type == session.TypeTurnStart {
			t, _ := turnNumber(event)
			in = t == n
		}
		if in {
			out = append(out, event)
		}
		if in && event.Type == session.TypeTurnEnd {
			in = false
		}
	}
	return out
}

func types(events []session.Event) []string {
	var out []string
	for _, event := range events {
		out = append(out, event.Type)
	}
	return out
}

// userTexts lists the text of each user/message.
func userTexts(events []session.Event) []string {
	var out []string
	for _, event := range events {
		if event.Type == session.TypeUserMessage {
			out = append(out, textOf(userMessageOf(event).Content))
		}
	}
	return out
}

func userSources(events []session.Event) []Source {
	var out []Source
	for _, event := range events {
		if event.Type == session.TypeUserMessage {
			out = append(out, sourceOf(userMessageOf(event)))
		}
	}
	return out
}

func turnEnds(events []session.Event) []EndReason {
	var out []EndReason
	for _, event := range events {
		if event.Type == session.TypeTurnEnd {
			out = append(out, turnEndOf(event).Reason)
		}
	}
	return out
}

func lastEnd(t *testing.T, events []session.Event) EndReason {
	t.Helper()
	ends := turnEnds(events)
	if len(ends) == 0 {
		t.Fatal("no turn ended")
	}
	return ends[len(ends)-1]
}

func splices(events []session.Event) []spliceData {
	var out []spliceData
	for _, event := range events {
		if event.Type == session.TypeInboxSpliced {
			var data spliceData
			_ = json.Unmarshal(event.Data, &data)
			out = append(out, data)
		}
	}
	return out
}

func turnCount(events []session.Event) int {
	return len(slices.DeleteFunc(types(events), func(s string) bool { return s != session.TypeTurnStart }))
}

func mustEqual[T any](t *testing.T, what string, got, want T) {
	t.Helper()
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s:\n got %s\nwant %s", what, gotJSON, wantJSON)
	}
}

func userMessage(id, text string, source Source) Message {
	return Message{ID: id, Role: llm.RoleUser, Content: []llm.Block{llm.Text(text)}, Source: mustJSON(source)}
}

// waitFor polls a condition.
func (h *harness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}
