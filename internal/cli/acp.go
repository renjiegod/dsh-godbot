// Ported from src/drivers/external/acp.js and
// src/host/team-runtime/core/local-agents/acp.js, which adapt DS Bot's Agent Client
// Protocol engine (Apache-2.0). The JSON-RPC client shape is patterned on
// LoopForge's internal/httpapi/assistant_engine_acp.go (MIT, Copyright (C) 2026
// Tencent, commit d458451). See THIRD_PARTY_NOTICES.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/llm"
)

const acpMCPServer = "godbot"

var (
	acpAuthError    = regexp.MustCompile(`(?i)not signed in|not logged in|login required|unauthorized|authentication`)
	acpTimeoutError = regexp.MustCompile(`(?i)timed out|timeout`)
)

// acpProto is one ACP agent process, which multiplexes sessions. A CLI that pins
// its shell commands to its process cwd (CwdPerProcess) runs one per folder: the
// engine then holds a worker per folder.
type acpProto struct {
	engine *Engine
	cwd    string // the process's folder, for a per-folder worker

	mu       sync.Mutex
	proc     *process
	peer     *peer
	starting chan struct{}
	startErr error
	caps     acpCaps
	sessionM map[*acpSession]bool
	commands map[string][]string // by the agent's session id
	workers  map[string]*acpProto
}

type acpCaps struct {
	mcp     string // http, stdio, none, or "" when the agent did not say
	close   bool
	image   bool
	load    bool
	version int
}

func newACPProto(e *Engine, cwd string) *acpProto {
	return &acpProto{engine: e, cwd: cwd, sessionM: map[*acpSession]bool{}, commands: map[string][]string{}, workers: map[string]*acpProto{}}
}

func (a *acpProto) mcpMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.caps.mcp
}

func (a *acpProto) ensure(ctx context.Context) (*peer, error) {
	a.mu.Lock()
	if a.peer != nil && a.starting == nil {
		p := a.peer
		a.mu.Unlock()
		return p, nil
	}
	if wait := a.starting; wait != nil {
		a.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
		a.mu.Lock()
		p, err := a.peer, a.startErr
		a.mu.Unlock()
		if p != nil {
			return p, nil
		}
		return nil, err
	}
	done := make(chan struct{})
	a.starting = done
	a.mu.Unlock()
	p, err := a.startPeer()
	a.mu.Lock()
	a.starting = nil
	a.startErr = err
	a.mu.Unlock()
	close(done)
	return p, err
}

func (a *acpProto) startPeer() (*peer, error) {
	name := a.engine.Def.Name
	proc, err := a.engine.startACP(a.cwd)
	if err != nil {
		return nil, err
	}
	p := newPeer(proc.write)
	p.onNotify = a.onNotice
	p.onRequest = a.onRequest
	a.mu.Lock()
	a.proc, a.peer = proc, p
	a.mu.Unlock()
	go func() {
		proc.lines(p.handleLine)
		<-proc.done
		a.gone(proc, p, coded(CodeExit, proc.exitText(name)))
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reply, err := p.request(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		// session.compaction asks for compaction_update notices.
		"clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false,
			"session": map[string]any{"compaction": map[string]any{}}},
		"clientInfo": map[string]any{"name": "godbot", "version": "1"},
	}, 30*time.Second)
	a.mu.Lock()
	replaced := a.proc != proc
	a.mu.Unlock()
	if err == nil && replaced {
		err = coded(CodeExit, name+" closed while starting")
	}
	if err != nil {
		p.close(err)
		a.mu.Lock()
		if a.proc == proc {
			a.proc, a.peer = nil, nil
		}
		a.mu.Unlock()
		_ = proc.stop(true)
		return nil, err
	}
	var init struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession     bool `json:"loadSession"`
			MCPCapabilities *struct {
				HTTP *bool `json:"http"`
				SSE  bool  `json:"sse"`
			} `json:"mcpCapabilities"`
			SessionCapabilities *struct {
				Close json.RawMessage `json:"close"`
			} `json:"sessionCapabilities"`
			PromptCapabilities *struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
		} `json:"agentCapabilities"`
	}
	_ = json.Unmarshal(reply, &init)
	caps := acpCaps{load: init.AgentCapabilities.LoadSession, version: init.ProtocolVersion}
	// Streamable HTTP MCP when declared, the stdio bridge when HTTP is refused, and
	// a probe http -> stdio -> none when the agent says nothing.
	if m := init.AgentCapabilities.MCPCapabilities; m != nil && m.HTTP != nil {
		caps.mcp = "stdio"
		if *m.HTTP {
			caps.mcp = "http"
		}
	}
	if s := init.AgentCapabilities.SessionCapabilities; s != nil && len(s.Close) > 0 && string(s.Close) != "null" {
		caps.close = true
	}
	if pc := init.AgentCapabilities.PromptCapabilities; pc != nil {
		caps.image = pc.Image
	}
	a.mu.Lock()
	a.caps = caps
	a.mu.Unlock()
	return p, nil
}

