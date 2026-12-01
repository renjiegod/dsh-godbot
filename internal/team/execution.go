package team

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
)

type toolEvent struct {
	id, name, status, label string
	turn                    int64
	input, output           any
}

func toolEvents(events []object, turn int64) map[string]*toolEvent {
	tools := map[string]*toolEvent{}
	for _, event := range events {
		data := obj(event["data"])
		if v, ok := integer(data["turn"]); ok {
			turn = v
		}
		switch str(event["type"]) {
		case "tool/call", "tool/ptc-dispatch-start":
			id := firstString(data["subCallId"], data["callId"])
			args := data["arguments"]
			parsed := obj(args)
			if value := str(args); value != "" {
				_ = decodeStored(value, &parsed)
			}
			if id != "" && tools[id] == nil {
				tools[id] = &toolEvent{id: id, name: str(data["name"]), status: "running", turn: turn,
					label: firstString(parsed["description"], parsed["path"], parsed["command"]), input: args}
			}
		case "tool/result", "tool/ptc-dispatch":
			message := obj(data["message"])
			id := firstString(data["subCallId"], message["toolCallId"], data["callId"])
			if tool := tools[id]; tool != nil {
				tool.status = "completed"
				if yes(message["isError"]) || message["ok"] == false || yes(data["isError"]) {
					tool.status = "failed"
				}
				tool.output = nonNull(message["content"], data["content"])
			}
		}
	}
	return tools
}

func interactiveTool(name string) bool {
	switch name {
	case "ask_user", "request_secret", "show_view", "group_relay":
		return true
	default:
		return false
	}
}

func (s *Service) execution(v *readView, endpoint string, body object) Reply {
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
	if id == "" || !validTurn || ws.ownerOf(sessionID) != id ||
		(!delegated && v.hiddenTurn(sessionID, turn)) {
		if endpoint == "chat-tool" {
			return Failure("bot/refused", "Tool call unavailable")
		}
		return Failure("bot/refused", "Work process unavailable")
	}
	if delegated && !v.privateDelegation(id, sessionID, turn) {
		return Failure("bot/refused", "Tool details unavailable")
	}
	return executionProjection(v, endpoint, sessionID, turn, body, delegated)
}

func executionProjection(v *readView, endpoint, sessionID string, turn int64, body object, delegated bool) Reply {
	events := v.jsonRowsOn(v.history, `SELECT data FROM execution_events WHERE part = ? AND turn = ? ORDER BY seq`, sessionID, turn)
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
	}
	if endpoint == "chat-tool" {
		wanted := str(body["toolId"])
		for _, event := range events {
			if wanted != "" && str(event["type"]) == "tool" && str(event["id"]) == wanted && !interactiveTool(str(event["name"])) {
				return Success(toolDetail(event))
			}
		}
		return Failure("bot/refused", "Tool call unavailable")
	}
	rows := make([]object, 0, len(events))
	for _, event := range events {
		switch kind := str(event["type"]); kind {
		case "input", "text", "error":
			if text := str(event["text"]); strings.TrimSpace(text) != "" {
				rows = append(rows, object{"type": kind, "text": clip(text, 4000)})
			}
		case "tool":
			id, name := str(event["id"]), str(event["name"])
			row := selectKeys(event, "type", "status", "workItemId", "exitCode", "durationMs", "parentId")
			row["name"] = firstString(name, id)
			if id != "" && !interactiveTool(name) {
				row["toolId"] = id
			}
			target := firstString(formatLocation(first(array(event["locations"]))), event["text"], event["target"])
			if target != "" {
				row["text"] = clip(target, 400)
			}
			if delegated {
				row["activityKind"] = firstString(event["activityKind"], "tool")
			}
			rows = append(rows, row)
		}
	}
	omitted := max(0, len(rows)-500)
	value := object{"running": false, "events": rows[omitted:]}
	if omitted > 0 {
		value["omitted"] = omitted
	}
	encoded, _ := json.Marshal(value)
	digest := sha256.Sum256(encoded)
	rev := hex.EncodeToString(digest[:8])
	if str(body["knownRev"]) == rev {
		return Success(object{"running": false, "rev": rev, "unchanged": true})
	}
	value["rev"] = rev
	return Success(value)
}

