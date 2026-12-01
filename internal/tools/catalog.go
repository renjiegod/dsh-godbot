package tools

// Which tools a session gets (core/tools.js shareBotTools and HIDDEN_TOOL_GROUPS):
// a Bot's session takes dsh's built-ins without the hidden groups, then the team
// tools and the Bot browser, plus the permission bridge on a local agent CLI; a
// group's own session takes group_relay only; a session outside the team takes
// dsh's built-ins Go implements. MCP connector tools join any session whose Bot
// has them.

import "slices"

// The tools Godbot hides from a Bot (core/tools.js). Godbot has its own group
// goals and its own automation, and Bots hand work to Bots instead of starting
// subagents.
const BlockingQuestionTool = "ask_user_question"

var (
	GoalTools       = []string{"create_goal", "update_goal", "get_goal"}
	DelegationTools = []string{"subagent", "subagent_fork", "subagent_codex", "subagent_claude_code", "list_subagent_models", "send_message",
		"interrupt_agent", "list_agents", "workflow", "ralph", "spawn_teammate", "wait_agent", "team_task_create", "team_task_get",
		"team_task_list", "team_task_update"}
	ScheduleTools = []string{"schedule_create", "schedule_edit", "schedule_view", "schedule_list"}
)

// The refusals the JS host gives a hidden tool's call.
const (
	GoalRefusal       = "Bot chats do not run /goal. To give a group a goal, use Set a goal in its + menu."
	ScheduleRefusal   = "Bots schedule work with the automation tool: it runs in your own chat and the user sees it under Automation."
	DelegationRefusal = "Bots do not start subagents, teammates or workflows. Do the work yourself, or hand it to another Bot with message_bot."
)

// HiddenFromBots reports a dsh tool Godbot hides from a Bot's sessions.
func HiddenFromBots(name string) bool {
	return name == BlockingQuestionTool || slices.Contains(GoalTools, name) || slices.Contains(DelegationTools, name) ||
		slices.Contains(ScheduleTools, name)
}

// RelayTool is the one tool a group's own session has.
const RelayTool = "group_relay"

// Unimplemented lists dsh built-ins this package does not run: the delegation
// tools other than the subagent hook (P2.3 has `subagent` only). Godbot hides
// them from every Bot, so a Bot's tool list is whole without them.
var Unimplemented = []string{"subagent_fork", "list_agents", "wait_agent", "send_message", "interrupt_agent", "workflow"}

// Kind is what a session is to the team.
type Kind int

const (
	// Plain is a session outside the team (a subagent's, a dsh session).
	Plain Kind = iota
	// Bot is a Bot's private chat part or its session in a group.
	Bot
	// Relay is a group's own session, which only relays.
	Relay
)

// ToolNames lists the names a session of kind gets, before connector tools:
// local adds the local agent CLI's permission bridge. A plain session lists
// "subagent" when the subagent hook is set (withSubagent).
func ToolNames(kind Kind, local, withSubagent bool) []string {
	c := Catalog()
	switch kind {
	case Relay:
		return []string{RelayTool}
	case Bot:
		var out []string
		for _, s := range c.Dsh {
			if !HiddenFromBots(s.Name) {
				out = append(out, s.Name)
			}
		}
		out = append(out, names(c.Team)...)
		out = append(out, names(c.Browser)...)
		if local {
			out = append(out, names(c.LocalAgent)...)
		}
		return out
	}
	var out []string
	for _, s := range c.Dsh {
		if slices.Contains(Unimplemented, s.Name) || (s.Name == "subagent" && !withSubagent) {
			continue
		}
		out = append(out, s.Name)
	}
	return out
}

// MCPResourceNames are the resource tools a connector server with resources adds.
func MCPResourceNames() []string { return names(Catalog().MCPResources) }
