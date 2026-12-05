package team

import (
	"strconv"
	"strings"
)

type toolAnchor struct {
	seq   int64
	block int
	line  int
}

type toolSlot struct {
	anchor              toolAnchor
	key, id, name, text string
	status, botTarget   string
}

type toolReadGroup struct {
	markers []toolSlot
	calls   []toolSlot
	owners  map[string]bool
	results map[string]object
}

var toolActivityStatus = map[string]string{
	"调用": "running", "完成": "completed", "失败": "failed", "已拒绝": "declined", "已中断": "interrupted",
}

func toolActivity(line string) (slot toolSlot, valid bool) {
	text, yes := strings.CutPrefix(line, "▸ ")
	if !yes {
		return slot, false
	}
	label, ref, _ := strings.Cut(text, "\ttool=")
	parts := strings.Split(strings.TrimSpace(label), " · ")
	slot.status = toolActivityStatus[parts[len(parts)-1]]
	if slot.status != "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 || parts[0] == "" {
		return slot, false
	}
	slot.name, slot.text = parts[0], strings.Join(parts[1:], " · ")
	var id string
	if ref != "" && decodeStored(ref, &id) == nil && estimateChars(id) <= 400 {
		slot.id = id
	}
	return slot, true
}

func toolMarkers(entries []toolSlot) []toolSlot {
	slots := []toolSlot{}
	seen := map[string]bool{}
	type pending struct {
		indices   []int
		ambiguous bool
	}
	pendingByLabel := map[string]pending{}
	for _, entry := range entries {
		if entry.id != "" {
			if seen[entry.id] {
				continue
			}
			seen[entry.id] = true
		} else {
			key := entry.name + "\x00" + entry.text
			var group = pendingByLabel[key]
			if entry.status == "running" {
				group.ambiguous = group.ambiguous || len(group.indices) != 0
				group.indices = append(group.indices, len(slots))
				pendingByLabel[key] = group
			} else if entry.status != "" && len(group.indices) != 0 {
				if !group.ambiguous {
					slots[group.indices[0]].status = entry.status
				}
				group.indices = group.indices[1:]
				if len(group.indices) == 0 {
					delete(pendingByLabel, key)
				} else {
					pendingByLabel[key] = group
				}
				continue
			}
		}
		slots = append(slots, entry)
	}
	return slots
}

func workToolReceipt(name, status string, output any) string {
	if status != "completed" {
		return ""
	}
	name = strings.TrimPrefix(strings.TrimPrefix(name, "mcp__godbot__"), "mcp_godbot_")
	if name != "work_open" && name != "work_link" {
		return ""
	}
	if block := array(output); len(block) == 1 {
		if first := obj(block[0]); str(first["type"]) == "text" {
			output = first["text"]
		}
	}
	data := obj(output)
	if raw := str(output); raw != "" {
		_ = decodeStored(raw, &data)
	}
	id := str(data["workItemId"])
	if !boardID.MatchString(id) {
		return ""
	}
	return id
}

// The outer tool row can open the Bot exchange without exposing message arguments.
func toolBotTarget(name string, input any) string {
	name = strings.TrimPrefix(strings.TrimPrefix(name, "mcp__godbot__"), "mcp_godbot_")
	if name != "message_bot" {
		return ""
	}
	data := obj(input)
	if raw := str(input); raw != "" {
		_ = decodeStored(raw, &data)
	}
	return head(strings.TrimSpace(str(data["to"])), 160)
}

func readToolGroups(events []object, turn int64, hidden func(int64) bool) map[int64]*toolReadGroup {
	result := map[int64]*toolReadGroup{}
	for _, event := range events {
		data := obj(event["data"])
		if found, ok := integer(data["turn"]); ok {
			turn = found
		}
		if turn == 0 || hidden(turn) {
			continue
		}
		group := result[turn]
		if group == nil {
			group = &toolReadGroup{owners: map[string]bool{}, results: map[string]object{}}
			result[turn] = group
		}
		seq := number(event["seq"])
		kind := str(event["type"])
		switch kind {
		case "assistant/message":
			for i, raw := range array(obj(data["message"])["content"]) {
				block := obj(raw)
				if str(block["type"]) != "reasoning" {
					continue
				}
				for line, text := range strings.Split(str(block["text"]), "\n") {
					if marker, ok := toolActivity(text); ok {
						marker.anchor = toolAnchor{seq: seq, block: i, line: line}
						marker.key = strconv.FormatInt(number(nonNull(data["step"], seq)), 10) + ":" + strconv.Itoa(i) + ":" + strconv.Itoa(line)
						group.markers = append(group.markers, marker)
					}
				}
			}
		case "assistant/attempt":
			// A local CLI may stop before writing an assistant message. The
			// attempt still has the activity markers needed to place receipts
			// (including late receipts) in their original turn.
			for i, block := range objects(data["stream"]) {
				if str(block["type"]) != "reasoning-chunks" {
					continue
				}
				for line, text := range strings.Split(strings.Join(stringsOf(block["texts"]), ""), "\n") {
					if marker, ok := toolActivity(text); ok {
						marker.anchor = toolAnchor{seq: seq, block: -1}
						marker.key = strconv.FormatInt(number(nonNull(data["step"], seq)), 10) + ":attempt:" + strconv.Itoa(i) + ":" + strconv.Itoa(line)
						group.markers = append(group.markers, marker)
					}
				}
			}
		case "tool/call", "tool/ptc-dispatch-start":
			id := firstString(data["subCallId"], data["callId"])
			if id != "" && !group.owners[id] {
				group.owners[id] = true
				group.calls = append(group.calls, toolSlot{anchor: toolAnchor{seq: seq, block: -1}, id: id, key: id, name: str(data["name"]), status: "running", botTarget: toolBotTarget(str(data["name"]), data["arguments"])})
			}
		case "tool/result", "tool/ptc-dispatch":
			message := obj(data["message"])
			id := firstString(data["subCallId"], message["toolCallId"], data["callId"])
			status := "completed"
			if yes(message["isError"]) || message["ok"] == false || yes(data["isError"]) {
				status = "failed"
			}
			group.results[id] = object{"status": status, "output": nonNull(message["content"], data["content"])}
		}
	}
	return result
}

