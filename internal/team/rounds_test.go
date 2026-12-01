package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// --- fakes --------------------------------------------------------------------------

type fakeTimer struct {
	d       time.Duration
	f       func()
	stopped atomic.Bool
	fired   atomic.Bool
}

func (t *fakeTimer) Stop() bool { return !t.stopped.Swap(true) }

type fakeTimers struct {
	mu   sync.Mutex
	list []*fakeTimer
}

func (ts *fakeTimers) after(d time.Duration, f func()) turns.Timer {
	t := &fakeTimer{d: d, f: f}
	ts.mu.Lock()
	ts.list = append(ts.list, t)
	ts.mu.Unlock()
	return t
}

func (ts *fakeTimers) fire(d time.Duration) int {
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

func (ts *fakeTimers) pending(d time.Duration) int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	n := 0
	for _, t := range ts.list {
		if t.d == d && !t.stopped.Load() && !t.fired.Load() {
			n++
		}
	}
	return n
}

type roomStore struct {
	mu      sync.Mutex
	rooms   map[string]RoundRoom
	members map[string]RoundMember
	book    map[string][]Line
	seq     map[string]int64
	seen    map[string]int64
	owners  map[string][2]string
}

func newRoomStore() *roomStore {
	return &roomStore{rooms: map[string]RoundRoom{}, members: map[string]RoundMember{}, book: map[string][]Line{},
		seq: map[string]int64{}, seen: map[string]int64{}, owners: map[string][2]string{}}
}

func (s *roomStore) Room(id string) (RoundRoom, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, ok := s.rooms[id]
	return room, ok
}

func (s *roomStore) Member(id string) (RoundMember, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.members[id]
	return m, ok
}

func sessionOf(roomID, botID string) string { return "room-" + roomID + "-" + botID }

func (s *roomStore) MemberSession(_ context.Context, roomID, botID string) (string, string, error) {
	id := sessionOf(roomID, botID)
	s.mu.Lock()
	s.owners[id] = [2]string{botID, roomID}
	s.mu.Unlock()
	return id, "", nil
}

func (s *roomStore) Say(roomID string, line Line) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq[roomID]++
	line["seq"] = s.seq[roomID]
	s.book[roomID] = append(s.book[roomID], line)
	return s.seq[roomID]
}

func (s *roomStore) Record(roomID string, record Line) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.book[roomID] = append(s.book[roomID], record)
}

func (s *roomStore) Seq(roomID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq[roomID]
}

func (s *roomStore) Log(roomID string) []Line {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Line
	for _, line := range s.book[roomID] {
		if line["seq"] != nil && line["kind"] != "working" && line["kind"] != "approval" {
			out = append(out, line)
		}
	}
	return out
}

func (s *roomStore) Seen(roomID, botID string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seq, ok := s.seen[roomID+"/"+botID]
	return seq, ok
}

func (s *roomStore) SetSeen(roomID, botID string, seq int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[roomID+"/"+botID] = seq
}

func (s *roomStore) Owner(id string) (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.owners[id]
	return o[0], o[1]
}

func (s *roomStore) records(roomID string) []Line {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.book[roomID])
}

// lines lists the book's lines as "who|kind|text".
func (s *roomStore) lines(roomID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, line := range s.book[roomID] {
		if line["seq"] == nil {
			continue
		}
		out = append(out, fmt.Sprintf("%v|%v|%v", line["who"], line["kind"], line["text"]))
	}
	return out
}

type delivered struct {
	d turns.Delivery
}

type roundEngine struct {
	mu        sync.Mutex
	delivered []turns.Delivery
	busy      map[string]bool
	approval  map[string]bool
	stopped   []string
	followups []turns.Message
	onDeliver func(d turns.Delivery)
}

func (e *roundEngine) Deliver(_ context.Context, d turns.Delivery) (string, error) {
	e.mu.Lock()
	e.delivered = append(e.delivered, d)
	on := e.onDeliver
	e.mu.Unlock()
	if on != nil {
		on(d)
	}
	return d.ExchangeID, nil
}

func (e *roundEngine) Followup(_ context.Context, _ string, m turns.Message) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.followups = append(e.followups, m)
	return nil
}

