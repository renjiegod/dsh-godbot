package agent

// Subagents (contracts/semantics/subagents.md §1): the `subagent` tool starts a
// child session of the same engine in the background and returns its name; the
// child's first message is the task with the result-delivery guidance. When the
// child settles (idle, nothing waiting) its closing message goes to the parent as
// a subagent-settled notice: an idle parent reads it in a turn of its own, a
// running one in its current turn's next step, a parent that is gone never gets
// it. Stopping a parent's turn does not stop its children.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// Subagent error codes.
const (
	CodeActivationLimit = "ACTIVATION_LIMIT_REACHED"
	CodeSubagentDepth   = "SUBAGENT_DEPTH"
)

const resultGuidance = "Your final answer is delivered automatically if your parent is still online. Include the result and relevant evidence in that answer; the parent does not receive your full transcript, tool output, or reasoning. If your last action is a message to your parent, the completion notice omits your final answer; include the result and relevant evidence in that message."

var subagentName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

type child struct {
	id     string
	parent string
	root   string
	name   string
	label  string
	depth  int
	route  *Route // a requested route; nil inherits the parent's
	active bool
}

type subagents struct {
	x        *Executor
	mu       sync.Mutex
	children map[string]*child          // by child session id
	names    map[string]map[string]bool // parent -> names taken
	counter  map[string]int             // parent -> agent-N counter
	offline  map[string]bool            // parents that will not hear back
}

func newSubagents(x *Executor) *subagents {
	return &subagents{x: x, children: map[string]*child{}, names: map[string]map[string]bool{}, counter: map[string]int{}, offline: map[string]bool{}}
}

// depth is a session's delegation depth (0 for a root).
func (s *subagents) depth(id string) int {
	if c := s.children[id]; c != nil {
		return c.depth
	}
	return 0
}

func (s *subagents) rootOf(id string) string {
	if c := s.children[id]; c != nil {
		return c.root
	}
	return id
}

func (s *subagents) activeIn(root string) int {
	n := 0
	for _, c := range s.children {
		if c.root == root && c.active {
			n++
		}
	}
	return n
}

// Detach marks a session offline: its children's settlement notices are
// dropped, as dsh drops a notice to a parent whose fiber is gone.
func (x *Executor) Detach(sessionID string) {
	x.subs.mu.Lock()
	defer x.subs.mu.Unlock()
	x.subs.offline[sessionID] = true
}

// SubagentRoute is a child's route: what its parent asked for, else the
// parent's own. ok is false for a session that is no subagent.
func (x *Executor) SubagentRoute(ctx context.Context, sessionID string) (Route, bool, error) {
	x.subs.mu.Lock()
	c := x.subs.children[sessionID]
	x.subs.mu.Unlock()
	if c == nil {
		return Route{}, false, nil
	}
	if c.route != nil {
		return *c.route, true, nil
	}
	route, err := x.cfg.Routes.Route(ctx, c.parent)
	return route, true, err
}

// subagentArgs are the subagent tool's arguments (dsh-tool-subagent).
type subagentArgs struct {
	Description     string `json:"description"`
	Prompt          string `json:"prompt"`
	Name            string `json:"name"`
	Cwd             string `json:"cwd"`
	AgentPreset     string `json:"agent_preset"`
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort"`
}

var subagentSchema = json.RawMessage(`{"type":"object","properties":{` +
	`"cwd":{"type":"string","description":"Initial child working directory. Relative paths use your current directory; omitted inherits it. Later directory changes in either agent are independent."},` +
	`"description":{"type":"string","description":"A short (3-5 word) description of the delegated task, for display. Use the language of the user's current request."},` +
	`"name":{"type":"string","description":"Optional short name for the subagent, unique among the subagents you create: lower-case letters, digits, and hyphens, starting with a letter, at most 32 characters; lead is reserved for the root agent. Omitted names default to agent-1, agent-2, and so on."},` +
	`"prompt":{"type":"string","description":"The complete, self-contained task for the subagent. It does not share this conversation's context, so include everything it needs."},` +
	`"provider":{"type":"string","description":"Child LLM provider id; requires ` + "`model`" + `."},` +
	`"model":{"type":"string","description":"Model id within that provider; requires ` + "`provider`" + `."},` +
	`"reasoning_effort":{"type":"string","description":"Reasoning effort id; requires ` + "`provider` and `model`" + `. Omit to use the selected model's default, even when it matches the parent or configured route."}` +
	`},"required":["description","prompt"],"additionalProperties":false}`)

// SubagentTool is dsh's `subagent` tool (spawn provider), for a Toolset to offer.
func (x *Executor) SubagentTool() Tool { return subagentTool{x} }

