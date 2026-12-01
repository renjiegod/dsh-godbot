package agent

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
	"github.com/renjiegod/godbot/internal/turns"
)

// --- clock and timers ---------------------------------------------------------

type fakeClock struct{ ms atomic.Int64 }

func (c *fakeClock) now() time.Time          { return time.UnixMilli(c.ms.Load()) }
func (c *fakeClock) advance(d time.Duration) { c.ms.Add(d.Milliseconds()) }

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

func (ts *timers) afterFunc(d time.Duration, f func()) turns.Timer {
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

// fireAll runs every pending timer.
func (ts *timers) fireAll() int {
	ts.mu.Lock()
	var due []*fakeTimer
	for _, t := range ts.list {
		if !t.stopped.Load() && !t.fired.Swap(true) {
			due = append(due, t)
		}
	}
	ts.mu.Unlock()
	for _, t := range due {
		t.f()
	}
	return len(due)
}

// --- the team's parts ------------------------------------------------------------

type memBot struct {
	id       string
	name     string
	chat     string
	segments []Segment
	open     []Thread
	desired  [2]string
	engine   string
	workDir  string
}

// memParts is the team's record of parts, kept in memory: the Parts, Folders and
// Engines the custodian reads, and the turns.Team the engine routes with.
type memParts struct {
	mu        sync.Mutex
	db        *session.DB
	newID     func() string
	bots      map[string]*memBot
	order     []string
	owners    map[string]Place
	past      map[string]Place
	rooms     map[string]string
	cwd       map[string]string
	switching map[string]Place
	archived  []string
	// engines by provider; "" is the model engine.
	routeEngines map[string]string
	createErr    error
	moveErr      error
	// createHook sees each fresh part; false leaves its session uncreated.
	createHook func(id string) bool
}

func newParts(db *session.DB, newID func() string) *memParts {
	return &memParts{db: db, newID: newID, bots: map[string]*memBot{}, owners: map[string]Place{}, past: map[string]Place{},
		rooms: map[string]string{}, cwd: map[string]string{}, switching: map[string]Place{}, routeEngines: map[string]string{}}
}

func (p *memParts) Place(id string) (Place, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	place, ok := p.owners[id]
	return place, ok
}

func (p *memParts) Past(id string) (Place, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	place, ok := p.past[id]
	return place, ok
}

// threadLocked finds the thread a part belongs to.
func (p *memParts) threadLocked(id string) (bot *memBot, index int, ok bool) {
	for _, botID := range p.order {
		b := p.bots[botID]
		if b.chat == id || slices.ContainsFunc(b.segments, func(s Segment) bool { return s.SessionID == id }) {
			return b, -1, true
		}
		for i, t := range b.open {
			if t.SessionID == id || slices.ContainsFunc(t.Segments, func(s Segment) bool { return s.SessionID == id }) {
				return b, i, true
			}
		}
	}
	return nil, 0, false
}

func (p *memParts) Thread(id string) ([]Segment, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b, i, ok := p.threadLocked(id)
	if !ok {
		if place, live := p.owners[id]; live && place.RoomID != "" {
			return nil, id
		}
		return nil, ""
	}
	if i < 0 {
		return slices.Clone(b.segments), b.chat
	}
	return slices.Clone(b.open[i].Segments), b.open[i].SessionID
}

func (p *memParts) Chat(botID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b := p.bots[botID]; b != nil {
		return b.chat
	}
	return ""
}

func (p *memParts) RoomName(roomID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rooms[roomID]
}

func (p *memParts) Create(ctx context.Context, place Place, title string) (string, error) {
	p.mu.Lock()
	if p.createErr != nil {
		p.mu.Unlock()
		return "", p.createErr
	}
	id := "part-" + p.newID()
	dir := "/work"
	if b := p.bots[place.BotID]; b != nil && b.workDir != "" {
		dir = b.workDir
	}
	p.cwd[id] = dir
	hook := p.createHook
	p.mu.Unlock()
	if hook != nil && !hook(id) {
		return id, nil
	}
	return id, p.db.Create(ctx, session.Header{ID: id, Cwd: dir})
}

// set changes the record under its lock.
func (p *memParts) set(f func(p *memParts)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f(p)
}

func (p *memParts) Move(_ context.Context, part, fresh string, segment Segment) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.moveErr != nil {
		return p.moveErr
	}
	b, i, ok := p.threadLocked(part)
	if !ok {
		return errors.New("no thread")
	}
	place := p.owners[part]
	if i < 0 {
		if b.chat != part {
			return errors.New("not current")
		}
		b.segments = append(b.segments, segment)
		b.chat = fresh
	} else {
		if b.open[i].SessionID != part {
			return errors.New("not current")
		}
		b.open[i].Segments = append(b.open[i].Segments, segment)
		b.open[i].SessionID = fresh
	}
	delete(p.owners, part)
	p.past[part] = place
	p.owners[fresh] = place
	return nil
}

