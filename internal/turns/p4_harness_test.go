package turns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

// --- durable store ------------------------------------------------------------------

// memStore keeps the durable fields in memory; fail refuses a save.
type memStore struct {
	mu     sync.Mutex
	fields map[string]map[string]json.RawMessage
	order  map[string][]string
	fail   func(changes []StoreChange) error
	saves  int
}

func newMemStore() *memStore {
	return &memStore{fields: map[string]map[string]json.RawMessage{}, order: map[string][]string{}}
}

func (s *memStore) Load(_ context.Context, field string) ([]StoredRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []StoredRow
	for _, id := range s.order[field] {
		if raw, ok := s.fields[field][id]; ok {
			out = append(out, StoredRow{ID: id, Data: raw})
		}
	}
	return out, nil
}

func (s *memStore) Save(_ context.Context, changes []StoreChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		if err := s.fail(changes); err != nil {
			return err
		}
	}
	s.saves++
	for _, c := range changes {
		if s.fields[c.Field] == nil {
			s.fields[c.Field] = map[string]json.RawMessage{}
		}
		if c.Data == nil {
			delete(s.fields[c.Field], c.ID)
			s.order[c.Field] = slices.DeleteFunc(s.order[c.Field], func(id string) bool { return id == c.ID })
			continue
		}
		if _, ok := s.fields[c.Field][c.ID]; !ok {
			s.order[c.Field] = append(s.order[c.Field], c.ID)
		}
		s.fields[c.Field][c.ID] = c.Data
	}
	return nil
}

func (s *memStore) put(field, id string, value any) {
	raw, _ := json.Marshal(value)
	_ = s.Save(context.Background(), []StoreChange{{Field: field, ID: id, Data: raw}})
}

func (s *memStore) get(field, id string, dest any) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := s.fields[field][id]
	if ok {
		_ = json.Unmarshal(raw, dest)
	}
	return ok
}

func (s *memStore) failing(field string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = func(changes []StoreChange) error {
		for _, c := range changes {
			if c.Field == field {
				return errors.New("state.json could not be written")
			}
		}
		return nil
	}
}

func (s *memStore) healthy() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = nil
}

// --- conversations ------------------------------------------------------------------

// convTeam adds a Bot's conversations to the fake team: its chat, and background
// conversations opened for Bot messages.
type convTeam struct {
	*fakeTeam
	db      *session.DB
	clock   *fakeClock
	cmu     sync.Mutex
	extra   map[string][]string // background conversations per Bot
	n       int
	members map[string][]string
	admins  map[string]string
}

func (c *convTeam) Conversations(botID string) []Conversation {
	c.cmu.Lock()
	defer c.cmu.Unlock()
	chat := c.ChatOf(botID)
	var out []Conversation
	if chat != "" {
		out = append(out, Conversation{ID: chat, SessionID: chat, Parts: []string{chat}, Current: true})
	}
	extra := c.extra[botID]
	for i := len(extra) - 1; i >= 0; i-- {
		out = append(out, Conversation{ID: extra[i], SessionID: extra[i], Parts: []string{extra[i]}, Background: true})
	}
	return out
}

func (c *convTeam) ConversationHead(botID, part string) string {
	for _, conv := range c.Conversations(botID) {
		if slices.Contains(conv.Parts, part) {
			return conv.SessionID
		}
	}
	return ""
}

func (c *convTeam) OpenConversation(_ context.Context, botID, part string) (string, error) {
	return c.ConversationHead(botID, part), nil
}

func (c *convTeam) NewBackgroundConversation(ctx context.Context, botID, _ string) (string, error) {
	c.cmu.Lock()
	c.n++
	id := fmt.Sprintf("conv-%s-%d", botID, c.n)
	c.extra[botID] = append(c.extra[botID], id)
	c.cmu.Unlock()
	if err := c.db.Create(ctx, session.Header{ID: id, CreatedAt: c.clock.millis(), Cwd: "/work"}); err != nil {
		return "", err
	}
	c.setOwner(id, Owner{Kind: PrivateChat, BotID: botID, Background: true})
	return id, nil
}

func (c *convTeam) PartTalked(ctx context.Context, id string) bool {
	events, err := c.db.Read(ctx, id, 0)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(events, func(e session.Event) bool {
		return e.Type == session.TypeUserMessage || e.Type == session.TypeAssistantMessage
	})
}

func (c *convTeam) RoomMembers(roomID string) []string {
	c.cmu.Lock()
	defer c.cmu.Unlock()
	return slices.Clone(c.members[roomID])
}

func (c *convTeam) IsAdminOf(roomID, botID string) bool {
	c.cmu.Lock()
	defer c.cmu.Unlock()
	return c.admins[roomID] == botID
}

func (c *convTeam) RoomName(roomID string) string { return "Room " + roomID }

func (c *convTeam) RoomExists(roomID string) bool {
	c.cmu.Lock()
	defer c.cmu.Unlock()
	_, ok := c.members[roomID]
	return ok
}

// --- hooks: P4 -----------------------------------------------------------------------

func (h *fakeHooks) AttachLong(text, name string) (LongText, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.long {
		return LongText{}, false
	}
	h.calls = append(h.calls, "AttachLong "+name)
	return LongText{Text: headOf(text, 2000), Files: []json.RawMessage{json.RawMessage(`{"attachmentId":"file-1","name":"` + name + `"}`)}, Length: utf16Len(text)}, true
}

