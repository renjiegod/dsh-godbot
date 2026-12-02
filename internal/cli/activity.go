// Ported from src/host/team-runtime/tool-activity.js and shared/tool-timeline.js
// (toolReference), with local-agents.js codexTool's names. See THIRD_PARTY_NOTICES.

package cli

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// toolNames are Codex app-server item kinds as the chat names their calls
// (local-agents.js codexTool).
var toolNames = map[string]string{"commandExecution": "Shell", "fileChange": "Edit", "webSearch": "WebSearch",
	"imageView": "ImageView", "imageGeneration": "ImageGeneration"}

// ToolName is the name the chat gives a CLI's own tool call.
func ToolName(tool ToolEvent) string {
	if mapped, ok := toolNames[tool.Name]; ok {
		return mapped
	}
	if tool.Name == "mcpToolCall" || tool.Name == "dynamicToolCall" {
		return firstNonEmpty(tool.Title, tool.Name)
	}
	return tool.Name
}

var activityLabels = map[string]string{"running": "调用", "started": "调用", "pending": "调用", "completed": "完成", "failed": "失败",
	"declined": "已拒绝", "interrupted": "已中断"}

var displaySpace = regexp.MustCompile(`[\s\p{Cc}\p{Cf}]+`)

func display(value string, limit int) string {
	value = strings.TrimSpace(displaySpace.ReplaceAllString(value, " "))
	if utf8.RuneCountInString(value) > limit {
		value = string([]rune(value)[:limit])
	}
	return value
}

// ActivityLine is the line a CLI's own tool call leaves in the turn's reasoning as
// it starts and ends (tool-activity.js toolActivity, with toolReference's id):
// the chat places the call there. ok false for a change that is no status.
func ActivityLine(tool ToolEvent) (string, bool) {
	label, ok := activityLabels[tool.Status]
	if !ok {
		return "", false
	}
	title := display(ToolName(tool), 160)
	if title == "" {
		title = "tool"
	}
	line := "▸ " + title
	if detail := display(tool.Target, 240); detail != "" {
		line += " · " + detail
	}
	line += " · " + label
	if tool.ID != "" && len(tool.ID) <= 400 {
		id, _ := json.Marshal(tool.ID)
		line += "\ttool=" + string(id)
	}
	return line, true
}
