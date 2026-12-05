package team

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
)

func interactiveTool(name string) bool {
	switch name {
	case "ask_user", "request_secret", "show_view", "show_component", "group_relay":
		return true
	default:
		return false
	}
}

// executionToolLists projects only tool previews for the open chat. Individual
// receipts still go through chat-tool, including its visibility checks.
func (v *readView) executionToolLists(body object, writable bool) Reply {
	botID, part := str(body["botId"]), str(body["sessionId"])
	if botID == "" || v.workspace().ownerOf(part) != botID {
		return Failure("bot/refused", "Work process unavailable")
	}
	read := func(turn int64) object {
		events := []object{}
		running := v.turnRunning != nil && v.turnRunning(part, turn)
		if !v.hiddenTurn(part, turn) || writable && v.privateDelegationFromBot(botID, part, turn, true) {
			for _, event := range v.executionToolEvents(part, turn) {
				if str(event["type"]) != "tool" || interactiveTool(str(event["name"])) {
					continue
				}
				events = append(events, executionToolPreview(event))
			}
		}
		return object{"events": events, "running": running}
	}
	if turns, ok := body["turns"].([]any); ok {
		batch := map[int64]object{}
		for _, value := range turns[:min(len(turns), 200)] {
			if turn, ok := integer(value); ok && batch[turn] == nil {
				batch[turn] = read(turn)
			}
		}
		return Success(object{"byTurn": batch})
	}
	if turn, ok := integer(body["turn"]); ok {
		return Success(read(turn))
	}
	return Failure("bot/invalid", "A turn number is required.")
}

// The Web history and inline previews read the same execution receipts. Keep
// full arguments and outputs on the individually authorized detail read.
func executionToolPreview(event object) object {
	row := selectKeys(event, "type", "id", "name", "status", "activityKind", "text", "locations", "exitCode", "durationMs", "parentId")
	if str(row["text"]) == "" && array(row["locations"]) == nil {
		if target := receiptTarget(event); target != "" {
			row["target"] = target
		}
	}
	if item := firstString(event["workItemId"], workToolReceipt(str(event["name"]), str(event["status"]), event["output"])); item != "" {
		row["workItemId"] = item
	}
	if agent := agentPreview(event); agent != nil {
		row["agent"] = agent
	}
	row["detailAvailable"] = event["input"] != nil || event["output"] != nil || event["error"] != nil || event["changes"] != nil || row["agent"] != nil
	return row
}

func agentPreview(event object) object {
	detail := obj(event["agent"])
	if str(detail["action"]) == "" {
		return nil
	}
	preview := selectKeys(detail, "action", "model", "reasoningEffort")
	if agents := objects(detail["agents"]); len(agents) > 0 {
		rows := make([]object, 0, len(agents))
		for _, agent := range agents {
			rows = append(rows, selectKeys(agent, "threadId", "path", "status"))
		}
		preview["agents"] = rows
	}
	return preview
}

func (v *readView) numberedExecution(body object) Reply {
	bot, part := str(body["botId"]), str(body["sessionId"])
	turn, ok := integer(body["turn"])
	ws := v.workspace()
	if !ok || ws.entity("bots", bot) == nil || ws.ownerOf(part) != bot || v.hiddenTurn(part, turn) {
		return Failure("bot/refused", "Work process unavailable")
	}
	if body["toolId"] != nil && (str(body["toolId"]) == "" || estimateChars(str(body["toolId"])) > 400) {
		return Failure("bot/invalid", "Tool call unavailable")
	}
	wanted := str(body["toolId"])
	rows := []any{}
	for _, event := range orderedExecution(v.executionEvents(part, turn)) {
		if str(event["type"]) != "tool" {
			if wanted == "" {
				rows = append(rows, event)
			}
			continue
		}
		if wanted == "" {
			rows = append(rows, executionToolPreview(event))
		} else if str(event["id"]) == wanted && !interactiveTool(str(event["name"])) {
			rows = append(rows, stripInlineData(v.withNativeAgentDetail(part, turn, event)))
			break
		}
	}
	return Success(object{"events": rows, "running": v.turnRunning != nil && v.turnRunning(part, turn)})
}

