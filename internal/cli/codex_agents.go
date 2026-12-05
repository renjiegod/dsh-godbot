package cli

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	codexParticipantLimit = 16
	codexAgentTextLimit   = 8192
	// JSON may take six bytes per byte of text. Keep room under the
	// receipt's 256 KiB field limit for participant IDs and for an initial
	// prompt that may be absent in a later receipt.
	codexAgentTextBudget = 24 << 10
)

func (detail *ToolAgent) clip(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	detail.Truncated = true
	const ellipsis = "…"
	if limit < len(ellipsis) {
		return ""
	}
	end := limit - len(ellipsis)
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + ellipsis
}

// codexAgentTool reads the metadata shared by streamed and historical items.
func codexAgentTool(item map[string]json.RawMessage, started bool) *ToolEvent {
	kind := decode[string](item["type"])
	detail := &ToolAgent{}
	detail.Model = detail.clip(decode[string](item["model"]), 160)
	detail.ReasoningEffort = detail.clip(decode[string](item["reasoningEffort"]), 40)
	tool := &ToolEvent{ID: decode[string](item["id"]), Name: kind, Kind: "agent", Status: "completed", Agent: detail}
	if started {
		tool.Status = "running"
	}
	switch kind {
	case "collabAgentToolCall":
		detail.Action = detail.clip(decode[string](item["tool"]), 80)
		detail.Prompt = detail.clip(decode[string](item["prompt"]), codexAgentTextLimit)
		if !started {
			switch status := decode[string](item["status"]); status {
			case "inProgress":
				tool.Status = "running"
			case "failed", "interrupted":
				tool.Status = status
			}
		}
		states := decode[map[string]ToolParticipant](item["agentsStates"])
		// Native receivers are already in call order. Some Codex versions
		// send statuses for additional receivers only in agentsStates.
		seen := map[string]bool{}
		remaining := codexAgentTextBudget - len(detail.Prompt)
		for _, ids := range [][]string{decode[[]string](item["receiverThreadIds"]), slices.Sorted(maps.Keys(states))} {
			for _, id := range ids {
				if id == "" || seen[id] {
					continue
				}
				if len(id) > 400 || len(detail.Agents) >= codexParticipantLimit {
					detail.Truncated = true
					continue
				}
				state := states[id]
				message := detail.clip(state.Message, min(remaining, codexAgentTextLimit))
				remaining -= len(message)
				detail.Agents = append(detail.Agents, ToolParticipant{ThreadID: id, Status: detail.clip(state.Status, 40), Message: message})
				seen[id] = true
			}
		}
	case "subAgentActivity":
		detail.Action = detail.clip(decode[string](item["kind"]), 80)
		tool.Target = detail.clip(decode[string](item["agentPath"]), 400)
		id := decode[string](item["agentThreadId"])
		switch {
		case len(id) > 400:
			detail.Truncated = true
		case id != "":
			status := ""
			switch detail.Action {
			case "started":
				status = "running"
			case "completed", "interrupted":
				status = detail.Action
			}
			detail.Agents = []ToolParticipant{{ThreadID: id, Path: tool.Target, Status: status}}
		}
	}
	return tool
}

// Child notices carry their own thread and turn, and cannot be sent through
// the root chat. Keep only children named by that root's own launch receipts.
type codexChild struct {
	threadID   string
	parentTurn string
	firstTurn  string
	toolID     string
	detail     ToolAgent
	state      ToolParticipant
}

func (t *codexThread) child(threadID string) *codexChild {
	for _, child := range t.children {
		if child.threadID == threadID {
			return child
		}
	}
	return nil
}

func (c *codexProto) childOwner(threadID string) (*codexThread, *codexChild) {
	var owner *codexThread
	var binding *codexChild
	for thread := range c.threads {
		if child := thread.child(threadID); child != nil {
			if binding != nil {
				return nil, nil
			}
			owner, binding = thread, child
		}
	}
	return owner, binding
}