func (e *roundEngine) Busy(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.busy[id]
}

func (e *roundEngine) StopRoomTurn(id, exchangeID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopped = append(e.stopped, id+" "+exchangeID)
}

func (e *roundEngine) WaitsForApproval(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.approval[id]
}

func (e *roundEngine) Cancel(context.Context, string, turns.Cause, bool) error { return nil }

func (e *roundEngine) deliveries() []turns.Delivery {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.delivered)
}

type roundsHarness struct {
	t      *testing.T
	store  *roomStore
	engine *roundEngine
	timers *fakeTimers
	r      *Rounds
	ids    atomic.Int64
}

func newRoundsHarness(t *testing.T, mode string, members ...string) *roundsHarness {
	h := &roundsHarness{t: t, store: newRoomStore(), engine: &roundEngine{busy: map[string]bool{}, approval: map[string]bool{}}, timers: &fakeTimers{}}
	for _, id := range members {
		h.store.members[id] = RoundMember{ID: id, Name: "Bot" + id}
	}
	h.store.rooms["g"] = RoundRoom{ID: "g", Name: "Group", Admin: members[0], Mode: mode, Members: members, Session: "room-g"}
	h.r = NewRounds(RoundsConfig{Store: h.store, Engine: h.engine, AfterFunc: h.timers.after,
		NewID: func() string { return fmt.Sprintf("x%d", h.ids.Add(1)) }})
	t.Cleanup(h.r.Close)
	return h
}

func (h *roundsHarness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *roundsHarness) delivered(n int) []turns.Delivery {
	h.t.Helper()
	h.waitFor(fmt.Sprintf("%d deliveries", n), func() bool { return len(h.engine.deliveries()) >= n })
	return h.engine.deliveries()
}

func (h *roundsHarness) answer(exchangeID, text string) {
	h.t.Helper()
	if !h.r.RoomWaiter(exchangeID, &text, nil) {
		h.t.Fatalf("no waiter for %s", exchangeID)
	}
}

func (h *roundsHarness) idle() {
	h.t.Helper()
	h.waitFor("the round to end", func() bool { return !h.r.Active("g") })
}

func (h *roundsHarness) slotStatus(botID string) string {
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	rd := h.r.running["g"]
	if rd == nil {
		return ""
	}
	for _, s := range rd.slots {
		if s.id == botID {
			return s.status
		}
	}
	return ""
}

// --- cases ----------------------------------------------------------------------------

// SEM-ROOM-001: a member at earlier work is steered with the call, and the round
// goes on at once.
func testRoomBusySteered(t *testing.T) {
	h := newRoundsHarness(t, "everyone", "A", "B")
	h.engine.busy[sessionOf("g", "A")] = true
	h.r.Relay("g", []Post{{Text: "@BotA status please"}})
	d := h.delivered(1)[0]
	if !d.Steer || d.Role != "room" || d.To != "A" || d.SessionID != sessionOf("g", "A") {
		t.Fatalf("delivery %+v", d)
	}
	h.idle()
	if lines := h.store.lines("g"); !slices.Contains(lines, "BotA|working|<nil>") {
		t.Fatalf("lines %v", lines)
	}
}

// SEM-ROOM-002: 240 s without any event of the member is a miss; a non-team tool
// starts a 15 s grace after which the round goes on; any event restarts the wait.
func testRoomTimeouts(t *testing.T) {
	h := newRoundsHarness(t, "everyone", "A", "B")
	h.r.Relay("g", []Post{{Text: "@BotA count"}})
	d := h.delivered(1)[0]
	if h.timers.pending(RoomReplyTimeout) != 1 {
		t.Fatal("no reply wait")
	}
	h.r.TouchRoomTurn(d.SessionID)
	if h.timers.pending(RoomReplyTimeout) != 1 || len(h.timers.list) != 2 {
		t.Fatalf("touch did not restart the wait: %d timers", len(h.timers.list))
	}
	h.r.WorkRoomTurn(d.SessionID, "list_bots")
	if h.timers.pending(RoomWorkGrace) != 0 {
		t.Fatal("a team tool started the grace")
	}
	h.timers.fire(RoomReplyTimeout)
	h.idle()
	lines := h.store.lines("g")
	if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "Godbot|notice|") }) {
		t.Fatalf("lines %v", lines)
	}
	h.r.Relay("g", []Post{{Text: "@BotB build it"}})
	d = h.delivered(2)[1]
	h.r.WorkRoomTurn(d.SessionID, "bash")
	h.r.WorkRoomTurn(d.SessionID, "bash")
	if h.timers.pending(RoomWorkGrace) != 1 {
		t.Fatal("no work grace")
	}
	h.timers.fire(RoomWorkGrace)
	h.idle()
	if lines := h.store.lines("g"); !slices.Contains(lines, "BotB|working|<nil>") {
		t.Fatalf("lines %v", lines)
	}
}

