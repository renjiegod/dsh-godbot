package host

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/team"
)

func TestGroupTodoEndpointAndMemberShareDurableRows(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	if err := r.change(ctx, func(st *teamState) error {
		for id, name := range map[string]string{"lead": "Lead", "worker": "Worker", "other": "Other"} {
			st.objectField("bots")[id] = object{"id": id, "name": name}
			st.touchEntity("bots", id)
		}
		st.fields["mainBotIds"] = []any{"lead"}
		st.touch("mainBotIds")
		st.objectField("rooms")["room"] = object{"id": "room", "name": "Project",
			"sessionId": "room-current", "members": []any{"worker"},
			"sessions": object{"worker": "member-current"}}
		st.touchEntity("rooms", "room")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runTool := func(sessionID string, fields object) string {
		t.Helper()
		args, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		result, err := (teamTools{r}).RunTeamTool(ctx, agent.ToolCall{SessionID: sessionID, Name: "group_todo", Arguments: args})
		if err != nil || len(result.Content) != 1 {
			t.Fatalf("tool result: %#v, %v", result, err)
		}
		return result.Content[0].Text
	}
	if result := runTool("other", object{"group": "room", "action": "list"}); !strings.Contains(result, "Groups: none.") {
		t.Fatalf("non-member saw the room: %q", result)
	}
	if result := runTool("member-current", object{"group": "pRoJeCt", "action": "add", "text": "share   the receipt"}); !strings.Contains(result, `Added "share the receipt"`) {
		t.Fatalf("add: %q", result)
	}
	call := func(fields object) object {
		t.Helper()
		fields["roomId"] = "room-current"
		reply, handled := r.Write(ctx, team.BrowserOwner, "room-todo", fields)
		if !handled || !reply.OK {
			t.Fatalf("room-todo: %+v", reply)
		}
		return obj(*reply.Value)
	}
	if got := numberField(call(object{"action": "clear"})["removed"]); got != 0 {
		t.Fatalf("clearing completed items deleted an open item: %d", got)
	}
	seed := objects(call(object{"action": "clear"})["todos"])[0]
	if seed["createdBy"] != "worker" {
		t.Fatalf("member provenance missing: %+v", seed)
	}
	id := str(seed["id"])
	if result := runTool("lead", object{"group": "room", "action": "check", "id": id[:8]}); !strings.Contains(result, `Ticked "share the receipt"`) {
		t.Fatalf("Main Bot check: %q", result)
	}
	item := obj(call(object{"id": id})["item"])
	if item["done"] != false || item["doneAt"] != nil || item["doneBy"] != nil {
		t.Fatalf("panel reopen: %+v", item)
	}
	call(object{"id": id, "done": true})
	if got := numberField(call(object{"action": "clear"})["removed"]); got != 1 {
		t.Fatalf("completed row was not cleared: %d", got)
	}
	st, err := loadState(ctx, r.home)
	if err != nil {
		t.Fatal(err)
	}
	if len(objects(st.room("room")["todos"])) != 0 {
		t.Fatalf("removed rows reappeared from durable state: %v", st.room("room"))
	}
}

func numberField(value any) int64 {
	n, _ := integer(value)
	return n
}