func (p *memParts) Open(_ context.Context, botID, part, fresh string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.bots[botID]
	b.open = append(b.open, Thread{SessionID: part, Segments: b.segments})
	b.segments = nil
	b.chat = fresh
	p.owners[fresh] = Place{BotID: botID}
	return nil
}

func (p *memParts) Archive(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.archived = append(p.archived, id)
	return nil
}

func (p *memParts) Switching() map[string]Place {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]Place{}
	for id, place := range p.switching {
		out[id] = place
	}
	return out
}

func (p *memParts) Mark(id string, place *Place) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if place == nil {
		delete(p.switching, id)
	} else {
		p.switching[id] = *place
	}
	return nil
}

func (p *memParts) Desired(botID string) (string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b := p.bots[botID]; b != nil {
		return b.desired[0], b.desired[1]
	}
	return "", ""
}

func (p *memParts) Cwd(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cwd[id]
}

func (p *memParts) WorkDir(place Place) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b := p.bots[place.BotID]; b != nil {
		return b.workDir
	}
	return ""
}

func (p *memParts) BotEngine(botID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b := p.bots[botID]; b != nil {
		return b.engine
	}
	return ""
}

func (p *memParts) RouteEngine(provider, _ string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if engine, ok := p.routeEngines[provider]; ok {
		return engine
	}
	return "model"
}

func (p *memParts) archivedList() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.archived)
}

func (p *memParts) bot(id string) memBot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return *p.bots[id]
}

// turns.Team over the same record.

func (p *memParts) Owner(id string) turns.Owner {
	p.mu.Lock()
	defer p.mu.Unlock()
	if place, ok := p.owners[id]; ok {
		if place.RoomID != "" {
			return turns.Owner{Kind: turns.GroupMember, BotID: place.BotID, RoomID: place.RoomID, RoomName: p.rooms[place.RoomID]}
		}
		return turns.Owner{Kind: turns.PrivateChat, BotID: place.BotID, Background: p.bots[place.BotID].chat != id}
	}
	if place, ok := p.past[id]; ok {
		return turns.Owner{Kind: turns.PastPart, BotID: place.BotID, RoomID: place.RoomID}
	}
	return turns.Owner{}
}

func (p *memParts) Bot(id string) (turns.Bot, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.bots[id]
	if b == nil {
		return turns.Bot{}, false
	}
	return turns.Bot{ID: b.id, Name: b.name, Model: "fake/m"}, true
}

func (p *memParts) Bots() []turns.Bot {
	var out []turns.Bot
	for _, id := range slices.Clone(p.order) {
		if bot, ok := p.Bot(id); ok {
			out = append(out, bot)
		}
	}
	return out
}

func (p *memParts) FindBot(name string) (turns.Bot, bool) {
	for _, bot := range p.Bots() {
		if bot.Name == name {
			return bot, true
		}
	}
	return turns.Bot{}, false
}

func (p *memParts) ChatOf(botID string) string { return p.Chat(botID) }

