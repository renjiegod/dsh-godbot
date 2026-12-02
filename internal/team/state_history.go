package team

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"
)

type historyView struct {
	fields   object
	tails    map[string]object
	revision int64
	version  int64
}

// ConversationClock is optional on a Writer: a version that moves whenever the
// conversation lists may read differently (a saved team, a user's message that
// makes a fresh part talked), so the cached view is read again.
type ConversationClock interface {
	ConversationVersion() int64
}

func (s *Service) conversationVersion() int64 {
	if clock, ok := s.config.Writer.(ConversationClock); ok {
		return clock.ConversationVersion()
	}
	return 0
}

// Loading the historical list metadata is independent of the first State
// request. Later polls carry the committed view through the live revision. A
// writable host changes the team under it: a view of an older revision or
// conversation version (new conversations, their titles, a fresh part talked
// in) is served while the current one loads, and its load announces itself on
// the live feed.
func (s *Service) conversationHistory(revision int64) historyView {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	if s.history != nil {
		if s.config.Writer != nil && (s.history.revision != revision || s.history.version != s.conversationVersion()) && !s.historyLoading {
			s.historyLoading = true
			go s.loadConversationHistory()
		}
		return *s.history
	}
	if !s.historyLoading {
		s.historyLoading = true
		go s.loadConversationHistory()
	}
	return historyView{}
}

func (s *Service) loadConversationHistory() {
	ctx, cancel := context.WithTimeout(s.config.Context, 15*time.Second)
	defer cancel()
	ready := historyView{tails: map[string]object{}, version: s.conversationVersion()}
	reply := s.repo.read(ctx, func(v *readView) Reply {
		ws := v.workspace()
		ready.revision = v.revision()
		ready.fields = v.conversationFields(ws, true)
		for _, bot := range ws.all("bots") {
			part := currentPart(bot)
			at, preview := v.tail(part, str(bot["id"]))
			ready.tails[part] = object{"lastAt": at, "preview": preview}
		}
		return Success(nil)
	})
	s.historyMu.Lock()
	s.historyLoading = false
	loaded := reply.OK && ctx.Err() == nil
	if loaded {
		s.history = &ready
	}
	s.historyMu.Unlock()
	if loaded && (len(ready.tails) != 0 || len(obj(ready.fields["partTitles"])) != 0) {
		s.publishLive()
	}
}

func (v *readView) copiedJSON(path string, dest any) bool {
	raw, err := v.file(path, 8<<20)
	return err == nil && decodeStored(string(raw), dest) == nil
}

func botStateFiles(v *readView, ws *workspace) (cards, chats object) {
	cards, chats = object{}, object{}
	for _, bot := range ws.all("bots") {
		id := str(bot["id"])
		if !plainLedgerName.MatchString(id) {
			continue
		}
		if rows := v.asideCards(id, currentPart(bot)); len(rows) > 0 {
			cards[id] = rows
		}
		var side []object
		if stored, found := obj(ws.fields["sideChats"])[id]; found {
			side = objects(stored)
		} else {
			v.copiedJSON("side/"+id+".json", &side)
		}
		if len(side) > 0 {
			sort.SliceStable(side, func(i, j int) bool { return number(side[i]["createdAt"]) < number(side[j]["createdAt"]) })
			chats[id] = side
		}
	}
	return cards, chats
}

func (v *readView) tail(sessionID, botID string) (time int64, text string) {
	before := int64(math.MaxInt64)
	for range 10 {
		events, more, seed := v.eventPage(sessionID, before)
		items := v.chatItems(events, sessionID, botID, seed, pageOptions{})
		for i := len(items) - 1; i >= 0; i-- {
			item := items[i]
			switch str(item["kind"]) {
			case "bot", "user", "answer", "post", "view":
				text := firstString(item["text"], item["title"], strings.Join(stringsOf(item["texts"]), " "))
				return number(item["time"]), strings.Join(strings.Fields(text), " ")
			}
		}
		if !more || len(events) == 0 {
			break
		}
		before = number(events[0]["seq"])
	}
	return 0, ""
}