// SEM-ROOM-003: a member waiting for an approval gives up its place; a later call
// while it still waits yields at once.
func testRoomApprovalYields(t *testing.T) {
	h := newRoundsHarness(t, "everyone", "A", "B")
	h.r.Relay("g", []Post{{Text: "@BotA deploy"}})
	d := h.delivered(1)[0]
	h.r.YieldRoomTurn(d.SessionID)
	h.idle()
	if lines := h.store.lines("g"); !slices.Contains(lines, "BotA|approval|<nil>") {
		t.Fatalf("lines %v", lines)
	}
	h.engine.mu.Lock()
	h.engine.approval[d.SessionID] = true
	h.engine.mu.Unlock()
	h.r.Relay("g", []Post{{Text: "@BotA and the docs"}})
	h.delivered(2)
	h.idle()
	n := 0
	for _, line := range h.store.lines("g") {
		if line == "BotA|approval|<nil>" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("lines %v", h.store.lines("g"))
	}
}

// SEM-ROOM-004: new ordered calls go ahead of the ordered calls still waiting, in
// their order and once each; an unordered call goes last and starts when free.
func testRoomOrderedCalls(t *testing.T) {
	r := NewRounds(RoundsConfig{Store: newRoomStore(), Engine: &roundEngine{}})
	m := func(id string) RoundMember { return RoundMember{ID: id, Name: id} }
	rd := &round{nudge: make(chan struct{}, 1)}
	r.callIn(rd, []RoundMember{m("M1"), m("M2")}, "first", "", true)
	r.callIn(rd, []RoundMember{m("M3"), m("M1")}, "second", "", true)
	r.callIn(rd, []RoundMember{m("M4")}, "third", "", false)
	var order []string
	for _, s := range rd.slots {
		order = append(order, s.id)
	}
	if !slices.Equal(order, []string{"M3", "M1", "M2", "M4"}) {
		t.Fatalf("order %v", order)
	}
	if rd.slots[1].note != "second" || rd.slots[3].ordered {
		t.Fatalf("slots %+v", rd.slots)
	}
	if !startable(rd, rd.slots[0]) || startable(rd, rd.slots[1]) || !startable(rd, rd.slots[3]) {
		t.Fatal("startable")
	}
	rd.slots[0].status = "speaking"
	if startable(rd, rd.slots[1]) {
		t.Fatal("M1 started while M3 speaks")
	}
	rd.slots[0].status = "posted"
	if !startable(rd, rd.slots[1]) || startable(rd, rd.slots[2]) {
		t.Fatal("after M3")
	}
}

