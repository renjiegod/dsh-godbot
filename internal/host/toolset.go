package host

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
)

// The host's toolset is internal/tools.Set (P2.5) over the team: what each
// session is (Sessions), the team tools (Team), the approval cards (Approvals),
// the jobs' notices and the steers that move a shell to the background (the turn
// engine), the images read_image keeps (the session attachments) and the GODBOT_TEST
// approval-policy file. Host services Godbot runs later (web search, schedules,
// goals, skills, plugins) stay listed, so the tool names match the JS host's, and
// fail when called with TOOL_CONTEXT_UNAVAILABLE.

// newToolSet builds the Set; the agent loop and the engine are bound lazily, as
// both are built after it.
func (r *Runtime) newToolSet() *tools.Set {
	return tools.New(tools.Config{
		Sessions:   toolSessions{r},
		Log:        r.db,
		Presets:    tools.NewPresets(r.db, tools.PresetOptions{Default: r.defaultPreset()}),
		Approvals:  r.toolApprovals,
		Jobs:       tools.NewJobs(tools.JobsConfig{Notifier: engineHooks{r}, Now: r.cfg.Now, Warn: r.warn}),
		Sandbox:    r.cfg.Sandbox,
		Secrets:    tools.EntrySecrets{Entries: r.secretEntries, BotOf: r.botOfSession},
		Team:       teamTools{r},
		Subagent:   subagentTool{r},
		Inbox:      engineHooks{r},
		Images:     r.files,
		TestPolicy: tools.TestPolicyPath(r.home.Dir),
		SpillDir:   filepath.Join(r.home.Dir, "tool-output"),
		Now:        r.cfg.Now,
	})
}

// newApprovals is the approval service the tools and the team channel share:
// cards for a Bot's sessions, answered by approval-answer; the policy of the
// session's preset (never refuses without a card).
func (r *Runtime) newApprovals() *tools.Approvals {
	approvals := tools.NewApprovals(tools.ApprovalConfig{
		Owner: func(sessionID string) (tools.Owner, bool) {
			owner := teamView{r}.Owner(sessionID)
			if owner.BotID == "" || (owner.Kind != turns.PrivateChat && owner.Kind != turns.GroupMember) {
				return tools.Owner{}, false
			}
			out := tools.Owner{BotID: owner.BotID}
			if owner.Kind == turns.GroupMember {
				out.RoomID = owner.RoomID
			}
			return out, true
		},
		Policy: func(_ context.Context, sessionID string) (tools.Policy, error) {
			return tools.Policy(r.approvalPolicy(teamView{r}.PermissionPreset(sessionID))), nil
		},
		Note: func(sessionID string, approval *turns.Approval) {
			if r.engine != nil {
				r.engine.NoteApproval(sessionID, approval)
			}
		},
		Now:   r.cfg.Now,
		NewID: r.cfg.NewID,
	})
	approvals.Subscribe(func(tools.ApprovalEvent) { r.liveChanged() })
	return approvals
}

// toolSessions tells the tools what a session is, from the team.
type toolSessions struct{ r *Runtime }

func (s toolSessions) Session(_ context.Context, sessionID string) (tools.SessionInfo, error) {
	owner := teamView(s).Owner(sessionID)
	info := tools.SessionInfo{Kind: tools.Plain, Cwd: s.r.cwdFor(sessionID)}
	switch owner.Kind {
	case turns.GroupRoom:
		info.Kind = tools.Relay
	case turns.PrivateChat, turns.GroupMember, turns.PastPart:
		if owner.BotID == "" {
			return info, nil
		}
		info.Kind, info.BotID = tools.Bot, owner.BotID
		if owner.Kind == turns.GroupMember {
			info.RoomID = owner.RoomID
		}
		if bot, ok := teamView(s).Bot(owner.BotID); ok {
			info.Local = strings.HasPrefix(bot.Model, "local-")
		}
	}
	return info, nil
}

// engineHooks is the engine as the tools see it: jobs' notices and the input
// waiting in a session.
type engineHooks struct{ r *Runtime }

func (e engineHooks) JobSettled(ctx context.Context, sessionID string, notice turns.Message) error {
	return e.r.engine.JobSettled(ctx, sessionID, notice)
}