func (v *readView) inlineToolDetail(body object, writable bool) Reply {
	botID, part, wanted := str(body["botId"]), str(body["sessionId"]), str(body["toolId"])
	turn, ok := integer(body["turn"])
	if !ok || botID == "" || v.workspace().ownerOf(part) != botID ||
		(v.hiddenTurn(part, turn) && !(writable && v.privateDelegationFromBot(botID, part, turn, true))) {
		return Failure("bot/refused", "Tool call unavailable")
	}
	for _, event := range v.executionToolEvents(part, turn) {
		if str(event["type"]) == "tool" && str(event["id"]) == wanted && !interactiveTool(str(event["name"])) {
			return Success(object{"events": []any{stripInlineData(v.withNativeAgentDetail(part, turn, event))}})
		}
	}
	return Failure("bot/refused", "Tool call unavailable")
}

// Older Codex receipts omitted their agent metadata. Restore it for an authorized
// detail read only, from the matching item in that session's native turn.
func (v *readView) withNativeAgentDetail(part string, turn int64, event object) object {
	name, id := str(event["name"]), str(event["id"])
	if v.nativeTurns == nil || event["agent"] != nil || id == "" ||
		(name != "collabAgentToolCall" && name != "subAgentActivity") ||
		(v.turnRunning != nil && v.turnRunning(part, turn)) {
		return event
	}
	for _, native := range v.matchNative(part, turn, v.loggedExecution(part, turn)) {
		if str(native["type"]) != "tool" || str(native["id"]) != id || str(native["name"]) != name ||
			str(native["activityKind"]) != "agent" {
			continue
		}
		if agent := obj(native["agent"]); str(agent["action"]) != "" {
			detail := maps.Clone(event)
			detail["agent"] = agent
			return detail
		}
	}
	return event
}

func (s *Service) execution(v *readView, endpoint string, body object, phoneDelegation bool) Reply {
	ws := v.workspace()
	id := str(body["botId"])
	sessionID := str(body["sessionId"])
	turn, validTurn := integer(body["turn"])
	switch endpoint {
	case "run-stats":
		bot := ws.entity("bots", id)
		if bot == nil {
			return Failure("bot/not-found", "Unknown Bot")
		}
		return Success(runStats(v, currentPart(bot)))
	case "turn-restart":
		if sessionID == "" || !validTurn || id == "" || ws.ownerOf(sessionID) != id {
			return Success(nil)
		}
		value := v.restartStatus(sessionID, turn)
		if value == nil {
			return Success(nil)
		}
		return Success(value)
	case "background-output":
		return backgroundOutput(v, sessionID, str(body["taskId"]))
	}

	delegated := str(body["scope"]) == "delegated"
	// Android opens inline tool rows with an unscoped chat-tool call. Use the same
	// direct delegation check as the chat page, with the mobile detail response.
	inlinePhoneTool := phoneDelegation && endpoint == "chat-tool" && str(body["scope"]) == ""
	if id == "" || !validTurn || ws.ownerOf(sessionID) != id ||
		(!delegated && v.hiddenTurn(sessionID, turn) && !(inlinePhoneTool && v.privateDelegationFromBot(id, sessionID, turn, true))) {
		if endpoint == "chat-tool" {
			return Failure("bot/refused", "Tool call unavailable")
		}
		return Failure("bot/refused", "Work process unavailable")
	}
	if delegated && !v.privateDelegation(id, sessionID, turn) {
		return Failure("bot/refused", "Tool details unavailable")
	}
	return executionProjection(v, endpoint, sessionID, turn, body, delegated, false)
}

type processRow struct {
	Type         string  `json:"type"`
	ToolID       string  `json:"toolId,omitempty"`
	Name         *string `json:"name,omitempty"`
	Status       *string `json:"status,omitempty"`
	WorkItemID   string  `json:"workItemId,omitempty"`
	ActivityKind string  `json:"activityKind,omitempty"`
	Text         string  `json:"text,omitempty"`
	ExitCode     any     `json:"exitCode,omitempty"`
	DurationMs   any     `json:"durationMs,omitempty"`
	ParentID     string  `json:"parentId,omitempty"`
	Agent        object  `json:"agent,omitempty"`
}

