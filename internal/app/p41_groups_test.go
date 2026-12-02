package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

type groupRow struct {
	Kind  string `json:"kind"`
	BotID string `json:"botId"`
	Text  string `json:"text"`
}

func (h *g2Host) groupRows(roomID string) []groupRow {
	var out struct {
		Rows []groupRow `json:"rows"`
	}
	h.call("group-rows", map[string]any{"roomId": roomID, "from": 0, "to": 2_000_000_000}, &out)
	return out.Rows
}

func types(events []session.Event) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.Type)
	}
	return out
}

func hasRow(rows []groupRow, botID, text string) bool {
	for _, row := range rows {
		if row.BotID == botID && strings.Contains(row.Text, text) {
			return true
		}
	}
	return false
}

func TestGroupProgressWhileMemberSpeaks(t *testing.T) {
	worker := seedBot{id: "bot-worker", name: "Worker", model: lead.model}
	h := newG2Host(t, lead, worker)
	h.start()
	const marker = "hold this member reply"
	const answer = "The member finished the held reply."
	entered, release := make(chan struct{}, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	h.model.Respond(func(ctx context.Context, call fakemessages.Call) any {
		if !strings.Contains(call.LastUserInput(), marker) {
			return fakemessages.DefaultReply
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return answer
		case <-ctx.Done():
			return fakemessages.DefaultReply
		}
	})

	var room struct {
		ID string `json:"id"`
	}
	h.call("create-room", map[string]any{"name": "Live progress", "members": []string{lead.id, worker.id}}, &room)
	h.call("send", map[string]any{"sessionId": room.ID, "text": "@Lead " + marker}, nil)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the named member never entered the held model call")
	}

	type rowRange struct {
		From   int64  `json:"from"`
		Anchor string `json:"anchor"`
	}
	var liveCallID string
	var open rowRange
	until(t, "the room's group_relay result", func() bool {
		for _, event := range h.events(room.ID) {
			if event.Type != session.TypeToolResult {
				continue
			}
			var data struct {
				Message struct {
					ToolCallID string `json:"toolCallId"`
					ToolName   string `json:"toolName"`
					Content    []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(event.Data, &data) != nil || data.Message.ToolName != "group_relay" || len(data.Message.Content) != 1 {
				continue
			}
			if json.Unmarshal([]byte(data.Message.Content[0].Text), &open) == nil && open.Anchor != "" {
				liveCallID = data.Message.ToolCallID
				return liveCallID != ""
			}
		}
		return false
	})

	type roundProgress struct {
		CallID   string     `json:"callId"`
		Replies  []groupRow `json:"replies"`
		Speaking []string   `json:"speaking"`
	}
	type groupView struct {
		Rows     []groupRow `json:"rows"`
		Open     bool       `json:"open"`
		Active   bool       `json:"active"`
		Speaking []string   `json:"speaking"`
	}
	roomArg := map[string]any{"roomId": room.ID}
	var progress []roundProgress
	h.call("room-progress", roomArg, &progress)
	if len(progress) != 1 || progress[0].CallID != liveCallID || !slices.Equal(progress[0].Speaking, []string{lead.id}) ||
		progress[0].Replies == nil || len(progress[0].Replies) != 0 {
		t.Fatalf("held model call should expose its relay ID and speaker: %+v", progress)
	}
	h.call("room-progress", map[string]any{"roomId": "absent"}, &progress)
	if progress == nil || len(progress) != 0 {
		t.Fatalf("other rooms must have no progress: %+v", progress)
	}
	readOpen := func() groupView {
		var result groupView
		h.call("group-rows", map[string]any{"roomId": room.ID, "from": open.From, "anchor": open.Anchor}, &result)
		return result
	}
	if group := readOpen(); !group.Open || !group.Active || !slices.Equal(group.Speaking, []string{lead.id}) {
		t.Fatalf("the open relay rows should show the speaker: %+v", group)
	}
	var views []groupView
	h.call("group-rows-many", map[string]any{"roomId": room.ID, "ranges": []any{open, map[string]any{"from": open.From, "to": open.From}}}, &views)
	if len(views) != 2 || !views[0].Open || !views[0].Active || !slices.Equal(views[0].Speaking, []string{lead.id}) ||
		views[1].Open || views[1].Active || views[1].Speaking == nil || len(views[1].Speaking) != 0 {
		t.Fatalf("only the open range should show live status: %+v", views)
	}

	unblock()
	until(t, "the reply settles and the room stops speaking", func() bool {
		h.call("room-progress", roomArg, &progress)
		group := readOpen()
		return progress != nil && len(progress) == 0 && group.Open && !group.Active &&
			group.Speaking != nil && len(group.Speaking) == 0 && hasRow(group.Rows, lead.id, answer)
	})
}

// TestP41GroupRounds runs group rounds on the writable host (P4.1): a group made
// through the team channel, a plain message the admin answers, an @-call the
// named member answers, a member that calls another, the relay anchors the chat
// reads, and a deleted group.
func TestP41GroupRounds(t *testing.T) {
	worker := seedBot{id: "bot-worker", name: "Worker", model: "deepseek-official/deepseek-flash"}
	h := newG2Host(t, lead, worker)
	h.start()
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		// A member reads the earlier lines of the group too: the newest marker wins.
		switch {
		case strings.Contains(input, "relay-step"):
			return "Worker did the relay step."
		case strings.Contains(input, "relay-this"):
			return "@Worker please take relay-step"
		case strings.Contains(input, "worker-only"):
			return "Worker answers worker-only."
		case strings.Contains(input, "plain-question"):
			return "Lead answers the plain question."
		}
		return fakemessages.DefaultReply
	})
	var room struct {
		ID    string   `json:"id"`
		Admin string   `json:"admin"`
		Mode  string   `json:"mode"`
		Name  string   `json:"name"`
		Mem   []string `json:"members"`
	}
	h.call("create-room", map[string]any{"name": "Build room", "members": []string{lead.id, worker.id}}, &room)
	if room.Admin != lead.id || room.Mode != "admin" || room.Name != "Build room" || len(room.Mem) != 2 {
		t.Fatalf("room %+v", room)
	}
	if r := h.try("create-room", map[string]any{"name": "Build room", "members": []string{lead.id, worker.id}}); r.OK {
		t.Fatal("a second group took the same name")
	}

	h.call("send", map[string]any{"sessionId": room.ID, "text": "plain-question for the group"}, nil)
	until(t, "the admin answers a plain message", func() bool { return hasRow(h.groupRows(room.ID), lead.id, "Lead answers the plain question.") })
	if hasRow(h.groupRows(room.ID), worker.id, "") {
		t.Fatal("the worker answered a plain message in an admin group")
	}

	h.call("send", map[string]any{"sessionId": room.ID, "text": "@Worker worker-only please"}, nil)
	defer func() {
		if t.Failed() {
			t.Logf("rows %+v", h.groupRows(room.ID))
			for _, call := range h.model.Calls() {
				t.Logf("call %s: %.300q", call.Session(), call.LastUserInput())
			}
			t.Logf("room events %v", types(h.events(room.ID)))
		}
	}()
	until(t, "the named member answers", func() bool { return hasRow(h.groupRows(room.ID), worker.id, "Worker answers worker-only.") })

	h.call("send", map[string]any{"sessionId": room.ID, "text": "relay-this to the team"}, nil)
	until(t, "a member's @-call is answered", func() bool { return hasRow(h.groupRows(room.ID), worker.id, "Worker did the relay step.") })

	var chat struct {
		Items []struct {
			Kind  string `json:"kind"`
			Text  string `json:"text"`
			BotID string `json:"botId"`
		} `json:"items"`
	}
	until(t, "the group chat reads its rounds", func() bool {
		h.call("room-chat", map[string]any{"roomId": room.ID}, &chat)
		users, bots := 0, 0
		for _, item := range chat.Items {
			switch item.Kind {
			case "user":
				users++
			case "bot":
				bots++
			}
		}
		return users == 3 && bots >= 4
	})
	// The group's own session never called the model: every call came from a
	// member's session.
	var state struct {
		Rooms []struct {
			ID       string            `json:"id"`
			Sessions map[string]string `json:"sessions"`
		} `json:"rooms"`
	}
	h.call("state", map[string]any{}, &state)
	for _, call := range h.model.Calls() {
		if call.Session() == room.ID {
			t.Fatalf("the group's own session called the model: %s", call.Body)
		}
	}

	var view json.RawMessage
	h.call("delete-room", map[string]any{"id": room.ID}, &view)
	if strings.Contains(string(view), room.ID) {
		t.Fatal("the deleted group is still in the team")
	}
}
