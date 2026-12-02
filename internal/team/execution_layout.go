package team

import (
	"regexp"
	"strings"
)

func (v *readView) executionEvents(part string, turn int64) []object {
	saved := first(v.rowMap(v.history, "SELECT turn FROM execution_turns WHERE part=? AND turn=?", part, turn))
	if saved == nil {
		logged := v.loggedExecution(part, turn)
		if native := v.matchNative(part, turn, logged); native != nil {
			return native
		}
		return logged
	}
	events := v.orderedRowsOn(v.history, "SELECT data FROM execution_events WHERE part=? AND turn=? ORDER BY seq", part, turn)
	for _, row := range events {
		seq, ok := integer(row["messageSeq"])
		if !ok || str(row["type"]) != "text" || len(objects(row["layout"])) != 0 {
			continue
		}
		event := first(v.jsonRows("SELECT line FROM session_events WHERE session_id=? AND seq=? AND type='assistant/message'", part, seq))
		pieces := processText(obj(obj(event["data"])["message"])["content"])
		if len(objects(pieces["layout"])) > 0 {
			row["layout"] = pieces["layout"]
		}
	}
	return events
}

func (v *readView) executionToolEvents(part string, turn int64) []object {
	if first(v.rowMap(v.history, "SELECT turn FROM execution_turns WHERE part=? AND turn=?", part, turn)) == nil {
		return v.executionEvents(part, turn)
	}
	return v.jsonRowsOn(v.history, "SELECT data FROM execution_events WHERE part=? AND turn=? AND identity LIKE 'tool:%' ORDER BY seq", part, turn)
}

// Before execution_history was populated, ordinary DSH calls and replies
// lived only in the numbered Session turn's events.
func (v *readView) loggedExecution(part string, turn int64) []object {
	logged := v.orderedRowsOn(v.db, `WITH start AS (
		SELECT seq FROM session_events WHERE session_id=?1 AND type='turn/start' AND json_extract(line,'$.data.turn')=?2
		ORDER BY seq DESC LIMIT 1)
		SELECT line FROM session_events, start WHERE session_id=?1 AND session_events.seq>start.seq
		AND session_events.seq <= coalesce((SELECT min(next.seq) FROM session_events next
			WHERE next.session_id=?1 AND next.seq>start.seq AND next.type IN ('turn/start','turn/end')), 9007199254740991)
		ORDER BY session_events.seq`, part, turn)
	rows := []object{}
	tools := map[string]object{}
	for _, event := range logged {
		data := obj(event["data"])
		if value, ok := integer(data["turn"]); ok && value != turn {
			continue
		}
		message := obj(data["message"])
		switch str(event["type"]) {
		case "assistant/message":
			if row := processText(message["content"]); row != nil {
				rows = append(rows, row)
			}
		case "user/message":
			source := obj(nonNull(data["source"], message["source"]))
			if kind := str(source["kind"]); kind != "user" && (kind != "bot" || str(source["role"]) != "request" || yes(source["handoff"])) {
				continue
			}
			if text := processTextBlocks(nonNull(data["content"], message["content"])); text != "" {
				rows = append(rows, object{"type": "input", "text": text})
			}
		case "tool/call", "tool/ptc-dispatch-start", "tool/result", "tool/ptc-dispatch":
			id := firstString(data["subCallId"], message["toolCallId"], data["callId"])
			if id == "" {
				continue
			}
			row := tools[id]
			if row == nil {
				row = object{"type": "tool", "id": id, "status": "running"}
				tools[id] = row
				rows = append(rows, row)
			}
			if data["subCallId"] != nil && data["callId"] != nil {
				row["parentId"] = data["callId"]
			}
			for from, to := range map[string]string{"name": "name", "arguments": "input"} {
				if data[from] != nil {
					row[to] = data[from]
				}
			}
			if kind := str(event["type"]); kind == "tool/result" || kind == "tool/ptc-dispatch" {
				row["status"] = "completed"
				if yes(message["isError"]) || message["ok"] == false || yes(data["isError"]) {
					row["status"] = "failed"
				}
				row["output"] = nonNull(message["content"], data["content"])
				if code := obj(data["meta"])["exitCode"]; code != nil {
					row["exitCode"] = code
				}
				// A command's working directory is in its result (the shell's value).
				if cwd, ok := obj(data["meta"])["cwd"].(string); ok && cwd != "" {
					row["cwd"] = cwd
				}
			}
		case "turn/end":
			if reason := obj(data["reason"]); str(reason["kind"]) == "error" || str(reason["kind"]) == "failed" {
				rows = append(rows, object{"type": "error", "text": firstString(obj(reason["error"])["message"], reason["message"], "执行失败")})
			}
		}
	}
	return rows
}

