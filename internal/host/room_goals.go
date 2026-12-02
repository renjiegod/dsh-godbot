package host

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

const (
	roomGoalTitleLimit = 80
	roomGoalBriefLimit = 2000
	roomGoalEventLimit = 50
	roomGoalPastLimit  = 5
)

type roomGoalAction struct {
	event    team.Line
	cue      string
	text     string
	stopWork bool
}

func (r *Runtime) roomGoalEndpoint(ctx context.Context, endpoint string, body object) error {
	// A pause that stops work must finish stopping the group before a later
	// resume queues the admin's round.
	r.roomGoalsMu.Lock()
	defer r.roomGoalsMu.Unlock()
	var roomID, roomSession, goalID string
	var action roomGoalAction
	err := r.change(ctx, func(st *teamState) error {
		ref := str(body["roomId"])
		room := st.room(ref)
		if owner := st.idx.owners[ref]; room == nil && owner.RoomID != "" && owner.BotID == "" {
			room = st.room(owner.RoomID)
		}
		if room == nil {
			return refused("Unknown group chat")
		}
		var err error
		if endpoint == "goal-draft" {
			action, err = r.draftRoomGoal(st, room, str(body["text"]))
		} else {
			action, err = r.controlRoomGoal(room, body)
		}
		if err != nil {
			return err
		}
		roomID, roomSession = str(room["id"]), roomPart(room)
		goalID = str(obj(room["goal"])["id"])
		st.touchEntity("rooms", roomID)
		return nil
	})
	if err != nil {
		return err
	}
	if action.event != nil {
		(roomStore{r}).Say(roomID, action.event)
	}
	if action.stopWork {
		_, err = r.stopRoomWork(r.ctx, roomID)
		return err
	}
	if action.cue == "" {
		return nil
	}
	if err := r.ensureSession(r.ctx, roomSession); err != nil {
		return err
	}
	return r.engine.Followup(r.ctx, roomSession, turns.Message{
		ID: r.cfg.NewID(), Role: llm.RoleUser, Content: []llm.Block{llm.Text(action.text)},
		Source: mustJSON(turns.Source{Kind: turns.KindBot, Form: "relay", Role: "goal", RoomID: roomID,
			ExchangeID: r.cfg.NewID(), GoalCue: action.cue, GoalID: goalID, SenderName: "You"}),
	})
}

func (r *Runtime) draftRoomGoal(st *teamState, room object, text string) (roomGoalAction, error) {
	text = strings.TrimSpace(text)
	if text == "" || utf16Length(text) > roomGoalBriefLimit {
		return roomGoalAction{}, invalid("Write what this group should achieve, in at most 2000 characters.")
	}
	admin := str(room["admin"])
	if !slices.Contains(strs(room["members"]), admin) || st.bot(admin) == nil {
		return roomGoalAction{}, refused("This group has no admin. Set one in the group settings first.")
	}
	goal := obj(room["goal"])
	status := str(goal["status"])
	if status == "active" || status == "paused" {
		return roomGoalAction{}, refused("This group already has a goal. Stop it first.")
	}
	if status == "complete" || status == "stopped" {
		archiveRoomGoal(room)
	}
	now := r.now()
	var excerpt string
	if status != "drafting" {
		id := strings.ReplaceAll(r.cfg.NewID(), "-", "")
		id = utf16Head(id, 8)
		goal = object{"id": "goal-" + id, "status": "drafting", "objective": "", "acceptance": "", "by": "user",
			"constraints": []any{}, "stages": []any{}, "current": -1, "createdAt": now,
			"counter": object{"stage": 0, "task": 0}}
		room["goal"] = goal
	} else {
		excerpt = headOfText(text, 300)
	}
	title, _, _ := strings.Cut(text, "\n")
	goal["title"], goal["brief"] = utf16Head(title, roomGoalTitleLimit), text
	touchRoomGoal(goal, "draft", excerpt, now)
	return roomGoalAction{event: roomGoalNotice(goal, "draft", ""), cue: "draft", text: "[Goal request]\n" + text}, nil
}

func (r *Runtime) controlRoomGoal(room, body object) (roomGoalAction, error) {
	goal := obj(room["goal"])
	if goal == nil || str(goal["id"]) != str(body["goalId"]) {
		return roomGoalAction{}, refusal{"bot/stale", "The goal has changed. Look again."}
	}
	status, action := str(goal["status"]), str(body["action"])
	wrongState := func(expected string) (roomGoalAction, error) {
		return roomGoalAction{}, refused(fmt.Sprintf("The goal of %q is %s; %s needs it to be %s.", str(room["name"]), status, action, expected))
	}
	now := r.now()
	var effect roomGoalAction
	var text string
	switch action {
	case "pause":
		if status != "active" {
			return wrongState("active")
		}
		goal["status"], goal["pausedBy"] = "paused", "user"
		effect.stopWork = body["stopWork"] == true
	case "resume":
		if status != "paused" {
			return wrongState("paused")
		}
		goal["status"] = "active"
		delete(goal, "pausedBy")
		effect.cue, effect.text = "resume", "[Goal resumed]"
	case "stop":
		if status != "drafting" && status != "active" && status != "paused" {
			return wrongState("drafting, active or paused")
		}
		text = "Stopped by the user"
		goal["status"], goal["reason"], goal["endedAt"] = "stopped", text, now
		effect.stopWork = true
	case "clear":
		if status == "active" || status == "paused" {
			return wrongState("drafting, complete or stopped")
		}
		if status == "drafting" {
			delete(room, "goal")
		} else {
			archiveRoomGoal(room)
		}
		return effect, nil
	default:
		return effect, invalid("Nothing to do")
	}
	touchRoomGoal(goal, action, text, now)
	effect.event = roomGoalNotice(goal, action, text)
	return effect, nil
}

func roomGoalNotice(goal object, kind, text string) team.Line {
	line := team.Line{"who": "Godbot", "kind": "notice", "reason": "goal", "event": kind,
		"title": str(goal["title"]), "count": len(objects(goal["stages"]))}
	if text != "" {
		line["text"] = text
	}
	return line
}

func touchRoomGoal(goal object, kind, text string, now int64) {
	revision, _ := integer(goal["revision"])
	goal["revision"], goal["updatedAt"], goal["nudges"] = revision+1, now, 0
	delete(goal, "idle")
	event := object{"at": now, "kind": kind, "by": "user"}
	if text != "" {
		event["text"] = text
	}
	list := append(listOf(goal["events"]), event)
	goal["events"] = list[max(0, len(list)-roomGoalEventLimit):]
}

func archiveRoomGoal(room object) {
	list := append(listOf(room["pastGoals"]), room["goal"])
	room["pastGoals"] = list[max(0, len(list)-roomGoalPastLimit):]
	delete(room, "goal")
}
