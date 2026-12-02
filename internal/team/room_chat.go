package team

import (
	"regexp"
	"strconv"
	"strings"
)

var roomRoundEvents = map[string]bool{
	"done": true, "stopped": true, "working": true, "approval": true, "failed": true,
	"missed": true, "lookup": true, "resumed": true, "cut": true,
}

var roomPostHeader = regexp.MustCompile(`^\[Group post from [^\r\n]*\]\r?\n`)

func roomWork(source object) object {
	part := str(source["sessionId"])
	turn, valid := integer(source["turn"])
	if part == "" || !valid {
		return nil
	}
	out := object{"sessionId": part, "turn": turn}
	if n := number(source["tools"]); n > 0 {
		out["tools"] = n
	}
	return out
}

func roomReminder(text string) string {
	values := []string{}
	for line := range strings.SplitSeq(text, "\n") {
		if encoded, ok := strings.CutPrefix(line, "reminder_prompt_json: "); ok {
			var prompt string
			if decodeStored(encoded, &prompt) != nil {
				return ""
			}
			if strings.TrimSpace(prompt) != "" {
				values = append(values, prompt)
			}
		}
		if encoded, ok := strings.CutPrefix(line, "reminders_json: "); ok {
			var tasks []object
			if decodeStored(encoded, &tasks) != nil {
				return ""
			}
			for _, task := range tasks {
				if prompt := str(task["reminder_prompt"]); strings.TrimSpace(prompt) != "" {
					values = append(values, prompt)
				}
			}
		}
	}
	return strings.Join(values, " · ")
}

func roomInput(event object, partID string) object {
	data := obj(event["data"])
	source := obj(data["source"])
	id := strconv.FormatInt(number(event["seq"]), 10)
	item := object{"id": id, "time": event["time"]}
	text := contentText(data["content"])
	switch str(source["kind"]) {
	case "user":
		item["kind"], item["text"], item["sessionId"] = "user", text, partID
		refs := []object{}
		for _, block := range objects(data["content"]) {
			if attachment := obj(block["attachment"]); str(block["type"]) == "image" && attachment != nil {
				ref := selectKeys(attachment, "attachmentId", "name")
				mime := nonNull(attachment["mediaType"], nonNull(attachment["mime"], attachment["mimeType"]))
				if mime != nil {
					ref["mime"] = mime
				}
				refs = append(refs, ref)
			}
		}
		if len(refs) > 0 {
			item["images"], item["imageRefs"] = len(refs), refs
		}
	case "schedule":
		item["kind"], item["event"], item["text"] = "event", "schedule", roomReminder(text)
		if id := source["workItemId"]; id != nil {
			item["workItemId"] = id
		}
	case "bot":
		if str(source["role"]) != "post" || source["logged"] != nil || source["failed"] != nil ||
			yes(source["resumed"]) || yes(source["stopped"]) || yes(source["done"]) {
			return nil
		}
		item["kind"], item["text"], item["sessionId"] = "bot", roomPostHeader.ReplaceAllString(text, ""), partID
		item["botId"], item["name"] = source["senderSessionId"], source["senderName"]
		if work := roomWork(obj(source["work"])); work != nil {
			item["work"] = work
		}
		if length := source["length"]; length != nil {
			for _, block := range objects(data["content"]) {
				if str(block["type"]) == "file" && block["attachment"] != nil {
					item["whole"] = object{"length": length, "file": block["attachment"]}
					break
				}
			}
		}
	default:
		return nil
	}
	return item
}

func roomReply(reply object, id, partID string) object {
	item := object{"id": id, "time": reply["time"]}
	kind := str(reply["kind"])
	switch kind {
	case "user":
		item["kind"], item["text"], item["sessionId"] = "user", str(reply["text"]), partID
		return item
	case "":
		item["kind"], item["text"], item["sessionId"] = "bot", str(reply["text"]), partID
		if duration := reply["duration"]; duration != nil {
			item["duration"] = duration
		}
	default:
		if !roomRoundEvents[kind] {
			return nil
		}
		item["kind"], item["event"] = "event", kind
		for _, key := range []string{"text", "code"} {
			if value := str(reply[key]); value != "" {
				item[key] = value
			}
		}
	}
	for _, key := range []string{"botId", "name", "color"} {
		if value := str(reply[key]); value != "" {
			item[key] = value
		}
	}
	if work := roomWork(obj(reply["work"])); work != nil {
		item["work"] = work
	}
	if changes := obj(reply["changes"]); changes != nil {
		item["changes"] = changes
	}
	return item
}

func (v *readView) roomItems(events []object, room object, partID string) []object {
	items := []object{}
	ws := v.workspace()
	var book []object
	loaded := false
	for _, event := range events {
		switch str(event["type"]) {
		case "user/message":
			if row := roomInput(event, partID); row != nil {
				items = append(items, row)
			}
		case "tool/result":
			message := obj(obj(event["data"])["message"])
			var relay object
			if decodeStored(contentText(message["content"]), &relay) != nil || relay == nil {
				continue
			}
			replies := array(relay["replies"])
			if _, ok := integer(relay["from"]); ok {
				if !loaded {
					loaded, book = true, v.groupBook(room)
				}
				for key, value := range relay {
					if key != "from" && key != "to" && key != "anchor" {
						delete(relay, key)
					} else if key == "to" && !isInteger(value) {
						delete(relay, key)
					}
				}
				rows := objects(groupRange(ws, room, book, relay)["rows"])
				replies = make([]any, 0, len(rows))
				for _, row := range rows {
					replies = append(replies, row)
				}
			}
			callID := firstString(message["toolCallId"], strconv.FormatInt(number(event["seq"]), 10))
			for i, raw := range replies {
				if row := roomReply(obj(raw), callID+":"+strconv.Itoa(i), partID); row != nil {
					items = append(items, row)
				}
			}
		}
	}
	return items
}