func (a *acpProto) gone(proc *process, p *peer, err error) {
	p.close(err)
	a.mu.Lock()
	if a.proc != proc {
		a.mu.Unlock()
		return
	}
	a.proc, a.peer = nil, nil
	var sessions []*acpSession
	for s := range a.sessionM {
		s.isDead = true
		sessions = append(sessions, s)
	}
	a.mu.Unlock()
	for _, s := range sessions {
		s.push(rawEvent{Event: Event{Type: EventDone}, err: err, dead: true})
	}
}

func (a *acpProto) sessionOf(id string) *acpSession {
	for s := range a.sessionM {
		if s.sessionID == id {
			return s
		}
	}
	return nil
}

type acpUpdate struct {
	SessionID string                     `json:"sessionId"`
	Status    string                     `json:"status"`
	Update    map[string]json.RawMessage `json:"update"`
}

func (a *acpProto) onNotice(method string, raw json.RawMessage) {
	params := decode[acpUpdate](raw)
	kind := decode[string](params.Update["sessionUpdate"])
	a.mu.Lock()
	// An agent may list a session's commands before it answers session/new.
	if kind == "available_commands_update" {
		var commands []struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(params.Update["availableCommands"], &commands)
		var names []string
		for _, c := range commands {
			if c.Name != "" {
				names = append(names, c.Name)
			}
		}
		a.commands[params.SessionID] = names
		a.mu.Unlock()
		return
	}
	s := a.sessionOf(params.SessionID)
	if s == nil {
		a.mu.Unlock()
		return
	}
	if s.strict && !s.isRunning && kind != "current_mode_update" && kind != "config_option_update" {
		a.mu.Unlock()
		return
	}
	var events []rawEvent
	push := func(e rawEvent) { events = append(events, e) }
	switch {
	case method == "_cognition.ai/compaction":
		// Devin CLI reports its compaction this way, not as compaction_update.
		status := acpCompaction(params.Status)
		if status == "completed" {
			s.compactions++
		}
		push(rawEvent{Event: Event{Type: EventCompaction, Compaction: status}})
	case method != "session/update":
	case kind == "agent_message_chunk":
		push(rawEvent{Event: Event{Type: EventText, Text: acpText(params.Update["content"])}})
	case kind == "agent_thought_chunk":
		push(rawEvent{Event: Event{Type: EventThought, Text: acpText(params.Update["content"])}})
	case kind == "tool_call" || kind == "tool_call_update":
		// A permission request names the call only by id; its title, kind and input
		// came with the call's own updates, so they are kept here.
		id := decode[string](params.Update["toolCallId"])
		call := mergeCall(s.calls[id], params.Update)
		if id != "" {
			s.calls[id] = call
		}
		exitCode := acpExitCode(call)
		name := firstNonEmpty(decode[string](call["name"]), decode[string](call["toolName"]), acpToolNames[decode[string](call["kind"])], "工具")
		push(rawEvent{Event: Event{Type: EventTool, Tool: &ToolEvent{ID: id, Name: name,
			Title: describeCall(call), Status: acpToolStatus(call, exitCode), Locations: call["locations"], Content: call["content"],
			Input: call["rawInput"], Output: call["rawOutput"], ExitCode: exitCode}}})
	case kind == "plan":
		push(rawEvent{Event: Event{Type: EventTool, Tool: &ToolEvent{Name: "plan", Status: "updated", Title: acpPlan(params.Update["entries"])}}})
	case kind == "usage_update":
		// Devin sends each one twice, the second marked as a subagent's.
		meta := decode[map[string]json.RawMessage](params.Update["_meta"])
		if _, sub := meta["cognition.ai/subagent_context"]; sub {
			break
		}
		var used, size *int
		_ = json.Unmarshal(params.Update["used"], &used)
		_ = json.Unmarshal(params.Update["size"], &size)
		if used != nil {
			context := &ContextUsage{Used: *used}
			if size != nil {
				context.Size = *size
			}
			push(rawEvent{Event: Event{Type: EventContext, Context: context}})
		}
	case kind == "current_mode_update":
		s.mode = decode[string](params.Update["currentModeId"])
	case kind == "config_option_update":
		if options := params.Update["configOptions"]; options != nil {
			s.configOptions = decode[[]acpConfigOption](options)
		}
	case kind == "compaction_update":
		status := acpCompaction(decode[string](params.Update["status"]))
		if status == "completed" {
			s.compactions++
		}
		push(rawEvent{Event: Event{Type: EventCompaction, Compaction: status}})
	}
	violation := s.strict && s.isRunning && !s.strictConfigMatches()
	if violation {
		s.isRunning = false
		s.isDead = true
	}
	a.mu.Unlock()
	if violation {
		s.push(rawEvent{Event: Event{Type: EventDone}, err: coded(CodeError, "the ACP agent changed its routing configuration during the turn"), dead: true})
		go func() { _ = a.close(context.Background(), true) }()
		return
	}
	for _, e := range events {
		s.push(e)
	}
}

