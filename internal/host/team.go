package host

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// team is turns.Team over the stored team state. The engine calls it with its
// lock held: it reads and saves the team, never calls the engine.
type teamView struct{ r *Runtime }

var _ turns.Team = teamView{}

func (t teamView) Owner(sessionID string) turns.Owner {
	var owner turns.Owner
	t.r.read(func(st *teamState) { owner = st.idx.owners[sessionID] })
	return owner
}

func botOf(st *teamState, bot object) turns.Bot {
	id := str(bot["id"])
	out := turns.Bot{
		ID: id, Name: str(bot["name"]), Main: st.isMain(id), Private: yes(bot["private"]),
		Permission: str(bot["permission"]), Model: firstString(bot["model"], bot["appliedModel"]),
		Kickoff: bot["kickoff"] != nil && bot["kickoff"] != false,
	}
	if profile, ok := bot["accountProfileId"]; ok && profile != nil {
		out.Sandboxed = true
	}
	if raw, ok := bot["failover"]; ok && raw != nil {
		var policy turns.FailoverPolicy
		if json.Unmarshal(mustJSON(raw), &policy) == nil {
			out.Failover = &policy
		}
	}
	return out
}

func (t teamView) Bot(id string) (turns.Bot, bool) {
	var out turns.Bot
	var ok bool
	t.r.read(func(st *teamState) {
		if bot := st.bot(id); bot != nil {
			out, ok = botOf(st, bot), true
		}
	})
	return out, ok
}

func (t teamView) Bots() []turns.Bot {
	var out []turns.Bot
	t.r.read(func(st *teamState) {
		for _, bot := range st.all("bots") {
			out = append(out, botOf(st, bot))
		}
	})
	return out
}

func (t teamView) FindBot(name string) (turns.Bot, bool) {
	for _, bot := range t.Bots() {
		if bot.Name == name {
			return bot, true
		}
	}
	return turns.Bot{}, false
}

func (t teamView) ChatOf(botID string) string {
	var part string
	t.r.read(func(st *teamState) {
		if bot := st.bot(botID); bot != nil {
			part = currentPart(bot)
		}
	})
	return part
}

func (t teamView) SessionsOf(botID string) []string {
	var out []string
	t.r.read(func(st *teamState) {
		bot := st.bot(botID)
		if bot == nil {
			return
		}
		out = append(out, currentPart(bot))
		for _, open := range objects(bot["openParts"]) {
			if part := str(open["sessionId"]); part != "" {
				out = append(out, part)
			}
		}
		for _, room := range st.all("rooms") {
			if part := str(obj(room["sessions"])[botID]); part != "" {
				out = append(out, part)
			}
		}
	})
	return out
}

func (t teamView) RoomSession(roomID, botID string) string {
	var part string
	t.r.read(func(st *teamState) { part = str(obj(st.room(roomID)["sessions"])[botID]) })
	return part
}

// ConversationFor is botConversationForPart: a live part of the Bot's own chat
// is itself, an earlier part goes on in its thread's current part, anything else
// is the Bot's current chat.
func (t teamView) ConversationFor(_ context.Context, botID, part string) (string, error) {
	var out string
	t.r.read(func(st *teamState) {
		bot := st.bot(botID)
		if bot == nil {
			return
		}
		out = currentPart(bot)
		if part == "" {
			return
		}
		if place, ok := st.idx.places[part]; ok && place.BotID == botID && place.RoomID == "" {
			out = part
			return
		}
		if place, ok := st.idx.past[part]; ok && place.BotID == botID && place.RoomID == "" {
			if current := st.threadCurrent(part); current != "" {
				out = current
			}
		}
	})
	return out, nil
}

// LaterTarget is laterTarget: a live session itself, else the part that
// succeeded an earlier one, else nothing.
func (t teamView) LaterTarget(sessionID string) string {
	var out string
	t.r.read(func(st *teamState) {
		if _, ok := st.idx.places[sessionID]; ok {
			out = sessionID
			return
		}
		place, ok := st.idx.past[sessionID]
		if !ok {
			return
		}
		if place.RoomID == "" {
			out = st.threadCurrent(sessionID)
			return
		}
		if place.BotID != "" {
			out = str(obj(st.room(place.RoomID)["sessions"])[place.BotID])
		}
	})
	return out
}