func (p *memParts) SessionsOf(botID string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for id, place := range p.owners {
		if place.BotID == botID {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (p *memParts) RoomSession(roomID, botID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, place := range p.owners {
		if place.RoomID == roomID && place.BotID == botID {
			return id
		}
	}
	return ""
}

func (p *memParts) ConversationFor(_ context.Context, botID, part string) (string, error) {
	if place, ok := p.Place(part); part != "" && ok && place.BotID == botID && place.RoomID == "" {
		return part, nil
	}
	return p.Chat(botID), nil
}

func (p *memParts) LaterTarget(id string) string {
	if place, ok := p.Place(id); ok && place.RoomID == "" {
		return id
	}
	_, current := p.Thread(id)
	return current
}

func (p *memParts) NewConversation(context.Context, string, string) (string, error) {
	return "", errors.New("no new conversations")
}
func (p *memParts) PermissionPreset(string) string            { return "" }
func (p *memParts) ReadOnly() bool                            { return false }
func (p *memParts) BotState(string) turns.BotState            { return turns.BotState{} }
func (p *memParts) SaveBotState(string, turns.BotState) error { return nil }
func (p *memParts) MarkExchangeTurn(string, int64)            {}
func (p *memParts) UnmarkExchangeTurn(string, int64)          {}

// --- routes, tools, prompts ---------------------------------------------------------

type fakeRoutes struct {
	mu     sync.Mutex
	routes map[string]Route // by session; "" is the default
	infos  map[string]llm.ModelInfo
}

func (r *fakeRoutes) set(sessionID string, route Route) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes[sessionID] = route
}

func (r *fakeRoutes) Route(_ context.Context, sessionID string) (Route, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if route, ok := r.routes[sessionID]; ok {
		return route, nil
	}
	return r.routes[""], nil
}

func (r *fakeRoutes) Resolve(_ context.Context, provider, model string) (Route, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	route := r.routes[""]
	route.Provider, route.Model = provider, model
	if info, ok := r.infos[provider+"/"+model]; ok {
		route.Info = info
	}
	return route, nil
}

type toolset struct {
	mu    sync.Mutex
	tools []Tool
}

func (s *toolset) add(tools ...Tool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = append(s.tools, tools...)
}

func (s *toolset) Tools(context.Context, string) ([]Tool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.tools), nil
}

type prompts struct{ parts *memParts }

func (p prompts) Persona(id string) (Persona, bool) {
	place, ok := p.parts.Place(id)
	if !ok || place.BotID == "" {
		return Persona{}, false
	}
	return Persona{Name: p.parts.bot(place.BotID).name}, true
}
func (p prompts) Memory(string) string { return "# Your memory\n(empty)" }
func (p prompts) Cwd(id string) string { return p.parts.Cwd(id) }

// --- the scripted model ---------------------------------------------------------------

// reply is one scripted answer.
type reply struct {
	text    string
	calls   []llm.Block
	finish  llm.FinishKind
	usage   *llm.Usage
	fail    *llm.Failure // the request fails before any chunk
	midFail *llm.Failure // the stream fails after its text
	block   bool         // after its text the stream waits for the turn to stop
	entered chan struct{}
	purpose string          // only a request with this purpose takes it ("" any conversation request)
	hold    <-chan struct{} // the stream sends nothing until it is closed
	before  func()          // runs when the request arrives
}

type scripted struct {
	mu       sync.Mutex
	queue    []reply
	aux      []reply // replies for requests with a purpose
	requests []llm.Request
	fallback string
	// respond answers a request before the queues do.
	respond func(req llm.Request) (reply, bool)
}

func (s *scripted) say(replies ...reply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range replies {
		if r.purpose != "" {
			s.aux = append(s.aux, r)
		} else {
			s.queue = append(s.queue, r)
		}
	}
}

func (s *scripted) seen() []llm.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *scripted) conversation() []llm.Request {
	var out []llm.Request
	for _, r := range s.seen() {
		if r.Purpose == "" {
			out = append(out, r)
		}
	}
	return out
}

