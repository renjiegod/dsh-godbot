package tools

// The Set is the agent.Toolset of the Go host. Each call goes through dsh's and
// Godbot's pipeline around a tool body:
//
//  1. tools/pre-execute: the GODBOT_TEST=1 approval-policy file may deny or ask;
//     an ask becomes an approval (allowed-once runs the call; rejected,
//     cancelled and unavailable fail with APPROVAL_*, a cancelled turn aborts
//     before dispatch).
//  2. tools/execute: the workspace execution policies of a team session
//     (governance.js), then the body with its argument validation.
//  3. Every stored secret value leaves the result before it is recorded
//     (secrets.js).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// SessionInfo is what a session is to the tools.
type SessionInfo struct {
	Kind Kind
	// BotID is the Bot a team session (or a subagent working under one) belongs
	// to; empty outside the team.
	BotID string
	// RoomID is set for a member's group session.
	RoomID string
	// Local marks a Bot that runs on a local agent CLI.
	Local bool
	// Cwd is the session's working directory and workspace root.
	Cwd string
}

// Private reports a Bot's private chat part, where a steer moves a foreground
// shell to the background.
func (i SessionInfo) Private() bool { return i.Kind == Bot && i.RoomID == "" }

// Sessions tells the tools what a session is.
type Sessions interface {
	Session(ctx context.Context, sessionID string) (SessionInfo, error)
}

// Service runs the calls of a tool family whose effects belong to the host
// (web search, questions, schedules, goals, skills, plugins, presented files).
type Service interface {
	Run(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error)
}

// ServiceFunc adapts a function to Service.
type ServiceFunc func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error)

func (f ServiceFunc) Run(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	return f(ctx, call)
}

// Team runs the team tools and the Bot browser's tools: their effects are the
// host's (P2.6, P4). call.Name says which tool.
type Team interface {
	RunTeamTool(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error)
}

// Connector is what a session's Bot reaches through MCP connectors.
type Connector struct {
	// Tools are the connector tools (mcp__<server>__<tool>).
	Tools []agent.Tool
	// ResourceServers name the servers that offer resources; any adds the three
	// resource tools, which call Resources.
	ResourceServers []string
	Resources       func(ctx context.Context, server, method string, params map[string]string) (json.RawMessage, error)
}

// Connectors lists a session's connector tools.
type Connectors interface {
	Connector(ctx context.Context, sessionID string) (Connector, error)
}

// Secrets are the stored secrets the tools hand to a Bot's shell and keep out of
// results.
type Secrets interface {
	// Usable lists the secrets a session's Bot may use.
	Usable(ctx context.Context, sessionID string) ([]secrets.Named, error)
	// Stored lists every stored secret.
	Stored(ctx context.Context) ([]secrets.Named, error)
}

// Inbox reads a session's waiting input (turns.Engine.Pending).
type Inbox interface {
	Pending(ctx context.Context, sessionID string) (nextStep, nextTurn []turns.Message, err error)
}

// Config wires a Set.
type Config struct {
	Sessions Sessions
	// Presets resolve sandbox modes and approval policies; nil uses dsh-base's
	// defaults over Log.
	Presets *Presets
	Log     EventLog
	// Approvals answer approval requests; nil makes every ask unavailable.
	Approvals *Approvals
	// Governance applies execution policies to team sessions (optional).
	Governance *Governance
	// Jobs is the job registry; nil makes a fresh one.
	Jobs *Jobs
	// Sandbox confines shell commands (DetectRunner); zero runs them unconfined.
	Sandbox SandboxRunner
	Secrets Secrets
	Team    Team
	// Desktop are the expected tools for a configured dedicated virtual display.
	Desktop    []agent.Tool
	Connectors Connectors
	// Subagent is the subagent hook (agent.Executor.SubagentTool) offered to
	// sessions outside the team.
	Subagent agent.Tool
	Inbox    Inbox
	// Images keeps what read_image returns (session.Attachments).
	Images Images

	Search    Service // web_search
	Questions Service // ask_user_question
	Schedules Service // schedule_*
	Goals     Service // get_goal, create_goal, update_goal
	Skills    Service // skill
	Plugins   Service // plugin_manager
	Present   Service // present, after its files are checked

	// TestPolicy is the GODBOT_TEST=1 approval-policy file (TestPolicyPath).
	TestPolicy string
	HTTP       *http.Client
	// Env is the base environment of a shell command (os.Environ).
	Env func() []string
	// ShellTimeout is a foreground command's default wait (60 s, at most 10 min).
	ShellTimeout time.Duration
	// SteerGrace is how long a steered foreground command may still finish (1 s).
	SteerGrace time.Duration
	// SpillDir keeps full outputs a result truncates (os.TempDir).
	SpillDir string
	Now      func() time.Time
}

