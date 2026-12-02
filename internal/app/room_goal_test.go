package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

type goalRoomView struct {
	ID   string
	Goal *struct {
		ID, Title, Brief, Status, Reason, PausedBy string
		Revision                                   int
		Events                                     []struct{ Kind, By string }
	}
	PastGoals []struct{ ID, Status string }
}

func groupGoalRoom(t *testing.T, h *g2Host, roomID, endpoint string, data map[string]any) goalRoomView {
	t.Helper()
	var team struct{ Rooms []goalRoomView }
	h.call(endpoint, data, &team)
	for _, room := range team.Rooms {
		if room.ID == roomID {
			return room
		}
	}
	t.Fatalf("%s did not return group %s", endpoint, roomID)
	return goalRoomView{}
}

func TestGroupGoalDraftIsDurableAndCallsOnlyItsAdmin(t *testing.T) {
	worker := seedBot{id: "bot-worker", name: "Worker", model: lead.model}
	h := newG2Host(t, lead, worker)
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		if strings.Contains(input, "Goal draft fixture") && strings.Contains(input, "group_goal") {
			return "Admin received the goal draft."
		}
		return fakemessages.DefaultReply
	})
	h.start()
	var room goalRoomView
	h.call("create-room", map[string]any{"name": "Goal fixture", "mode": "everyone",
		"members": []string{lead.id, worker.id}}, &room)
	var unowned goalRoomView
	h.call("create-room", map[string]any{"name": "Unowned fixture", "admin": "",
		"members": []string{lead.id, worker.id}}, &unowned)
	if r := h.try("goal-draft", map[string]any{"roomId": unowned.ID, "text": "A goal"}); r.OK || r.Error.Code != "bot/refused" {
		t.Fatalf("draft without a current admin: %+v", r)
	}
	if r := h.try("goal-draft", map[string]any{"roomId": room.ID, "text": strings.Repeat("😀", 1001)}); r.OK || r.Error.Code != "bot/invalid" {
		t.Fatalf("brief over the frozen length: %+v", r)
	}
	draft := func(text string) goalRoomView {
		return groupGoalRoom(t, h, room.ID, "goal-draft", map[string]any{"roomId": room.ID, "text": text})
	}
	first := draft("Goal draft fixture\nVerify the outcome with @Worker.")
	if first.Goal == nil || !strings.HasPrefix(first.Goal.ID, "goal-") || first.Goal.Status != "drafting" ||
		first.Goal.Title != "Goal draft fixture" || first.Goal.Revision != 1 {
		t.Fatalf("first draft: %+v", first.Goal)
	}
	until(t, "the group admin replies to the goal draft", func() bool {
		return hasRow(h.groupRows(room.ID), lead.id, "Admin received the goal draft.")
	})
	if rows := h.groupRows(room.ID); !hasRow(rows, "", "Verify the outcome with @Worker") || hasRow(rows, worker.id, "") {
		t.Fatalf("the goal request reached an unexpected group member: %+v", rows)
	}
	revised := draft("Goal draft fixture revised\nUse the Android and Web evidence.")
	if revised.Goal == nil || revised.Goal.ID != first.Goal.ID || revised.Goal.Revision != 2 ||
		len(revised.Goal.Events) != 2 || revised.Goal.Events[1].By != "user" {
		t.Fatalf("revised draft: %+v", revised.Goal)
	}
	if r := h.try("goal-control", map[string]any{"roomId": room.ID, "goalId": "retired", "action": "clear"}); r.OK || r.Error.Code != "bot/stale" {
		t.Fatalf("stale goal clear: %+v", r)
	}
	h.restart()
	read := groupGoalRoom(t, h, room.ID, "state", nil)
	if read.Goal == nil || read.Goal.Brief != revised.Goal.Brief || read.Goal.ID != first.Goal.ID {
		t.Fatalf("restart lost the draft: %+v", read.Goal)
	}
	cleared := groupGoalRoom(t, h, room.ID, "goal-control", map[string]any{
		"roomId": room.ID, "goalId": first.Goal.ID, "action": "clear",
	})
	if cleared.Goal != nil || len(cleared.PastGoals) != 0 {
		t.Fatalf("clear unexpectedly archived a draft: %+v", cleared)
	}
}

