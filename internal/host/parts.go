package host

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
)

// parts is agent.Parts over the team state: bot.sessionId, bot.segments and
// bot.openParts for a Bot's own chat; room.sessions, room.segments and room.parts
// for groups (core/threads.js, parts.js).
type parts struct{ r *Runtime }

var (
	_ agent.Parts   = parts{}
	_ agent.Folders = parts{}
	_ agent.Engines = parts{}
)

func (p parts) Place(sessionID string) (agent.Place, bool) {
	var place agent.Place
	var ok bool
	p.r.read(func(st *teamState) { place, ok = st.idx.places[sessionID] })
	return place, ok
}

func (p parts) Past(sessionID string) (agent.Place, bool) {
	var place agent.Place
	var ok bool
	p.r.read(func(st *teamState) { place, ok = st.idx.past[sessionID] })
	return place, ok
}

func segmentsOf(value any) []agent.Segment {
	var out []agent.Segment
	for _, raw := range objects(value) {
		var segment agent.Segment
		if decode(mustJSON(raw), &segment) == nil && segment.SessionID != "" {
			out = append(out, segment)
		}
	}
	return out
}

func (p parts) Thread(sessionID string) ([]agent.Segment, string) {
	var earlier []agent.Segment
	var current string
	p.r.read(func(st *teamState) {
		if bot, i, ok := st.threadOf(sessionID); ok {
			if i < 0 {
				earlier, current = segmentsOf(bot["segments"]), currentPart(bot)
			} else {
				open := objects(bot["openParts"])[i]
				earlier, current = segmentsOf(open["segments"]), str(open["sessionId"])
			}
			return
		}
		place, live := st.idx.places[sessionID]
		if !live {
			place = st.idx.past[sessionID]
		}
		if place.RoomID == "" {
			return
		}
		room := st.room(place.RoomID)
		if place.BotID == "" {
			earlier, current = segmentsOf(room["parts"]), roomPart(room)
			return
		}
		earlier = segmentsOf(obj(room["segments"])[place.BotID])
		current = str(obj(room["sessions"])[place.BotID])
	})
	return earlier, current
}

func (p parts) Chat(botID string) string { return teamView(p).ChatOf(botID) }

func (p parts) RoomName(roomID string) string {
	var name string
	p.r.read(func(st *teamState) { name = str(st.room(roomID)["name"]) })
	return name
}

func (p parts) Create(ctx context.Context, place agent.Place, _ string) (string, error) {
	id := "session-" + p.r.cfg.NewID()
	dir := p.WorkDir(place)
	if dir == "" {
		dir = p.r.cfg.WorkDir
	}
	_ = os.MkdirAll(dir, 0o700)
	if err := p.r.db.Create(ctx, session.Header{ID: id, Cwd: dir, CreatedAt: p.r.now()}); err != nil {
		return id, err
	}
	p.r.seedPermission(ctx, id, p.r.presetOf(place))
	return id, nil
}

var errNotCurrent = errors.New("the part is no longer its thread's current part")

// Move records that part's thread moved on to fresh (parts.js pushThreadPart).
func (p parts) Move(ctx context.Context, part, fresh string, segment agent.Segment) error {
	var raw object
	if err := decode(mustJSON(segment), &raw); err != nil {
		return err
	}
	var effects []func(*store.WriteTx) error
	if segment.Manual {
		effects = append(effects, recordConversationStart(fresh, segment.EndedAt, false))
	}
	return p.r.registerPart(ctx, fresh, func(st *teamState) error {
		if bot, i, ok := st.threadOf(part); ok {
			if i < 0 {
				if currentPart(bot) != part {
					return errNotCurrent
				}
				p.r.windowPolicy.revoke(str(bot["id"]))
				bot["segments"] = append(listOf(bot["segments"]), raw)
				bot["sessionId"] = fresh
			} else {
				opens := listOf(bot["openParts"])
				open := obj(opens[i])
				if str(open["sessionId"]) != part {
					return errNotCurrent
				}
				open["segments"] = append(listOf(open["segments"]), raw)
				open["sessionId"] = fresh
			}
			st.touchEntity("bots", str(bot["id"]))
			return nil
		}
		place, ok := st.idx.places[part]
		if !ok || place.RoomID == "" {
			return errNotCurrent
		}
		room := st.room(place.RoomID)
		if place.BotID == "" {
			if roomPart(room) != part {
				return errNotCurrent
			}
			room["parts"] = append(listOf(room["parts"]), raw)
			room["sessionId"] = fresh
		} else {
			sessions := obj(room["sessions"])
			if str(sessions[place.BotID]) != part {
				return errNotCurrent
			}
			segments := obj(room["segments"])
			if segments == nil {
				segments = object{}
				room["segments"] = segments
			}
			segments[place.BotID] = append(listOf(segments[place.BotID]), raw)
			sessions[place.BotID] = fresh
		}
		st.touchEntity("rooms", place.RoomID)
		return nil
	}, effects...)
}

