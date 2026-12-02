package host

// A Bot's own conversations (core/threads.js) as Bot-to-Bot routing and the
// session switcher use them: the current thread is bot.sessionId with its earlier
// parts in bot.segments; a thread that goes on in the background keeps its own in
// bot.openParts. A part that ends a conversation (a New session, a switch) closes
// it; the parts after it start the next one. A conversation is named by its first
// part and goes on in its head.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

var _ turns.Conversations = teamView{}

func endsConversation(segment object) bool {
	return yes(segment["manual"]) || yes(segment["cut"]) || str(segment["fallback"]) == "manual"
}

// ownConversations lists a Bot's conversations: the open ones first, then the
// archived ones, latest ended first.
func ownConversations(bot object) []turns.Conversation {
	if bot == nil {
		return nil
	}
	var open, archived []turns.Conversation
	threads := []object{bot}
	opens := objects(bot["openParts"])
	for i := len(opens) - 1; i >= 0; i-- {
		threads = append(threads, opens[i])
	}
	for i, thread := range threads {
		var parts []string
		for _, segment := range objects(thread["segments"]) {
			id := str(segment["sessionId"])
			parts = append(parts, id)
			if !endsConversation(segment) {
				continue
			}
			ended, _ := integer(segment["endedAt"])
			archived = append(archived, turns.Conversation{ID: parts[0], SessionID: id, Parts: parts, EndedAt: max(ended, 1)})
			parts = nil
		}
		head := str(thread["sessionId"])
		if i == 0 {
			head = currentPart(bot)
		}
		parts = append(parts, head)
		open = append(open, turns.Conversation{ID: parts[0], SessionID: head, Parts: parts, Current: i == 0, Background: i > 0})
	}
	slices.SortStableFunc(archived, func(a, b turns.Conversation) int { return int(b.EndedAt - a.EndedAt) })
	return append(open, archived...)
}

// botThread finds the live thread a part heads: -1 for the current one, the open
// part's index for a background one.
func botThread(bot object, part string) (int, bool) {
	if part == "" || bot == nil {
		return 0, false
	}
	if currentPart(bot) == part {
		return -1, true
	}
	for i, open := range objects(bot["openParts"]) {
		if str(open["sessionId"]) == part {
			return i, true
		}
	}
	return 0, false
}

type earlier struct {
	thread int // -1 current
	at     int
}

func (e earlier) segments(bot object) []any {
	if e.thread < 0 {
		return listOf(bot["segments"])
	}
	return listOf(obj(listOf(bot["openParts"])[e.thread])["segments"])
}

// earlierPlace is where an earlier part sits in a thread's chain.
func earlierPlace(bot object, part string) (earlier, bool) {
	for i, segment := range objects(bot["segments"]) {
		if str(segment["sessionId"]) == part {
			return earlier{-1, i}, true
		}
	}
	for t, open := range objects(bot["openParts"]) {
		for i, segment := range objects(open["segments"]) {
			if str(segment["sessionId"]) == part {
				return earlier{t, i}, true
			}
		}
	}
	return earlier{}, false
}

// conversationHead is the part a conversation goes on in, for any of its parts.
func conversationHead(bot object, part string) string {
	if part == "" || bot == nil {
		return ""
	}
	if _, ok := botThread(bot, part); ok {
		return part
	}
	place, ok := earlierPlace(bot, part)
	if !ok {
		return ""
	}
	segments := objects(place.segments(bot))
	for _, segment := range segments[place.at:] {
		if endsConversation(segment) {
			return str(segment["sessionId"])
		}
	}
	if place.thread < 0 {
		return currentPart(bot)
	}
	return str(objects(bot["openParts"])[place.thread]["sessionId"])
}