func (e engineHooks) Pending(ctx context.Context, sessionID string) ([]turns.Message, []turns.Message, error) {
	return e.r.engine.Pending(ctx, sessionID)
}

// subagentTool is the agent loop's subagent tool, bound after the loop is built.
type subagentTool struct{ r *Runtime }

func (s subagentTool) Definition() llm.ToolSchema { return s.r.loop.SubagentTool().Definition() }
func (s subagentTool) Execute(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	return s.r.loop.SubagentTool().Execute(ctx, call)
}

// botOfSession names a session's Bot.
func (r *Runtime) botOfSession(sessionID string) string { return teamView{r}.Owner(sessionID).BotID }

// secretEntries are the team's plaintext secrets (settings.secrets). An
// encrypted secrets file stays locked until the secrets panel unlocks it (P4).
func (r *Runtime) secretEntries() []secrets.Entry {
	var raw string
	err := r.home.Read(r.ctx, func(tx *store.ReadTx) error {
		data, err := tx.Settings("secrets")
		raw = string(data)
		return err
	})
	if err != nil || raw == "" {
		return nil
	}
	var doc struct {
		Encrypted bool            `json:"encrypted"`
		Secrets   []secrets.Entry `json:"secrets"`
	}
	if json.Unmarshal([]byte(raw), &doc) != nil || doc.Encrypted {
		return nil
	}
	return doc.Secrets
}

// --- team tools ------------------------------------------------------------------

// teamTools runs the team and Bot browser tools (tools.Team). G2 runs the ones a
// Bot's own chat needs: ask_user, list_bots and the memory tools. The others
// (Bot-to-Bot messages, groups, work board, automation, components, capabilities,
// connectors, secrets, skills, the Bot browser) belong to the team runtime of a
// later step and fail when called.
type teamTools struct{ r *Runtime }

func (t teamTools) RunTeamTool(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	switch call.Name {
	case "ask_user":
		return t.r.AskUserTool().Execute(ctx, call)
	case "list_bots":
		return t.r.listBots(call)
	case "remember":
		return t.r.memory.remember(ctx, call)
	case "forget":
		return t.r.memory.forget(ctx, call)
	case "recall":
		return t.r.memory.recall(ctx, call)
	case "automation":
		return t.r.automationTool(ctx, call)
	}
	return agent.ToolResult{}, &agent.ToolError{Name: "ToolContextUnavailableError", Code: tools.CodeUnavailable,
		Message: call.Name + " runs on a later Godbot host; this one runs a Bot's own chat."}
}