func (t *codexThread) agentNotice(item map[string]json.RawMessage, turn string, started bool) *rawEvent {
	tool := codexAgentTool(item, started)
	if tool.ID == "" {
		return nil
	}
	if tool.Name == "collabAgentToolCall" && tool.Agent.Action == "spawnAgent" && len(tool.Agent.Agents) == 1 {
		t.trackChild(tool, turn, tool.Agent.Agents[0])
	}
	if tool.Name == "subAgentActivity" && len(tool.Agent.Agents) == 1 {
		state := tool.Agent.Agents[0]
		child := t.child(state.ThreadID)
		switch tool.Agent.Action {
		case "started":
			child = t.trackChild(tool, turn, state)
			if child != nil && child.toolID == tool.ID {
				child.detail.Model = firstNonEmpty(tool.Agent.Model, child.detail.Model)
				child.detail.ReasoningEffort = firstNonEmpty(tool.Agent.ReasoningEffort, child.detail.ReasoningEffort)
				child.detail.Truncated = child.detail.Truncated || tool.Agent.Truncated
				tool.Agent = child.snapshot()
			}
		case "completed", "interrupted":
			if started {
				return nil
			}
			if child != nil && child.state.Status == "running" {
				child.state.Status = state.Status
				return child.update(t)
			}
			if child != nil {
				return nil
			}
		}
	}
	return &rawEvent{Event: Event{Type: EventTool, Tool: tool}, turn: turn}
}

func (t *codexThread) trackChild(tool *ToolEvent, turn string, state ToolParticipant) *codexChild {
	if child := t.child(state.ThreadID); child != nil {
		return child
	}
	if turn == "" || state.ThreadID == t.threadID {
		return nil
	}
	// Retain recent launches for notifications after the root turn.
	const recentChildren = 128
	if len(t.children) == recentChildren {
		t.children = slices.Delete(t.children, 0, 1)
	}
	child := &codexChild{threadID: state.ThreadID, parentTurn: turn, toolID: tool.ID, detail: *tool.Agent, state: state}
	t.children = append(t.children, child)
	return child
}

func (child *codexChild) snapshot() *ToolAgent {
	detail := child.detail
	detail.Agents = []ToolParticipant{child.state}
	return &detail
}

func (child *codexChild) update(owner *codexThread) *rawEvent {
	// An update patches the already-recorded launch, including when the root
	// has moved on. A child's completion must never close the root's turn.
	tool := &ToolEvent{ID: child.toolID, Status: "updated", Agent: child.snapshot(), Late: child.parentTurn != owner.turnID}
	return &rawEvent{Event: Event{Type: EventTool, Tool: tool}, turn: child.parentTurn}
}

func (child *codexChild) notice(owner *codexThread, method string, params codexParams) *rawEvent {
	if child == nil {
		return nil
	}
	turn := params.TurnID
	if params.Turn != nil {
		turn = params.Turn.ID
	}
	if turn == "" {
		return nil
	}
	if child.firstTurn == "" {
		switch method {
		case "turn/started", "item/completed", "turn/completed":
			child.firstTurn = turn
		}
	}
	if child.firstTurn != turn {
		return nil
	}
	previous, prompt, truncated := child.state, child.detail.Prompt, child.detail.Truncated
	switch method {
	case "turn/started":
		child.state.Status = "running"
	case "item/completed":
		child.readItem(params.Item)
	case "turn/completed":
		if params.Turn == nil {
			return nil
		}
		for _, item := range decode[[]map[string]json.RawMessage](params.Turn.Items) {
			child.readItem(item)
		}
		switch params.Turn.Status {
		case "completed", "interrupted":
			child.state.Status = params.Turn.Status
		case "failed":
			child.state.Status = "failed"
			if child.state.Message == "" && params.Turn.Error != nil {
				child.state.Message = child.detail.clip(params.Turn.Error.Message, codexAgentTextLimit)
			}
		}
	}
	if previous == child.state && prompt == child.detail.Prompt && truncated == child.detail.Truncated {
		return nil
	}
	return child.update(owner)
}

func (child *codexChild) readItem(item map[string]json.RawMessage) {
	switch decode[string](item["type"]) {
	case "agentMessage", "agent_message":
		phase := decode[string](item["phase"])
		if text := decode[string](item["text"]); (phase == "" || phase == "final_answer") && text != "" {
			child.state.Message = child.detail.clip(text, codexAgentTextLimit)
		}
	case "userMessage":
		if child.detail.Prompt == "" {
			var texts []string
			for _, block := range decode[[]struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}](item["content"]) {
				if block.Type == "text" && block.Text != "" {
					texts = append(texts, block.Text)
				}
			}
			child.detail.Prompt = child.detail.clip(strings.Join(texts, "\n\n"), codexAgentTextLimit)
		}
	}
}