var acpToolNames = map[string]string{
	"read": "Read", "edit": "Edit", "delete": "Delete", "move": "Move", "search": "Search",
	"execute": "Shell", "fetch": "Fetch", "think": "Think",
}

func acpCompaction(status string) string {
	switch status {
	case "completed":
		return "completed"
	case "started", "in_progress":
		return "started"
	}
	return "failed"
}

// onRequest answers what the agent asks: a permission prompt becomes a Request;
// a call to Godbot's own team server is allowed once here (the host already
// narrowed what the Bot may call). The rest is refused: the client holds no
// editor or terminal of its own.
func (a *acpProto) onRequest(method string, raw json.RawMessage, respond func(any, error)) {
	if method != "session/request_permission" {
		respond(nil, errMethodNotFound(method))
		return
	}
	var params struct {
		SessionID string                     `json:"sessionId"`
		ToolCall  map[string]json.RawMessage `json:"toolCall"`
		Options   []Option                   `json:"options"`
	}
	_ = json.Unmarshal(raw, &params)
	a.mu.Lock()
	s := a.sessionOf(params.SessionID)
	blocked := s != nil && s.strict && !s.isRunning
	var call map[string]json.RawMessage
	if s != nil {
		call = mergeCall(s.calls[decode[string](params.ToolCall["toolCallId"])], params.ToolCall)
	}
	a.mu.Unlock()
	if s == nil {
		respond(nil, &RPCError{Code: -32603, Message: "unknown session"})
		return
	}
	if blocked {
		respond(map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil)
		return
	}
	if s.strict {
		params.Options = slices.DeleteFunc(params.Options, func(option Option) bool {
			return option.Kind != "allow_once" && option.Kind != "reject_once"
		})
		if len(params.Options) == 0 {
			respond(map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil)
			return
		}
	}
	selected := func(id string) any {
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": id}}
	}
	if ownToolCall(call) {
		for _, option := range params.Options {
			if option.Kind == "allow_once" {
				respond(selected(option.ID), nil)
				return
			}
		}
	}
	action := describeCall(call)
	ask(s.push, "", Request{Kind: RequestPermission, Action: action, Detail: acpDetail(call, action),
		Options: params.Options, Changes: acpChangeKinds[decode[string](call["kind"])]}, func(answer *Answer) {
		if answer == nil || answer.Decision == "" {
			respond(map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil)
			return
		}
		respond(selected(answer.Decision), nil)
	})
}

type acpConfigOption struct {
	ID           string           `json:"id"`
	Category     string           `json:"category"`
	CurrentValue json.RawMessage  `json:"currentValue"`
	Options      []acpOptionValue `json:"options"`
}

type acpOptionValue struct {
	ID    string `json:"id"`
	Value string `json:"value"`
	Name  string `json:"name"`
}

func configOptionOf(options []acpConfigOption, category string) *acpConfigOption {
	for i := range options {
		if firstNonEmpty(options[i].Category, options[i].ID) == category {
			return &options[i]
		}
	}
	return nil
}

// acpSession is one ACP session.
type acpSession struct {
	proto         *acpProto
	push          func(rawEvent)
	sessionID     string
	isDead        bool
	released      bool
	isRunning     bool
	strict        bool
	strictOptions map[string]string
	calls         map[string]map[string]json.RawMessage
	configOptions []acpConfigOption
	modes         []string
	models        []string
	model         string
	mode          string
	compactions   int
}