func executionProjection(v *readView, endpoint, sessionID string, turn int64, body object, delegated, associated bool) Reply {
	events := v.executionEvents(sessionID, turn)
	if delegated {
		events = slices.DeleteFunc(events, func(event object) bool {
			name := str(event["name"])
			for _, excluded := range []string{"ask_user", "request_secret", "show_view", "show_component", "group_relay", "message_bot"} {
				if name == excluded || name == "mcp_godbot_"+excluded || strings.HasSuffix(name, "__"+excluded) {
					return true
				}
			}
			return str(event["type"]) != "tool"
		})
	} else if endpoint != "chat-tool" {
		events = orderedExecution(events)
	}
	if endpoint == "chat-tool" {
		wanted := str(body["toolId"])
		for _, event := range events {
			if wanted != "" && str(event["type"]) == "tool" && str(event["id"]) == wanted && !interactiveTool(str(event["name"])) {
				return Success(toolDetail(v.withNativeAgentDetail(sessionID, turn, event), v.order))
			}
		}
		return Failure("bot/refused", "Tool call unavailable")
	}
	rows := make([]processRow, 0, len(events))
	for _, event := range events {
		switch kind := str(event["type"]); kind {
		case "input", "text", "error":
			if text := str(event["text"]); strings.TrimSpace(text) != "" {
				rows = append(rows, processRow{Type: kind, Text: clippedJS(text, 4000)})
			}
		case "tool":
			id, name := str(event["id"]), str(event["name"])
			label := firstString(name, id)
			row := processRow{Type: "tool", Name: &label, WorkItemID: firstString(event["workItemId"],
				workToolReceipt(name, str(event["status"]), event["output"])), ParentID: str(event["parentId"])}
			if status, ok := event["status"].(string); ok {
				row.Status = &status
			}
			if id != "" && !interactiveTool(name) {
				row.ToolID = id
			}
			target := firstString(formatLocation(first(array(event["locations"]))), event["text"], event["target"])
			if target == "" && array(event["locations"]) == nil {
				target = receiptTarget(event)
			}
			row.Text = clippedJS(target, 400)
			if delegated {
				row.ActivityKind = toolKind(name, target, str(event["activityKind"]))
			}
			if row.Agent = agentPreview(event); row.Agent != nil {
				row.ActivityKind = "agent"
			}
			if n, ok := event["exitCode"].(json.Number); ok {
				row.ExitCode = n
			}
			if n, ok := event["durationMs"].(json.Number); ok {
				row.DurationMs = n
			}
			rows = append(rows, row)
		}
	}
	end := len(rows)
	if before, ok := integer(body["before"]); associated && ok && before > 0 {
		end = int(min(before, int64(end)))
	}
	omitted := max(0, end-500)
	running := v.turnRunning != nil && v.turnRunning(sessionID, turn)
	value := object{"running": running, "events": rows[omitted:end]}
	if omitted > 0 {
		value["omitted"] = omitted
	}
	// The frozen host hashes this property order even though the response is
	// ordinary JSON. Preserve it so the next host can compare a cached receipt.
	stable := struct {
		Running bool         `json:"running"`
		Events  []processRow `json:"events"`
		Omitted int          `json:"omitted,omitempty"`
	}{running, rows[omitted:end], omitted}
	digest := sha256.Sum256(encodeJSJSON(stable))
	rev := hex.EncodeToString(digest[:8])
	if str(body["knownRev"]) == rev {
		return Success(object{"running": running, "rev": rev, "unchanged": true})
	}
	value["rev"] = rev
	return Success(value)
}

func clippedJS(text string, limit int) string {
	short := head(text, limit)
	if short == text {
		return text
	}
	return short + "…"
}

var skillPath = regexp.MustCompile(`(?i)(^|[/\\])skills[/\\][^/\\]+[/\\]SKILL\.md$`)
var toolKinds = map[string]string{
	"bash": "command", "shell": "command", "pwsh": "command", "powershell": "command", "execcommand": "command", "runcommand": "command",
	"writestdin": "command", "commandexecution": "command", "terminalexec": "command",
	"runcode": "code", "cuaruncode": "code",
	"read": "read", "readfile": "read", "viewfile": "read", "readimage": "read", "imageview": "read", "listdirectory": "read", "listfiles": "read",
	"search": "search", "grep": "search", "glob": "search", "find": "search", "grepsearch": "search", "filesearch": "search",
	"edit": "edit", "write": "edit", "multiedit": "edit", "writefile": "edit", "applypatch": "edit", "filechange": "edit",
	"replacefilecontent": "edit", "multireplacefilecontent": "edit", "delete": "edit", "move": "edit",
	"skill": "skill", "loadskill": "skill", "useskill": "skill", "skillload": "skill",
	"websearch": "webSearch", "searchweb": "webSearch",
	"webfetch": "webFetch", "fetch": "webFetch", "readurlcontent": "webFetch", "browse": "webFetch", "browsersubagent": "webFetch",
	"agent": "agent", "subagent": "agent", "spawnagent": "agent", "collabagenttoolcall": "agent", "subagentactivity": "agent",
	"plan": "plan", "todowrite": "plan", "updateplan": "plan", "tasklist": "plan", "creategoal": "plan", "updategoal": "plan",
	"imagegeneration": "image", "generateimage": "image",
}

