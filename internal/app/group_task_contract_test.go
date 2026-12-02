package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

func TestLegacyGroupTaskNoteAndCancel(t *testing.T) {
	worker := seedBot{id: "worker-for-old-task", name: "Worker", model: lead.model}
	h := newG2Host(t, lead, worker)
	h.start()
	var room struct {
		ID string `json:"id"`
	}
	h.call("create-room", map[string]any{"name": "Imported room", "members": []string{lead.id, worker.id}}, &room)
	h.stop()
	ctx := t.Context()
	db, err := store.OpenHome(ctx, h.home)
	if err != nil {
		t.Fatal(err)
	}
	var before map[string]any
	err = db.Read(ctx, func(tx *store.ReadTx) error {
		body, err := tx.Entity("rooms", room.ID)
		if err != nil {
			return err
		}
		return json.Unmarshal(body, &before)
	})
	if err != nil {
		t.Fatal(err)
	}
	before["tasks"] = map[string]any{"t_existing": map[string]any{
		"id": "t_existing", "goal": "An older group task", "status": "review", "botId": worker.id,
		"startedAt": 1700000000000, "updatedAt": 1700000000000,
	}}
	embedded, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Write(ctx, func(tx *store.WriteTx) error { return tx.PutEntity("rooms", room.ID, embedded) })
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	h.start()
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if strings.Contains(call.LastUserInput(), "Actually verify the historical task") {
			return "This is the response to the saved task note"
		}
		return "Ready"
	})
	find := func(endpoint string, body map[string]any) (task struct {
		Status string `json:"status"`
		Notes  []struct {
			Text string `json:"text"`
			By   string `json:"by"`
		} `json:"notes"`
	}) {
		t.Helper()
		var view struct {
			Rooms []struct {
				ID    string                     `json:"id"`
				Tasks map[string]json.RawMessage `json:"tasks"`
			} `json:"rooms"`
		}
		h.call(endpoint, body, &view)
		for _, item := range view.Rooms {
			if item.ID == room.ID {
				if err := json.Unmarshal(item.Tasks["t_existing"], &task); err != nil {
					t.Fatalf("legacy task missing from the team response: %v", err)
				}
				return task
			}
		}
		t.Fatal("group missing from the team response")
		return
	}
	request := map[string]any{"roomId": room.ID, "id": "t_existing", "text": "  Actually verify  \n the historical task   "}
	task := find("task-note", request)
	if len(task.Notes) != 1 || task.Notes[0].By != "user" || task.Notes[0].Text != "Actually verify the historical task" || task.Status != "review" {
		t.Fatalf("wrong updated task: %+v", task)
	}
	until(t, "the task owner replies to the note", func() bool {
		return hasRow(h.groupRows(room.ID), worker.id, "This is the response to the saved task note")
	})
	if task := find("task-cancel", request); task.Status != "cancelled" || len(task.Notes) != 1 {
		t.Fatalf("wrong cancelled task: %+v", task)
	}
	if response := h.try("task-note", request); response.OK || response.Error.Code != "bot/refused" {
		t.Fatalf("accepted a note on a cancelled task: %+v", response)
	}
	h.stop()
	h.start()
	if task := find("state", nil); task.Status != "cancelled" || len(task.Notes) != 1 {
		t.Fatalf("restart lost the task action: %+v", task)
	}
}