func (v *readView) privateDelegation(botID, sessionID string, turn int64) bool {
	if !v.hiddenTurn(sessionID, turn) || conversationID(v.workspace().entity("bots", botID), sessionID) == "" {
		return false
	}
	events := v.jsonRows(`SELECT line FROM session_events WHERE session_id=? AND type IN
		('turn/start','turn/end','user/message','assistant/message','assistant/attempt') ORDER BY seq`, sessionID)
	var current int64
	var pending object
	waiting := false
	private := func(source object) bool {
		return str(source["kind"]) == "bot" && str(source["role"]) == "request" && !yes(source["handoff"]) &&
			str(source["roomId"]) == "" && str(source["senderRoomId"]) == "" && str(source["audience"]) != "user" &&
			(strings.HasPrefix(str(source["exchangeId"]), "board-comment/") || str(source["senderSessionId"]) != "")
	}
	for _, event := range events {
		data := obj(event["data"])
		switch str(event["type"]) {
		case "turn/start":
			current = number(data["turn"])
			waiting = pending == nil
			if current == turn && private(pending) {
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
				if current == turn && private(source) {
					return true
				}
			}
		case "assistant/message", "assistant/attempt":
			waiting, pending = false, nil
		}
	}
	return false
}

func toolDetail(event object) object {
	fields := object{}
	for _, key := range []string{"cwd", "input", "output", "error", "changes"} {
		data := event[key]
		if data == nil {
			continue
		}
		text, ok := data.(string)
		if !ok {
			encoded, _ := json.MarshalIndent(stripInlineData(data), "", "  ")
			text = string(encoded)
		}
		safe := clip(text, 8192)
		for _, field := range stringsOf(event["truncatedFields"]) {
			if field == key && safe == text {
				safe += "…"
			}
		}
		fields[key] = safe
	}
	return fields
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

func runStats(v *readView, sessionID string) object {
	usage := object{"uncachedInputTokens": int64(0), "cacheReadTokens": int64(0), "cacheWriteTokens": int64(0), "outputTokens": int64(0)}
	stats := object{"turns": int64(0), "steps": int64(0), "decodeTokens": int64(0), "decodeMs": int64(0),
		"llmMs": int64(0), "toolMs": int64(0), "ttftMs": int64(0), "ttftSteps": int64(0)}
	pressure := object{}
	rows := v.jsonRows(`SELECT line FROM session_events WHERE session_id = ? AND type IN
		('turn/start','step/start','assistant/message','tool/result','request/context') ORDER BY seq`, sessionID)
	for _, event := range rows {
		data := obj(event["data"])
		switch str(event["type"]) {
		case "turn/start":
			stats["turns"] = number(stats["turns"]) + 1
		case "step/start":
			stats["steps"] = number(stats["steps"]) + 1
		case "request/context":
			for _, key := range []string{"contextWindow", "pressureTokens", "projectedTokens"} {
				if item := data[key]; item != nil {
					pressure[key] = item
				}
			}
		case "assistant/message":
			use := obj(data["usage"])
			ensure := map[string]any{
				"uncachedInputTokens": nonNull(use["uncachedInputTokens"], use["inputTokens"]),
				"cacheReadTokens":     use["cacheReadTokens"],
				"cacheWriteTokens":    use["cacheWriteTokens"],
				"outputTokens":        use["outputTokens"],
			}
			for key, value := range ensure {
				usage[key] = number(usage[key]) + number(value)
			}
			stats["decodeTokens"] = number(stats["decodeTokens"]) + number(use["outputTokens"])
			for _, key := range []string{"decodeMs", "llmMs", "ttftMs"} {
				stats[key] = number(stats[key]) + number(data[key])
			}
			if data["ttftMs"] != nil {
				stats["ttftSteps"] = number(stats["ttftSteps"]) + 1
			}
		case "tool/result":
			stats["toolMs"] = number(stats["toolMs"]) + number(data["durationMs"])
		}
	}
	return object{"contextPressure": pressure, "sessionStats": stats, "tokenUsage": usage}
}