// SEM-ROOM-005: the user's plain message while a round runs is logged at once and
// called in it; a message with an image, and what follows it, opens the next round.
func testRoomJoinsRound(t *testing.T) {
	h := newRoundsHarness(t, "admin", "A", "B")
	h.r.Relay("g", []Post{{Text: "@BotA plan"}})
	first := h.delivered(1)[0]
	h.r.Relay("g", []Post{{Text: "@BotB check too"}})
	if lines := h.store.lines("g"); len(lines) != 2 || lines[1] != "User|<nil>|@BotB check too" {
		t.Fatalf("lines %v", lines)
	}
	second := h.delivered(2)[1]
	if second.To != "B" {
		t.Fatalf("second %+v", second)
	}
	image := json.RawMessage(`{"attachmentId":"img-1"}`)
	h.r.Relay("g", []Post{{Text: "this one", Images: []json.RawMessage{image}}})
	h.r.Relay("g", []Post{{Text: "@BotB after the image"}})
	if lines := h.store.lines("g"); len(lines) != 2 {
		t.Fatalf("the image went into the running round: %v", lines)
	}
	h.answer(first.ExchangeID, "planned")
	h.answer(second.ExchangeID, "checked")
	third := h.delivered(3)[2]
	if third.To != "B" || len(third.Images) != 1 {
		t.Fatalf("next round %+v", third)
	}
	lines := h.store.lines("g")
	if !slices.Contains(lines, "User|<nil>|this one") || !slices.Contains(lines, "User|<nil>|@BotB after the image") {
		t.Fatalf("lines %v", lines)
	}
	if slices.Index(lines, "User|<nil>|this one") > slices.Index(lines, "User|<nil>|@BotB after the image") {
		t.Fatalf("order %v", lines)
	}
}

// --- engine-backed cases -----------------------------------------------------------------

type roomTeam struct {
	owners map[string]turns.Owner
	bots   map[string]turns.Bot
}

func (t roomTeam) Owner(id string) turns.Owner { return t.owners[id] }
func (t roomTeam) Bot(id string) (turns.Bot, bool) {
	b, ok := t.bots[id]
	return b, ok
}
func (t roomTeam) Bots() []turns.Bot {
	var out []turns.Bot
	for _, b := range t.bots {
		out = append(out, b)
	}
	return out
}
func (t roomTeam) FindBot(name string) (turns.Bot, bool) {
	for _, b := range t.bots {
		if b.Name == name {
			return b, true
		}
	}
	return turns.Bot{}, false
}
func (t roomTeam) SessionsOf(botID string) []string                                { return []string{sessionOf("g", botID)} }
func (t roomTeam) ConversationFor(context.Context, string, string) (string, error) { return "", nil }
func (t roomTeam) NewConversation(context.Context, string, string) (string, error) {
	return "", errors.New("no conversations")
}
func (t roomTeam) ChatOf(string) string                      { return "" }
func (t roomTeam) ReadOnly() bool                            { return false }
func (t roomTeam) RoomSession(roomID, botID string) string   { return sessionOf(roomID, botID) }
func (t roomTeam) BotState(string) turns.BotState            { return turns.BotState{} }
func (t roomTeam) SaveBotState(string, turns.BotState) error { return nil }
func (t roomTeam) MarkExchangeTurn(string, int64)            {}
func (t roomTeam) UnmarkExchangeTurn(string, int64)          {}
func (t roomTeam) LaterTarget(id string) string              { return id }
func (t roomTeam) PermissionPreset(string) string            { return "" }

type noModels struct{ calls atomic.Int64 }

func (m *noModels) Stream(context.Context, llm.Request) (llm.Stream, error) {
	m.calls.Add(1)
	return nil, errors.New("no model here")
}

type roomHooks struct {
	turns.NopHooks
	r *Rounds
}

func (h roomHooks) RoomWaiter(id string, text *string, f *turns.Failure) bool {
	return h.r.RoomWaiter(id, text, f)
}
func (h roomHooks) LateRoomReply(id string, info turns.Source, text string, shown bool, n int) {
	h.r.LateRoomReply(id, info, text, shown, n)
}
func (h roomHooks) LateRoomFailure(id string, info turns.Source, f turns.Failure) {
	h.r.LateRoomFailure(id, info, f)
}
func (h roomHooks) RoomStepText(id string, info turns.Source, text string, first bool) {
	h.r.RoomStepText(id, info, text, first)
}
func (h roomHooks) TouchRoomTurn(id string)                      { h.r.TouchRoomTurn(id) }
func (h roomHooks) WorkRoomTurn(id, tool string)                 { h.r.WorkRoomTurn(id, tool) }
func (h roomHooks) TouchRoomWaiter(id string)                    { h.r.TouchRoomWaiter(id) }
func (h roomHooks) FailRoomTurn(id string, f turns.Failure) bool { return h.r.FailRoomTurn(id, f) }
func (h roomHooks) CallsRoomMember(id string, info turns.Source, text string) bool {
	return h.r.CallsRoomMember(id, info, text)
}
func (h roomHooks) RoomResumed(roomID, botID string) { h.r.RoomResumed(roomID, botID) }
func (h roomHooks) HelperFailed(id, child, reason, helper, closing string) {
	h.r.HelperFailed(id, child, reason, helper, closing)
}