func listOf(value any) []any {
	list, _ := value.([]any)
	return list
}

// Open makes fresh the Bot's foreground thread while part goes on in the
// background (threads.js startOpenPart).
func (p parts) Open(ctx context.Context, botID, part, fresh string) error {
	now := p.r.now()
	err := p.r.registerPart(ctx, fresh, func(st *teamState) error {
		bot := st.bot(botID)
		if bot == nil {
			return errors.New("unknown Bot")
		}
		if currentPart(bot) != part {
			return errNotCurrent
		}
		p.r.windowPolicy.revoke(botID)
		open := object{"sessionId": part, "startedAt": now}
		if at := firstNonNil(bot["threadStartedAt"], bot["createdAt"]); at != nil {
			open["threadStartedAt"] = at
		}
		if segments := listOf(bot["segments"]); len(segments) > 0 {
			open["segments"] = segments
		}
		bot["openParts"] = append(listOf(bot["openParts"]), open)
		delete(bot, "segments")
		bot["sessionId"] = fresh
		bot["threadStartedAt"] = open["startedAt"]
		st.touchEntity("bots", botID)
		return nil
	}, recordConversationStart(fresh, now, true))
	if err == nil {
		p.r.cancelNativeWindows(botID)
	}
	return err
}

func recordConversationStart(sessionID string, time int64, opening bool) func(*store.WriteTx) error {
	return func(tx *store.WriteTx) error {
		return tx.PutRecord(store.ConversationStarts, sessionID, mustJSON(object{"time": time, "opening": opening}))
	}
}

// Archive archives an earlier part the way dsh's workspace list did. Its
// schedules move first to the part its thread goes on in, and what is left on
// it stops (the archive's stopActivity); a move that fails keeps the part.
func (p parts) Archive(ctx context.Context, sessionID string) error {
	if err := p.r.moveSchedules(ctx, sessionID); err != nil {
		return err
	}
	_, err := p.r.home.Main.ExecContext(ctx, "UPDATE sessions SET archived = 1 WHERE id = ?", sessionID)
	if err == nil {
		p.r.changes.forget(sessionID)
	}
	return err
}

func (p parts) Switching() map[string]agent.Place {
	out := map[string]agent.Place{}
	p.r.read(func(st *teamState) {
		for id, raw := range obj(st.fields["switching"]) {
			entry := obj(raw)
			out[id] = agent.Place{BotID: str(entry["botId"]), RoomID: str(entry["roomId"])}
		}
	})
	return out
}

func (p parts) Mark(sessionID string, place *agent.Place) error {
	return p.r.change(p.r.ctx, func(st *teamState) error {
		switching := st.objectField("switching")
		if place == nil {
			if _, ok := switching[sessionID]; !ok {
				return nil
			}
			delete(switching, sessionID)
		} else {
			entry := object{}
			if place.BotID != "" {
				entry["botId"] = place.BotID
			}
			if place.RoomID != "" {
				entry["roomId"] = place.RoomID
			}
			switching[sessionID] = entry
		}
		st.touch("switching")
		return nil
	})
}

func (p parts) Desired(botID string) (string, string) {
	var ref string
	p.r.read(func(st *teamState) {
		bot := st.bot(botID)
		ref = firstString(bot["model"], bot["appliedModel"])
	})
	if ref == "" {
		return "", ""
	}
	return splitRef(ref)
}

func (p parts) Cwd(sessionID string) string {
	var cwd string
	if err := p.r.home.Main.QueryRow("SELECT cwd FROM sessions WHERE id = ?", sessionID).Scan(&cwd); err == nil && cwd != "" {
		return cwd
	}
	return p.r.cwdFor(sessionID)
}

func (p parts) WorkDir(place agent.Place) string { return p.r.workDir(place) }

func (p parts) BotEngine(botID string) string {
	provider, _ := p.Desired(botID)
	return p.RouteEngine(provider, "")
}

func (parts) RouteEngine(provider, _ string) string {
	if strings.HasPrefix(provider, "local-") {
		return provider
	}
	return "model"
}