// Set is the toolset.
type Set struct {
	cfg     Config
	presets *Presets
	jobs    *Jobs
	steer   steering

	mu  sync.Mutex
	cwd map[string]string // working_directory changes, by session
}

var _ agent.Toolset = (*Set)(nil)

// New returns a Set over cfg.
func New(cfg Config) *Set {
	if cfg.Presets == nil {
		cfg.Presets = NewPresets(cfg.Log, PresetOptions{})
	}
	if cfg.Jobs == nil {
		cfg.Jobs = NewJobs(JobsConfig{})
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Env == nil {
		cfg.Env = os.Environ
	}
	if cfg.ShellTimeout <= 0 {
		cfg.ShellTimeout = 60 * time.Second
	}
	if cfg.SteerGrace <= 0 {
		cfg.SteerGrace = time.Second
	}
	if cfg.SpillDir == "" {
		cfg.SpillDir = filepath.Join(os.TempDir(), "godbot-tool-output")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Set{cfg: cfg, presets: cfg.Presets, jobs: cfg.Jobs, steer: steering{waiters: map[string]chan struct{}{}}, cwd: map[string]string{}}
}

// Presets, Approvals and Jobs are the services the host reads too.
func (s *Set) Presets() *Presets     { return s.presets }
func (s *Set) Approvals() *Approvals { return s.cfg.Approvals }
func (s *Set) Jobs() *Jobs           { return s.jobs }

func (s *Set) session(ctx context.Context, id string) (SessionInfo, error) {
	if s.cfg.Sessions == nil {
		return SessionInfo{}, nil
	}
	return s.cfg.Sessions.Session(ctx, id)
}

// Tools lists a session's tools (agent.Toolset).
func (s *Set) Tools(ctx context.Context, sessionID string) ([]agent.Tool, error) {
	info, err := s.session(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var out []agent.Tool
	for _, name := range ToolNames(info.Kind, info.Local, s.cfg.Subagent != nil) {
		if info.Private() && name == "browser_status" {
			for _, tool := range s.cfg.Desktop {
				out = append(out, s.wrapTool(tool))
			}
		}
		out = append(out, s.tool(name))
	}
	if s.cfg.Connectors != nil && info.Kind != Relay {
		connector, err := s.cfg.Connectors.Connector(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		if len(connector.ResourceServers) > 0 {
			for _, name := range MCPResourceNames() {
				out = append(out, s.wrap(mustSchema(name).LLM(), s.resourceTool(connector), true))
			}
		}
		for _, tool := range connector.Tools {
			out = append(out, s.wrapTool(tool))
		}
	}
	return out, nil
}

// body is one tool's implementation.
type body func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error)

// parallelSafe lists the dsh tools that declare isConcurrencySafe, and the
// team tools that only read.
var parallelSafe = map[string]bool{"read": true, "read_image": true, "glob": true, "grep": true, "job_list": true,
	"schedule_list": true, "schedule_view": true, "list_mcp_resources": true, "list_mcp_resource_templates": true, "read_mcp_resource": true}

func (s *Set) tool(name string) agent.Tool {
	if name == "subagent" && s.cfg.Subagent != nil {
		return s.wrapTool(s.cfg.Subagent)
	}
	schema := mustSchema(name).LLM()
	return s.wrap(schema, s.bodyOf(name), parallelSafe[name])
}

// bodyOf picks a tool's implementation.
func (s *Set) bodyOf(name string) body {
	switch name {
	case "bash":
		return s.bash
	case "read":
		return s.read
	case "read_image":
		return s.readImage
	case "write":
		return s.write
	case "edit":
		return s.edit
	case "glob":
		return s.glob
	case "grep":
		return s.grep
	case "web_fetch":
		return s.webFetch
	case "web_search":
		return s.service(name, s.cfg.Search)
	case "todo_write":
		return s.todoWrite
	case "ask_user_question":
		return s.service(name, s.cfg.Questions)
	case "present":
		return s.present
	case "skill":
		return s.service(name, s.cfg.Skills)
	case "working_directory":
		return s.workingDirectory
	case "plugin_manager":
		return s.pluginManager
	case "job_output":
		return s.jobOutput
	case "job_list":
		return s.jobList
	case "job_kill":
		return s.jobKill
	case "schedule_create", "schedule_list", "schedule_view", "schedule_edit":
		return s.service(name, s.cfg.Schedules)
	case "get_goal", "create_goal", "update_goal":
		return s.service(name, s.cfg.Goals)
	case "approve_agent_action":
		return s.approveAgentAction
	}
	return s.teamTool(name)
}

// service validates a call and hands it to a host service.
func (s *Set) service(name string, service Service) body {
	return func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
		if err := decode(mustSchema(name), call, nil); err != nil {
			return agent.ToolResult{}, err
		}
		if service == nil {
			return agent.ToolResult{}, toolError("ToolContextUnavailableError", CodeUnavailable, name+" is not available in this host")
		}
		return service.Run(ctx, call)
	}
}

// teamTool hands a team or browser tool to the host.
func (s *Set) teamTool(name string) body {
	return func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
		if err := decode(mustSchema(name), call, nil); err != nil {
			return agent.ToolResult{}, err
		}
		if s.cfg.Team == nil {
			return agent.ToolResult{}, toolError("ToolContextUnavailableError", CodeUnavailable, "team tools are not available in this host")
		}
		return s.cfg.Team.RunTeamTool(ctx, call)
	}
}

// gated is one tool inside the pipeline.
type gated struct {
	s      *Set
	schema llm.ToolSchema
	run    body
	safe   func(agent.ToolCall) bool
}

func (s *Set) wrap(schema llm.ToolSchema, run body, safe bool) agent.Tool {
	return gated{s: s, schema: schema, run: run, safe: func(agent.ToolCall) bool { return safe }}
}

func (s *Set) wrapTool(tool agent.Tool) agent.Tool {
	safe := func(call agent.ToolCall) bool {
		if p, ok := tool.(agent.ParallelTool); ok {
			return p.Parallel(call)
		}
		return false
	}
	return gated{s: s, schema: tool.Definition(), run: tool.Execute, safe: safe}
}

func (g gated) Definition() llm.ToolSchema        { return g.schema }
func (g gated) Parallel(call agent.ToolCall) bool { return g.safe(call) }

func (g gated) Execute(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	s := g.s
	info, err := s.session(ctx, call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	// 1. tools/pre-execute.
	verdict, err := s.preExecute(call)
	if err != nil {
		return agent.ToolResult{}, err
	}
	switch verdict.Kind {
	case "deny":
		return agent.ToolResult{}, toolError("PolicyError", CodePolicyDenied, verdict.Reason)
	case "ask":
		outcome, err := s.ask(ctx, call, verdict.Reason)
		if err != nil {
			return agent.ToolResult{}, err
		}
		if denial := approvalDenial(ctx, call.Name, outcome); denial != nil {
			return *denial, nil
		}
	}
	if ctx.Err() != nil {
		return abortedBeforeDispatch(), nil
	}
	// 2. tools/execute: the execution policies, then the body.
	var result agent.ToolResult
	run := func() (bool, error) {
		result, err = g.run(ctx, call)
		return err != nil || result.IsError, err
	}
	if s.cfg.Governance != nil && info.BotID != "" {
		approve := func(ctx context.Context, reason string) (Outcome, error) { return s.ask(ctx, call, reason) }
		if gerr := s.cfg.Governance.authorize(ctx, call.SessionID, info.BotID, call.Name, call.Arguments, approve, run); gerr != nil && err == nil {
			err = gerr
		}
	} else {
		_, _ = run()
	}
	// 3. stored secret values leave the result.
	redact := s.redactor(ctx)
	if err != nil {
		var te *agent.ToolError
		if errors.As(err, &te) {
			copied := *te
			copied.Message = redact(te.Error())
			return agent.ToolResult{}, &copied
		}
		if ctx.Err() != nil {
			return agent.ToolResult{}, err
		}
		return agent.ToolResult{}, errors.New(redact(err.Error()))
	}
	return redactResult(result, redact), nil
}

// approvalDenial maps a non-grant to dsh's denial (serviceAsk); nil allows.
func approvalDenial(ctx context.Context, tool string, outcome Outcome) *agent.ToolResult {
	var code, message string
	switch outcome {
	case AllowedOnce:
		return nil
	case Rejected:
		code, message = CodeApprovalRejected, fmt.Sprintf("the user rejected tool %q", tool)
	case Cancelled:
		if ctx.Err() != nil {
			result := abortedBeforeDispatch()
			return &result
		}
		code, message = CodeApprovalCancelled, fmt.Sprintf("approval for tool %q was cancelled", tool)
	default:
		code, message = CodeApprovalUnavailable, fmt.Sprintf("tool %q requires approval, but no approval channel is available", tool)
	}
	result := errorResult(message, &agent.ToolError{Name: "ApprovalError", Code: code})
	return &result
}

func abortedBeforeDispatch() agent.ToolResult {
	return errorResult("tool call aborted before dispatch", &agent.ToolError{Name: "AbortError", Code: agent.CodeToolAbortedBeforeCall})
}

// ask requests an approval for a call.
func (s *Set) ask(ctx context.Context, call agent.ToolCall, reason string) (Outcome, error) {
	if s.cfg.Approvals == nil {
		return Unavailable, nil
	}
	return s.cfg.Approvals.Request(ctx, ApprovalRequest{SessionID: call.SessionID, ToolName: call.Name, CallID: call.CallID,
		Reason: reason, Args: call.Arguments, Append: call.Append})
}

// approveAgentAction is approve_agent_action: a local agent CLI's permission
// prompt as an ordinary card; only an explicit allow answers allow.
func (s *Set) approveAgentAction(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	var args struct {
		Action string `json:"action"`
		Detail string `json:"detail"`
	}
	if err := decode(mustSchema("approve_agent_action"), call, &args); err != nil {
		return agent.ToolResult{}, err
	}
	if s.cfg.Approvals == nil {
		return agent.ToolResult{Content: textBlocks("denied: approvals are not available here")}, nil
	}
	text := args.Action
	if args.Detail != "" {
		text += "\n" + args.Detail
	}
	text = clip(text, 500)
	outcome, err := s.cfg.Approvals.Request(ctx, ApprovalRequest{SessionID: call.SessionID, ToolName: call.Name, CallID: call.CallID,
		Reason: text, DisplayReason: map[string]string{"en": text}, Args: call.Arguments, Append: call.Append})
	if err != nil {
		return agent.ToolResult{}, err
	}
	decision := "deny"
	if outcome == AllowedOnce {
		decision = "allow"
	}
	return agent.ToolResult{Content: textBlocks(string(mustJSON(map[string]string{"decision": decision})))}, nil
}

// cwdOf is a session's working directory: the one working_directory entered,
// else the session's own.
func (s *Set) cwdOf(id string, info SessionInfo) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dir := s.cwd[id]; dir != "" {
		return dir
	}
	return info.Cwd
}

// policyOf is a call's sandbox policy: the session's mode over its workspace.
func (s *Set) policyOf(ctx context.Context, id string, info SessionInfo) (SandboxPolicy, error) {
	mode, _, err := s.presets.Effective(ctx, id)
	if err != nil {
		return SandboxPolicy{}, err
	}
	return SandboxPolicy{Mode: mode, WorkspaceRoot: info.Cwd}, nil
}

// --- steering -------------------------------------------------------------------

// steering wakes foreground shells when the user steers a private chat
// (core/steer.js).
type steering struct {
	mu      sync.Mutex
	waiters map[string]chan struct{}
}

func (st *steering) channel(id string) <-chan struct{} {
	st.mu.Lock()
	defer st.mu.Unlock()
	ch := st.waiters[id]
	if ch == nil {
		ch = make(chan struct{})
		st.waiters[id] = ch
	}
	return ch
}

func (st *steering) signal(id string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if ch := st.waiters[id]; ch != nil {
		close(ch)
		delete(st.waiters, id)
	}
}

// Observe reads the session events (turns.Config.Observe): a user steer into a
// session wakes its foreground shell. It never calls the engine.
func (s *Set) Observe(sessionID string, event session.Event) {
	if event.Type != session.TypeInboxSpliced {
		return
	}
	var data struct {
		Target   string `json:"target"`
		Inserted []struct {
			Source struct {
				Kind string `json:"kind"`
			} `json:"source"`
		} `json:"inserted"`
	}
	if json.Unmarshal(event.Data, &data) != nil || (data.Target != string(turns.NextStep) && data.Target != "nextStep") {
		return
	}
	for _, m := range data.Inserted {
		if m.Source.Kind == turns.KindUser {
			s.steer.signal(sessionID)
			return
		}
	}
}

// Steer wakes a session's foreground shell directly.
func (s *Set) Steer(sessionID string) { s.steer.signal(sessionID) }

// steered reports a user steer already waiting in a session's next step.
func (s *Set) steered(ctx context.Context, id string) bool {
	if s.cfg.Inbox == nil {
		return false
	}
	nextStep, _, err := s.cfg.Inbox.Pending(ctx, id)
	if err != nil {
		return false
	}
	for _, m := range nextStep {
		var source struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(m.Source, &source) == nil && source.Kind == turns.KindUser {
			return true
		}
	}
	return false
}

func textBlocks(text string) []llm.Block { return []llm.Block{llm.Text(text)} }