func processTextBlocks(content any) string {
	if text, ok := content.(string); ok {
		return text
	}
	blocks := []string{}
	for _, block := range objects(content) {
		if str(block["type"]) == "text" {
			blocks = append(blocks, str(block["text"]))
		}
	}
	return strings.Join(blocks, "\n\n")
}

func processText(content any) object {
	layout := []object{}
	hasTool := false
	for _, block := range objects(content) {
		switch str(block["type"]) {
		case "text":
			if text := str(block["text"]); text != "" {
				layout = append(layout, object{"type": "text", "text": text})
			}
		case "tool-call":
			if id := str(block["id"]); id != "" {
				layout = append(layout, object{"type": "host-tool", "id": id})
				hasTool = true
			}
		case "reasoning":
			for line := range strings.SplitSeq(str(block["text"]), "\n") {
				if slot, ok := toolActivity(line); ok {
					layout = append(layout, object{"type": "activity", "name": slot.name, "text": slot.text, "id": slot.id, "status": slot.status})
					hasTool = true
				}
			}
		}
	}
	if hasTool && len(encodeJSJSON(layout)) <= 256<<10 {
		return object{"type": "text", "layout": layout}
	}
	if text := processTextBlocks(content); text != "" {
		return object{"type": "text", "text": text}
	}
	return nil
}

func orderedExecution(events []object) []object {
	var markers []toolSlot
	receipts := []object{}
	byID, host := map[string]object{}, map[string]bool{}
	for i, row := range events {
		if str(row["type"]) == "tool" {
			byID[str(row["id"])] = row
			receipts = append(receipts, row)
		}
		for j, piece := range objects(row["layout"]) {
			switch str(piece["type"]) {
			case "host-tool":
				host[str(piece["id"])] = true
			case "activity":
				markers = append(markers, toolSlot{anchor: toolAnchor{seq: int64(i), block: j},
					id: str(piece["id"]), name: str(piece["name"]), text: str(piece["text"]), status: str(piece["status"])})
			}
		}
	}
	slots := toolMarkers(markers)
	referenced := map[string]bool{}
	withoutID := map[string]int{}
	for _, slot := range slots {
		if slot.id == "" {
			withoutID[slot.name]++
		} else {
			referenced[slot.id] = true
		}
	}
	candidates := map[string][]object{}
	for _, row := range receipts {
		id, name := str(row["id"]), str(row["name"])
		if !host[id] && !referenced[id] {
			candidates[name] = append(candidates[name], row)
		}
	}
	mirrors := toolMirrorIDs(receipts, host)
	placed := map[string]bool{}
	bound := map[toolAnchor]object{}
	next := map[string]int{}
	for _, slot := range slots {
		if slot.id == "" && len(candidates[slot.name]) == withoutID[slot.name] {
			n := next[slot.name]
			slot.id = str(candidates[slot.name][n]["id"])
			next[slot.name] = n + 1
		}
		if mirrors[slot.id] {
			continue
		}
		row := object{"type": "tool", "id": slot.id, "name": slot.name, "text": slot.text}
		if slot.status != "" {
			row["status"] = slot.status
		}
		for key, field := range byID[slot.id] {
			row[key] = field
		}
		bound[slot.anchor] = row
		placed[slot.id] = slot.id != ""
	}
	out := []object{}
	shown := map[string]bool{}
	for i, row := range events {
		if id := str(row["id"]); str(row["type"]) == "tool" && (host[id] || mirrors[id] || placed[id]) {
			continue
		}
		layout := objects(row["layout"])
		if len(layout) == 0 {
			out = append(out, row)
			continue
		}
		for j, piece := range layout {
			switch str(piece["type"]) {
			case "text":
				out = append(out, piece)
			case "host-tool":
				piece = byID[str(piece["id"])]
				fallthrough
			case "activity":
				if str(piece["type"]) != "tool" {
					piece = bound[toolAnchor{seq: int64(i), block: j}]
				}
				if id := str(piece["id"]); piece != nil && !shown[id] {
					out = append(out, piece)
					shown[id] = id != ""
				}
			}
		}
	}
	return out
}

