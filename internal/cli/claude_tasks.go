// Ported from src/drivers/external/claude-tasks.js. See THIRD_PARTY_NOTICES.

package cli

import (
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// BackgroundTask is one background task a CLI process runs (a Claude Code shell,
// Monitor or subagent), as the chat lists it.
type BackgroundTask struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"` // shell, monitor, agent, workflow, mcp, remote, teammate, task
	Title   string    `json:"title"`
	Command string    `json:"command,omitempty"`
	Agent   string    `json:"agent,omitempty"`
	Since   time.Time `json:"since"`
	// Output: the CLI can read the end of its output (TaskOutput).
	Output bool `json:"output,omitempty"`
}

// TaskOutput is the end of a background task's output, as plain text.
type TaskOutput struct {
	Output     string `json:"output"`
	ShownBytes int    `json:"shownBytes"`
	TotalBytes int    `json:"totalBytes"`
	Truncated  bool   `json:"truncated"`
}

var claudeTaskKinds = map[string]string{
	"local_bash": "shell", "local_agent": "agent", "local_workflow": "workflow", "mcp_task": "mcp",
	"remote_agent": "remote", "in_process_teammate": "teammate", "monitor_mcp": "monitor", "monitor_ws": "monitor",
}

const (
	taskTitleMax   = 200
	taskCommandMax = 4000
	taskKept       = 64
)

type claudeTaskCall struct {
	name  string
	input map[string]json.RawMessage
}

type claudeTaskStart struct {
	toolUseID, description, agent string
}

type claudeTask struct {
	ID           string `json:"task_id"`
	TaskType     string `json:"task_type"`
	Description  string `json:"description"`
	ToolUseID    string `json:"tool_use_id"`
	SubagentType string `json:"subagent_type"`
	OffHost      bool   `json:"off_host"`
	Ambient      bool   `json:"ambient"`
}

// claudeTaskBook keeps what the host can tell about each background task a
// Claude Code process runs. Claude Code runs shells, Monitors and subagents inside
// its own process, so they end with it. After each change it sends
// `system/background_tasks_changed` with every task still live, which replaces
// what it said before. An `off_host` task works outside the process and an
// `ambient` one is the CLI's own housekeeping: neither keeps the process.
type claudeTaskBook struct {
	now    func() time.Time
	live   []claudeTask
	calls  map[string]claudeTaskCall
	callID []string
	starts map[string]claudeTaskStart
	since  map[string]time.Time
}

func newClaudeTaskBook(now func() time.Time) *claudeTaskBook {
	return &claudeTaskBook{now: now, calls: map[string]claudeTaskCall{}, starts: map[string]claudeTaskStart{}, since: map[string]time.Time{}}
}

// noteCall remembers a tool call of the model's, which a task_started may name.
func (b *claudeTaskBook) noteCall(id, name string, input json.RawMessage) {
	if id == "" {
		return
	}
	b.calls[id] = claudeTaskCall{name: name, input: decode[map[string]json.RawMessage](input)}
	b.callID = append(slices.DeleteFunc(b.callID, func(x string) bool { return x == id }), id)
	for len(b.callID) > taskKept {
		delete(b.calls, b.callID[0])
		b.callID = b.callID[1:]
	}
}

// observe reads a system event; it reports whether the live set changed.
func (b *claudeTaskBook) observe(line *claudeLine) bool {
	if line.Type != "system" {
		return false
	}
	id := line.TaskID
	switch line.Subtype {
	case "task_started":
		if id == "" {
			return false
		}
		b.starts[id] = claudeTaskStart{toolUseID: line.ToolUseID, description: line.Description, agent: firstNonEmpty(line.SubagentType, line.WorkflowName)}
		if _, ok := b.since[id]; !ok {
			b.since[id] = b.now()
		}
		return false
	case "task_updated":
		if id == "" {
			return false
		}
		patch := decode[map[string]json.RawMessage](line.Patch)
		if description := decode[string](patch["description"]); description != "" {
			if start, ok := b.starts[id]; ok {
				start.description = description
				b.starts[id] = start
			}
		}
		return false
	case "background_tasks_changed":
	default:
		return false
	}
	before := map[string]bool{}
	for _, task := range b.live {
		before[task.ID] = true
	}
	var tasks []claudeTask
	_ = json.Unmarshal(line.Tasks, &tasks)
	b.live = b.live[:0:0]
	now := map[string]bool{}
	for _, task := range tasks {
		if task.ID == "" || task.OffHost || task.Ambient {
			continue
		}
		b.live = append(b.live, task)
		now[task.ID] = true
		if _, ok := b.since[task.ID]; !ok {
			b.since[task.ID] = b.now()
		}
	}
	// A task that left the set has ended; its id is not used again.
	for id := range before {
		if !now[id] {
			delete(b.starts, id)
			delete(b.since, id)
		}
	}
	for len(b.starts) > taskKept {
		for id := range b.starts {
			delete(b.starts, id)
			break
		}
	}
	return true
}

// view lists the live tasks, oldest first.
func (b *claudeTaskBook) view() []BackgroundTask {
	out := make([]BackgroundTask, 0, len(b.live))
	for _, task := range b.live {
		start := b.starts[task.ID]
		callID := start.toolUseID
		if callID == "" {
			callID = task.ToolUseID
		}
		call := b.calls[callID]
		command := ""
		if call.name == "Bash" || call.name == "Monitor" {
			command = clip(decode[string](call.input["command"]), taskCommandMax)
		}
		kind := claudeTaskKinds[task.TaskType]
		if call.name == "Monitor" {
			kind = "monitor"
		}
		if kind == "" {
			kind = "task"
		}
		since, ok := b.since[task.ID]
		if !ok {
			since = b.now()
		}
		out = append(out, BackgroundTask{
			ID:      task.ID,
			Kind:    kind,
			Title:   firstNonEmpty(clip(start.description, taskTitleMax), clip(task.Description, taskTitleMax), clip(decode[string](call.input["description"]), taskTitleMax)),
			Command: command,
			Agent:   firstNonEmpty(clip(task.SubagentType, taskTitleMax), clip(start.agent, taskTitleMax), clip(decode[string](call.input["subagent_type"]), taskTitleMax)),
			Since:   since,
			Output:  task.TaskType == "local_bash",
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

func clip(text string, max int) string {
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > max {
		return string(runes[:max-1]) + "…"
	}
	return text
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

var (
	ansiSequence = regexp.MustCompile("\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|\x1b\\[[0-?]*[ -/]*[@-~]|\x1b[@-Z\\\\-_]")
	controlChars = regexp.MustCompile("[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")
)

// plainTaskOutput is what a command printed, as plain text: colours and cursor
// moves go, and a line a progress bar redrew with carriage returns keeps what it
// last showed.
func plainTaskOutput(text string) string {
	if text == "" {
		return ""
	}
	text = ansiSequence.ReplaceAllString(text, "")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.Contains(line, "\r") {
			parts := strings.Split(line, "\r")
			last := ""
			for _, part := range parts {
				if part != "" {
					last = part
				}
			}
			lines[i] = last
		}
	}
	return controlChars.ReplaceAllString(strings.Join(lines, "\n"), "")
}
