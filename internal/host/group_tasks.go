package host

import (
	"context"
	"strings"

	"github.com/renjiegod/godbot/internal/turns"
)

// changeGroupTask serves user actions on tasks stored in earlier room records.
func (r *Runtime) changeGroupTask(ctx context.Context, operation string, body object) error {
	roomID, taskID := str(body["roomId"]), str(body["id"])
	note := utf16Head(strings.Join(strings.Fields(str(body["text"])), " "), 500)
	var notification string
	err := r.change(ctx, func(st *teamState) error {
		room := st.room(roomID)
		if owner := st.idx.owners[roomID]; room == nil && owner.Kind == turns.GroupRoom {
			roomID = owner.RoomID
			room = st.room(roomID)
		}
		if room == nil {
			return refused("No such group.")
		}
		task := obj(obj(room["tasks"])[taskID])
		if task == nil {
			return refused("No such task.")
		}
		switch str(task["status"]) {
		case "active", "review", "blocked":
		default:
			return refused("That task is already finished.")
		}
		at := r.now()
		if operation == "task-note" {
			if note == "" {
				return refused("Write a note first.")
			}
			task["notes"] = append(listOf(task["notes"]), object{"at": at, "by": "user", "text": note})
			if bot := st.bot(str(task["botId"])); bot != nil {
				notification = "@" + str(bot["name"]) + " " + note
			}
		} else {
			task["status"] = "cancelled"
		}
		task["updatedAt"] = at
		room["workBoardTasksRevision"] = num(room["workBoardTasksRevision"]) + 1
		st.touchEntity("rooms", roomID)
		return nil
	})
	if err != nil || notification == "" {
		return err
	}
	return r.send(ctx, object{"sessionId": roomID, "text": notification})
}