// NewConversation opens a fresh foreground conversation of a Bot; the one it
// had goes on in the background.
// The new conversation opens beside the Bot's own chat, as a background one
// (parts.js newBotConversation): the Bot's foreground chat stays where it is.
func (t teamView) NewConversation(ctx context.Context, botID, title string) (string, error) {
	p := parts(t)
	fresh, err := p.Create(ctx, agent.Place{BotID: botID}, title)
	if err != nil {
		return "", err
	}
	now := t.r.now()
	return fresh, t.r.registerPart(ctx, fresh, func(st *teamState) error {
		bot := st.bot(botID)
		if bot == nil {
			return errors.New("unknown Bot")
		}
		bot["openParts"] = append(listOf(bot["openParts"]), object{"sessionId": fresh, "segments": []any{}, "startedAt": now, "threadStartedAt": now})
		st.touchEntity("bots", botID)
		return nil
	})
}

func (t teamView) PermissionPreset(sessionID string) string {
	var preset string
	t.r.read(func(st *teamState) {
		owner := st.idx.owners[sessionID]
		if owner.RoomID != "" {
			preset = str(st.room(owner.RoomID)["permission"])
		}
		if preset == "" && owner.BotID != "" {
			preset = str(st.bot(owner.BotID)["permission"])
		}
	})
	if preset == "" {
		preset = t.r.defaultPreset()
	}
	return preset
}

func (teamView) ReadOnly() bool { return false }

func (t teamView) BotState(botID string) turns.BotState {
	var state turns.BotState
	t.r.read(func(st *teamState) {
		bot := st.bot(botID)
		if bot == nil {
			return
		}
		view := object{}
		for _, key := range []string{"failures", "blocked", "failoverHistory"} {
			if value, ok := bot[key]; ok {
				view[key] = value
			}
		}
		_ = json.Unmarshal(mustJSON(view), &state)
	})
	return state
}

func (t teamView) SaveBotState(botID string, state turns.BotState) error {
	var fields object
	if err := decode(mustJSON(state), &fields); err != nil {
		return err
	}
	return t.r.change(t.r.ctx, func(st *teamState) error {
		bot := st.bot(botID)
		if bot == nil {
			return nil
		}
		for _, key := range []string{"failures", "blocked", "failoverHistory"} {
			value, present := fields[key]
			if !present {
				if _, had := bot[key]; !had {
					continue
				}
				delete(bot, key)
			} else {
				bot[key] = value
			}
			st.touchEntity("bots", botID)
		}
		return nil
	})
}

func (t teamView) MarkExchangeTurn(sessionID string, turn int64) {
	_ = t.r.change(t.r.ctx, func(st *teamState) error {
		turnsOf := st.objectField("exchangeTurns")
		list, _ := turnsOf[sessionID].([]any)
		for _, value := range list {
			if n, ok := integer(value); ok && n == turn {
				return nil
			}
		}
		turnsOf[sessionID] = append(list, json.Number(formatRevision(turn)))
		st.touch("exchangeTurns")
		return nil
	})
}

func (t teamView) UnmarkExchangeTurn(sessionID string, turn int64) {
	_ = t.r.change(t.r.ctx, func(st *teamState) error {
		turnsOf := st.objectField("exchangeTurns")
		list, _ := turnsOf[sessionID].([]any)
		kept := slices.DeleteFunc(slices.Clone(list), func(value any) bool {
			n, ok := integer(value)
			return ok && n == turn
		})
		if len(kept) == len(list) {
			return nil
		}
		if len(kept) == 0 {
			delete(turnsOf, sessionID)
		} else {
			turnsOf[sessionID] = kept
		}
		st.touch("exchangeTurns")
		return nil
	})
}

