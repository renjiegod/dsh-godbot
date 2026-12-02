package host

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/turns"
)

const roomTodoMax, roomTodoTextMax = 100, 200

type roomTodoResult struct {
	item    object
	todos   []object
	removed int
}

func (r *Runtime) roomTodoEndpoint(ctx context.Context, body object) (object, error) {
	action := str(body["action"])
	if action != "clear" && action != "remove" {
		action = "check"
	}
	var result object
	err := r.change(ctx, func(st *teamState) error {
		id := str(body["roomId"])
		room := st.room(id)
		if owner := st.idx.owners[id]; room == nil && owner.Kind == turns.GroupRoom {
			room = st.room(owner.RoomID)
		}
		if room == nil {
			return refusal{"room/not-found", "Unknown group chat"}
		}
		todos, err := r.changeRoomTodos(st, room, action, body, "")
		if err != nil {
			return err
		}
		result = object{"todos": todos.todos}
		if action == "clear" {
			result["removed"] = todos.removed
		} else {
			result["item"] = todos.item
		}
		return nil
	})
	return result, err
}

// changeRoomTodos serves both the group member tool and the user's group
// details. The team state lock covers the item lookup, change and save.
func (r *Runtime) changeRoomTodos(st *teamState, room object, action string, fields object, by string) (roomTodoResult, error) {
	todos := objects(room["todos"])
	out := roomTodoResult{}
	changed := false
	switch action {
	case "list":
	case "add":
		text := strings.Join(strings.Fields(str(fields["text"])), " ")
		if text == "" {
			return out, refused("Write the to-do first.")
		}
		if len(utf16.Encode([]rune(text))) > roomTodoTextMax {
			return out, refusedf("Keep a to-do under %d characters.", roomTodoTextMax)
		}
		if len(todos) >= roomTodoMax {
			return out, refusedf("The shared to-do list is full (%d). Remove one or clear the completed items.", roomTodoMax)
		}
		out.item = object{"id": r.cfg.NewID(), "text": text, "done": false, "createdAt": r.now(), "createdBy": by}
		todos, changed = append(todos, out.item), true
	case "check", "remove":
		at, err := roomTodoIndex(todos, str(fields["id"]), by != "")
		if err != nil {
			return out, err
		}
		out.item = todos[at]
		if action == "remove" {
			todos, changed = slices.Delete(todos, at, at+1), true
			break
		}
		done, given := fields["done"].(bool)
		if !given {
			// The panel toggles when it omits done. A member tool ticks by default.
			if by != "" {
				_, supplied := fields["done"]
				done = !supplied
			} else {
				done = !yes(out.item["done"])
			}
		}
		if out.item["done"] != done {
			out.item["done"], changed = done, true
			if done {
				out.item["doneAt"] = r.now()
				if by != "" {
					out.item["doneBy"] = by
				}
			} else {
				delete(out.item, "doneAt")
				delete(out.item, "doneBy")
			}
		}
	case "clear":
		previous := len(todos)
		todos = slices.DeleteFunc(todos, func(row object) bool { return yes(row["done"]) })
		out.removed = previous - len(todos)
		changed = out.removed > 0
	default:
		return out, refused(`Use action "list", "add", "check", "remove" or "clear".`)
	}
	if changed {
		room["todos"] = todos
		st.touchEntity("rooms", str(room["id"]))
	}
	out.todos = make([]object, 0, len(todos))
	for _, row := range todos {
		out.todos = append(out.todos, cloneObject(row))
	}
	if out.item != nil {
		out.item = cloneObject(out.item)
	}
	return out, nil
}

func roomTodoIndex(todos []object, ref string, prefix bool) (int, error) {
	if prefix {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return -1, refused("Which to-do? Pass the id from the list.")
		}
	}
	if found := slices.IndexFunc(todos, func(todo object) bool { return str(todo["id"]) == ref }); found >= 0 {
		return found, nil
	}
	if !prefix {
		return -1, refused("That to-do is no longer on the list.")
	}
	found := -1
	for i, todo := range todos {
		if strings.HasPrefix(str(todo["id"]), ref) {
			if found != -1 {
				return -1, refusedf("Several to-dos start with %q. Use a longer id.", ref)
			}
			found = i
		}
	}
	if found == -1 {
		return -1, refusedf("No to-do with id %q on the list.", ref)
	}
	return found, nil
}

