package host

// Group chats on the writable host (P4.1): the rooms in the team state, their
// books in ledger/group-<id>.jsonl, the members' group sessions, and the rounds
// internal/team runs over them. The group's own session runs the relay step of
// team.Rounds instead of the agent loop.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

const (
	roomLogMax     = 60
	roomNameMax    = 60
	roomNoticeMax  = 2000
	roomMaxMembers = 12
)

var plainLedger = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ledgerFile is the book file of a ledger book (core/ledger.js bookFile).
func ledgerFile(book string) string {
	if len(book) <= 160 && plainLedger.MatchString(book) {
		return book + ".jsonl"
	}
	sum := sha256.Sum256([]byte(book))
	return hex.EncodeToString(sum[:16]) + ".jsonl"
}

// ledger appends records to the books under <home>/ledger.
type ledger struct {
	dir string
	mu  sync.Mutex
}

func (l *ledger) append(book string, record any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(l.dir, ledgerFile(book)), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(jsStringify(record) + "\n")
	return err
}

func (l *ledger) drop(book string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = os.Remove(filepath.Join(l.dir, ledgerFile(book)))
}

// --- team.RoomStore -----------------------------------------------------------------

type roomStore struct{ r *Runtime }

var _ team.RoomStore = roomStore{}

func roundRoom(room object) team.RoundRoom {
	var goal object
	if stored := obj(room["goal"]); stored != nil {
		goal = cloneObject(stored)
	}
	return team.RoundRoom{ID: str(room["id"]), Name: str(room["name"]), Admin: str(room["admin"]), Mode: str(room["mode"]),
		Notice: str(room["notice"]), Members: strs(room["members"]), Session: roomPart(room), Goal: goal}
}

func (s roomStore) Room(roomID string) (team.RoundRoom, bool) {
	var out team.RoundRoom
	var ok bool
	s.r.read(func(st *teamState) {
		if room := st.room(roomID); room != nil {
			out, ok = roundRoom(room), true
		}
	})
	return out, ok
}

func (s roomStore) Member(botID string) (team.RoundMember, bool) {
	var out team.RoundMember
	var ok bool
	s.r.read(func(st *teamState) {
		if bot := st.bot(botID); bot != nil {
			out, ok = team.RoundMember{ID: botID, Name: str(bot["name"])}, true
		}
	})
	return out, ok
}

// MemberSession is a member's group session, made on its first turn there.
func (s roomStore) MemberSession(ctx context.Context, roomID, botID string) (string, string, error) {
	r := s.r
	var known string
	var present bool
	r.read(func(st *teamState) {
		room := st.room(roomID)
		present = room != nil && slices.Contains(strs(room["members"]), botID) && st.bot(botID) != nil
		known = str(obj(room["sessions"])[botID])
	})
	if !present {
		return "", "", nil
	}
	if known != "" {
		return known, "", r.ensureSession(ctx, known)
	}
	id := "session-" + r.cfg.NewID()
	var kept, dir string
	err := r.registerPart(ctx, id, func(st *teamState) error {
		room := st.room(roomID)
		if room == nil || !slices.Contains(strs(room["members"]), botID) || st.bot(botID) == nil {
			return nil
		}
		sessions := obj(room["sessions"])
		if sessions == nil {
			sessions = object{}
			room["sessions"] = sessions
		}
		if existing := str(sessions[botID]); existing != "" {
			kept = existing
			return nil
		}
		dir = r.placeFolder(st, agent.Place{BotID: botID, RoomID: roomID})
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		sessions[botID] = id
		if seen := obj(room["seen"]); seen != nil {
			delete(seen, botID)
		}
		st.touchEntity("rooms", roomID)
		kept = id
		return nil
	}, func(tx *store.WriteTx) error {
		if kept != id {
			return nil
		}
		return r.db.CreateInTeamWrite(ctx, tx, session.Header{ID: id, Cwd: dir, CreatedAt: r.now()})
	})
	if err != nil {
		return "", "", err
	}
	return kept, "", nil
}

// memberLine: lines only the group chat draws stay out of the log members read.
func memberLine(record object) bool {
	kind := str(record["kind"])
	return kind != "working" && kind != "approval"
}

// cutLine keeps the start of a long line in the log; the book has it whole.
func cutLine(record object) object {
	text := str(record["text"])
	kept := headOfText(text, 2000)
	if kept == text {
		return record
	}
	out := object{}
	for k, v := range record {
		out[k] = v
	}
	out["text"], out["length"] = kept, utf16Length(text)
	return out
}

