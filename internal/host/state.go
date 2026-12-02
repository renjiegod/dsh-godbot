package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

// keyedKinds are the state.json fields kept one entity per row (the import's
// entities table); every other field is a plain team field.
var keyedKinds = map[string]bool{"bots": true, "rooms": true, "agents": true,
	"botInbox": true, "requests": true, "works": true, "abandonedWorks": true,
	// botGoals by conversation, the capability library as its one "items" row:
	// the import keeps both one entity per key.
	"botGoals": true, "capabilities": true}

// teamState is the team as the host runs it: state.json's fields, loaded once from
// godbot.db and written back field by field. The runtime's mutex guards it.
type teamState struct {
	fields   object
	order    map[string][]string // entity ids per keyed kind, in stored order
	revision int64

	dirtyFields   map[string]bool
	dirtyEntities map[[2]string]bool
	gone          map[[2]string]bool
	revisionOnly  bool // a team file changed outside SQLite

	idx index
}

// index is who owns which session, rebuilt after every change.
type index struct {
	owners map[string]turns.Owner
	places map[string]agent.Place // live sessions
	past   map[string]agent.Place // earlier parts
}

func loadState(ctx context.Context, home *store.Home) (*teamState, error) {
	st := &teamState{fields: object{}, order: map[string][]string{}}
	err := home.Read(ctx, func(tx *store.ReadTx) error {
		rows, err := tx.Query("SELECT name, value FROM team_fields")
		if err != nil {
			return err
		}
		for rows.Next() {
			var name, raw string
			if err := rows.Scan(&name, &raw); err != nil {
				rows.Close()
				return err
			}
			var value any
			if err := decode([]byte(raw), &value); err != nil {
				rows.Close()
				return fmt.Errorf("team field %s: %w", name, err)
			}
			st.fields[name] = value
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query("SELECT kind, id, data FROM entities ORDER BY kind, position, id")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind, id, raw string
			if err := rows.Scan(&kind, &id, &raw); err != nil {
				return err
			}
			var value any
			if err := decode([]byte(raw), &value); err != nil {
				return fmt.Errorf("%s %s: %w", kind, id, err)
			}
			byID := obj(st.fields[kind])
			if byID == nil {
				byID = object{}
				st.fields[kind] = byID
			}
			byID[id] = value
			st.order[kind] = append(st.order[kind], id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		revision, err := tx.Revision()
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		st.revision = revision
		return nil
	})
	if err != nil {
		return nil, err
	}
	for kind := range keyedKinds {
		if st.fields[kind] == nil {
			st.fields[kind] = object{}
		}
	}
	st.reset()
	st.reindex()
	return st, nil
}

func (st *teamState) reset() {
	st.dirtyFields = map[string]bool{}
	st.dirtyEntities = map[[2]string]bool{}
	st.gone = map[[2]string]bool{}
	st.revisionOnly = false
}

func (st *teamState) dirty() bool {
	return st.revisionOnly || len(st.dirtyFields) > 0 || len(st.dirtyEntities) > 0 || len(st.gone) > 0
}

// touch marks a plain field changed.
func (st *teamState) touch(field string) { st.dirtyFields[field] = true }

// touchEntity marks one entity changed.
func (st *teamState) touchEntity(kind, id string) {
	st.dirtyEntities[[2]string{kind, id}] = true
	delete(st.gone, [2]string{kind, id})
	if !slices.Contains(st.order[kind], id) {
		st.order[kind] = append(st.order[kind], id)
	}
}

func (st *teamState) entity(kind, id string) object {
	return obj(obj(st.fields[kind])[id])
}

func (st *teamState) all(kind string) []object {
	var out []object
	byID := obj(st.fields[kind])
	for _, id := range st.order[kind] {
		if entity := obj(byID[id]); entity != nil {
			out = append(out, entity)
		}
	}
	return out
}

// field returns a plain object field, creating it.
func (st *teamState) objectField(name string) object {
	value := obj(st.fields[name])
	if value == nil {
		value = object{}
		st.fields[name] = value
	}
	return value
}

func (st *teamState) bot(id string) object  { return st.entity("bots", id) }
func (st *teamState) room(id string) object { return st.entity("rooms", id) }

func (st *teamState) mainBotIDs() []string {
	ids := strs(st.fields["mainBotIds"])
	if len(ids) == 0 {
		if id := str(st.fields["mainBotId"]); id != "" {
			ids = []string{id}
		}
	}
	return ids
}

func (st *teamState) isMain(id string) bool { return slices.Contains(st.mainBotIDs(), id) }

// commit writes the changed fields and entities and advances the revision, in
// one transaction. Nothing is written when nothing changed.
func (st *teamState) commit(ctx context.Context, home *store.Home, effects ...func(*store.WriteTx) error) (bool, error) {
	if !st.dirty() {
		return false, nil
	}
	var revision int64
	err := home.Write(ctx, func(tx *store.WriteTx) error {
		for name := range st.dirtyFields {
			if keyedKinds[name] {
				continue
			}
			value, present := st.fields[name]
			if !present {
				if err := tx.DeleteField(name); err != nil {
					return err
				}
				continue
			}
			raw, err := json.Marshal(value)
			if err != nil {
				return err
			}
			if err := tx.SetField(name, raw); err != nil {
				return err
			}
		}
		for key := range st.dirtyEntities {
			entity := st.entity(key[0], key[1])
			if entity == nil {
				continue
			}
			raw, err := json.Marshal(entity)
			if err != nil {
				return err
			}
			if err := tx.PutEntity(key[0], key[1], raw); err != nil {
				return err
			}
		}
		for key := range st.gone {
			if err := tx.DeleteEntity(key[0], key[1]); err != nil {
				return err
			}
		}
		for _, apply := range effects {
			if err := apply(tx); err != nil {
				return err
			}
		}
		var err error
		revision, err = tx.BumpRevision()
		return err
	})
	if err != nil {
		return false, err
	}
	st.revision = revision
	st.reset()
	st.reindex()
	return true, nil
}

// currentPart is a Bot's foreground private part: bot.sessionId ?? bot.id.
func currentPart(bot object) string { return firstString(bot["sessionId"], bot["id"]) }

func roomPart(room object) string { return firstString(room["sessionId"], room["id"]) }

func segmentIDs(value any) []string {
	var out []string
	for _, segment := range objects(value) {
		if id := str(segment["sessionId"]); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func (st *teamState) reindex() {
	idx := index{owners: map[string]turns.Owner{}, places: map[string]agent.Place{}, past: map[string]agent.Place{}}
	for _, room := range st.all("rooms") {
		roomID := str(room["id"])
		name := str(room["name"])
		for _, part := range segmentIDs(room["parts"]) {
			idx.past[part] = agent.Place{RoomID: roomID}
			idx.owners[part] = turns.Owner{Kind: turns.PastPart, RoomID: roomID, RoomName: name}
		}
		for botID, list := range obj(room["segments"]) {
			for _, part := range segmentIDs(list) {
				idx.past[part] = agent.Place{BotID: botID, RoomID: roomID}
				idx.owners[part] = turns.Owner{Kind: turns.PastPart, BotID: botID, RoomID: roomID, RoomName: name}
			}
		}
	}
	for _, bot := range st.all("bots") {
		botID := str(bot["id"])
		for _, part := range segmentIDs(bot["segments"]) {
			idx.past[part] = agent.Place{BotID: botID}
			idx.owners[part] = turns.Owner{Kind: turns.PastPart, BotID: botID}
		}
		for _, open := range objects(bot["openParts"]) {
			for _, part := range segmentIDs(open["segments"]) {
				idx.past[part] = agent.Place{BotID: botID}
				idx.owners[part] = turns.Owner{Kind: turns.PastPart, BotID: botID}
			}
		}
	}
	for _, room := range st.all("rooms") {
		roomID := str(room["id"])
		name := str(room["name"])
		for botID, value := range obj(room["sessions"]) {
			if part := str(value); part != "" {
				idx.places[part] = agent.Place{BotID: botID, RoomID: roomID}
				idx.owners[part] = turns.Owner{Kind: turns.GroupMember, BotID: botID, RoomID: roomID, RoomName: name}
				delete(idx.past, part)
			}
		}
		if part := roomPart(room); part != "" {
			idx.places[part] = agent.Place{RoomID: roomID}
			idx.owners[part] = turns.Owner{Kind: turns.GroupRoom, RoomID: roomID, RoomName: name}
			delete(idx.past, part)
		}
	}
	for _, bot := range st.all("bots") {
		botID := str(bot["id"])
		for _, open := range objects(bot["openParts"]) {
			if part := str(open["sessionId"]); part != "" {
				idx.places[part] = agent.Place{BotID: botID}
				idx.owners[part] = turns.Owner{Kind: turns.PrivateChat, BotID: botID, Background: true}
				delete(idx.past, part)
			}
		}
		if part := currentPart(bot); part != "" {
			idx.places[part] = agent.Place{BotID: botID}
			idx.owners[part] = turns.Owner{Kind: turns.PrivateChat, BotID: botID}
			delete(idx.past, part)
		}
	}
	st.idx = idx
}

// threadOf finds the thread a private part belongs to: the Bot, the open part
// index (-1 for the foreground thread) and whether it was found.
func (st *teamState) threadOf(part string) (object, int, bool) {
	for _, bot := range st.all("bots") {
		if currentPart(bot) == part || slices.Contains(segmentIDs(bot["segments"]), part) {
			return bot, -1, true
		}
		for i, open := range objects(bot["openParts"]) {
			if str(open["sessionId"]) == part || slices.Contains(segmentIDs(open["segments"]), part) {
				return bot, i, true
			}
		}
	}
	return nil, 0, false
}

// threadCurrent is the part a private thread goes on in now.
func (st *teamState) threadCurrent(part string) string {
	bot, i, ok := st.threadOf(part)
	if !ok {
		return ""
	}
	if i < 0 {
		return currentPart(bot)
	}
	return str(objects(bot["openParts"])[i]["sessionId"])
}

func formatRevision(revision int64) string { return strconv.FormatInt(revision, 10) }
