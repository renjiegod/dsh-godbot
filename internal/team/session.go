package team

import (
	"database/sql"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

const messagesPerPage = 60

func (v *readView) eventPage(sessionID string, before int64) ([]object, bool, int64) {
	var boundary int64
	v.query(v.db, `SELECT min(seq, COALESCE((SELECT min(value) FROM json_each(line, '$.sourceEventSeqs')), seq))
		FROM session_events WHERE session_id = ? AND seq < ?
		AND type IN ('user/message','assistant/message') AND json_extract(line, '$.surfaceOp')='append'
		ORDER BY seq DESC LIMIT 1 OFFSET ?`, []any{sessionID, before, messagesPerPage - 1}, func(rows *sql.Rows) error {
		return rows.Scan(&boundary)
	})
	events := v.jsonRows(`SELECT line FROM session_events WHERE session_id = ? AND seq >= ? AND seq < ? ORDER BY seq`,
		sessionID, boundary, before)
	var seed int64
	if len(events) != 0 && number(events[0]["seq"]) > 0 {
		v.query(v.db, `SELECT json_extract(line, '$.data.turn') FROM session_events
			WHERE session_id = ? AND seq < ? AND type = 'turn/start'
			AND json_type(line,'$.data.turn')='integer' ORDER BY seq DESC LIMIT 1`,
			[]any{sessionID, number(events[0]["seq"])}, func(rows *sql.Rows) error { return rows.Scan(&seed) })
	}
	return events, boundary > 0, seed
}

func threadAt(threads [][]chatPart, id string) []chatPart {
	for _, thread := range threads {
		for _, part := range thread {
			if part.id == id {
				return thread
			}
		}
	}
	return nil
}

func (w *workspace) ownerOf(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	for _, bot := range w.all("bots") {
		if threadAt(botThreads(bot), sessionID) != nil {
			return str(bot["id"])
		}
	}
	for _, room := range w.all("rooms") {
		for _, member := range stringsOf(room["members"]) {
			if sessionID == str(obj(room["sessions"])[member]) ||
				slices.Contains(partIDs(objects(obj(room["segments"])[member])), sessionID) {
				return member
			}
		}
	}
	return ""
}

func (w *workspace) roomOf(part string) object {
	if part == "" {
		return nil
	}
	if room := w.entity("rooms", part); room != nil {
		return room
	}
	for _, room := range w.all("rooms") {
		if roomPart(room) == part || slices.Contains(partIDs(objects(room["parts"])), part) {
			return room
		}
	}
	return nil
}

// withLiveAttempt adds the step under way, as far as it has spoken, to the newest
// page of a chat (mobile-tool-timeline.js withLiveAttempt): it is not saved until
// the step ends, and a local agent's turn can run long.
func (v *readView) withLiveAttempt(events []object, sessionID string) []object {
	if v.liveAttempt == nil {
		return events
	}
	attempt, ok := v.liveAttempt(sessionID)
	if !ok {
		return events
	}
	for _, event := range events {
		kind := str(event["type"])
		data := obj(event["data"])
		if (kind == "assistant/message" || kind == "assistant/attempt") && number(data["turn"]) == attempt.Turn && number(data["step"]) == attempt.Step {
			return events
		}
	}
	content := make([]any, 0, len(attempt.Content))
	for _, block := range attempt.Content {
		content = append(content, object(block))
	}
	live := object{"type": "assistant/message", "time": attempt.Time,
		"data": object{"turn": attempt.Turn, "step": attempt.Step, "message": object{"content": content}}}
	return append(slices.Clone(events), live)
}

func chatCursor(body object) object {
	if c := obj(body["cursor"]); c != nil {
		return c
	}
	if n, ok := integer(body["anchorSeq"]); ok && n >= 0 && n < 9007199254740991 {
		return object{"beforeSeq": n + 1}
	}
	return nil
}

type pageOptions struct {
	inline, statuses, room, steps, delegated, reasoning, durations, background bool
	privateReplies, requestIDs                                                 bool
}

func (v *readView) partPage(parts []chatPart, index, floor int, cursor object, owner string, options pageOptions) object {
	part := parts[index]
	before := int64(math.MaxInt64)
	if seq, ok := integer(cursor["beforeSeq"]); ok {
		before = seq
	}
	events, more, seed := v.eventPage(part.id, before)
	if !options.room && before == int64(math.MaxInt64) {
		events = v.withLiveAttempt(events, part.id)
	}
	var items []object
	if options.room {
		items = v.roomItems(events, v.workspace().entity("rooms", owner), part.id)
	} else {
		items = v.chatItems(events, part.id, owner, seed, options)
		if index < len(parts)-1 {
			for _, item := range items {
				kind := str(item["kind"])
				if item["sessionId"] == nil && (kind == "post" || kind == "bot") {
					item["sessionId"] = part.id
				}
			}
		}
	}
	var next any
	if more && len(events) > 0 {
		next = object{"part": index, "beforeSeq": events[0]["seq"]}
	} else if index > floor {
		next = object{"part": index - 1}
	}
	if !options.room && !more && index > floor {
		items = append([]object{{"kind": "divider", "time": part.startedAt}}, items...)
	}
	if options.steps && !options.inline {
		items = v.applySteps(items, events, part.id)
	}
	return object{"items": items, "cursor": next}
}

func chat(v *readView, body object, privateReplies bool) Reply {
	ws := v.workspace()
	id := str(body["botId"])
	bot := ws.entity("bots", id)
	if bot == nil {
		return Failure("bot/not-found", "Unknown Bot")
	}
	parts := partsFor(bot, "segments", currentPart(bot))
	if requested := str(body["partId"]); requested != "" {
		p := threadAt(botThreads(bot), requested)
		if p == nil {
			return Failure("bot/not-found", "Unknown Bot")
		}
		for _, part := range p {
			if part.id == requested {
				parts = []chatPart{part}
				break
			}
		}
	}
	if len(parts) == 0 {
		return Failure("bot/not-found", "Unknown Bot")
	}
	cursor := chatCursor(body)
	index := len(parts) - 1
	if p, set := integer(cursor["part"]); set {
		index = int(p)
	}
	floor := floorOf(parts, len(parts)-1)
	if index < floor || index >= len(parts) {
		page := object{"sessionId": parts[len(parts)-1].id, "items": []any{}, "cursor": nil}
		v.withChatAgentRoute(body, page)
		return Success(page)
	}
	inline := yes(body["inlineTools"])
	page := v.partPage(parts, index, floor, cursor, id,
		pageOptions{inline: inline, statuses: yes(body["turnStatuses"]), steps: yes(body["steps"]), durations: yes(body["turnDurations"]),
			delegated: yes(body["includeDelegated"]), reasoning: yes(body["showReasoning"]), background: yes(body["backgroundEvents"]),
			privateReplies: privateReplies, requestIDs: yes(body["includeRequestIds"])})
	page["sessionId"] = parts[len(parts)-1].id
	v.withChatAgentRoute(body, page)
	if inline {
		page["inlineTools"] = true
	}
	if yes(body["includePartStart"]) {
		if start := v.partStart(parts[len(parts)-1].id); start != nil {
			page["partStart"] = start
		}
	}
	return Success(page)
}

func (v *readView) withChatAgentRoute(body, page object) {
	if yes(body["agentRouting"]) {
		if route := agentRouteView(v.record(agentRoutesCollection, str(page["sessionId"]))); route != nil {
			page["agentRoute"] = route
		} else {
			page["agentRoute"] = nil
		}
	}
}

// partStart is the standalone rendering hint for the New session divider.
func (v *readView) partStart(id string) object {
	if start := v.record(store.ConversationStarts, id); start != nil {
		return start
	}
	// Older chats stored the divider as an opening message after runtime context.
	events := v.jsonRows(`SELECT line FROM session_events WHERE session_id = ? AND type = 'user/message'
		AND coalesce(json_extract(line, '$.data.source.kind'), '') <> ? ORDER BY seq LIMIT 1`, id, turns.KindRuntimeContext)
	if len(events) == 0 {
		return nil
	}
	event := events[0]
	source := obj(obj(event["data"])["source"])
	if !yes(source["handoff"]) || !(yes(source["manual"]) || yes(source["opening"])) {
		return nil
	}
	return object{"time": event["time"], "opening": yes(source["opening"])}
}

func roomChat(v *readView, body object) Reply {
	ws := v.workspace()
	id := str(body["roomId"])
	room := ws.entity("rooms", id)
	if room == nil {
		return Failure("bot/not-found", "Unknown group chat")
	}
	parts := partsFor(room, "parts", roomPart(room))
	if id := str(body["partId"]); id != "" {
		var only []chatPart
		for _, part := range parts {
			if part.id == id {
				only = []chatPart{part}
				break
			}
		}
		if only == nil {
			return Failure("bot/not-found", "Unknown group chat part")
		}
		parts = only
	}
	cursor := chatCursor(body)
	index := len(parts) - 1
	if p, ok := integer(cursor["part"]); ok {
		index = int(p)
	}
	result := object{"items": []any{}, "cursor": nil}
	if index >= 0 && index < len(parts) {
		result = v.partPage(parts, index, 0, cursor, id, pageOptions{room: true, steps: yes(body["steps"])})
	}
	result["roomId"], result["running"], result["speaking"] = id, false, nil
	return Success(result)
}

func earlier(v *readView, body object, privateReplies bool) Reply {
	sessionID := str(body["sessionId"])
	ws := v.workspace()
	var parts []chatPart
	var botID string
	if room := ws.roomOf(sessionID); room != nil {
		parts = partsFor(room, "parts", roomPart(room))
	} else {
		botID = ws.ownerOf(sessionID)
		parts = threadAt(botThreads(ws.entity("bots", botID)), sessionID)
	}
	at := -1
	for i, part := range parts {
		if part.id == sessionID {
			at = i
			break
		}
	}
	var startedAt any
	if at >= 0 {
		startedAt = parts[at].startedAt
	}
	cursor := obj(body["cursor"])
	index := at - 1
	if p, ok := integer(cursor["part"]); ok {
		index = int(p)
	}
	floor := floorOf(parts, max(0, at))
	if at <= 0 || index < floor || index >= at {
		return Success(object{"items": []any{}, "cursor": nil, "startedAt": startedAt})
	}
	page := v.partPage(parts, index, floor, cursor, botID, pageOptions{privateReplies: privateReplies})
	page["startedAt"] = startedAt
	page["btw"] = v.asideCards(botID, parts[index].id)
	return Success(page)
}

func (v *readView) asideCards(botID, partID string) []object {
	if !plainLedgerName.MatchString(botID) || !plainLedgerName.MatchString(partID) {
		return []object{}
	}
	var cards []object
	if !v.copiedJSON("btw/"+botID+"/"+partID+".json", &cards) || cards == nil {
		return []object{}
	}
	return cards
}

var groupPostPrefix = regexp.MustCompile(`^\[Group post from (?:[^\r\n]*\]\r?\n|[^\]\r\n]*\])`)

func contentText(content any) string {
	var text []string
	for _, block := range objects(content) {
		if str(block["type"]) == "text" {
			text = append(text, str(block["text"]))
		}
	}
	return strings.Join(text, "\n")
}

func timelineID(parts ...any) string {
	return string(encodeJSJSON(parts))
}

func (v *readView) hiddenTurn(id string, turn int64) bool {
	for _, n := range array(obj(v.workspace().fields["exchangeTurns"])[id]) {
		if number(n) == turn {
			return true
		}
	}
	return false
}

func (v *readView) chatItems(events []object, partID, owner string, turn int64, options pageOptions) []object {
	items := []object{}
	presented := map[int64][]object{}
	componentCalls := map[string]bool{}
	hiddenTurns := map[int64]bool{}
	hidden := func(n int64) bool {
		if value, ok := hiddenTurns[n]; ok {
			return value
		}
		value := v.hiddenTurn(partID, n) && !(options.delegated && v.privateDelegationFromBot(owner, partID, n, true))
		hiddenTurns[n] = value
		return value
	}
	var toolRows map[toolAnchor][]object
	if options.inline {
		toolRows = v.inlineTools(events, partID, owner, turn, hidden)
	}
	// The private requests whose turn the profile owner may inspect from this chat:
	// the trigger's event row opens the turn's tool details (parts.js displayItems).
	var openings map[int64]int64
	if owner != "" && len(array(obj(v.workspace().fields["exchangeTurns"])[partID])) > 0 {
		openings = delegatedOpenings(events)
	}
	var turnStarted int64
	hasUser := false
	for _, event := range events {
		data := obj(event["data"])
		kind := str(event["type"])
		if n, ok := integer(data["turn"]); ok {
			turn = n
		}
		stamp := func(item object) {
			if seq := event["seq"]; seq != nil {
				item["seq"] = seq
			} else if options.inline && kind == "assistant/message" {
				item["live"] = true
			}
			if t := event["time"]; t != nil {
				item["time"] = t
			}
			if turn != 0 {
				item["turn"] = turn
			}
			items = append(items, item)
		}
		seq := number(event["seq"])
		for _, item := range toolRows[toolAnchor{seq: seq, block: -1}] {
			stamp(item)
		}
		switch kind {
		case "turn/start":
			turnStarted = number(event["time"])
		case "user/message":
			if source := obj(data["source"]); options.background && str(source["kind"]) == "bot" && str(source["role"]) == "background" {
				stamp(object{"kind": "event", "role": "background"})
				continue
			}
			if item := projectUser(data); item != nil {
				if options.requestIDs && item["kind"] == "user" {
					if requestID := str(obj(data["source"])["rpcId"]); sendRequestID.MatchString(requestID) {
						item["requestId"] = requestID
					}
				}
				hasUser = hasUser || item["kind"] == "user"
				if opened, ok := openings[number(event["seq"])]; ok && str(item["kind"]) == "event" && v.hiddenTurn(partID, opened) {
					item["delegatedTools"] = object{"botId": owner, "sessionId": partID, "turn": opened}
				}
				stamp(item)
			}
		case "tool/call", "tool/ptc-dispatch-start":
			name := strings.TrimPrefix(strings.TrimPrefix(str(data["name"]), "mcp__godbot__"), "mcp_godbot_")
			if name == "show_component" || name == "show_view" {
				componentCalls[firstString(data["callId"], data["subCallId"])] = true
			}
		case "tool/result", "tool/ptc-dispatch":
			message := obj(data["message"])
			callID := firstString(data["subCallId"], message["toolCallId"], data["callId"])
			if callID == "" || !componentCalls[callID] || yes(message["isError"]) || message["ok"] == false || yes(data["isError"]) {
				continue
			}
			text := contentText(nonNull(message["content"], data["content"]))
			var receipt object
			if len(text) > 16_384 || decodeStored(text, &receipt) != nil || receipt["kind"] != "godbot-component-v1" ||
				str(obj(receipt["view"])["type"]) == "" {
				continue
			}
			closed := obj(obj(v.workspace().fields["closedCards"])[partID])[callID]
			row := object{"title": receipt["title"], "view": receipt["view"], "callId": callID}
			if closed != nil {
				row["kind"], row["closed"] = "closed", closed
				stamp(row)
			} else if !yes(receipt["interactive"]) && !hidden(turn) {
				row["kind"] = "view"
				stamp(row)
			}
		case "deliverables/presented":
			fileIndex := 0
			for _, file := range objects(data["files"]) {
				if path, ok := file["path"].(string); ok {
					presented[turn] = append(presented[turn], object{"name": fileName(path), "sessionId": partID, "seq": event["seq"], "index": fileIndex})
					fileIndex++
				}
			}
		case "assistant/message", session.TypePrivateAssistantReply:
			if hidden(turn) || event["type"] == session.TypePrivateAssistantReply && !options.privateReplies {
				continue
			}
			for i, raw := range array(obj(data["message"])["content"]) {
				block := obj(raw)
				text := str(block["text"])
				if str(block["type"]) == "reasoning" && (options.inline || options.reasoning) {
					v.chatReasoning(partID, turn, event, seq, i, text, toolRows, options.reasoning, stamp)
				}
				if _, visible := assistantText(block); !visible {
					continue
				}
				item := object{"kind": "bot", "text": text}
				if options.inline {
					item["timelineId"] = timelineID(partID, turn, "text", nonNull(data["step"], event["seq"]), i)
				}
				stamp(item)
			}
		case "turn/end":
			if (options.statuses || options.durations) && !hidden(turn) {
				if outcome := turnOutcome(obj(data["reason"])); outcome != nil && outcome["status"] == "completed" {
					if duration := number(event["time"]) - turnStarted; options.durations && hasUser && turnStarted > 0 && duration >= 0 {
						stamp(object{"kind": "turn-completion", "durationMs": duration, "timelineId": timelineID(partID, turn, "completion")})
					}
				} else if options.statuses && outcome != nil {
					outcome["kind"] = "turn-status"
					outcome["timelineId"] = timelineID(partID, turn, "outcome")
					if restart := v.restartStatus(partID, turn); restart != nil && outcome["cause"] == "host-interrupted" {
						outcome["cause"], outcome["restart"] = "update-restart", restart
					}
					stamp(outcome)
				}
			}
			turnStarted = 0
			hasUser = false
		}
	}
	for _, item := range slices.Backward(items) {
		turn := number(item["turn"])
		kind := str(item["kind"])
		if len(presented[turn]) > 0 && (kind == "bot" || kind == "post") {
			item["files"] = presented[turn]
			delete(presented, turn)
		}
	}
	return items
}

func (v *readView) chatReasoning(part string, turn int64, event object, seq int64, block int, text string, tools map[toolAnchor][]object, show bool, stamp func(object)) {
	show = show && !v.hiddenTurn(part, turn)
	var prose []string
	flush := func(line int) {
		if text := strings.TrimSpace(strings.Join(prose, "\n")); text != "" {
			step := nonNull(obj(event["data"])["step"], seq)
			stamp(object{"kind": "reasoning", "text": text, "timelineId": timelineID(part, turn, "reasoning", step, block, line-len(prose))})
		}
		prose = prose[:0]
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if _, marker := toolActivity(line); marker {
			flush(i)
			for _, item := range tools[toolAnchor{seq: seq, block: block, line: i}] {
				stamp(item)
			}
		} else if show {
			prose = append(prose, line)
		}
	}
	flush(len(lines))
}

// delegatedOpenings maps the user/message that opened a private request's turn to
// that turn (delegated-tools.js delegatedOpenings): the message before a turn/start
// that claimed it, or the first input of a turn nothing has answered yet.
func delegatedOpenings(events []object) map[int64]int64 {
	out := map[int64]int64{}
	private := func(source object) bool {
		return str(source["kind"]) == "bot" && str(source["role"]) == "request" && !yes(source["handoff"]) &&
			str(source["roomId"]) == "" && str(source["senderRoomId"]) == "" && str(source["audience"]) != "user" &&
			(strings.HasPrefix(str(source["exchangeId"]), "board-comment/") || str(source["senderSessionId"]) != "")
	}
	var turn int64
	var pending object
	waiting := false
	for _, event := range events {
		data := obj(event["data"])
		switch str(event["type"]) {
		case "turn/start":
			turn = number(data["turn"])
			waiting = pending == nil
			if pending != nil && private(obj(obj(pending["data"])["source"])) {
				out[number(pending["seq"])] = turn
			}
			pending = nil
		case "turn/end":
			turn, pending, waiting = 0, nil, false
		case "user/message":
			source := obj(data["source"])
			if !slices.Contains([]string{"user", "schedule", "bot", "bot-reply"}, str(source["kind"])) {
				continue
			}
			if turn == 0 {
				pending = event
			} else if waiting {
				waiting = false
				if private(source) {
					out[number(event["seq"])] = turn
				}
			}
		case "assistant/message", "assistant/attempt":
			waiting, pending = false, nil
		}
	}
	return out
}

func projectUser(data object) object {
	source := obj(data["source"])
	text := contentText(data["content"])
	switch kind := str(source["kind"]); kind {
	case "user":
		out := object{"kind": "user", "text": text}
		var images int
		refs := []object{}
		for _, block := range objects(data["content"]) {
			if str(block["type"]) != "image" {
				continue
			}
			images++
			if item := obj(block["attachment"]); item != nil {
				ref := selectKeys(item, "attachmentId", "name")
				ref["mime"] = nonNull(item["mediaType"], nonNull(item["mime"], item["mimeType"]))
				refs = append(refs, ref)
			}
		}
		if images > 0 {
			out["images"] = images
		}
		if len(refs) > 0 {
			out["imageRefs"] = refs
		}
		if src := source["via"]; src != nil {
			out["via"] = src
		}
		return out
	case "user-question-reply":
		var reply object
		if decodeStored(text, &reply) != nil {
			return nil
		}
		if len(objects(reply["questions"])) > 0 {
			return object{"kind": "answer", "questions": reply["questions"], "answers": nonNull(reply["answers"], []any{})}
		}
		if len(objects(reply["views"])) > 0 {
			return object{"kind": "answer", "text": text, "views": reply["views"], "answers": nonNull(reply["answers"], []any{})}
		}
	case "bot":
		role := str(source["role"])
		if role == "post" {
			item := object{"kind": "post", "text": groupPostPrefix.ReplaceAllString(text, ""), "botId": source["senderSessionId"], "name": source["senderName"]}
			for _, key := range []string{"claims", "changes", "work"} {
				if value := source[key]; value != nil {
					item[key] = value
				}
			}
			if length := source["length"]; length != nil {
				for _, block := range objects(data["content"]) {
					if str(block["type"]) == "file" && block["attachment"] != nil {
						item["file"], item["length"] = block["attachment"], length
						break
					}
				}
			}
			return item
		}
		if !yes(source["handoff"]) && !yes(source["deferred"]) &&
			slices.Contains([]string{"request", "reply", "report", "stopped"}, role) {
			item := object{"kind": "event", "role": role, "name": source["senderName"], "botId": source["senderSessionId"], "roomId": source["roomId"]}
			if work := source["workItemId"]; work != nil {
				item["workItemId"] = work
			}
			return item
		}
	case "schedule":
		item := object{"kind": "event", "role": "schedule", "text": head(roomReminder(text), 120)}
		if work := source["workItemId"]; work != nil {
			item["workItemId"] = work
		}
		return item
	}
	return nil
}

// turnOutcome normalizes a turn/end reason as the turn engine does
// (turns.OutcomeOf, contracts/semantics/turns.md §2.3); nil for a reason with no
// verdict.
func turnOutcome(reason object) object {
	end := turns.EndReason{Kind: turns.EndKind(str(reason["kind"]))}
	if why := obj(reason["reason"]); why != nil {
		end.Reason = &turns.Cause{Kind: turns.CauseKind(str(why["kind"])), Reason: str(why["reason"])}
	}
	if failure := obj(reason["error"]); failure != nil {
		end.Error = &llm.Failure{Code: str(failure["code"]), Message: str(failure["message"])}
	}
	outcome, ok := turns.OutcomeOf(end)
	if !ok {
		return nil
	}
	out := object{"status": outcome.Status}
	if outcome.Cause != "" {
		out["cause"] = outcome.Cause
	}
	if outcome.Code != "" {
		out["code"] = outcome.Code
	}
	return out
}

func (v *readView) restartStatus(sessionID string, turn int64) object {
	row := first(v.rowMap(v.history, "SELECT resumed_turn, needs_retry FROM execution_restarts WHERE part = ? AND turn = ?", sessionID, turn))
	if row == nil {
		return nil
	}
	if resumed, ok := integer(row["resumed_turn"]); ok {
		return object{"phase": "resumed", "turn": resumed}
	}
	if number(row["needs_retry"]) == 1 {
		return object{"phase": "retry"}
	}
	return object{"phase": "waiting"}
}

func thinking(v *readView, body object) Reply {
	sessionID := str(body["sessionId"])
	turn, ok := coercedInteger(body["turn"])
	if !ok || body["turn"] == nil || v.workspace().ownerOf(sessionID) == "" {
		return Success(nil)
	}
	if total, found := v.thinkingTime(sessionID, turn); found {
		return Success(object{"ms": total})
	}
	return Success(object{})
}

func (v *readView) thinkingTime(sessionID string, turn int64) (total int64, found bool) {
	events := v.jsonRows(`SELECT line FROM session_events WHERE session_id=? AND type='assistant/message'
		AND json_extract(line,'$.data.turn')=? ORDER BY seq`, sessionID, turn)
	for _, event := range events {
		var lo, hi int64
		timed := false
		for _, block := range objects(obj(event["data"])["stream"]) {
			if str(block["type"]) != "reasoning-chunks" || len(array(block["texts"])) == 0 {
				continue
			}
			start := number(block["time0"])
			end := start
			for _, gap := range array(block["dt"]) {
				end += number(gap)
			}
			if !timed {
				lo, hi = start, end
			} else {
				lo, hi = min(lo, start), max(hi, end)
			}
			timed = true
		}
		if timed {
			total += hi - lo
			found = true
		}
	}
	return total, found
}

func formatLocation(value any) string {
	switch x := value.(type) {
	case string:
		return x
	default:
		m := obj(x)
		path := str(m["path"])
		if path != "" && m["line"] != nil {
			return fmt.Sprintf("%s:%v", path, m["line"])
		}
		return path
	}
}