func visibleTodoRoom(st *teamState, ref, botID string) (object, error) {
	room := st.room(ref)
	if room != nil && (st.isMain(botID) || containsID(strs(room["members"]), botID)) {
		return room, nil
	}
	wanted := normalize(unquote(ref))
	var visible []string
	var found object
	for _, candidate := range st.all("rooms") {
		if !st.isMain(botID) && !containsID(strs(candidate["members"]), botID) {
			continue
		}
		name := str(candidate["name"])
		visible = append(visible, fmt.Sprintf("%q", name))
		if room == nil && normalize(name) == wanted {
			if found != nil {
				return nil, refusedf("Several group chats are called %q. Rename one first.", unquote(ref))
			}
			found = candidate
		}
	}
	if found != nil {
		return found, nil
	}
	groups := strings.Join(visible, ", ")
	if groups == "" {
		groups = "none"
	}
	return nil, refusedf("No group chat called %q that you can see. Groups: %s.", unquote(ref), groups)
}

func (r *Runtime) groupTodoTool(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var fields object
	if err := json.Unmarshal(call.Arguments, &fields); err != nil {
		return agent.TextResult("Supply the group and a to-do action."), nil
	}
	botID := r.botOfSession(call.SessionID)
	action := strings.TrimSpace(str(fields["action"]))
	var roomName string
	var out roomTodoResult
	err := r.change(ctx, func(st *teamState) error {
		if st.bot(botID) == nil {
			return refused("Only Bots on the team can use a group to-do list.")
		}
		room, err := visibleTodoRoom(st, str(fields["group"]), botID)
		if err != nil {
			return err
		}
		roomName = str(room["name"])
		out, err = r.changeRoomTodos(st, room, action, fields, botID)
		return err
	})
	if err != nil {
		if roomName != "" {
			return agent.TextResult(fmt.Sprintf("Could not change the to-do list of %q: %s", roomName, err)), nil
		}
		return agent.TextResult(err.Error()), nil
	}
	open := len(out.todos)
	for _, todo := range out.todos {
		if yes(todo["done"]) {
			open--
		}
	}
	text := str(out.item["text"])
	switch action {
	case "list":
		return agent.TextResult(formatRoomTodos(roomName, out.todos, open)), nil
	case "add":
		return agent.TextResult(fmt.Sprintf("Added %q to the shared to-do list of %q (%d open, todo %s).", text, roomName, open, todoShortID(out.item))), nil
	case "check":
		verb := "Unticked"
		if yes(out.item["done"]) {
			verb = "Ticked"
		}
		return agent.TextResult(fmt.Sprintf("%s %q (%d open).", verb, text, open)), nil
	case "remove":
		return agent.TextResult(fmt.Sprintf("Removed %q from the shared to-do list of %q (%d open).", text, roomName, open)), nil
	case "clear":
		if out.removed == 0 {
			return agent.TextResult(fmt.Sprintf("No completed to-dos to clear on %q (%d open).", roomName, open)), nil
		}
		noun := "to-dos"
		if out.removed == 1 {
			noun = "to-do"
		}
		return agent.TextResult(fmt.Sprintf("Cleared %d completed %s from %q (%d open).", out.removed, noun, roomName, open)), nil
	}
	return agent.TextResult(`Use action "list", "add", "check", "remove" or "clear".`), nil
}

func formatRoomTodos(name string, todos []object, open int) string {
	if len(todos) == 0 {
		return fmt.Sprintf(`The shared to-do list of %q is empty. Add one with action "add".`, name)
	}
	slices.SortStableFunc(todos, func(a, b object) int {
		if yes(a["done"]) != yes(b["done"]) {
			if yes(a["done"]) {
				return 1
			}
			return -1
		}
		left, _ := integer(a["createdAt"])
		right, _ := integer(b["createdAt"])
		return cmp.Compare(left, right)
	})
	lines := []string{fmt.Sprintf("Shared to-do list of %q (%d open, %d done):", name, open, len(todos)-open)}
	for _, todo := range todos {
		mark := " "
		if yes(todo["done"]) {
			mark = "x"
		}
		lines = append(lines, fmt.Sprintf("- [%s] %s (todo %s)", mark, str(todo["text"]), todoShortID(todo)))
	}
	return strings.Join(lines, "\n")
}

func todoShortID(todo object) string {
	id := str(todo["id"])
	return id[:min(8, len(id))]
}