func (a *acpProto) serversFor(m *MCP, mode string) []any {
	if m == nil || mode == "none" {
		return []any{}
	}
	if mode == "stdio" {
		if len(m.StdioCommand) == 0 {
			return nil
		}
		return []any{map[string]any{"name": acpMCPServer, "command": m.StdioCommand[0], "args": m.StdioCommand[1:],
			"env": []any{map[string]string{"name": "GODBOT_MCP_URL", "value": m.URL}, map[string]string{"name": "GODBOT_MCP_TOKEN", "value": m.Token}}}}
	}
	return []any{map[string]any{"type": "http", "name": acpMCPServer, "url": m.URL,
		"headers": []any{map[string]string{"name": "Authorization", "value": "Bearer " + m.Token}}}}
}

// mcpLadder is the order of MCP transports to try: Streamable HTTP, the stdio
// bridge, then a session without team tools.
func (a *acpProto) mcpLadder(m *MCP, strict bool) []string {
	if m == nil {
		if strict {
			return nil
		}
		return []string{"none"}
	}
	var modes []string
	switch a.mcpMode() {
	case "none":
		if strict {
			modes = []string{"http", "stdio"}
		} else {
			return []string{"none"}
		}
	case "stdio":
		modes = []string{"stdio", "none"}
	default:
		modes = []string{"http", "stdio", "none"}
	}
	if len(m.StdioCommand) == 0 || strict {
		var out []string
		for _, mode := range modes {
			if (mode != "stdio" || len(m.StdioCommand) > 0) && (mode != "none" || !strict) {
				out = append(out, mode)
			}
		}
		modes = out
	}
	return modes
}

func (a *acpProto) open(ctx context.Context, o OpenOptions, push func(rawEvent)) (native, error) {
	if a.engine.Def.CwdPerProcess && a.cwd == "" {
		a.mu.Lock()
		worker := a.workers[o.Cwd]
		if worker == nil {
			worker = newACPProto(a.engine, o.Cwd)
			a.workers[o.Cwd] = worker
		}
		a.mu.Unlock()
		return worker.open(ctx, o, push)
	}
	p, err := a.ensure(ctx)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	caps := a.caps
	a.mu.Unlock()
	if o.StrictACP {
		if caps.version != 1 {
			return nil, coded(CodeError, "the agent did not negotiate ACP protocol version 1")
		}
		if o.ResumeID != "" && !caps.load {
			return nil, coded(CodeError, "the agent cannot load the bound ACP session")
		}
		if len(a.mcpLadder(o.MCP, true)) == 0 {
			return nil, coded(CodeError, "the agent has no supported transport for required Godbot tools")
		}
	}
	s := &acpSession{proto: a, push: push, strict: o.StrictACP, calls: map[string]map[string]json.RawMessage{}}
	a.mu.Lock()
	a.sessionM[s] = true
	a.mu.Unlock()
	var reply json.RawMessage
	if o.ResumeID != "" {
		a.mu.Lock()
		s.sessionID = o.ResumeID
		a.mu.Unlock()
		reply, err = a.load(ctx, p, o)
	} else {
		reply, err = a.newSession(ctx, p, o)
	}
	if err != nil {
		a.mu.Lock()
		delete(a.sessionM, s)
		a.mu.Unlock()
		return nil, err
	}
	var listed struct {
		SessionID     string            `json:"sessionId"`
		ConfigOptions []acpConfigOption `json:"configOptions"`
		Modes         *struct {
			CurrentModeID  string `json:"currentModeId"`
			AvailableModes []struct {
				ID string `json:"id"`
			} `json:"availableModes"`
		} `json:"modes"`
		Models *struct {
			CurrentModelID  string `json:"currentModelId"`
			AvailableModels []struct {
				ModelID string `json:"modelId"`
			} `json:"availableModels"`
		} `json:"models"`
	}
	decodeErr := json.Unmarshal(reply, &listed)
	if o.StrictACP && (decodeErr != nil || string(reply) == "null" || (o.ResumeID != "" && listed.SessionID != "" && listed.SessionID != o.ResumeID) || (o.ResumeID == "" && listed.SessionID == "")) {
		_ = s.release(ctx, false)
		return nil, coded(CodeError, "the agent did not confirm the requested ACP session")
	}
	a.mu.Lock()
	s.sessionID = firstNonEmpty(listed.SessionID, s.sessionID)
	s.configOptions = listed.ConfigOptions
	if listed.Modes != nil {
		s.mode = listed.Modes.CurrentModeID
		for _, m := range listed.Modes.AvailableModes {
			s.modes = append(s.modes, m.ID)
		}
	} else if option := configOptionOf(listed.ConfigOptions, "mode"); option != nil {
		for _, value := range option.Options {
			s.modes = append(s.modes, firstNonEmpty(value.ID, value.Value))
		}
	}
	if listed.Models != nil {
		s.model = listed.Models.CurrentModelID
		for _, m := range listed.Models.AvailableModels {
			s.models = append(s.models, m.ModelID)
		}
	}
	a.mu.Unlock()
	if o.StrictACP {
		if err := s.configureStrict(ctx, o); err != nil {
			_ = s.release(ctx, false)
			return nil, err
		}
		return s, nil
	}
	// The preset maps to a mode only once the agent has listed its own.
	if o.Preset != "" {
		if mode := ACPMode(o.Preset, s.modes, a.engine.Def.Modes); mode != "" {
			_ = s.setOption(ctx, "mode", mode)
		}
	}
	// A model the agent does not take fails the open: going on would answer with a
	// model the user did not pick.
	if o.Model != "" && o.Model != "default" {
		if err := s.setOption(ctx, "model", o.Model); err != nil {
			_ = s.release(ctx, false)
			return nil, coded(CodeModel, fmt.Sprintf("%s did not switch to the model %s: %v. Pick another model in the Bot's settings.", a.engine.Def.Name, o.Model, err))
		}
	}
	if o.Effort != "" {
		_ = s.setOption(ctx, "thought_level", o.Effort)
	}
	return s, nil
}