// takeConversation takes a whole archived conversation, whose head ends it at
// place, out of its chain; it returns the parts before its head.
func takeConversation(bot object, place earlier) []any {
	segments := place.segments(bot)
	floor := 0
	for i := place.at - 1; i >= 0; i-- {
		if endsConversation(obj(segments[i])) {
			floor = i + 1
			break
		}
	}
	taken := slices.Clone(segments[floor : place.at+1])
	rest := slices.Concat(segments[:floor], segments[place.at+1:])
	if place.thread < 0 {
		if len(rest) == 0 {
			delete(bot, "segments")
		} else {
			bot["segments"] = rest
		}
	} else {
		open := obj(listOf(bot["openParts"])[place.thread])
		open["segments"] = rest
	}
	return taken[:len(taken)-1]
}

func archivedPlace(bot object, head string) (earlier, bool) {
	place, ok := earlierPlace(bot, head)
	if !ok || !endsConversation(obj(place.segments(bot)[place.at])) {
		return earlier{}, false
	}
	return place, true
}

func (t teamView) Conversations(botID string) []turns.Conversation {
	var out []turns.Conversation
	t.r.read(func(st *teamState) { out = ownConversations(st.bot(botID)) })
	return out
}

func (t teamView) ConversationHead(botID, part string) string {
	var out string
	t.r.read(func(st *teamState) { out = conversationHead(st.bot(botID), part) })
	return out
}

// OpenConversation reopens an archived conversation beside the current one.
func (t teamView) OpenConversation(ctx context.Context, botID, part string) (string, error) {
	r := t.r
	var head string
	var preset string
	reopened := false
	err := r.change(ctx, func(st *teamState) error {
		bot := st.bot(botID)
		head = conversationHead(bot, part)
		if head == "" {
			return nil
		}
		if _, live := botThread(bot, head); live {
			return nil
		}
		place, ok := archivedPlace(bot, head)
		if !ok {
			return nil
		}
		taken := takeConversation(bot, place)
		open := object{"sessionId": head, "segments": taken, "startedAt": r.now()}
		bot["openParts"] = append(listOf(bot["openParts"]), open)
		st.touchEntity("bots", botID)
		reopened = true
		preset = str(bot["permission"])
		return nil
	}, func(tx *store.WriteTx) error {
		return r.applySessionPreset(ctx, tx, head, preset)
	})
	if err != nil {
		return "", err
	}
	if reopened {
		_, _ = r.home.Main.ExecContext(ctx, "UPDATE sessions SET archived = 0 WHERE id = ?", head)
	}
	return head, nil
}