func (s roomStore) Say(roomID string, line team.Line) int64 {
	r := s.r
	var seq int64
	var title string
	var committedLine object
	err := r.change(r.ctx, func(st *teamState) error {
		room := st.room(roomID)
		if room == nil {
			return nil
		}
		title = str(room["name"])
		last, ok := integer(room["seq"])
		if !ok {
			last = int64(len(listOf(room["log"])))
		}
		seq = last + 1
		room["seq"] = seq
		record := object{}
		for k, v := range line {
			record[k] = v
		}
		if changes := r.changes.groupLine(obj(record["work"])); changes != nil {
			record["changes"] = changes
		}
		record["seq"] = seq
		if record["time"] == nil {
			record["time"] = r.now()
		}
		if err := r.ledger.append("group-"+roomID, record); err == nil {
			committedLine = record
		} else {
			r.warn("godbot: could not append to group ledger: %s", err)
		}
		if memberLine(record) {
			log := append(listOf(room["log"]), any(cutLine(record)))
			room["log"] = log[max(0, len(log)-roomLogMax):]
		}
		st.touchEntity("rooms", roomID)
		return nil
	})
	if err == nil && committedLine != nil {
		s.recordRunLine(roomID, committedLine)
	}
	if err == nil && seq > 0 {
		r.roomChanged(roomID)
	}
	if err == nil && seq > 0 && str(line["who"]) != "User" {
		botID := str(line["botId"])
		switch str(line["kind"]) {
		case "":
			r.botNotice(botID, object{"kind": "group", "roomId": roomID, "title": title, "text": line["text"]})
		case "done":
			r.botNotice(botID, object{"kind": "done", "roomId": roomID, "title": title, "text": ""})
		}
	}
	r.liveChanged()
	return seq
}

func (s roomStore) Record(roomID string, record team.Line) {
	if err := s.r.ledger.append("group-"+roomID, record); err != nil {
		s.r.warn("godbot: could not append to group ledger: %s", err)
		return
	}
	s.recordRunLine(roomID, object(record))
}

func (s roomStore) recordRunLine(roomID string, record object) {
	if b := s.r.board; b != nil {
		b.async(func() { b.full.ledgerLine("group-"+roomID, record) })
	}
}

func (s roomStore) Seq(roomID string) int64 {
	var seq int64
	s.r.read(func(st *teamState) {
		room := st.room(roomID)
		var ok bool
		if seq, ok = integer(room["seq"]); !ok {
			seq = int64(len(listOf(room["log"])))
		}
	})
	return seq
}

func (s roomStore) Log(roomID string) []team.Line {
	var out []team.Line
	s.r.read(func(st *teamState) {
		for _, line := range objects(st.room(roomID)["log"]) {
			copied := team.Line{}
			for k, v := range line {
				copied[k] = v
			}
			out = append(out, copied)
		}
	})
	return out
}

func (s roomStore) Seen(roomID, botID string) (int64, bool) {
	var seq int64
	var ok bool
	s.r.read(func(st *teamState) { seq, ok = integer(obj(st.room(roomID)["seen"])[botID]) })
	return seq, ok
}

func (s roomStore) SetSeen(roomID, botID, sessionID string, seq int64) {
	_ = s.r.change(s.r.ctx, func(st *teamState) error {
		room := st.room(roomID)
		// A folder change may move the session to an earlier part before
		// delivery returns. Removing the member detaches every such part.
		owner, known := st.idx.owners[sessionID]
		if !known || room == nil || owner.RoomID != roomID || owner.BotID != botID {
			return nil
		}
		seen := obj(room["seen"])
		if current, ok := integer(seen[botID]); ok && current >= seq {
			return nil
		}
		if seen == nil {
			seen = object{}
			room["seen"] = seen
		}
		seen[botID] = seq
		st.touchEntity("rooms", roomID)
		return nil
	})
}

func (s roomStore) Owner(sessionID string) (string, string) {
	var owner turns.Owner
	s.r.read(func(st *teamState) { owner = st.idx.owners[sessionID] })
	if owner.Kind != turns.GroupMember {
		return "", ""
	}
	return owner.BotID, owner.RoomID
}

// --- team.RoundEngine ------------------------------------------------------------------

type roundEngine struct{ r *Runtime }