func (s *scripted) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	var r reply
	list := &s.queue
	if req.Purpose != "" {
		list = &s.aux
	}
	responded := false
	if s.respond != nil {
		r, responded = s.respond(req)
	}
	switch {
	case responded:
	case len(*list) > 0:
		r, *list = (*list)[0], (*list)[1:]
	case req.Purpose != "":
		s.mu.Unlock()
		return nil, &llm.Failure{Code: llm.CodeServer, Message: "no scripted auxiliary reply"}
	default:
		r = reply{text: s.fallback}
		if r.text == "" {
			r.text = "ok"
		}
	}
	s.mu.Unlock()
	if r.before != nil {
		r.before()
	}
	if r.hold != nil {
		select {
		case <-r.hold:
		case <-ctx.Done():
			return nil, &llm.Failure{Code: llm.CodeAborted, Message: "The model request was aborted."}
		}
	}
	if r.fail != nil {
		return nil, r.fail
	}
	var chunks []llm.Chunk
	index := 0
	if r.text != "" {
		chunks = append(chunks, llm.Chunk{Type: llm.ChunkBlockStart, Index: 0, BlockType: llm.BlockText})
		half := len(r.text) / 2
		chunks = append(chunks, llm.Chunk{Type: llm.ChunkTextDelta, Index: 0, Text: r.text[:half]}, llm.Chunk{Type: llm.ChunkTextDelta, Index: 0, Text: r.text[half:]})
		if !r.block && r.midFail == nil {
			block := llm.Text(r.text)
			chunks = append(chunks, llm.Chunk{Type: llm.ChunkBlockEnd, Index: 0, Block: &block})
		}
		index++
	}
	var tail []llm.Chunk
	for _, call := range r.calls {
		block := call
		tail = append(tail,
			llm.Chunk{Type: llm.ChunkBlockStart, Index: index, BlockType: llm.BlockToolCall},
			llm.Chunk{Type: llm.ChunkToolCallDelta, Index: index, ID: call.ID, Name: call.Name, ArgumentsDelta: call.Arguments},
			llm.Chunk{Type: llm.ChunkBlockEnd, Index: index, Block: &block})
		index++
	}
	if r.block {
		// The calls the stream was about to send stay unfinished.
		if len(tail) > 0 {
			chunks = append(chunks, tail[:2]...)
		}
	} else {
		chunks = append(chunks, tail...)
	}
	finish := r.finish
	if finish == "" {
		finish = llm.FinishStop
		if len(r.calls) > 0 {
			finish = llm.FinishToolCalls
		}
	}
	return &scriptStream{ctx: ctx, chunks: chunks, usage: r.usage, finish: finish, block: r.block, midFail: r.midFail, entered: r.entered}, nil
}

type scriptStream struct {
	ctx     context.Context
	chunks  []llm.Chunk
	usage   *llm.Usage
	finish  llm.FinishKind
	block   bool
	midFail *llm.Failure
	entered chan struct{}
	done    bool
}

func (s *scriptStream) Recv() (llm.Chunk, error) {
	if len(s.chunks) > 0 {
		c := s.chunks[0]
		s.chunks = s.chunks[1:]
		return c, nil
	}
	if s.block {
		if s.entered != nil {
			close(s.entered)
			s.entered = nil
		}
		<-s.ctx.Done()
		return llm.Chunk{}, &llm.Failure{Code: llm.CodeAborted, Message: "The model request was aborted."}
	}
	if s.midFail != nil {
		return llm.Chunk{}, s.midFail
	}
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	s.done = true
	if s.usage != nil {
		usage := *s.usage
		s.usage = nil
		s.done = false
		return llm.Chunk{Type: llm.ChunkUsage, Usage: &usage}, nil
	}
	return llm.Chunk{Type: llm.ChunkFinish, Finish: &llm.Finish{Kind: s.finish}}, nil
}

func (s *scriptStream) Close() error { return nil }

// --- diagnostics and hooks -------------------------------------------------------------

type fakeDiag struct {
	mu      sync.Mutex
	entries []turns.Diagnostic
}

func (d *fakeDiag) Note(entry turns.Diagnostic) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries = append(d.entries, entry)
}

func (d *fakeDiag) Clean(text string) string { return text }

func (d *fakeDiag) texts(source string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, e := range d.entries {
		if source == "" || e.Source == source {
			out = append(out, e.Text)
		}
	}
	return out
}

type hooks struct {
	turns.NopHooks
	x *Executor
}

func (h hooks) NoteCutOffTurn(id string, withoutText, premature bool) {
	h.x.NoteCutOffTurn(id, withoutText, premature)
}