func (a *acpProto) newSession(ctx context.Context, p *peer, o OpenOptions) (json.RawMessage, error) {
	ladder := a.mcpLadder(o.MCP, o.StrictACP)
	var last error
	for i, mode := range ladder {
		reply, err := p.request(ctx, "session/new", map[string]any{"cwd": o.Cwd, "mcpServers": a.serversFor(o.MCP, mode)}, 60*time.Second)
		if err == nil {
			if o.MCP != nil {
				a.mu.Lock()
				a.caps.mcp = mode
				a.mu.Unlock()
			}
			return reply, nil
		}
		last = err
		if o.MCP == nil || acpAuthError.MatchString(err.Error()) || acpTimeoutError.MatchString(err.Error()) || DeliveryUnknown(err) || i == len(ladder)-1 {
			return nil, err
		}
	}
	return nil, last
}

// load resumes a session over the same transport ladder; a session the agent no
// longer has becomes a new one, which the Runner replays the conversation into.
func (a *acpProto) load(ctx context.Context, p *peer, o OpenOptions) (json.RawMessage, error) {
	var last error
	for _, mode := range a.mcpLadder(o.MCP, o.StrictACP) {
		reply, err := p.request(ctx, "session/load", map[string]any{"cwd": o.Cwd, "mcpServers": a.serversFor(o.MCP, mode), "sessionId": o.ResumeID}, 30*time.Second)
		if err == nil {
			if o.MCP != nil {
				a.mu.Lock()
				a.caps.mcp = mode
				a.mu.Unlock()
			}
			if o.StrictACP {
				return reply, nil
			}
			var listed struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(reply, &listed) == nil && listed.SessionID == "" {
				// session/load answers without the id; the session is the one asked for.
				var fields map[string]json.RawMessage
				if json.Unmarshal(reply, &fields) != nil || fields == nil {
					fields = map[string]json.RawMessage{}
				}
				fields["sessionId"], _ = json.Marshal(o.ResumeID)
				reply, _ = json.Marshal(fields)
			}
			return reply, nil
		}
		last = err
		if acpAuthError.MatchString(err.Error()) || acpTimeoutError.MatchString(err.Error()) || DeliveryUnknown(err) {
			return nil, err
		}
	}
	if o.StrictACP {
		return nil, fmt.Errorf("could not load the bound ACP session: %w", last)
	}
	return a.newSession(ctx, p, o)
}

func (a *acpProto) sessions() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := len(a.sessionM)
	for _, worker := range a.workers {
		n += worker.sessions()
	}
	return n
}