func (e roundEngine) Deliver(ctx context.Context, d turns.Delivery) (string, error) {
	if err := e.r.ensureSession(ctx, d.SessionID); err != nil {
		return "", err
	}
	if b := e.r.board; b != nil && d.Role == "room" && d.RoundStart > 0 {
		if err := b.full.memberDelivery(d.RoomID, d.RoundStart, &d); err != nil {
			return "", err
		}
	}
	return e.r.engine.Deliver(ctx, d)
}

func (e roundEngine) Followup(ctx context.Context, sessionID string, m turns.Message) error {
	if err := e.r.ensureSession(ctx, sessionID); err != nil {
		return err
	}
	return e.r.engine.Followup(ctx, sessionID, m)
}

func (e roundEngine) TurnWork(sessionID string) (turns.TurnWork, bool) {
	return e.r.engine.TurnWork(sessionID)
}

func (e roundEngine) Busy(sessionID string) bool {
	return e.r.engine.Running(sessionID) || e.r.engine.BackgroundWork(sessionID)
}

func (e roundEngine) StopRoomTurn(sessionID, exchangeID string) {
	e.r.engine.StopRoomTurn(sessionID, exchangeID)
}

func (e roundEngine) WaitsForApproval(sessionID string) bool {
	return e.r.toolApprovals.Waits(sessionID)
}

func (e roundEngine) Cancel(ctx context.Context, sessionID string, cause turns.Cause, keep bool) error {
	return e.r.engine.Cancel(ctx, sessionID, cause, keep)
}

// --- the executor ------------------------------------------------------------------------

// roomOf is the group whose own session sessionID is, or "": a group's own session
// runs the relay step (rounds), not a model or CLI (routedExecutor).
func (r *Runtime) roomOf(sessionID string) string {
	owner := teamView{r}.Owner(sessionID)
	if owner.Kind == turns.GroupRoom {
		return owner.RoomID
	}
	return ""
}

// --- endpoints ------------------------------------------------------------------------------

func (r *Runtime) GroupRoundStatus(roomID string) team.GroupRoundStatus {
	return r.rounds.Status(roomID)
}

func (r *Runtime) autoRoomName(st *teamState, members []string) string {
	names := []string{"You"}
	for _, id := range members {
		if bot := st.bot(id); bot != nil {
			names = append(names, str(bot["name"]))
		}
	}
	return strings.Join(names, ", ")
}

func (r *Runtime) checkMembers(st *teamState, members []string) error {
	if len(members) < 2 {
		return refused("A group chat needs at least two Bots")
	}
	if len(members) > roomMaxMembers {
		return refused("A group chat holds at most 12 Bots")
	}
	for _, id := range members {
		if bot := st.bot(id); bot != nil && yes(bot["private"]) {
			return refused(str(bot["name"]) + " is private and cannot join a group chat")
		}
	}
	return nil
}

func (r *Runtime) cleanRoomName(st *teamState, text, self string) (string, error) {
	name := clip(strings.Join(strings.Fields(unquote(text)), " "), roomNameMax)
	if name == "" {
		return "", nil
	}
	for _, room := range st.all("rooms") {
		if str(room["id"]) != self && normalize(str(room["name"])) == normalize(name) {
			return "", refused(`Another group chat is already called "` + name + `"`)
		}
	}
	return name, nil
}