// The presence of a user, answer or Bot delivery distinguishes a fresh part
// from a greeting, internal handoff, or system prompt.
func talked(source object, hasSource bool) bool {
	kind := str(source["kind"])
	switch kind {
	case "", "user", "user-question-reply":
		return kind != "" || !hasSource || source["kind"] == nil
	case "bot":
		return !yes(source["handoff"]) && str(source["role"]) != "kickoff"
	default:
		return false
	}
}

type partFacts struct {
	talked  bool
	title   string
	updated int64
}

func (v *readView) partFacts(id string, includeActivity bool) partFacts {
	result := partFacts{}
	events := v.jsonRows(`SELECT line FROM session_events WHERE session_id=? AND type='user/message' ORDER BY seq`, id)
	for _, event := range events {
		data := obj(event["data"])
		source, found := data["source"]
		row := obj(source)
		result.talked = result.talked || talked(row, found)
		if result.title == "" {
			switch str(row["kind"]) {
			case "user":
				result.title = partTitle(contentText(data["content"]))
			case "bot":
				if str(row["role"]) == "request" && !yes(row["handoff"]) {
					result.title = requestTitle(contentText(data["content"]), str(row["title"]))
				}
			}
		}
	}
	if includeActivity {
		// DSH's session list orders by the later of when the session was created and
		// the time of the user's last prompt, last in sequence (applySessionListMetadata);
		// Bot replies and handoffs do not move it.
		row := first(v.rowMap(v.db, `SELECT max(s.created_at, coalesce((SELECT e.time FROM session_events e
			WHERE e.session_id=s.id AND e.type='user/message' AND json_extract(e.line,'$.data.source.kind')='user'
			ORDER BY e.seq DESC LIMIT 1), 0)) AS updated FROM sessions s WHERE s.id=?`, id))
		result.updated = number(row["updated"])
	}
	return result
}

func (v *readView) conversationFields(ws *workspace, includeActivity bool) object {
	titles, activity, empty, fresh := object{}, object{}, object{}, object{}
	for _, bot := range ws.all("bots") {
		id := str(bot["id"])
		current := currentPart(bot)
		blank := []string{}
		for _, chain := range botThreads(bot) {
			carriedTitle := ""
			for i, part := range chain {
				facts := v.partFacts(part.id, includeActivity)
				if !facts.talked && part.id != current {
					blank = append(blank, part.id)
				}
				if includeActivity && facts.updated > 0 {
					activity[part.id] = facts.updated
				}
				if i > 0 && chain[i-1].cut {
					carriedTitle = ""
				}
				if facts.title != "" {
					carriedTitle = facts.title
				}
				if carriedTitle != "" {
					titles[part.id] = carriedTitle
				}
			}
		}
		if len(blank) > 0 {
			empty[id] = blank
		}
		chain := threadAt(botThreads(bot), current)
		if len(chain) == 0 {
			continue
		}
		earliest := floorOf(chain, len(chain)-1)
		unused := true
		for _, part := range chain[earliest:] {
			if v.partFacts(part.id, false).talked {
				unused = false
				break
			}
		}
		if unused && str(ws.entity("botGoals", chain[earliest].id)["status"]) != "active" {
			fresh[id] = "empty"
		}
	}
	for _, agent := range ws.all("agents") {
		for _, id := range stringsOf(agent["sessions"]) {
			if ws.ownerOf(id) != "" || ws.roomOf(id) != nil {
				continue
			}
			row := first(v.rowMap(v.db, `SELECT (SELECT json_extract(e.line,'$.data.title')
				FROM session_events e WHERE e.session_id=s.id AND e.type='session/title' ORDER BY e.seq DESC LIMIT 1) AS title,
				max(s.created_at, coalesce((SELECT e.time FROM session_events e WHERE e.session_id=s.id
				AND e.type='user/message' AND json_extract(e.line,'$.data.source.kind')='user' ORDER BY e.seq DESC LIMIT 1),0)) AS updated
				FROM sessions s WHERE s.id=? AND s.archived=0 AND coalesce(s.parent_id,'')=''
				AND coalesce(json_extract(s.header,'$.origin'),'')<>'subagent'`, id))
			if title := str(row["title"]); title != "" {
				titles[id] = title
			}
			if includeActivity && number(row["updated"]) > 0 {
				activity[id] = row["updated"]
			}
		}
	}
	return object{"partTitles": titles, "partActivity": activity, "emptyParts": empty, "newSessions": fresh}
}