// listBots is core/tools.js list_bots for the team this host runs: every Bot
// with its role, model and what it does now, and the group chats the caller sees.
func (r *Runtime) listBots(call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		Bot   string `json:"bot"`
		Group string `json:"group"`
	}
	_ = json.Unmarshal(call.Arguments, &args)
	self := r.botOfSession(call.SessionID)
	type row struct {
		id, name, role, model, workDir, instructions, section string
		main, private                                         bool
	}
	var bots []row
	var rooms []object
	var sections map[string]string
	r.read(func(st *teamState) {
		sections = map[string]string{}
		for _, section := range objects(st.fields["sections"]) {
			sections[str(section["id"])] = str(section["name"])
		}
		for _, bot := range st.all("bots") {
			bots = append(bots, row{id: str(bot["id"]), name: str(bot["name"]), role: str(bot["role"]),
				model: firstString(bot["appliedModel"], bot["model"]), workDir: str(bot["workDir"]), section: sections[str(bot["sectionId"])],
				instructions: str(bot["instructions"]), main: st.isMain(str(bot["id"])), private: yes(bot["private"])})
		}
		for _, room := range st.all("rooms") {
			if st.isMain(self) || containsID(strs(room["members"]), self) {
				rooms = append(rooms, room)
			}
		}
	})
	if len(bots) == 0 {
		return agent.TextResult("No Bots yet."), nil
	}
	if args.Group != "" {
		return agent.TextResult("Group chats run on a later Godbot host: " + strings.TrimSpace(args.Group) + " is not available here."), nil
	}
	none := "Group chats: none you can see."
	if args.Bot != "" {
		var picked []row
		names := make([]string, 0, len(bots))
		for _, bot := range bots {
			names = append(names, bot.name)
			if bot.name == strings.TrimSpace(args.Bot) {
				picked = append(picked, bot)
			}
		}
		if len(picked) == 0 {
			return agent.TextResult("No Bot named " + args.Bot + ". Team: " + strings.Join(names, ", ")), nil
		}
		bots = picked
		none = "Group chats: " + picked[0].name + " is in none you can see."
		var kept []object
		for _, room := range rooms {
			if containsID(strs(room["members"]), picked[0].id) {
				kept = append(kept, room)
			}
		}
		rooms = kept
	}
	lines := []string{"Bots:"}
	for _, bot := range bots {
		if bot.private && bot.id != self {
			tags := []string{}
			if bot.role != "" {
				tags = append(tags, bot.role)
			}
			lines = append(lines, "- "+bot.name+" ("+strings.Join(append(tags, "private Bot, closed to other Bots"), ", ")+")")
			continue
		}
		var tags []string
		for _, tag := range []string{bot.role, sectionTag(bot.section), modelTag(bot.model), workTag(bot.workDir),
			flag(bot.main, "Main Bot"), flag(bot.private, "private"), flag(bot.id == self, "you")} {
			if tag != "" {
				tags = append(tags, tag)
			}
		}
		line := "- " + bot.name
		if len(tags) > 0 {
			line += " (" + strings.Join(tags, ", ") + ")"
		}
		if bot.instructions != "" {
			first, _, _ := strings.Cut(bot.instructions, "\n")
			line += " — " + clip(first, 120)
		}
		if bot.id != self {
			line += "\n  now: " + r.statusOf(bot.id)
		}
		lines = append(lines, line)
	}
	lines = append(lines, "")
	if len(rooms) == 0 {
		lines = append(lines, none)
	} else {
		lines = append(lines, "Group chats:")
		for _, room := range rooms {
			lines = append(lines, "- \""+str(room["name"])+"\"")
		}
	}
	return agent.TextResult(strings.Join(lines, "\n")), nil
}

func sectionTag(name string) string {
	if name == "" {
		return ""
	}
	return "section \"" + name + "\""
}

func modelTag(model string) string {
	if model == "" {
		return ""
	}
	return "model " + model
}

func workTag(dir string) string {
	if dir == "" {
		return ""
	}
	return "works in " + dir
}

func flag(on bool, text string) string {
	if on {
		return text
	}
	return ""
}

func containsID(list []string, id string) bool {
	for _, item := range list {
		if item == id {
			return true
		}
	}
	return false
}

// statusOf is handoffs.js statusOf for a Bot's own chats: waiting for an
// approval, working, or idle.
func (r *Runtime) statusOf(botID string) string {
	sessions := teamView{r}.SessionsOf(botID)
	for _, card := range r.toolApprovals.View() {
		if card.BotID == botID {
			tool := card.Tool
			if tool == "" {
				tool = "a tool"
			}
			return fmt.Sprintf("waiting for the user's approval to run %s %s (%s)", tool, r.placeOf(botID, card.SessionID), minutesSince(r.cfg.Now(), card.At))
		}
	}
	var lines []string
	for _, sessionID := range sessions {
		view, running := r.engine.Turn(sessionID)
		if !running {
			continue
		}
		line := "working " + r.placeOf(botID, sessionID) + " " + minutesSince(r.cfg.Now(), view.Since)
		r.mu.Lock()
		tool := r.running[sessionID]
		r.mu.Unlock()
		if tool != "" {
			line += ": running " + tool
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "idle"
	}
	return strings.Join(lines, "; ")
}

func (r *Runtime) placeOf(botID, sessionID string) string {
	owner := teamView{r}.Owner(sessionID)
	if owner.Kind == turns.GroupMember {
		return "in group \"" + owner.RoomName + "\""
	}
	if owner.Background {
		return "in another of its conversations"
	}
	return "in its own chat"
}

// minutesSince is handoffs.js minutes: how long ago, in whole minutes.
func minutesSince(now time.Time, at int64) string {
	minutes := int(now.Sub(time.UnixMilli(at)).Minutes())
	if minutes < 1 {
		return "for less than a minute"
	}
	return fmt.Sprintf("for %d min", minutes)
}