// createRoom makes a group (roster.js createRoom): its own session first, then the
// room that owns it.
func (r *Runtime) createRoom(ctx context.Context, body object) (object, error) {
	if err := r.bootstrap(ctx); err != nil {
		return nil, err
	}
	var members []string
	for _, id := range strs(body["members"]) {
		if !slices.Contains(members, id) {
			members = append(members, id)
		}
	}
	mode := str(body["mode"])
	if mode != "" && mode != "admin" && mode != "everyone" {
		return nil, refused("Reply mode must be one of everyone, admin")
	}
	if mode == "" {
		mode = "admin"
	}
	notice := strings.TrimSpace(str(body["notice"]))
	if utf16Length(notice) > roomNoticeMax {
		return nil, refused("A group's notice can hold at most 2000 characters")
	}
	id := "session-" + r.cfg.NewID()
	var room object
	err := r.change(ctx, func(st *teamState) error {
		var live []string
		for _, member := range members {
			if st.bot(member) != nil {
				live = append(live, member)
			}
		}
		if err := r.checkMembers(st, live); err != nil {
			return err
		}
		custom, err := r.cleanRoomName(st, str(body["name"]), "")
		if err != nil {
			return err
		}
		admin, given := body["admin"].(string)
		if !given {
			admin = ""
			for _, member := range live {
				if st.isMain(member) {
					admin = member
					break
				}
			}
		}
		if admin != "" && !slices.Contains(live, admin) {
			return refused("The admin must be a member of the group")
		}
		name := custom
		if name == "" {
			name = r.autoRoomName(st, live)
		}
		room = object{"id": id, "name": name, "members": anyList(live), "mode": mode, "notice": notice, "createdAt": r.now(), "createdBy": nil}
		if custom != "" {
			room["named"] = true
		}
		if admin != "" {
			room["admin"] = admin
		} else {
			room["admin"] = nil
		}
		obj(st.fields["rooms"])[id] = room
		st.touchEntity("rooms", id)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := r.ensureSession(ctx, id); err != nil {
		return nil, err
	}
	if yes(body["greet"]) {
		r.rounds.Greet(id)
	}
	var out object
	r.read(func(st *teamState) { out = cloneObject(st.room(id)) })
	return out, nil
}

func cloneObject(value object) object {
	var out object
	_ = decode(mustJSON(value), &out)
	return out
}

// detachRoomMember removes the old membership's routing and read position. Its
// transcripts remain in the session store as archived history.
func detachRoomMember(st *teamState, room object, member string) []string {
	parts := segmentIDs(obj(room["segments"])[member])
	if id := str(obj(room["sessions"])[member]); id != "" {
		parts = append(parts, id)
	}
	for _, field := range []string{"sessions", "segments", "seen", "memberDirs"} {
		delete(obj(room[field]), member)
	}
	switching := obj(st.fields["switching"])
	for _, id := range parts {
		if _, ok := switching[id]; ok {
			delete(switching, id)
			st.touch("switching")
		}
	}
	return parts
}

// updateRoom changes the group's settings and membership in one team write.
func (r *Runtime) updateRoom(ctx context.Context, body object) (object, error) {
	id := str(body["id"])
	var changes []string
	var retired []string
	var movedRoom string
	var permissionWrites map[string]string
	var permission, fallback string
	rawPermission, changesPermission := body["permission"]
	if changesPermission {
		if r.set == nil {
			return nil, refused("Permissions are not available in this Godbot host")
		}
		if rawPermission == nil || rawPermission == "" {
			fallback = r.defaultPreset()
		} else {
			var err error
			permission, err = r.set.Presets().CheckBotPreset(str(rawPermission), "a group's")
			if err != nil {
				return nil, refused(err.Error())
			}
		}
	}
	err := r.change(ctx, func(st *teamState) error {
		room := st.room(id)
		if room == nil {
			return refusal{"bot/not-found", "Unknown group chat"}
		}
		if value, moving := body["workDir"]; moving {
			input, ok := value.(string)
			if !ok && value != nil {
				return invalid("The working directory must be a folder path.")
			}
			dir, err := r.cleanWorkFolder(st, input, "")
			if err != nil {
				return err
			}
			if dir != str(room["workDir"]) {
				if dir == "" {
					delete(room, "workDir")
				} else {
					room["workDir"] = dir
				}
				delete(room, "memberDirs")
				delete(room, "folderNotice")
				changes = append(changes, "workDir")
				movedRoom = roomPart(room)
			}
		}
		members := strs(room["members"])
		if list, ok := body["members"].([]any); ok {
			members = nil
			for _, value := range list {
				if s, ok := value.(string); ok && !slices.Contains(members, s) && st.bot(s) != nil {
					members = append(members, s)
				}
			}
		}
		for _, add := range strs(body["add"]) {
			if !slices.Contains(members, add) && st.bot(add) != nil {
				members = append(members, add)
			}
		}
		for _, remove := range strs(body["remove"]) {
			members = slices.DeleteFunc(members, func(m string) bool { return m == remove })
		}
		previous := strs(room["members"])
		if !slices.Equal(members, previous) {
			if err := r.checkMembers(st, members); err != nil {
				return err
			}
			// A member added to a pre-upgrade room can still have an old
			// session binding from its previous membership.
			for _, member := range slices.Concat(previous, members) {
				if slices.Contains(previous, member) != slices.Contains(members, member) {
					retired = append(retired, detachRoomMember(st, room, member)...)
				}
			}
			room["members"] = anyList(members)
			changes = append(changes, "members")
		}
		if name, ok := body["name"].(string); ok {
			clean, err := r.cleanRoomName(st, name, id)
			if err != nil {
				return err
			}
			if clean == "" {
				clean = r.autoRoomName(st, members)
				delete(room, "named")
			} else {
				room["named"] = true
			}
			if clean != str(room["name"]) {
				room["name"] = clean
				changes = append(changes, "name")
			}
		}
		if notice, ok := body["notice"].(string); ok {
			notice = strings.TrimSpace(notice)
			if utf16Length(notice) > roomNoticeMax {
				return refused("A group's notice can hold at most 2000 characters")
			}
			if notice != str(room["notice"]) {
				room["notice"] = notice
				changes = append(changes, "notice")
			}
		}
		if mode, ok := body["mode"].(string); ok && mode != str(room["mode"]) {
			if mode != "admin" && mode != "everyone" {
				return refused("Reply mode must be one of everyone, admin")
			}
			room["mode"] = mode
			changes = append(changes, "mode")
		}
		if admin, ok := body["admin"]; ok {
			value := str(admin)
			if value != "" && !slices.Contains(members, value) {
				return refused("The admin must be a member of the group")
			}
			if value != str(room["admin"]) {
				if value == "" {
					room["admin"] = nil
				} else {
					room["admin"] = value
				}
				changes = append(changes, "admin")
			}
		} else if admin := str(room["admin"]); admin != "" && !slices.Contains(members, admin) {
			room["admin"] = nil
			changes = append(changes, "admin")
		}
		if changesPermission && permission != str(room["permission"]) {
			if permission == "" {
				delete(room, "permission")
			} else {
				room["permission"] = permission
			}
			changes = append(changes, "permission")
			permissionWrites = map[string]string{}
			for member, value := range obj(room["sessions"]) {
				if part := str(value); part != "" && st.bot(member) != nil {
					permissionWrites[part] = firstString(permission, st.bot(member)["permission"], fallback)
				}
			}
		}
		st.touchEntity("rooms", id)
		return nil
	}, func(tx *store.WriteTx) error {
		for _, part := range retired {
			if _, err := tx.Exec("UPDATE sessions SET archived = 1 WHERE id = ?", part); err != nil {
				return err
			}
		}
		for part, preset := range permissionWrites {
			if err := r.applySessionPreset(ctx, tx, part, preset); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, part := range retired {
		if err := r.stopRemovedSession(context.WithoutCancel(ctx), part); err != nil {
			r.warn("could not finish stopping archived group session %s: %v", part, err)
		}
	}
	if movedRoom != "" {
		r.loop.FollowFolder(r.ctx, movedRoom)
	}
	var out object
	r.read(func(st *teamState) { out = cloneObject(st.room(id)) })
	if changes == nil {
		changes = []string{}
	}
	return object{"room": out, "changes": anyList(changes)}, nil
}

// deleteRoom removes a group, stops its round and its members' work there.
func (r *Runtime) deleteRoom(ctx context.Context, id string) error {
	var sessions []string
	var roomSession string
	r.read(func(st *teamState) {
		room := st.room(id)
		if room == nil {
			return
		}
		roomSession = roomPart(room)
		for _, value := range obj(room["sessions"]) {
			if s := str(value); s != "" {
				sessions = append(sessions, s)
			}
		}
	})
	if roomSession == "" {
		return refused("Unknown group chat")
	}
	r.rounds.StopRound(id)
	err := r.change(ctx, func(st *teamState) error {
		rooms := obj(st.fields["rooms"])
		if _, ok := rooms[id]; !ok {
			return nil
		}
		delete(rooms, id)
		st.dropEntity("rooms", id)
		return nil
	})
	if err != nil {
		return err
	}
	r.ledger.drop("group-" + id)
	return r.archiveRemovedSessions(context.WithoutCancel(ctx), append(sessions, roomSession))
}

// stopRoomWork stops everything at work in a group: its round, then each member's
// turn there.
func (r *Runtime) stopRoomWork(ctx context.Context, roomID string) (bool, error) {
	var members map[string]string
	var known bool
	r.read(func(st *teamState) {
		room := st.room(roomID)
		known = room != nil
		members = map[string]string{}
		for botID, value := range obj(room["sessions"]) {
			members[botID] = str(value)
		}
	})
	if !known {
		return false, nil
	}
	stopped := r.rounds.StopRound(roomID)
	for botID, sessionID := range members {
		stopped = r.rounds.StopMemberWork(ctx, roomID, botID, sessionID) || stopped
	}
	return stopped, nil
}

func (r *Runtime) stopMemberWork(ctx context.Context, roomID, botID string) bool {
	var sessionID string
	r.read(func(st *teamState) { sessionID = str(obj(st.room(roomID)["sessions"])[botID]) })
	return r.rounds.StopMemberWork(ctx, roomID, botID, sessionID)
}

// --- hooks ---------------------------------------------------------------------------------

func (h hooks) RoomWaiter(exchangeID string, text *string, failure *turns.Failure) bool {
	return h.r.rounds.RoomWaiter(exchangeID, text, failure)
}
func (h hooks) LateRoomReply(sessionID string, info turns.Source, text string, shown bool, tools int) {
	h.r.rounds.LateRoomReply(sessionID, info, text, shown, tools)
}
func (h hooks) LateRoomFailure(sessionID string, info turns.Source, failure turns.Failure) {
	h.r.rounds.LateRoomFailure(sessionID, info, failure)
}
func (h hooks) RoomStepText(sessionID string, info turns.Source, text string, first bool) {
	h.r.rounds.RoomStepText(sessionID, info, text, first)
}
func (h hooks) TouchRoomTurn(sessionID string)               { h.r.rounds.TouchRoomTurn(sessionID) }
func (h hooks) WorkRoomTurn(sessionID, tool string)          { h.r.rounds.WorkRoomTurn(sessionID, tool) }
func (h hooks) TouchRoomWaiter(exchangeID string)            { h.r.rounds.TouchRoomWaiter(exchangeID) }
func (h hooks) RoomResumed(roomID, botID string)             { h.r.rounds.RoomResumed(roomID, botID) }
func (h hooks) FailRoomTurn(id string, f turns.Failure) bool { return h.r.rounds.FailRoomTurn(id, f) }
func (h hooks) CallsRoomMember(sessionID string, info turns.Source, text string) bool {
	return h.r.rounds.CallsRoomMember(sessionID, info, text)
}
func (h hooks) HelperFailed(sessionID, child, stopReason, helper, closing string) {
	h.r.rounds.HelperFailed(sessionID, child, stopReason, helper, closing)
}

// AttachLong keeps a long message as a file attachment (delivery.js attachLong).
func (h hooks) AttachLong(text, name string) (turns.LongText, bool) {
	ref, err := h.r.files.SaveFile(h.r.ctx, []byte(text), name)
	if err != nil {
		return turns.LongText{}, false
	}
	raw, err := json.Marshal(ref)
	if err != nil {
		return turns.LongText{}, false
	}
	return turns.LongText{Text: headOfText(text, 2000), Files: []json.RawMessage{raw}, Length: utf16Length(text)}, true
}

var _ turns.RoomHooks = hooks{}

// --- failover inside a group (core/failover.js) ----------------------------------------

func (h hooks) RoomFailoverInput(exchangeID string) (string, []json.RawMessage, []json.RawMessage, bool) {
	return h.r.rounds.RoomFailoverInput(exchangeID)
}

// RoomFailoverTarget: both Bots are members of the group, the target answers
// nothing in its running round, and a handoff never widens the permission: the
// group's own preset, else each Bot's, must match.
func (h hooks) RoomFailoverTarget(roomID, botID, targetID string) bool {
	ok := false
	h.r.read(func(st *teamState) {
		room := st.room(roomID)
		members := strs(room["members"])
		if room == nil || !slices.Contains(members, botID) || !slices.Contains(members, targetID) {
			return
		}
		preset := str(room["permission"])
		ok = preset != "" || str(st.bot(targetID)["permission"]) == str(st.bot(botID)["permission"])
	})
	return ok && !h.r.rounds.InRound(roomID, targetID)
}

func (h hooks) RoomFailoverSession(ctx context.Context, roomID, botID string) (string, error) {
	id, _, err := roomStore{h.r}.MemberSession(ctx, roomID, botID)
	return id, err
}

var _ turns.RoomFailover = hooks{}

// messageBot runs message_bot for a Bot's session.
func (r *Runtime) messageBot(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args turns.MessageBotArgs
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return agent.ToolResult{}, &agent.ToolError{Name: "Error", Message: "message_bot takes to and message"}
	}
	text, err := r.engine.MessageBot(ctx, call.SessionID, args)
	var refusal turns.ErrRefused
	if errors.As(err, &refusal) {
		return agent.ToolResult{}, &agent.ToolError{Name: "Error", Message: refusal.Text}
	}
	if err != nil {
		return agent.ToolResult{}, err
	}
	return agent.TextResult(text), nil
}