var (
	packageLabel = regexp.MustCompile(`^(?:npm|pnpm|yarn|bun)(?:\s+run)?\s+(?:test|build|lint|typecheck)(?:\s|$)`)
	commandName  = regexp.MustCompile(`^(?:[\w./\\:-]*[/\\])?([\w.-]+)(?:\s|$)`)
)

func commandTitle(raw string) string {
	command := strings.TrimSpace(raw)
	if task := packageLabel.FindString(command); task != "" {
		return strings.TrimSpace(task)
	}
	if prefix := commandName.FindStringSubmatch(command); prefix != nil {
		return prefix[1]
	}
	return ""
}

func receiptTarget(row object) string {
	value := row["input"]
	if text, ok := value.(string); ok {
		var parsed object
		if !strings.HasPrefix(strings.TrimSpace(text), "{") || decodeStored(text, &parsed) != nil {
			return commandTitle(text)
		}
		value = parsed
	}
	data := obj(value)
	arg := func(key string) string { return strings.TrimSpace(str(data[key])) }
	path := firstString(arg("file_path"), arg("path"))
	target := firstString(arg("description"), path, arg("pattern"), arg("query"), commandTitle(firstString(arg("command"), arg("cmd"))))
	if toolKind(str(row["name"]), path, str(row["activityKind"])) == "skill" {
		parts := strings.Split(strings.ReplaceAll(path, "\\", "/"), "/")
		var name string
		if len(parts) > 2 && skillPath.MatchString(path) {
			name = parts[len(parts)-2]
		}
		target = firstString(arg("name"), arg("skill"), name)
	}
	return head(strings.Join(strings.Fields(target), " "), 240)
}

// matchNative is the turn a local agent CLI recorded itself that is the same as a
// logged turn the execution history does not hold (execution-history.js
// matchNative): the one native turn, near the logged turn's start, whose text
// holds the logged turn's last words.
func (v *readView) matchNative(part string, turn int64, logged []object) []object {
	if v.nativeTurns == nil {
		return nil
	}
	last := ""
	for _, row := range logged {
		if str(row["type"]) != "text" {
			continue
		}
		text := strings.TrimSpace(str(row["text"]))
		if text == "" {
			for _, piece := range objects(row["layout"]) {
				if str(piece["type"]) == "text" && strings.TrimSpace(str(piece["text"])) != "" {
					text = strings.TrimSpace(str(piece["text"]))
				}
			}
		}
		if text != "" {
			last = text
		}
	}
	if last == "" {
		return nil
	}
	start := first(v.jsonRows(`SELECT line FROM session_events WHERE session_id=? AND type='turn/start'
		AND json_extract(line,'$.data.turn')=? ORDER BY seq DESC LIMIT 1`, part, turn))
	at, _ := integer(start["time"])
	window := int64(20_000)
	if len(last) >= 80 {
		window = 5 * 60_000
	}
	var match *NativeTurn
	natives := v.nativeTurns(part)
	for i := range natives {
		native := &natives[i]
		if at > 0 && !native.StartedAt.IsZero() {
			gap := native.StartedAt.UnixMilli() - at
			if gap < 0 {
				gap = -gap
			}
			if gap >= window {
				continue
			}
		}
		for _, event := range native.Events {
			if str(event["type"]) == "text" && strings.TrimSpace(str(event["text"])) == last {
				if match != nil {
					return nil
				}
				match = native
				break
			}
		}
	}
	if match == nil {
		return nil
	}
	rows := make([]object, 0, len(match.Events))
	for _, event := range match.Events {
		rows = append(rows, object(event))
	}
	return rows
}