func TestMigratedGroupGoalControlsPreserveProgressAndWakeAdmin(t *testing.T) {
	worker := seedBot{id: "bot-worker", name: "Worker", model: lead.model}
	h := newG2Host(t, lead, worker)
	pauseGate := newGate()
	t.Cleanup(pauseGate.open)
	const pauseMarker = "goal-pause-running-member-fixture"
	h.model.Respond(func(ctx context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		if strings.Contains(input, "resumed the goal") && strings.Contains(input, "Run the frozen cases") {
			return "Admin resumed the existing group goal."
		}
		if strings.Contains(input, pauseMarker) {
			pauseGate.wait(ctx)
			return "The running member finished."
		}
		return fakemessages.DefaultReply
	})
	h.start()
	var room goalRoomView
	h.call("create-room", map[string]any{"members": []string{lead.id, worker.id}}, &room)
	h.stop()
	db, err := store.OpenHome(t.Context(), h.home)
	if err != nil {
		t.Fatal(err)
	}
	active, err := json.Marshal(map[string]any{
		"id": "goal-migrated", "revision": 2, "status": "active", "title": "Release proof",
		"objective": "Verify the release", "acceptance": "Cases run", "nudges": 2, "idle": true, "current": 0,
		"stages": []any{map[string]any{"id": "s1", "title": "Run the frozen cases", "acceptance": "See reports",
			"status": "active", "tasks": []any{map[string]any{"id": "t1", "botId": lead.id, "task": "Check the group trace"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Main.Exec("UPDATE entities SET data=json_set(data,'$.goal',json(?)) WHERE kind='rooms' AND id=?",
		string(active), room.ID); err != nil {
		t.Fatal(err)
	}
	db.Close()
	h.start()
	control := func(action string, stopWork bool) goalRoomView {
		return groupGoalRoom(t, h, room.ID, "goal-control", map[string]any{
			"roomId": room.ID, "goalId": "goal-migrated", "action": action, "stopWork": stopWork,
		})
	}
	if r := h.try("goal-draft", map[string]any{"roomId": room.ID, "text": "Replace a running plan"}); r.OK || r.Error.Code != "bot/refused" {
		t.Fatalf("draft replaced a running goal: %+v", r)
	}
	h.call("send", map[string]any{"sessionId": room.ID, "text": "@Worker " + pauseMarker}, nil)
	var activeMember string
	h.model.Wait(t, "a group member starts work before pause", func(calls []fakemessages.Call) bool {
		for _, call := range calls {
			if strings.Contains(call.LastUserInput(), pauseMarker) {
				activeMember = call.Session()
				return true
			}
		}
		return false
	})
	if !h.state().PartsRunning[activeMember] {
		t.Fatal("the called group member was already idle before pause")
	}
	paused := control("pause", true)
	if paused.Goal == nil || paused.Goal.Status != "paused" || paused.Goal.Revision != 3 || paused.Goal.PausedBy != "user" {
		t.Fatalf("pause persisted incorrect state: %+v", paused.Goal)
	}
	h.idle(activeMember)
	pauseGate.open()
	resumed := control("resume", false)
	if resumed.Goal == nil || resumed.Goal.Status != "active" || resumed.Goal.Revision != 4 || resumed.Goal.PausedBy != "" {
		t.Fatalf("resume persisted incorrect state: %+v", resumed.Goal)
	}
	until(t, "the admin receives the resumed group's existing plan", func() bool {
		return hasRow(h.groupRows(room.ID), lead.id, "Admin resumed the existing group goal.")
	})
	stopped := control("stop", false)
	if stopped.Goal == nil || stopped.Goal.Status != "stopped" || stopped.Goal.Revision != 5 ||
		stopped.Goal.Reason != "Stopped by the user" {
		t.Fatalf("stop persisted incorrect state: %+v", stopped.Goal)
	}
	archived := control("clear", false)
	if archived.Goal != nil || len(archived.PastGoals) != 1 || archived.PastGoals[0].ID != "goal-migrated" ||
		archived.PastGoals[0].Status != "stopped" {
		t.Fatalf("finished group goal was not archived: %+v", archived)
	}
	h.restart()
	if archived := groupGoalRoom(t, h, room.ID, "state", nil); archived.Goal != nil || len(archived.PastGoals) != 1 {
		t.Fatalf("archive was not durable: %+v", archived)
	}
}