type subagentTool struct{ x *Executor }

func (t subagentTool) Definition() llm.ToolSchema {
	return llm.ToolSchema{Name: "subagent", Description: "Delegate a self-contained task to a subagent (a separate agent that works in its own context) " +
		"to offload focused, independent work — research, a scoped implementation, an analysis — so it does not consume this conversation's context. The subagent " +
		"returns its result, not its intermediate steps. This tool starts an independently managed subagent and immediately returns its name. If you are still online when it finishes, the runtime automatically delivers its completion notice. The notice includes the final answer unless the child sent you a message just before finishing." +
		" This backend does not accept follow-up messages." +
		" Omit `provider`, `model`, and `reasoning_effort` to use child defaults, falling back to compatible parent values.",
		Parameters: subagentSchema}
}

func (t subagentTool) Parallel(ToolCall) bool { return true }

func (t subagentTool) Execute(ctx context.Context, call ToolCall) (ToolResult, error) {
	var args subagentArgs
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return ToolResult{}, fmt.Errorf("invalid subagent arguments: %w", err)
	}
	if strings.TrimSpace(args.Description) == "" || strings.TrimSpace(args.Prompt) == "" {
		return ToolResult{}, fmt.Errorf("subagent needs a description and a prompt")
	}
	name, err := t.x.subs.start(ctx, call, args)
	if err != nil {
		return ToolResult{}, err
	}
	return ToolResult{Content: []llm.Block{llm.Text("started subagent " + name)},
		Meta: mustJSON(map[string]string{"kind": "activation", "name": name})}, nil
}

// start creates and wakes a child (manager.ts startActivation, delivery parent).
func (s *subagents) start(ctx context.Context, call ToolCall, args subagentArgs) (string, error) {
	x := s.x
	parent := call.SessionID
	s.mu.Lock()
	depth := s.depth(parent) + 1
	root := s.rootOf(parent)
	if depth > x.cfg.MaxSubagentDepth {
		s.mu.Unlock()
		return "", &ToolError{Name: "SubagentDepthError", Code: CodeSubagentDepth,
			Message: fmt.Sprintf("subagent depth %d exceeds the limit of %d", depth, x.cfg.MaxSubagentDepth)}
	}
	if s.activeIn(root) >= x.cfg.MaxActiveSubagents {
		s.mu.Unlock()
		return "", &ToolError{Name: "ActivationLimitError", Code: CodeActivationLimit,
			Message: fmt.Sprintf("at most %d subagents may run at once", x.cfg.MaxActiveSubagents)}
	}
	taken := s.names[parent]
	if taken == nil {
		taken = map[string]bool{}
		s.names[parent] = taken
	}
	name := args.Name
	if name != "" {
		if !subagentName.MatchString(name) || name == "lead" {
			s.mu.Unlock()
			return "", fmt.Errorf("invalid subagent name %q", name)
		}
		if taken[name] {
			s.mu.Unlock()
			return "", fmt.Errorf("a subagent named %q already exists", name)
		}
	} else {
		for {
			s.counter[parent]++
			name = fmt.Sprintf("agent-%d", s.counter[parent])
			if !taken[name] {
				break
			}
		}
	}
	taken[name] = true
	id := x.cfg.NewID()
	c := &child{id: id, parent: parent, root: root, name: name, label: strings.TrimSpace(args.Description), depth: depth, active: true}
	s.children[id] = c
	s.mu.Unlock()
	if args.Provider != "" && args.Model != "" {
		route, err := x.cfg.Routes.Resolve(ctx, args.Provider, args.Model)
		if err != nil {
			s.forget(c)
			return "", err
		}
		route.ReasoningEffort = args.ReasoningEffort
		c.route = &route
	}
	cwd := args.Cwd
	if cwd == "" && x.cfg.Prompts != nil {
		cwd = x.cfg.Prompts.Cwd(parent)
	}
	if err := x.cfg.Log.Create(ctx, session.Header{ID: id, CreatedAt: x.now(), Cwd: cwd, ParentSession: parent, Origin: "subagent",
		DelegationDepth: depth, AgentPreset: args.AgentPreset}); err != nil {
		s.forget(c)
		return "", err
	}
	if _, err := call.Append(ctx, session.Draft{Type: "subagent/catalog", Data: map[string]any{
		"version": 1, "childId": id, "childCreatedAt": x.now(), "mode": "continuable", "label": c.label, "name": name}}); err != nil {
		s.forget(c)
		return "", err
	}
	x.engine.SubagentStarted(id, parent)
	task := turns.Message{ID: x.cfg.NewID(), Role: llm.RoleUser, Content: []llm.Block{llm.Text(args.Prompt), llm.Text(resultGuidance)},
		Source: json.RawMessage(`{"kind":"user"}`)}
	if err := x.engine.Followup(ctx, id, task); err != nil {
		s.forget(c)
		x.engine.SubagentEnded(id)
		return "", err
	}
	return name, nil
}