func (h *fakeHooks) RoomWaiter(exchangeID string, text *string, failure *Failure) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	reply := "<nil>"
	if text != nil {
		reply = *text
	}
	if failure != nil {
		reply = "failure " + failure.Code
	}
	h.calls = append(h.calls, "RoomWaiter "+exchangeID+" "+reply)
	return h.waiters[exchangeID]
}

func (h *fakeHooks) RoomStepText(id string, info Source, text string, first bool) {
	h.record("RoomStepText %s %s %s %v", id, info.ExchangeID, text, first)
}

func (h *fakeHooks) TouchRoomTurn(id string)           { h.record("TouchRoomTurn %s", id) }
func (h *fakeHooks) WorkRoomTurn(id, tool string)      { h.record("WorkRoomTurn %s %s", id, tool) }
func (h *fakeHooks) TouchRoomWaiter(exchangeID string) { h.record("TouchRoomWaiter %s", exchangeID) }
func (h *fakeHooks) FailRoomTurn(string, Failure) bool { return false }
func (h *fakeHooks) RoomResumed(roomID, botID string)  { h.record("RoomResumed %s %s", roomID, botID) }
func (h *fakeHooks) HelperFailed(id, child, reason, helper, closing string) {
	h.record("HelperFailed %s %s %s", id, child, reason)
}
func (h *fakeHooks) CallsRoomMember(string, Source, string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.callsPeer
}

func (h *fakeHooks) FinishRecoveredInbox(string, string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.finishErr
}

var _ RoomHooks = (*fakeHooks)(nil)

// --- harness: P4 ----------------------------------------------------------------------

// newInboxHarness is a harness whose engine runs the Bot inbox over a memory
// store, with conversations and streamed model calls.
func newInboxHarness(t *testing.T) (*harness, *memStore, *convTeam) {
	t.Helper()
	h := newHarness(t)
	store := newMemStore()
	h.store = store
	h.results = t.TempDir()
	team := &convTeam{fakeTeam: h.team, db: h.db, clock: h.clock, extra: map[string][]string{}, members: map[string][]string{}, admins: map[string]string{}}
	h.exec.fallback = streamSay("ok")
	h.models.routes["fake/m"] = func(context.Context) *fakeStream { return &fakeStream{chunks: textChunks("ok")} }
	h.restartWith(team)
	return h, store, team
}

// restartWith restarts the engine over a team that adds conversations.
func (h *harness) restartWith(team Team) {
	h.p4team = team
	h.restart()
}

// pump runs the inbox timers that are due now, until none is left.
func (h *harness) pump() {
	h.t.Helper()
	for range 50 {
		if h.timers.fire(0) == 0 {
			return
		}
	}
}

// later advances the clock and fires the timers of that delay.
func (h *harness) later(d time.Duration) {
	h.clock.advance(d.Milliseconds())
	h.timers.fire(d)
	h.pump()
}

// modelInput is the input a step sends a model: every user message in the log.
func modelInput(ctx context.Context, step *Step) []llm.Message {
	events, _ := step.e.cfg.Log.Read(ctx, step.SessionID, 0)
	var out []llm.Message
	for _, event := range events {
		if event.Type == session.TypeUserMessage {
			out = append(out, userMessageOf(event))
		}
	}
	return out
}

// streamSay is a step that calls the model through Step.Stream, reads the whole
// stream and answers with text.
func streamSay(text string) stepFunc {
	return func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		stream, err := step.Stream(ctx, llm.Request{Provider: "fake", Model: "m", Messages: modelInput(ctx, step)})
		if err != nil {
			return 0, err
		}
		for {
			_, err := stream.Recv()
			if err != nil {
				break
			}
		}
		_ = stream.Close()
		if _, err := step.Append(ctx, header(step), assistant(step, llm.Text(text))); err != nil {
			return 0, err
		}
		return StepCompleted, nil
	}
}

// streamThen streams, then runs then (still inside the step).
func streamThen(then func(ctx context.Context, step *Step), text string) stepFunc {
	return func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		stream, err := step.Stream(ctx, llm.Request{Provider: "fake", Model: "m", Messages: modelInput(ctx, step)})
		if err != nil {
			return 0, err
		}
		for {
			if _, err := stream.Recv(); err != nil {
				break
			}
		}
		_ = stream.Close()
		then(ctx, step)
		if _, err := step.Append(ctx, header(step), assistant(step, llm.Text(text))); err != nil {
			return 0, err
		}
		return StepCompleted, nil
	}
}

func (h *harness) rows() []InboxRow { return h.e.InboxRows() }

func (h *harness) rowOf(id string) InboxRow {
	h.t.Helper()
	for _, row := range h.rows() {
		if row.ID == id {
			return row
		}
	}
	h.t.Fatalf("no inbox row %s", id)
	return InboxRow{}
}

func (h *harness) messageBot(from string, args MessageBotArgs) (string, error) {
	return h.e.MessageBot(h.t.Context(), from, args)
}

// relayTexts lists the text of each relay a session read.
func relayTexts(events []session.Event) []string {
	var out []string
	for _, r := range relays(events, "") {
		out = append(out, r.text)
	}
	return out
}

func (h *harness) works() map[string]Work { return h.e.Works() }

func sortedIDs[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