func toolMirrorIDs(receipts []object, host map[string]bool) map[string]bool {
	hosts, native := map[string][]object{}, map[string][]object{}
	for _, receipt := range receipts {
		id, name := str(receipt["id"]), str(receipt["name"])
		base := strings.TrimPrefix(strings.TrimPrefix(name, "mcp__godbot__"), "mcp_godbot_")
		if host[id] && strings.HasPrefix(id, "godbot-") {
			hosts[name] = append(hosts[name], receipt)
		} else if !host[id] && base != name {
			native[base] = append(native[base], receipt)
		}
	}
	skip := map[string]bool{}
	for name, shadow := range native {
		real := hosts[name]
		if len(real) != len(shadow) {
			continue
		}
		same := true
		for i := range shadow {
			same = same && shadow[i]["status"] == real[i]["status"]
		}
		if same {
			for _, receipt := range shadow {
				skip[str(receipt["id"])] = true
			}
		}
	}
	return skip
}

func (v *readView) inlineTools(events []object, partID, owner string, turn int64, hidden func(int64) bool) map[toolAnchor][]object {
	rows := map[toolAnchor][]object{}
	goSession := v.goSession(partID)
	for n, group := range readToolGroups(events, turn, hidden) {
		if len(group.markers)+len(group.calls) == 0 {
			continue
		}
		receipts := v.jsonRowsOn(v.history, `SELECT data FROM execution_events
			WHERE part=? AND turn=? AND json_extract(data,'$.type')='tool' ORDER BY seq`, partID, n)
		byID, unclaimed := map[string]object{}, map[string][]object{}
		referenced := map[string]bool{}
		withoutID := map[string]int{}
		slots := toolMarkers(group.markers)
		for _, slot := range slots {
			if slot.id != "" {
				referenced[slot.id] = true
			} else {
				withoutID[slot.name]++
			}
		}
		for _, receipt := range receipts {
			id, name := str(receipt["id"]), str(receipt["name"])
			byID[id] = receipt
			if !group.owners[id] && !referenced[id] {
				unclaimed[name] = append(unclaimed[name], receipt)
			}
		}
		skip := toolMirrorIDs(receipts, group.owners)
		active := v.turnRunning != nil && v.turnRunning(partID, n)
		appendRow := func(slot toolSlot, work string) {
			if skip[slot.id] {
				return
			}
			receipt := byID[slot.id]
			slot.name, slot.status = firstString(receipt["name"], slot.name), firstString(receipt["status"], slot.status)
			if slot.name == "" || interactiveTool(slot.name) {
				return
			}
			if slot.status == "" || (!active && (slot.status == "pending" || slot.status == "running")) {
				slot.status = "unknown"
			}
			row := object{"kind": "tool", "timelineId": timelineID(partID, n, "tool", firstString(slot.id, slot.key)),
				"sessionId": partID, "botId": owner, "turn": n, "name": slot.name, "status": slot.status}
			// chat-tool resolves a call by its receipt, or, in a session the Go
			// host started (which keeps no execution history yet), from the
			// session log.
			if receipt != nil || (slot.id != "" && len(receipts) == 0 && goSession) {
				row["toolId"] = slot.id
			}
			if agent := agentPreview(receipt); agent != nil {
				row["activityKind"] = "agent"
				row["agent"] = agent
			}
			text := firstString(formatLocation(first(array(receipt["locations"]))), receipt["text"], slot.text, receipt["target"])
			if text == "" && array(receipt["locations"]) == nil {
				text = receiptTarget(receipt)
			}
			if text != "" {
				row["text"] = head(text, 400)
			}
			if peer := firstString(slot.botTarget, toolBotTarget(slot.name, receipt["input"])); peer != "" {
				row["botTarget"] = peer
			}
			if item := firstString(receipt["workItemId"], work); item != "" {
				row["workItemId"] = item
			}
			rows[slot.anchor] = append(rows[slot.anchor], row)
		}
		positions := map[string]int{}
		for _, marker := range slots {
			if marker.id == "" && len(unclaimed[marker.name]) == withoutID[marker.name] {
				i := positions[marker.name]
				positions[marker.name] = i + 1
				marker.id = str(unclaimed[marker.name][i]["id"])
			}
			if !group.owners[marker.id] {
				appendRow(marker, "")
			}
		}
		for _, call := range group.calls {
			result := group.results[call.id]
			call.status = firstString(result["status"], call.status)
			appendRow(call, workToolReceipt(call.name, call.status, result["output"]))
		}
	}
	return rows
}

// goSession reports a session the Go host started (sessions.origin 'go'), as
// opposed to one imported from the JS host.
// A home from before the origin column (store schema 0003) has none.
func (v *readView) goSession(id string) bool {
	if v.db == nil || v.err != nil {
		return false
	}
	rows, err := v.db.Query("SELECT origin FROM sessions WHERE id = ?", id)
	if err != nil {
		return false
	}
	defer rows.Close()
	var origin string
	return rows.Next() && rows.Scan(&origin) == nil && origin == "go"
}