func (a *acpProto) close(ctx context.Context, force bool) error {
	a.mu.Lock()
	workers := maps.Clone(a.workers)
	a.workers = map[string]*acpProto{}
	proc := a.proc
	a.proc, a.peer = nil, nil
	a.mu.Unlock()
	var first error
	for _, worker := range workers {
		if err := worker.close(ctx, force); err != nil && first == nil {
			first = err
		}
	}
	if proc != nil {
		if err := proc.stop(force); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (a *acpProto) currentPeer() *peer {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.peer
}

func (s *acpSession) setOption(ctx context.Context, category, value string) error {
	a := s.proto
	p := a.currentPeer()
	if p == nil {
		return coded(CodeExit, a.engine.Def.Name+" connection closed")
	}
	a.mu.Lock()
	option := configOptionOf(s.configOptions, category)
	hasModels := len(s.models) > 0
	id := s.sessionID
	a.mu.Unlock()
	if category == "model" && option == nil && hasModels {
		_, err := p.request(ctx, "session/set_model", map[string]any{"sessionId": id, "modelId": value}, 15*time.Second)
		return err
	}
	configID := category
	if option != nil {
		configID = option.ID
	}
	reply, err := p.request(ctx, "session/set_config_option", map[string]any{"sessionId": id, "configId": configID, "value": value}, 15*time.Second)
	if err == nil {
		var listed struct {
			ConfigOptions []acpConfigOption `json:"configOptions"`
		}
		if json.Unmarshal(reply, &listed) == nil && listed.ConfigOptions != nil {
			a.mu.Lock()
			s.configOptions = listed.ConfigOptions
			a.mu.Unlock()
		}
		if category == "mode" {
			a.mu.Lock()
			s.mode = value
			a.mu.Unlock()
		}
		return nil
	}
	// Agents from before configOptions take model and mode by the older requests.
	if category == "model" && option == nil {
		_, err2 := p.request(ctx, "session/set_model", map[string]any{"sessionId": id, "modelId": value}, 15*time.Second)
		return err2
	}
	if category == "mode" {
		if _, err2 := p.request(ctx, "session/set_mode", map[string]any{"sessionId": id, "modeId": value}, 15*time.Second); err2 == nil {
			a.mu.Lock()
			s.mode = value
			a.mu.Unlock()
			return nil
		}
	}
	return err
}

func acpPrompt(input []Input) []map[string]any {
	var out []map[string]any
	for _, block := range input {
		switch {
		case block.Type == "image":
			out = append(out, map[string]any{"type": "image", "mimeType": firstNonEmpty(block.MediaType, "image/png"), "data": block.Data})
		case block.Text != "":
			out = append(out, map[string]any{"type": "text", "text": block.Text})
		}
	}
	if len(out) == 0 {
		out = []map[string]any{{"type": "text", "text": ""}}
	}
	return out
}

// acpUsage reads a prompt's usage. Some CLIs fold cached input into inputTokens
// (Devin), others count cachedReadTokens apart (Antigravity).
func acpUsage(raw json.RawMessage) *llm.Usage {
	var u struct {
		InputTokens       *int `json:"inputTokens"`
		OutputTokens      *int `json:"outputTokens"`
		TotalTokens       *int `json:"totalTokens"`
		CachedReadTokens  int  `json:"cachedReadTokens"`
		CachedWriteTokens int  `json:"cachedWriteTokens"`
		ThoughtTokens     int  `json:"thoughtTokens"`
	}
	if json.Unmarshal(raw, &u) != nil || (u.InputTokens == nil && u.OutputTokens == nil) {
		return nil
	}
	input, output := 0, 0
	if u.InputTokens != nil {
		input = *u.InputTokens
	}
	if u.OutputTokens != nil {
		output = *u.OutputTokens
	}
	read, write := u.CachedReadTokens, u.CachedWriteTokens
	separate := u.TotalTokens != nil && read+write > 0 && *u.TotalTokens >= input+read+write+output
	out := &llm.Usage{InputTokens: input, OutputTokens: output}
	if !separate && read+write <= input {
		out.InputTokens = input - read - write
	}
	if read > 0 {
		out.CacheReadTokens = intPtr(read)
	}
	if write > 0 {
		out.CacheWriteTokens = intPtr(write)
	}
	if u.ThoughtTokens > 0 {
		out.ReasoningTokens = intPtr(u.ThoughtTokens)
	}
	return out
}

func (s *acpSession) nativeID() string {
	s.proto.mu.Lock()
	defer s.proto.mu.Unlock()
	return s.sessionID
}

func (s *acpSession) dead() bool {
	s.proto.mu.Lock()
	defer s.proto.mu.Unlock()
	return s.isDead || s.released
}

func (s *acpSession) canSteer() bool { return false }

// prompt sends session/prompt, whose answer comes only when the agent's turn ends;
// it returns once the request is away.
func (s *acpSession) prompt(_ context.Context, input []Input, effort string, _ func(string)) error {
	p := s.proto.currentPeer()
	if p == nil {
		return coded(CodeExit, s.proto.engine.Def.Name+" connection closed")
	}
	if effort != "" {
		_ = s.setOption(context.Background(), "thought_level", effort)
	}
	return s.sendPrompt(p, input)
}

func (s *acpSession) sendPrompt(p *peer, input []Input) error {
	s.proto.mu.Lock()
	if s.strict && (p != s.proto.peer || s.isDead || s.released || !s.strictConfigMatches()) {
		s.proto.mu.Unlock()
		return coded(CodeError, "the ACP binding changed during dispatch")
	}
	s.isRunning = true
	id := s.sessionID
	s.proto.mu.Unlock()
	// The prompt is on the wire before this returns, so a cancel sent next reaches
	// the agent after it.
	wait, err := p.send("session/prompt", map[string]any{"sessionId": id, "prompt": acpPrompt(input)})
	if err != nil {
		s.proto.mu.Lock()
		s.isRunning = false
		s.proto.mu.Unlock()
		return err
	}
	go func() {
		reply, err := wait(context.Background(), 0)
		s.proto.mu.Lock()
		s.isRunning = false
		s.proto.mu.Unlock()
		if err != nil {
			s.push(rawEvent{Event: Event{Type: EventDone}, err: err})
			return
		}
		var result struct {
			StopReason string          `json:"stopReason"`
			Usage      json.RawMessage `json:"usage"`
		}
		_ = json.Unmarshal(reply, &result)
		reason := "completed"
		switch result.StopReason {
		case "cancelled", "canceled", "interrupted":
			reason = "interrupted"
		case "max_tokens":
			reason = "max-tokens"
		case "refusal":
			s.push(rawEvent{Event: Event{Type: EventDone}, err: &llm.Failure{Code: llm.CodeContentRefused, Message: "the agent refused to answer"}})
			return
		}
		s.push(rawEvent{Event: Event{Type: EventDone, Usage: acpUsage(result.Usage)}, reason: reason})
	}()
	return nil
}

func (s *acpSession) steer(context.Context, []Input, string) error { return ErrSteerUnsupported }

func (s *acpSession) cancel(context.Context) error {
	p := s.proto.currentPeer()
	if p == nil {
		return nil
	}
	return p.notify("session/cancel", map[string]any{"sessionId": s.nativeID()})
}

func (s *acpSession) remember() {
	s.proto.mu.Lock()
	proc := s.proto.proc
	s.proto.mu.Unlock()
	if proc != nil {
		proc.remember()
	}
}

// release takes the session out of the agent's list when the agent supports it.
func (s *acpSession) release(ctx context.Context, _ bool) error {
	a := s.proto
	a.mu.Lock()
	if s.released {
		a.mu.Unlock()
		return nil
	}
	s.released = true
	delete(a.sessionM, s)
	delete(a.commands, s.sessionID)
	closeIt := a.caps.close && a.peer != nil && !s.isDead
	p := a.peer
	id := s.sessionID
	empty := len(a.sessionM) == 0 && a.cwd != ""
	a.mu.Unlock()
	if closeIt {
		closeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, _ = p.request(closeCtx, "session/close", map[string]any{"sessionId": id}, 15*time.Second)
		cancel()
	}
	// A per-folder worker with nothing left leaves with its process.
	if empty {
		return a.close(ctx, false)
	}
	return nil
}

func acpText(raw json.RawMessage) string {
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		var block map[string]json.RawMessage
		if json.Unmarshal(raw, &block) != nil {
			return ""
		}
		blocks = []map[string]json.RawMessage{block}
	}
	var out strings.Builder
	for _, block := range blocks {
		if decode[string](block["type"]) == "text" {
			out.WriteString(decode[string](block["text"]))
		}
	}
	return out.String()
}

func acpPlan(raw json.RawMessage) string {
	var entries []struct {
		Content string `json:"content"`
		Title   string `json:"title"`
	}
	_ = json.Unmarshal(raw, &entries)
	lines := make([]string, len(entries))
	for i, entry := range entries {
		lines[i] = "- " + firstNonEmpty(entry.Content, entry.Title)
	}
	return strings.Join(lines, "\n")
}

func mergeCall(known, update map[string]json.RawMessage) map[string]json.RawMessage {
	out := maps.Clone(known)
	if out == nil {
		out = map[string]json.RawMessage{}
	}
	for key, value := range update {
		if key == "sessionUpdate" || len(value) == 0 || string(value) == "null" {
			continue
		}
		out[key] = value
	}
	return out
}

func acpExitCode(call map[string]json.RawMessage) *int {
	candidates := []json.RawMessage{call["exitCode"]}
	output := decode[map[string]json.RawMessage](call["rawOutput"])
	candidates = append(candidates, output["exit_code"], output["exitCode"])
	for _, raw := range candidates {
		var n int
		if len(raw) > 0 && json.Unmarshal(raw, &n) == nil {
			return &n
		}
	}
	return nil
}

func acpToolStatus(call map[string]json.RawMessage, exitCode *int) string {
	status := decode[string](call["status"])
	if status == "in_progress" {
		return "running"
	}
	return toolStatusWithExitCode(firstNonEmpty(status, "pending"), exitCode)
}

// acpChangeKinds are the tool kinds that change files or run something.
var acpChangeKinds = map[string]bool{"edit": true, "delete": true, "move": true, "execute": true}

var acpVerbs = map[string]string{"read": "Read", "edit": "Edit", "delete": "Delete", "move": "Move", "search": "Search",
	"execute": "Run", "think": "Think", "fetch": "Fetch"}

func acpInput(call map[string]json.RawMessage) map[string]json.RawMessage {
	return decode[map[string]json.RawMessage](call["rawInput"])
}

// describeCall is one line a person can act on: what kind of action, on what.
func describeCall(call map[string]json.RawMessage) string {
	input := acpInput(call)
	var target string
	command := firstNonEmpty(decode[string](input["command"]), decode[string](input["cmd"]), decode[string](input["CommandLine"]))
	if command != "" {
		if runes := []rune(command); len(runes) > 160 {
			command = string(runes[:157]) + "…"
		}
		target = "`" + command + "`"
	} else {
		var locations []struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(call["locations"], &locations)
		var paths []string
		for _, location := range locations {
			if location.Path != "" {
				paths = append(paths, location.Path)
			}
		}
		target = strings.Join(paths, ", ")
		if target == "" {
			for _, key := range []string{"path", "file_path", "Path", "TargetFile", "url", "query", "pattern"} {
				if value := decode[string](input[key]); value != "" {
					target = value
					break
				}
			}
		}
	}
	verb := acpVerbs[decode[string](call["kind"])]
	title := strings.TrimSpace(decode[string](call["title"]))
	raw := strings.ReplaceAll(target, "`", "")
	if title != "" && (target == "" || (strings.Contains(title, raw) && (verb == "" || title != raw))) {
		return title
	}
	if verb != "" && target != "" {
		return verb + " " + target
	}
	head := firstNonEmpty(title, verb, "Use a tool")
	if target == "" {
		return head
	}
	return head + ": " + target
}

// acpDetail is what the card adds under its one-line action: the call's other
// inputs, one per line.
func acpDetail(call map[string]json.RawMessage, action string) string {
	input := acpInput(call)
	var keys []string
	for key := range input {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var lines []string
	for _, key := range keys {
		raw := input[key]
		if len(raw) == 0 || string(raw) == "null" || string(raw) == `""` {
			continue
		}
		value := decode[string](raw)
		if value == "" {
			value = string(raw)
		}
		if strings.Contains(action, value) {
			continue
		}
		lines = append(lines, key+": "+value)
	}
	text := strings.Join(lines, "\n")
	if len(text) > 4000 {
		text = text[:4000]
	}
	return text
}

// ownToolCall reports whether a call goes to Godbot's own team server. ACP has no
// standard field for a call's MCP server, so each CLI marks it differently.
func ownToolCall(call map[string]json.RawMessage) bool {
	if call == nil {
		return false
	}
	input := acpInput(call)
	args := decode[map[string]json.RawMessage](call["args"])
	meta := decode[map[string]json.RawMessage](call["_meta"])
	name := firstNonEmpty(decode[string](call["name"]), decode[string](call["toolName"]))
	is := func(raw json.RawMessage) bool { return decode[string](raw) == acpMCPServer }
	return is(input["providerIdentifier"]) || is(input["serverName"]) || is(input["mcpServer"]) ||
		is(meta["mcpServer"]) || is(meta["serverName"]) ||
		strings.HasPrefix(decode[string](meta["cognition.ai/permissionRule"]), "mcp__"+acpMCPServer+"__") ||
		strings.HasPrefix(name, "mcp__"+acpMCPServer+"__") || strings.HasPrefix(name, "mcp_"+acpMCPServer+"_") ||
		strings.HasPrefix(name, acpMCPServer+"__") || strings.HasPrefix(name, acpMCPServer+":") || strings.HasPrefix(name, acpMCPServer+"/") ||
		(name == "call_mcp_tool" && (is(input["ServerName"]) || is(args["ServerName"])))
}

func newID() string { return uuid.NewString() }