// NewBackgroundConversation opens a fresh conversation beside the Bot's current one.
func (t teamView) NewBackgroundConversation(ctx context.Context, botID, title string) (string, error) {
	r := t.r
	var known bool
	r.read(func(st *teamState) { known = st.bot(botID) != nil })
	if !known {
		return "", errors.New("the receiving Bot no longer exists")
	}
	id := "session-" + r.cfg.NewID()
	dir := r.workDir(placeOfBot(botID))
	if err := r.db.Create(ctx, session.Header{ID: id, Cwd: dir, CreatedAt: r.now()}); err != nil {
		return "", err
	}
	err := r.registerPart(ctx, id, func(st *teamState) error {
		bot := st.bot(botID)
		if bot == nil {
			return errors.New("the receiving Bot no longer exists")
		}
		now := r.now()
		bot["openParts"] = append(listOf(bot["openParts"]), object{"sessionId": id, "segments": []any{}, "startedAt": now, "threadStartedAt": now})
		st.touchEntity("bots", botID)
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// PartTalked reports a part with any talk (parts.js partTalked).
func (t teamView) PartTalked(ctx context.Context, sessionID string) bool {
	events, err := t.r.db.Read(ctx, sessionID, 0)
	if err != nil {
		return !errors.Is(err, session.ErrNotFound)
	}
	return slices.ContainsFunc(events, func(e session.Event) bool {
		if e.Type != session.TypeUserMessage {
			return false
		}
		var input messageEvent
		_ = json.Unmarshal(e.Data, &input)
		source := decodeSourceOf(llm.Message{Source: input.Source})
		switch source.Kind {
		case "", turns.KindUser, turns.KindQuestionReply:
			return true
		case turns.KindBot:
			return !source.Handoff && source.Role != "kickoff"
		default:
			return false
		}
	})
}

func (t teamView) RoomName(roomID string) string {
	var name string
	t.r.read(func(st *teamState) { name = str(st.room(roomID)["name"]) })
	return name
}

func (t teamView) RoomExists(roomID string) bool {
	var ok bool
	t.r.read(func(st *teamState) { ok = st.room(roomID) != nil })
	return ok
}

func (t teamView) RoomMembers(roomID string) []string {
	var out []string
	t.r.read(func(st *teamState) { out = strs(st.room(roomID)["members"]) })
	return out
}

func (t teamView) IsAdminOf(roomID, botID string) bool {
	var ok bool
	t.r.read(func(st *teamState) { ok = botID != "" && str(st.room(roomID)["admin"]) == botID })
	return ok
}

// openPart opens one of a Bot's conversations by any of its parts (parts.js
// selectPart): false when it is the one on screen already.
func (r *Runtime) openPart(ctx context.Context, botID, part string) (bool, error) {
	var current, head string
	r.read(func(st *teamState) {
		bot := st.bot(botID)
		current = currentPart(bot)
		head = conversationHead(bot, part)
	})
	if current == "" {
		return false, refusal{"bot/not-found", "Unknown Bot"}
	}
	if head == "" {
		return false, refusal{"bot/not-found", "Unknown part"}
	}
	if head == current {
		return false, nil
	}
	busy := r.engine.Running(current) || r.engine.BackgroundWork(current)
	archiveCurrent := false
	var preset string
	err := r.change(ctx, func(st *teamState) error {
		bot := st.bot(botID)
		if currentPart(bot) != current || conversationHead(bot, part) != head {
			return refusal{"bot/busy", "Another session became current meanwhile; open this one again"}
		}
		if i, live := botThread(bot, head); live && i >= 0 {
			r.windowPolicy.revoke(botID)
			opens := listOf(bot["openParts"])
			target := obj(opens[i])
			opens = slices.Delete(opens, i, i+1)
			mine := object{"sessionId": current, "segments": listOf(bot["segments"])}
			if at, ok := bot["threadStartedAt"]; ok {
				mine["threadStartedAt"] = at
			}
			bot["openParts"] = append(opens, mine)
			bot["sessionId"] = head
			bot["segments"] = listOf(target["segments"])
			if at, ok := target["threadStartedAt"]; ok {
				bot["threadStartedAt"] = at
			} else {
				delete(bot, "threadStartedAt")
			}
			st.touchEntity("bots", botID)
			return nil
		}
		place, ok := archivedPlace(bot, head)
		if !ok {
			return refusal{"bot/not-found", "Unknown part"}
		}
		r.windowPolicy.revoke(botID)
		taken := takeConversation(bot, place)
		now := r.now()
		if busy {
			mine := object{"sessionId": current, "segments": listOf(bot["segments"]), "startedAt": now}
			if at, ok := bot["threadStartedAt"]; ok {
				mine["threadStartedAt"] = at
			}
			bot["openParts"] = append(listOf(bot["openParts"]), mine)
			bot["segments"] = taken
		} else {
			bot["segments"] = append(append(listOf(bot["segments"]), object{"sessionId": current, "endedAt": now, "cut": true}), taken...)
			archiveCurrent = true
		}
		bot["sessionId"] = head
		st.touchEntity("bots", botID)
		preset = str(bot["permission"])
		return nil
	}, func(tx *store.WriteTx) error {
		return r.applySessionPreset(ctx, tx, head, preset)
	})
	if err != nil {
		return false, err
	}
	r.cancelNativeWindows(botID)
	_, _ = r.home.Main.ExecContext(ctx, "UPDATE sessions SET archived = 0 WHERE id = ?", head)
	if archiveCurrent {
		if _, err := r.home.Main.ExecContext(ctx, "UPDATE sessions SET archived = 1 WHERE id = ?", current); err == nil {
			r.changes.forget(current)
		}
	}
	return true, nil
}

func placeOfBot(botID string) agent.Place { return agent.Place{BotID: botID} }