func toolKind(name, target, reported string) string {
	kind := reported
	if kind == "" {
		key := strings.NewReplacer("_", "", " ", "", "-", "").Replace(strings.ToLower(name))
		kind = toolKinds[key]
	}
	if kind == "read" && skillPath.MatchString(target) {
		return "skill"
	}
	return kind
}

func (v *readView) privateDelegation(botID, sessionID string, turn int64) bool {
	return v.privateDelegationFromBot(botID, sessionID, turn, false)
}

func privateDelegationSource(source object, direct bool) bool {
	return str(source["kind"]) == "bot" && str(source["role"]) == "request" && !yes(source["handoff"]) &&
		str(source["roomId"]) == "" && str(source["senderRoomId"]) == "" && str(source["audience"]) != "user" &&
		(str(source["senderSessionId"]) != "" || !direct && strings.HasPrefix(str(source["exchangeId"]), "board-comment/"))
}

func (v *readView) privateDelegationFromBot(botID, sessionID string, turn int64, direct bool) bool {
	if !v.hiddenTurn(sessionID, turn) || conversationID(v.workspace().entity("bots", botID), sessionID) == "" {
		return false
	}
	events := v.jsonRows(`SELECT line FROM session_events WHERE session_id=? AND type IN
		('turn/start','turn/end','user/message','assistant/message','assistant/attempt') ORDER BY seq`, sessionID)
	var current int64
	var pending object
	waiting := false
	for _, event := range events {
		data := obj(event["data"])
		switch str(event["type"]) {
		case "turn/start":
			current = number(data["turn"])
			waiting = pending == nil
			if current == turn && privateDelegationSource(pending, direct) {
				return true
			}
			pending = nil
		case "turn/end":
			current, pending, waiting = 0, nil, false
		case "user/message":
			source := obj(data["source"])
			if !slices.Contains([]string{"user", "schedule", "bot", "bot-reply"}, str(source["kind"])) {
				continue
			}
			if current == 0 {
				pending = source
			} else if waiting {
				waiting = false
				if current == turn && privateDelegationSource(source, direct) {
					return true
				}
			}
		case "assistant/message", "assistant/attempt":
			waiting, pending = false, nil
		}
	}
	return false
}

// toolDetail is the frozen host's mobileToolDetail fields: strings as they are,
// other values as JSON.stringify(value, elideBase64, 2) in their stored key order,
// cut at 8192 UTF-16 units (or marked cut when the history already cut them).
func toolDetail(event object, order keyOrder) object {
	fields := object{}
	if agent := obj(event["agent"]); str(agent["action"]) != "" {
		fields["agent"] = agent
	}
	for _, key := range []string{"cwd", "input", "output", "error", "changes"} {
		data := event[key]
		if data == nil {
			continue
		}
		text, ok := data.(string)
		if !ok {
			text = jsStringify(data, stringifyOptions{indent: "  ", order: order, elideBase64: true})
		}
		if short := head(text, 8192); short != text || slices.Contains(stringsOf(event["truncatedFields"]), key) {
			text = short + "…"
		}
		fields[key] = text
	}
	return fields
}

func backgroundOutput(v *readView, sessionID, taskID string) Reply {
	if taskID == "" || v.workspace().ownerOf(sessionID) == "" {
		return Failure("bot/stale", "That background task has ended")
	}
	for _, event := range v.jsonRowsOn(v.history, `SELECT data FROM execution_events
		WHERE part = ? AND json_extract(data,'$.taskId') = ? AND json_type(data,'$.output') = 'text'
		ORDER BY seq DESC LIMIT 1`, sessionID, taskID) {
		output := str(event["output"])
		total := number(nonNull(event["totalBytes"], len(output)))
		shown := min(len(output), 32<<10)
		return Success(object{"output": output[len(output)-shown:], "shownBytes": shown, "totalBytes": total, "truncated": int64(shown) < total})
	}
	return Failure("bot/stale", "That background task has ended")
}
func stripInlineData(value any) any {
	if row := obj(value); row != nil {
		out := object{}
		for key, v := range row {
			if key == "data" && str(row["type"]) == "base64" {
				out[key] = "…"
				continue
			}
			out[key] = stripInlineData(v)
		}
		return out
	}
	if rows := array(value); rows != nil {
		out := make([]any, 0, len(rows))
		for _, row := range rows {
			out = append(out, stripInlineData(row))
		}
		return out
	}
	return value
}