// --- the harness --------------------------------------------------------------------------

type harness struct {
	t      *testing.T
	home   *store.Home
	db     *session.DB
	clock  *fakeClock
	timers *timers
	parts  *memParts
	routes *fakeRoutes
	tools  *toolset
	model  *scripted
	models turns.Models
	diag   *fakeDiag
	x      *Executor
	e      *turns.Engine
	ids    atomic.Int64
	sleeps []time.Duration
	mu     sync.Mutex
}

type option func(*harness, *Config)

// withModels routes model calls to another gateway (a fixture model).
func withModels(models turns.Models) option {
	return func(h *harness, _ *Config) { h.models = models }
}

func withConfig(f func(*Config)) option {
	return func(_ *harness, c *Config) { f(c) }
}

// defaultRoute's lines: usable 190 000, hard 180 500, check 152 000; dsh's
// threshold 124 464 and retained tail 30 400 tokens. Tests reach them through the
// usage a scripted reply reports.
var defaultRoute = Route{Provider: "fake", Model: "m", Info: llm.ModelInfo{Provider: "fake", ID: "m", ContextWindow: 200_000, DefaultMaxTokens: 10_000,
	InputModalities: []string{"text", "image"}}}

func newHarness(t *testing.T, options ...option) *harness {
	t.Helper()
	home, err := store.OpenHome(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	clock := &fakeClock{}
	clock.ms.Store(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC).UnixMilli())
	h := &harness{t: t, home: home, clock: clock, timers: &timers{}, model: &scripted{}, diag: &fakeDiag{},
		routes: &fakeRoutes{routes: map[string]Route{"": defaultRoute}, infos: map[string]llm.ModelInfo{}}, tools: &toolset{}}
	h.models = h.model
	h.db = session.NewStore(home, session.WithClock(clock.now))
	newID := func() string { return fmt.Sprintf("id-%d", h.ids.Add(1)) }
	h.parts = newParts(h.db, newID)
	cfg := Config{Log: h.db, Routes: h.routes, Tools: h.tools, Prompts: prompts{h.parts}, Parts: h.parts, Diag: h.diag,
		TimeZone: time.UTC, Now: clock.now, NewID: newID, Random: func() float64 { return 0.5 },
		Sleep: func(ctx context.Context, d time.Duration) bool {
			h.mu.Lock()
			h.sleeps = append(h.sleeps, d)
			h.mu.Unlock()
			return ctx.Err() == nil
		},
		AfterFunc: h.timers.afterFunc}
	for _, option := range options {
		option(h, &cfg)
	}
	cfg.Models = h.models
	h.x = New(cfg)
	h.e = turns.New(turns.Config{Log: h.db, Journal: turns.SettingsJournal{Home: home}, Team: h.parts, Executor: h.x, Models: h.models,
		Hooks: hooks{x: h.x}, Diag: h.diag, Now: clock.now, NewID: newID, AfterFunc: h.timers.afterFunc, Notify: h.x.Notify})
	h.x.Attach(h.e)
	t.Cleanup(func() {
		h.settle()
		h.e.Close()
	})
	return h
}

// bot adds a Bot with its own chat.
func (h *harness) bot(id string) string {
	h.t.Helper()
	chat := "chat-" + id
	if err := h.db.Create(h.t.Context(), session.Header{ID: chat, Cwd: "/work"}); err != nil {
		h.t.Fatal(err)
	}
	h.parts.mu.Lock()
	h.parts.bots[id] = &memBot{id: id, name: strings.ToUpper(id[:1]) + id[1:], chat: chat}
	h.parts.order = append(h.parts.order, id)
	h.parts.owners[chat] = Place{BotID: id}
	h.parts.cwd[chat] = "/work"
	h.parts.mu.Unlock()
	return chat
}

// plain adds a session outside the team.
func (h *harness) plain(id string) string {
	h.t.Helper()
	if err := h.db.Create(h.t.Context(), session.Header{ID: id, Cwd: "/work"}); err != nil {
		h.t.Fatal(err)
	}
	return id
}