func (s *subagents) forget(c *child) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.children, c.id)
	delete(s.names[c.parent], c.name)
}

// idle settles a child whose turn ended with nothing left to do.
func (s *subagents) idle(ctx context.Context, id string) {
	s.mu.Lock()
	c := s.children[id]
	if c == nil || !c.active {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	x := s.x
	if x.engine.Running(id) {
		return
	}
	nextStep, nextTurn, err := x.engine.Pending(ctx, id)
	if err != nil || len(nextStep)+len(nextTurn) > 0 {
		return
	}
	s.mu.Lock()
	if !c.active {
		s.mu.Unlock()
		return
	}
	c.active = false
	offline := s.offline[c.parent]
	s.mu.Unlock()
	log, err := x.read(ctx, id)
	if err != nil {
		x.warn("godbot: subagent %s could not be read: %s", id, err)
		return
	}
	stop, closing := settlementOf(log)
	notice := settlementMessage(x.cfg.NewID(), id, c.name, stop, closing)
	if !offline {
		// A parent that is gone (no session, or detached) never hears back.
		var remote *turns.Error
		if err := x.engine.SubagentSettledNotice(ctx, c.parent, notice, false); err != nil && !(errors.As(err, &remote) && remote.Code == turns.CodeNotFound) {
			x.warn("godbot: the completion of subagent %s was not delivered: %s", c.name, err)
		}
	}
	x.engine.SubagentEnded(id)
}

// settlementOf reads how a child's last turn ended (lifecycle.ts stopReasonOf) and
// its closing text.
func settlementOf(log []session.Event) (string, []llm.Block) {
	stop := "completed"
	var closing []llm.Block
	for i := len(log) - 1; i >= 0; i-- {
		if log[i].Type == session.TypeTurnEnd {
			var data struct {
				Reason turns.EndReason `json:"reason"`
			}
			_ = json.Unmarshal(log[i].Data, &data)
			switch data.Reason.Kind {
			case turns.EndMaxTokens:
				stop = "max-tokens"
			case turns.EndAborted, turns.EndInterrupted:
				stop = "aborted"
			case turns.EndError:
				stop = "error"
			case turns.EndBlocked:
				stop = "refusal"
			}
			break
		}
	}
	for i := len(log) - 1; i >= 0; i-- {
		if log[i].Type != session.TypeAssistantMessage {
			continue
		}
		var data struct {
			Message llm.Message `json:"message"`
		}
		_ = json.Unmarshal(log[i].Data, &data)
		for _, block := range data.Message.Content {
			if block.Type == llm.BlockText && block.Text != "" {
				closing = append(closing, llm.Text(block.Text))
			}
		}
		break
	}
	return stop, closing
}

// settlementSummary is continuation-messages.ts settlementSummary.
func settlementSummary(name, stop string) string {
	subject := "Background subagent " + name
	switch stop {
	case "completed":
		return subject + " finished and will do no further work unless you send it more."
	case "aborted":
		return subject + " was stopped before it finished."
	case "max-tokens":
		return subject + " ran out of room before it finished."
	case "refusal":
		return subject + " declined the task."
	case "error":
		return subject + " failed before it finished."
	}
	return subject + " ended abnormally (" + stop + ") before it finished."
}

// settlementMessage is continuation-messages.ts createSettlementMessage.
func settlementMessage(id, childID, name, stop string, closing []llm.Block) turns.Message {
	summary := settlementSummary(name, stop)
	content := []llm.Block{llm.Text(summary)}
	if len(closing) == 0 {
		content = append(content, llm.Text("It left no closing message."))
	} else {
		content = append(content, llm.Text("Its closing message:"))
		content = append(content, closing...)
	}
	source := map[string]string{"kind": turns.KindSubagentSettled, "form": "notice", "summary": summary, "stopReason": stop, "senderSessionId": childID}
	return turns.Message{ID: id, Role: llm.RoleUser, Content: content, Source: mustJSON(source)}
}

// Children lists a parent's subagents that still run.
func (x *Executor) Children(parent string) []string {
	x.subs.mu.Lock()
	defer x.subs.mu.Unlock()
	var out []string
	for id, c := range x.subs.children {
		if c.parent == parent && c.active {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}