// routed sends room sessions to the relay step and others to a fixed reply.
type routed struct {
	r    *Rounds
	room map[string]string
}

func (x routed) Step(ctx context.Context, step *turns.Step) (turns.StepEnd, error) {
	if roomID := x.room[step.SessionID]; roomID != "" {
		return x.r.Step(ctx, step, roomID)
	}
	if err := step.AppendInput(ctx); err != nil {
		return 0, err
	}
	_, err := step.Append(ctx, session.Draft{Type: session.TypeAssistantMessage, SurfaceOp: session.Append, Data: map[string]any{
		"turn": step.Turn, "step": step.Number, "message": llm.Message{ID: fmt.Sprint(time.Now().UnixNano()), Role: llm.RoleAssistant,
			Content: []llm.Block{llm.Text("on it")}}}})
	return turns.StepCompleted, err
}

func engineHarness(t *testing.T) (*turns.Engine, *session.DB, *roomStore, *Rounds, *noModels) {
	home, err := store.OpenHome(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	db := session.NewStore(home)
	rs := newRoomStore()
	rs.members["A"] = RoundMember{ID: "A", Name: "BotA"}
	rs.rooms["g"] = RoundRoom{ID: "g", Name: "Group", Admin: "A", Mode: "admin", Members: []string{"A"}, Session: "room-g"}
	team := roomTeam{owners: map[string]turns.Owner{
		"room-g":            {Kind: turns.GroupRoom, RoomID: "g", RoomName: "Group"},
		sessionOf("g", "A"): {Kind: turns.GroupMember, BotID: "A", RoomID: "g", RoomName: "Group"},
	}, bots: map[string]turns.Bot{"A": {ID: "A", Name: "BotA"}}}
	rs.owners[sessionOf("g", "A")] = [2]string{"A", "g"}
	for id := range team.owners {
		if err := db.Create(t.Context(), session.Header{ID: id, Cwd: "/work"}); err != nil {
			t.Fatal(err)
		}
	}
	models := &noModels{}
	var engine *turns.Engine
	adapter := &engineAdapter{}
	rounds := NewRounds(RoundsConfig{Store: rs, Engine: adapter})
	engine = turns.New(turns.Config{Log: db, Team: team, Executor: routed{rounds, map[string]string{"room-g": "g"}}, Models: models,
		Hooks: roomHooks{r: rounds}})
	adapter.e = engine
	if err := engine.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rounds.Close(); engine.Close() })
	return engine, db, rs, rounds, models
}

type engineAdapter struct{ e *turns.Engine }

func (a *engineAdapter) Deliver(ctx context.Context, d turns.Delivery) (string, error) {
	return a.e.Deliver(ctx, d)
}
func (a *engineAdapter) Followup(ctx context.Context, id string, m turns.Message) error {
	return a.e.Followup(ctx, id, m)
}
func (a *engineAdapter) Busy(id string) bool                { return a.e.Running(id) || a.e.BackgroundWork(id) }
func (a *engineAdapter) StopRoomTurn(id, exchangeID string) { a.e.StopRoomTurn(id, exchangeID) }
func (a *engineAdapter) WaitsForApproval(string) bool       { return false }
func (a *engineAdapter) Cancel(ctx context.Context, id string, c turns.Cause, keep bool) error {
	return a.e.Cancel(ctx, id, c, keep)
}

