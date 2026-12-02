package team

import (
	"strings"

	"github.com/renjiegod/godbot/internal/session"
)

// MessageFeedItems projects one committed direct-chat event into the legacy
// team's message feed. The caller has already resolved an active chat owner and
// marked the assistant turn hidden if it belongs to a private exchange. A feed
// item has no page cursor, inline tools, or turn inherited from an earlier event.
func MessageFeedItems(event session.Event, hidden bool) []map[string]any {
	var data object
	if decodeStored(string(event.Data), &data) != nil {
		return nil
	}
	var items []map[string]any
	stamp := func(item object) {
		item["seq"], item["time"] = event.Seq, event.Time
		if turn, ok := integer(data["turn"]); ok {
			item["turn"] = turn
		}
		items = append(items, item)
	}
	switch event.Type {
	case session.TypeAssistantMessage:
		if hidden {
			return nil
		}
		for _, block := range objects(obj(data["message"])["content"]) {
			if text, visible := assistantText(block); visible {
				stamp(object{"kind": "bot", "text": text})
			}
		}
	case session.TypeUserMessage:
		item := projectFeedUser(data)
		if item != nil {
			stamp(item)
		}
	}
	return items
}

func assistantText(block object) (string, bool) {
	text, ok := block["text"].(string)
	return text, ok && str(block["type"]) == "text" && strings.TrimSpace(text) != ""
}

func projectFeedUser(data object) object {
	source := obj(data["source"])
	kind := str(source["kind"])
	if kind == "user-question-reply" {
		return projectFeedAnswer(contentText(data["content"]))
	}
	item := projectUser(data)
	if kind == "user" {
		// The frozen feed derives the IM label from the incoming IM request ID.
		delete(item, "via")
		if rpc := str(source["rpcId"]); strings.HasPrefix(rpc, "im:") {
			via, _, _ := strings.Cut(strings.TrimPrefix(rpc, "im:"), ":")
			if via != "" {
				item["via"] = via
			}
		}
	}
	return item
}

func projectFeedAnswer(text string) object {
	order := keyOrder{}
	reply, err := decodeOrdered(text, order)
	if err != nil {
		return nil
	}
	if reply["kind"] == "answer_to_pending_handoff" {
		id, idOK := reply["callId"].(string)
		reason, reasonOK := reply["reason"].(string)
		if !idOK || !reasonOK {
			return nil
		}
		note, outcome := str(reply["note"]), str(reply["outcome"])
		if outcome != "skipped" && outcome != "returned" {
			outcome = "done"
		}
		label := reason
		if note != "" {
			label += " — " + note
		}
		return object{"kind": "answer", "text": "[Browser handoff] " + label + "\nAnswer: " + outcome,
			"handoff": object{"callId": id, "reason": reason, "note": note, "outcome": outcome}}
	}
	if reply["kind"] != "answer_to_pending_question" {
		views := []object{}
		for _, view := range objects(reply["views"]) {
			_, idOK := view["id"].(string)
			_, titleOK := view["title"].(string)
			if idOK && titleOK && obj(view["view"]) != nil {
				views = append(views, view)
			}
		}
		if len(views) != 0 {
			answers := []object{}
			for _, answer := range objects(reply["answers"]) {
				_, idOK := answer["id"].(string)
				_, actionOK := answer["action"].(string)
				if idOK && actionOK && obj(answer["values"]) != nil {
					answers = append(answers, answer)
				}
			}
			var summaries []string
			for _, view := range views {
				heading := "[Answer to view card]"
				if title := str(view["title"]); title != "" {
					heading += " " + title
				}
				var answer object
				for _, row := range answers {
					if row["id"] == view["id"] {
						answer = row
						break
					}
				}
				summaries = append(summaries, heading+"\nAnswer: "+feedViewAnswer(obj(view["view"]), answer, order))
			}
			return object{"kind": "answer", "text": strings.Join(summaries, "\n\n"), "views": views, "answers": answers}
		}
	}
	questions, answers := []object{}, []object{}
	for _, item := range objects(reply["questions"]) {
		_, idOK := item["id"].(string)
		_, questionOK := item["question"].(string)
		if idOK && questionOK {
			questions = append(questions, item)
		}
	}
	if len(questions) == 0 {
		return nil
	}
	for _, item := range objects(reply["answers"]) {
		_, idOK := item["id"].(string)
		if idOK && array(item["selected"]) != nil {
			answers = append(answers, item)
		}
	}
	return object{"kind": "answer", "questions": questions, "answers": answers}
}

func feedViewAnswer(view, answer object, order keyOrder) string {
	values := obj(answer["values"])
	if values == nil {
		return "(skipped)"
	}
	inputs := feedViewInputs(view, obj(values["inputs"]))
	var parts []string
	switch {
	case array(values["selected"]) != nil:
		parts = append(parts, "selected: "+strings.Join(stringsOf(values["selected"]), ", "))
	case values["confirmed"] == true:
		parts = append(parts, "confirmed")
	case values["confirmed"] == false || values["canceled"] == true:
		parts = append(parts, "cancelled")
	case obj(values["fields"]) != nil:
		fields := obj(values["fields"])
		for _, name := range jsKeys(fields, order) {
			parts = append(parts, name+": "+jsText(fields[name]))
		}
	default:
		if len(inputs) == 0 {
			parts = append(parts, firstString(answer["action"], "(skipped)"))
		}
	}
	parts = append(parts, inputs...)
	return cutUTF16(firstString(strings.Join(parts, "; "), "(empty)"), 500)
}

func feedViewInputs(node object, inputs map[string]any) []string {
	if len(inputs) == 0 {
		return nil
	}
	var parts []string
	kind := str(node["type"])
	id := str(node["id"])
	if value, exists := inputs[id]; id != "" && exists && (kind == "toggle" || kind == "choice" || kind == "number" || kind == "slider") {
		label := firstString(node["label"], id)
		text := jsText(value)
		switch kind {
		case "toggle":
			text = "off"
			if value == true {
				text = "on"
			}
		case "choice":
			for _, option := range objects(node["options"]) {
				if text == str(option["value"]) {
					text = firstString(option["label"], text)
					break
				}
			}
		case "number", "slider":
			if unit := str(node["unit"]); unit != "" {
				text += " " + unit
			}
		}
		parts = append(parts, label+"="+text)
	}
	for _, child := range objects(node["children"]) {
		parts = append(parts, feedViewInputs(child, inputs)...)
	}
	return parts
}