// restoreUserTurnVisibility shows again a user's follow-up turn an older host
// left hidden as an exchange turn (core/turns.js restoreUserTurnVisibility): a
// turn a steer of the user started after another Bot's request was cut, whose
// first input is the user's. Only a Bot's own chat parts are checked.
func (r *Runtime) restoreUserTurnVisibility(ctx context.Context, sessionID string) {
	if sessionID == "" || (teamView{r}).ReadOnly() {
		return
	}
	hidden := map[int64]bool{}
	private := false
	r.read(func(st *teamState) {
		owner := st.idx.owners[sessionID]
		private = owner.Kind == turns.PrivateChat || (owner.Kind == turns.PastPart && owner.BotID != "" && owner.RoomID == "")
		for _, value := range listOf(obj(st.fields["exchangeTurns"])[sessionID]) {
			if n, ok := integer(value); ok {
				hidden[n] = true
			}
		}
	})
	if !private || len(hidden) == 0 {
		return
	}
	events, err := r.db.Read(ctx, sessionID, 0)
	if err != nil {
		return
	}
	restored := hiddenUserFollowups(events, hidden)
	if len(restored) == 0 {
		return
	}
	_ = r.change(ctx, func(st *teamState) error {
		turnsOf := st.objectField("exchangeTurns")
		list, _ := turnsOf[sessionID].([]any)
		kept := slices.DeleteFunc(slices.Clone(list), func(value any) bool {
			n, ok := integer(value)
			return ok && restored[n]
		})
		if len(kept) == len(list) {
			return nil
		}
		if len(kept) == 0 {
			delete(turnsOf, sessionID)
		} else {
			turnsOf[sessionID] = kept
		}
		st.touch("exchangeTurns")
		return nil
	})
}

// hiddenUserFollowups are the hidden turns a steer cut started whose first input
// is the user's (core/turns.js hiddenUserFollowups).
func hiddenUserFollowups(events []session.Event, hidden map[int64]bool) map[int64]bool {
	restored := map[int64]bool{}
	steered := false
	var candidate *int64
	for _, event := range events {
		switch event.Type {
		case session.TypeTurnEnd:
			var data struct {
				Reason turns.EndReason `json:"reason"`
			}
			_ = json.Unmarshal(event.Data, &data)
			outcome, _ := turns.OutcomeOf(data.Reason)
			steered, candidate = outcome.Cause == "steered", nil
		case session.TypeTurnStart:
			candidate = nil
			if turn, ok := turnOf(event); ok && steered && hidden[turn] {
				candidate = &turn
			}
			steered = false
		default:
			if candidate == nil {
				continue
			}
			kind := ""
			if event.Type == session.TypeUserMessage {
				var data struct {
					Source struct {
						Kind string `json:"kind"`
					} `json:"source"`
				}
				_ = json.Unmarshal(event.Data, &data)
				kind = data.Source.Kind
			}
			if kind == turns.KindUser {
				restored[*candidate] = true
			}
			if kind == turns.KindUser || kind == turns.KindBot || kind == turns.KindQuestionReply || kind == turns.KindSchedule ||
				event.Type == session.TypeAssistantMessage || event.Type == session.TypeAssistantAttempt {
				candidate = nil
			}
		}
	}
	return restored
}

// hooks are the engine's side effects the host owns: cards, the group rounds
// (groups.go delegates them to team.Rounds), long messages as files. The
// execution history waits for a later step and answers as a team without one
// (turns.NopHooks).
type hooks struct {
	turns.NopHooks
	r *Runtime
}

var _ turns.Hooks = hooks{}

// CloseCards closes the question and view cards a user message answers
// (core/turns.js closeAnsweredCards).
func (h hooks) CloseCards(sessionID string) {
	_ = h.r.change(h.r.ctx, func(st *teamState) error {
		for _, field := range []string{"questions", "views"} {
			cards := obj(st.fields[field])
			if card := obj(cards[sessionID]); card != nil {
				closed := st.objectField("closedCards")
				entry := object{"kind": strings.TrimSuffix(field, "s"), "outcome": "replied", "at": h.r.now()}
				if id := str(card["id"]); id != "" {
					entry["id"] = id
				}
				if field == "views" {
					closeComponentView(st, sessionID, card, "replied")
				} else {
					closed[sessionID] = entry
				}
				delete(cards, sessionID)
				st.touch(field)
				st.touch("closedCards")
			}
		}
		return nil
	})
}

func (h hooks) WaitsForApproval(sessionID string) bool { return h.r.toolApprovals.Waits(sessionID) }

// PauseBotGoalForStop pauses the active goal of a chat the user stopped
// (bot-goals.js pauseForStop). The engine's lock is held: the change runs after.
func (h hooks) PauseBotGoalForStop(sessionID string) { go h.r.goals.pauseForStop(sessionID) }

// NoteCutOffTurn passes each ended turn to the custodian's cutoff count.
func (h hooks) NoteCutOffTurn(sessionID string, withoutText, premature bool) {
	h.r.loop.NoteCutOffTurn(sessionID, withoutText, premature)
}