func waitIdle(t *testing.T, e *turns.Engine, ids ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, id := range ids {
		if err := e.WaitIdle(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
}

// SEM-ROOM-006: the group's own session calls no model: a message to relay runs a
// synthesized group_relay; nothing to relay ends the turn at once.
func testRoomSessionNoModel(t *testing.T) {
	engine, db, rs, rounds, models := engineHarness(t)
	if err := engine.Prompt(t.Context(), turns.PromptRequest{SessionID: "room-g", Mode: turns.ModeQueue, Content: []llm.Block{llm.Text("hello group")}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(rs.lines("g"), "BotA|<nil>|on it") {
		if time.Now().After(deadline) {
			t.Fatalf("lines %v", rs.lines("g"))
		}
		time.Sleep(time.Millisecond)
	}
	waitIdle(t, engine, "room-g", sessionOf("g", "A"))
	for rounds.Active("g") {
		time.Sleep(time.Millisecond)
	}
	events, err := db.Read(t.Context(), "room-g", 0)
	if err != nil {
		t.Fatal(err)
	}
	var calls, results []string
	for _, event := range events {
		switch event.Type {
		case session.TypeToolCall:
			var data struct{ Name string }
			_ = json.Unmarshal(event.Data, &data)
			calls = append(calls, data.Name)
		case session.TypeToolResult:
			var data struct {
				Message struct{ Content []llm.Block }
			}
			_ = json.Unmarshal(event.Data, &data)
			results = append(results, data.Message.Content[0].Text)
		}
	}
	if !slices.Equal(calls, []string{"group_relay"}) || len(results) != 1 || !strings.HasPrefix(results[0], `{"anchor":"`) {
		t.Fatalf("calls %v results %v", calls, results)
	}
	if models.calls.Load() != 0 {
		t.Fatalf("%d model calls", models.calls.Load())
	}
	// Input that opens no relay ends the turn without one.
	notice := turns.Message{ID: "n1", Role: llm.RoleUser, Content: []llm.Block{llm.Text("runtime facts")}, Source: json.RawMessage(`{"kind":"runtime-context"}`)}
	if err := engine.Followup(t.Context(), "room-g", notice); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, engine, "room-g")
	events, _ = db.Read(t.Context(), "room-g", 0)
	var last []string
	for _, event := range events[len(events)-5:] {
		last = append(last, event.Type)
	}
	if last[len(last)-1] != session.TypeTurnEnd || slices.Contains(last, session.TypeToolCall) || models.calls.Load() != 0 {
		t.Fatalf("last events %v", last)
	}
}

// SEM-SUB-005: a member's helper that ended in error leaves one row in the group,
// however its ending is told; one the user stopped leaves none.
func testHelperFailedRow(t *testing.T) {
	engine, _, rs, _, _ := engineHarness(t)
	member := sessionOf("g", "A")
	n := 0
	notice := func(child, reason string) turns.Message {
		n++
		return turns.Message{ID: fmt.Sprint(child, reason, n), Role: llm.RoleUser, Content: []llm.Block{llm.Text("Background subagent " + child + " failed before it finished."),
			llm.Text("Its closing message:"), llm.Text("half the build")},
			Source: json.RawMessage(`{"kind":"subagent-settled","senderSessionId":"` + child + `","stopReason":"` + reason + `"}`)}
	}
	engine.SubagentStarted("child-1", member)
	if err := engine.SubagentSettledNotice(t.Context(), member, notice("child-1", "error"), false); err != nil {
		t.Fatal(err)
	}
	if err := engine.SubagentSettledNotice(t.Context(), member, notice("child-1", "error"), false); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, engine, member)
	rows := 0
	for _, line := range rs.records("g") {
		if line["reason"] == "helper-failed" {
			rows++
			if !strings.Contains(str(line["detail"]), "subagent ended (error): half the build") {
				t.Fatalf("row %v", line)
			}
		}
	}
	if rows != 1 {
		t.Fatalf("%d rows: %v", rows, rs.records("g"))
	}
	engine.SubagentStarted("child-2", member)
	engine.StopRoomTurn(member, "nothing")
	if err := engine.SubagentSettledNotice(t.Context(), member, notice("child-2", "aborted"), false); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, engine, member)
	rows = 0
	for _, line := range rs.records("g") {
		if line["reason"] == "helper-failed" {
			rows++
		}
	}
	if rows != 1 {
		t.Fatalf("a stopped helper left a row: %v", rs.records("g"))
	}
}
