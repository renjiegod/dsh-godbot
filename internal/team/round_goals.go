package team

import (
	"fmt"
	"strings"
)

func roomGoalPosts(room RoundRoom, posts []Post) []Post {
	goalID, status := str(room.Goal["id"]), str(room.Goal["status"])
	kept := posts[:0]
	for _, post := range posts {
		switch post.GoalCue {
		case "resume":
			if post.GoalID != goalID || status != "active" {
				continue
			}
		case "draft":
			if post.GoalID != goalID || status != "drafting" {
				// The user's text remains in the room when a queued draft was
				// superseded. It no longer directs the admin to draft anything.
				post.GoalCue, post.GoalID = "", ""
			}
		}
		kept = append(kept, post)
	}
	return kept
}

func roomGoalCueNote(cue string) string {
	if cue == "resume" {
		return "the user resumed the goal"
	}
	return "the user wants to set a goal for this group"
}

func roomGoalPrompt(room RoundRoom, member RoundMember) string {
	goal := room.Goal
	status := str(goal["status"])
	admin := isAdmin(room, member.ID)
	var lines []string
	switch status {
	case "drafting":
		brief := str(goal["brief"])
		if admin {
			lines = []string{"The user wants this group to reach a goal: " + brief,
				"Find the facts and align on the objective and how to check it with the user. Ask only for decisions the user needs to make."}
		} else {
			lines = []string{"The admin is aligning a goal for this group: " + brief, "Help with facts when asked."}
		}
	case "active", "paused":
		lines = []string{"Goal: " + str(goal["title"]), "Objective: " + str(goal["objective"]), "Done when: " + str(goal["acceptance"])}
		if rules := stringsOf(goal["constraints"]); len(rules) > 0 {
			lines = append(lines, "Rules: "+strings.Join(rules, "; "))
		}
		stages := objects(goal["stages"])
		if index := int(number(goal["current"])); index >= 0 && index < len(stages) {
			stage := stages[index]
			lines = append(lines, fmt.Sprintf("Current stage %d: %s. Done when: %s", index+1, str(stage["title"]), str(stage["acceptance"])))
			for _, task := range objects(stage["tasks"]) {
				if admin || str(task["botId"]) == member.ID {
					lines = append(lines, "- "+str(task["task"]))
				}
			}
		}
		if status == "paused" {
			lines = append(lines, "The user paused the goal. Do not start new stage work.")
		}
	default:
		return ""
	}
	return "<group_goal status=\"" + status + "\">\n" + strings.Join(lines, "\n") + "\n</group_goal>"
}
