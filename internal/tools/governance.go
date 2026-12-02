package tools

// Workspace execution policies (contracts/semantics/approvals.md §5,
// core/governance.js): rules that deny or ask before a team session's tool
// runs. A read-only origin may not run a tool that changes anything; otherwise
// the matching rules decide, deny before ask, and no match allows. An ask goes
// through an approval and is judged again once answered, so a rule changed
// while the card waited refuses the call. Every decision is audited.

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/turns"
)

// readTools are the tools that change nothing (governance.js readTools).
var readTools = []string{
	"list_bots", "get_bot", "read", "read_file", "list_files", "grep", "glob", "search_files",
	"read_group_chat", "read_bot_chat", "read_bot_skill", "recall", "web_search", "web_fetch", "browser_open",
	"browser_status", "browser_snapshot", "browser_screenshot", "browser_back", "godbot_desktop_view",
	"list_components", "show_component", "show_view", "ask_user", "ask_user_question", "work_context", "work_progress", "work_submit",
}

// IsReadTool reports a call that changes nothing (isReadTool).
func IsReadTool(tool string, args json.RawMessage) bool {
	if tool == "browser_tabs" {
		var fields struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(args, &fields)
		return fields.Action == "" || fields.Action == "list"
	}
	return slices.Contains(readTools, tool)
}

// Rule is one execution policy (state.executionPolicies).
type Rule struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Tool    string `json:"tool"`
	BotID   string `json:"botId"`
	Target  string `json:"target"`
	Origin  string `json:"origin"`
	Effect  string `json:"effect"` // deny or ask
	Enabled bool   `json:"enabled"`
}

// Action is one tool call as the policies judge it.
type Action struct {
	SessionID string       `json:"sessionId"`
	BotID     string       `json:"botId,omitempty"`
	Origin    turns.Origin `json:"origin"`
	Name      string       `json:"name"`
	Target    string       `json:"target,omitempty"`
	ReadOnly  bool         `json:"readOnly"`
}

