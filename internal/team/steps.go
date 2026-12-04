package team

import (
	"regexp"
	"slices"
)

var stepNames = map[string]string{
	"list_secrets": "Checking the keys", "ask_user_question": "Waiting for your answer",
	"message_bot": "Asking another Bot", "stop_bot": "Stopping another Bot",
	"create_bot": "Creating a Bot", "update_bot": "Updating a Bot", "create_group": "Creating a group",
	"update_group": "Updating the group", "delete_group": "Deleting the group", "post_to_group": "Posting in the group",
	"list_bots": "Checking the team", "read_group_chat": "Reading a group chat", "read_own_chat": "Looking back through the chat",
	"remember": "Saving to memory", "forget": "Updating memory", "recall": "Checking memory",
}

var stepPhrases = []struct {
	match *regexp.Regexp
	label string
}{
	{regexp.MustCompile(`(?i)web_?search|search_?web`), "Searching online"},
	{regexp.MustCompile(`(?i)fetch|browse|browser|web`), "Reading a page"},
	{regexp.MustCompile(`(?i)shell|bash|pwsh|powershell|exec|command|terminal`), "Running shell commands"},
	{regexp.MustCompile(`(?i)^(read|view|cat)\b|read_`), "Opening a file"},
	{regexp.MustCompile(`(?i)grep|glob|list_dir|^ls$|find|search`), "Looking through files"},
	{regexp.MustCompile(`(?i)write|edit|patch|apply|replace`), "Writing changes"},
	{regexp.MustCompile(`(?i)image|photo|draw`), "Working on an image"},
}

func stepLabel(name string) any {
	if label := stepNames[name]; label != "" {
		return label
	}
	for _, entry := range stepPhrases {
		if entry.match.MatchString(name) {
			return entry.label
		}
	}
	return nil
}

func (v *readView) applySteps(items, events []object, sessionID string) []object {
	order := []int64{}
	tools := map[int64][]object{}
	var turn int64
	valid := false
	for _, event := range events {
		data := obj(event["data"])
		if str(event["type"]) == "turn/start" {
			if n, ok := integer(data["turn"]); ok {
				turn, valid = n, !v.hiddenTurn(sessionID, n)
			}
			continue
		}
		if !valid {
			continue
		}
		switch str(event["type"]) {
		case "tool/call":
			name, ok := data["name"].(string)
			if !ok || slices.Contains([]string{"ask_user", "request_secret", "group_relay"}, name) {
				continue
			}
			if tools[turn] == nil {
				order = append(order, turn)
			}
			tools[turn] = append(tools[turn], object{"callId": data["callId"], "name": name, "label": stepLabel(name)})
		case "tool/result":
			message := obj(data["message"])
			if ok, found := message["ok"].(bool); found {
				for _, tool := range tools[turn] {
					if str(tool["callId"]) == str(message["toolCallId"]) {
						tool["ok"] = ok
						break
					}
				}
			}
		}
	}
	for _, turn := range order {
		list := tools[turn]
		for _, tool := range list {
			delete(tool, "callId")
		}
		time := events[len(events)-1]["time"]
		at := len(items)
		for i := len(items) - 1; i >= 0; i-- {
			if n, ok := integer(items[i]["turn"]); ok && n == turn {
				at, time = i+1, items[i]["time"]
				break
			}
		}
		row := object{"kind": "steps", "turn": turn, "tools": list, "time": time}
		if ms, _ := v.thinkingTime(sessionID, turn); ms > 0 {
			row["ms"] = ms
		}
		items = slices.Insert(items, at, row)
	}
	return items
}