func (h *harness) prompt(id, text string) {
	h.t.Helper()
	if err := h.e.Prompt(h.t.Context(), turns.PromptRequest{SessionID: id, Mode: turns.ModeQueue, Content: []llm.Block{llm.Text(text)}}); err != nil {
		h.t.Fatal(err)
	}
}

// settle waits until no turn runs and no background work is left.
func (h *harness) settle() {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	quiet := 0
	for quiet < 3 {
		if time.Now().After(deadline) {
			h.t.Fatal("the loop did not settle")
		}
		busy := h.x.running.Load() > 0
		for _, id := range h.sessions() {
			busy = busy || h.e.Running(id)
		}
		if busy {
			quiet = 0
		} else {
			quiet++
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (h *harness) sessions() []string {
	rows, err := h.home.Main.QueryContext(context.Background(), "SELECT id FROM sessions")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

func (h *harness) events(id string) []session.Event {
	h.t.Helper()
	events, err := h.db.Read(context.Background(), id, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	return events
}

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

func (h *harness) wait(ch <-chan struct{}) {
	h.t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		h.t.Fatal("timed out")
	}
}

// --- reading the log ---------------------------------------------------------------------

func types(events []session.Event) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.Type)
	}
	return out
}

func ofType(events []session.Event, kind string) []session.Event {
	var out []session.Event
	for _, e := range events {
		if e.Type == kind {
			out = append(out, e)
		}
	}
	return out
}

func turnEnds(events []session.Event) []turns.EndReason {
	var out []turns.EndReason
	for _, e := range ofType(events, session.TypeTurnEnd) {
		var data struct {
			Reason turns.EndReason `json:"reason"`
		}
		_ = json.Unmarshal(e.Data, &data)
		out = append(out, data.Reason)
	}
	return out
}

func lastEnd(t *testing.T, events []session.Event) turns.EndReason {
	t.Helper()
	ends := turnEnds(events)
	if len(ends) == 0 {
		t.Fatal("no turn ended")
	}
	return ends[len(ends)-1]
}

func userTexts(events []session.Event) []string {
	var out []string
	for _, e := range ofType(events, session.TypeUserMessage) {
		var m llm.Message
		_ = json.Unmarshal(e.Data, &m)
		out = append(out, textOf(m.Content))
	}
	return out
}

func userMessages(events []session.Event) []llm.Message {
	var out []llm.Message
	for _, e := range ofType(events, session.TypeUserMessage) {
		var m llm.Message
		_ = json.Unmarshal(e.Data, &m)
		out = append(out, m)
	}
	return out
}

func assistantOf(e session.Event) (llm.Message, map[string]json.RawMessage) {
	var data map[string]json.RawMessage
	_ = json.Unmarshal(e.Data, &data)
	var m llm.Message
	_ = json.Unmarshal(data["message"], &m)
	return m, data
}

func resultOf(e session.Event) (llm.Message, map[string]string) {
	var data struct {
		Message llm.Message       `json:"message"`
		Error   map[string]string `json:"error"`
	}
	_ = json.Unmarshal(e.Data, &data)
	return data.Message, data.Error
}

func field(e session.Event, key string) string {
	var data map[string]json.RawMessage
	_ = json.Unmarshal(e.Data, &data)
	var s string
	if json.Unmarshal(data[key], &s) == nil {
		return s
	}
	return string(data[key])
}

func call(id, name, args string) llm.Block { return llm.ToolCall(id, name, args) }

func usage(input int) *llm.Usage { return &llm.Usage{InputTokens: input, OutputTokens: 10} }

func mustEqual[T any](t *testing.T, what string, got, want T) {
	t.Helper()
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s:\n got %s\nwant %s", what, gotJSON, wantJSON)
	}
}

// echoTool answers with its arguments.
func echoTool(name string, safe bool) Tool {
	return ToolFunc{Schema: llm.ToolSchema{Name: name, Description: "Echo.", Parameters: json.RawMessage(`{"type":"object"}`)}, Safe: safe,
		Run: func(_ context.Context, call ToolCall) (ToolResult, error) {
			return TextResult("done " + string(call.Arguments)), nil
		}}
}

func (c *custodian) baseOf(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.base[id]
}