// Decision is a policy verdict.
type Decision struct {
	Decision string `json:"decision"` // allow, deny or ask
	RuleID   string `json:"ruleId,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

func matchesTool(pattern string, action Action) bool {
	return pattern == "*" || (pattern == "changes" && !action.ReadOnly) ||
		(strings.HasSuffix(pattern, "*") && strings.HasPrefix(action.Name, strings.TrimSuffix(pattern, "*"))) || pattern == action.Name
}

func matchingRules(rules []Rule, action Action) []Rule {
	var out []Rule
	for _, rule := range rules {
		if !rule.Enabled || (rule.BotID != "" && rule.BotID != action.BotID) {
			continue
		}
		origin := action.Origin
		if !(rule.Origin == "any" || (rule.Origin == "unattended" && origin.Unattended) || rule.Origin == origin.Kind ||
			(origin.RootKind != "" && rule.Origin == origin.RootKind)) {
			continue
		}
		if rule.Target != "" && action.Target != rule.Target && !strings.HasPrefix(action.Target, rule.Target+"/") {
			continue
		}
		if matchesTool(rule.Tool, action) {
			out = append(out, rule)
		}
	}
	return out
}

// Decide judges one action (decideExecution).
func Decide(rules []Rule, action Action) Decision {
	if action.Origin.ReadOnly && !action.ReadOnly {
		return Decision{Decision: "deny", Reason: "此自动化只检查并反馈"}
	}
	applicable := matchingRules(rules, action)
	for _, effect := range []string{"deny", "ask"} {
		for _, rule := range applicable {
			if rule.Effect == effect {
				return Decision{Decision: effect, RuleID: rule.ID, Reason: rule.Name}
			}
		}
	}
	return Decision{Decision: "allow"}
}

// NativePreset is the preset a local agent CLI's own session must run under for
// the origin of its turn (governance.nativePreset): read-only, workspace-write,
// or "" when no rule narrows it.
func NativePreset(rules []Rule, botID string, origin turns.Origin) string {
	if origin.ReadOnly {
		return "read-only"
	}
	applicable := matchingRules(rules, Action{Name: "approve_agent_action", BotID: botID, Origin: origin})
	for _, rule := range applicable {
		if rule.Effect == "deny" && (rule.Tool == "*" || rule.Tool == "changes") {
			return "read-only"
		}
	}
	if len(applicable) > 0 {
		return "workspace-write"
	}
	return ""
}

// AuditEntry is one row of the tool-governance-audit ledger.
type AuditEntry struct {
	Action
	Decision
	Phase  string `json:"phase"` // decision, answer, rechecked or execution
	Effect string `json:"effect,omitempty"`
	ID     string `json:"id"`
	Time   int64  `json:"time"`
}

// Governance applies the execution policies to team sessions.
type Governance struct {
	// Rules are the current policies.
	Rules func() []Rule
	// Origin is the origin of the turn a session runs (turns governance stage).
	Origin func(sessionID string) turns.Origin
	// Audit appends one ledger row.
	Audit func(AuditEntry) error
	// Redact replaces stored secret values in a target.
	Redact func(string) string
	Now    func() time.Time
	NewID  func() string
}

// target is what a call acts on (targetOf): a URL's origin, a path, a folder or
// a connector; a value carrying a secret is no target.
func (g *Governance) target(tool string, args json.RawMessage) string {
	var fields map[string]any
	_ = json.Unmarshal(args, &fields)
	var value string
	for _, key := range []string{"url", "path", "file_path", "filePath", "cwd", "connector"} {
		if text, ok := fields[key].(string); ok {
			value = text
			break
		}
	}
	target := clip(strings.TrimSpace(value), 512)
	if parsed, err := url.Parse(target); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return ""
		}
		target = parsed.Scheme + "://" + parsed.Host
	}
	if target == "" || (g.Redact != nil && g.Redact(target) != target) {
		return ""
	}
	return target
}

func (g *Governance) audit(action Action, decision Decision, phase, effect string) error {
	if g.Audit == nil {
		return nil
	}
	now, newID := g.Now, g.NewID
	if now == nil {
		now = time.Now
	}
	if newID == nil {
		newID = newUUID
	}
	return g.Audit(AuditEntry{Action: action, Decision: decision, Phase: phase, Effect: effect, ID: newID(), Time: now().UnixMilli()})
}

// ask is how an ask rule reaches an approval card.
type ask func(ctx context.Context, reason string) (Outcome, error)

// Authorize judges one call and, when a rule asks, waits for the approval and
// judges it again (authorize). run is the call's body.
func (g *Governance) authorize(ctx context.Context, sessionID, botID, tool string, args json.RawMessage, approve ask,
	run func() (bool, error)) error {
	origin := turns.Origin{Kind: "unknown", Actor: "owner", Unattended: true}
	if g.Origin != nil {
		origin = g.Origin(sessionID)
	}
	action := Action{SessionID: sessionID, BotID: botID, Origin: origin, Name: tool, Target: g.target(tool, args), ReadOnly: IsReadTool(tool, args)}
	return g.AuthorizeAction(ctx, action, approve, run)
}

// AuthorizeAction applies workspace policy to a typed action outside a tool body.
func (g *Governance) AuthorizeAction(ctx context.Context, action Action, approve func(context.Context, string) (Outcome, error), run func() (bool, error)) error {
	rules := func() []Rule {
		if g.Rules == nil {
			return nil
		}
		return g.Rules()
	}
	decision := Decide(rules(), action)
	if err := g.audit(action, decision, "decision", ""); err != nil {
		return err
	}
	switch decision.Decision {
	case "deny":
		return toolError("PolicyError", CodePolicyDenied, "工作区执行策略已拒绝 · "+decision.Reason)
	case "ask":
		if approve == nil {
			return toolError("PolicyError", CodePolicyDenied, "该操作需要工作区审批，请从可审批的 Bot 会话执行")
		}
		outcome, err := approve(ctx, decision.Reason+" · "+action.Origin.Kind+" · "+action.Name)
		if err != nil {
			return err
		}
		granted := outcome == AllowedOnce
		effect := "declined"
		if granted {
			effect = "approved"
		}
		if err := g.audit(action, decision, "answer", effect); err != nil {
			return err
		}
		if !granted {
			if outcome == Cancelled && ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return toolError("PolicyError", CodePolicyDenied, "工作区执行策略的审批未通过")
		}
		now := Decide(rules(), action)
		if now.Decision == "deny" || (now.Decision == "ask" && now.RuleID != decision.RuleID) {
			_ = g.audit(action, now, "rechecked", "")
			return toolError("PolicyError", CodePolicyDenied, "审批等待期间执行策略已改变，请重试")
		}
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	failed, err := run()
	if failed || err != nil {
		_ = g.audit(action, decision, "execution", "failed")
	}
	return err
}

// AllowInboxSteer is governance.allowInboxSteer's rule check: a Bot's request may
// steer a native turn only when no policy applies to one origin and not the other
// (the turn cannot be reopened under a narrower preset while it runs).
func AllowInboxSteer(rules []Rule, botID string, running, incoming turns.Origin) bool {
	applies := func(rule Rule, origin turns.Origin) bool {
		return rule.Origin == "any" || rule.Origin == origin.Kind || (origin.RootKind != "" && rule.Origin == origin.RootKind) ||
			(rule.Origin == "unattended" && origin.Unattended)
	}
	for _, rule := range rules {
		if rule.Enabled && (rule.BotID == "" || rule.BotID == botID) && applies(rule, running) != applies(rule, incoming) {
			return false
		}
	}
	return true
}
