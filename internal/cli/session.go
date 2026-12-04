// Ported from src/drivers/external/index.js (openExternal), which adapts DS Bot's
// local agent handle (Apache-2.0). See THIRD_PARTY_NOTICES.

package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/sandbox"
	"github.com/renjiegod/godbot/internal/turns"
)

// MCP is Godbot's loopback team tool server a CLI session is given: an
// authenticated HTTP endpoint on 127.0.0.1.
type MCP struct {
	URL   string
	Token string
	// StdioCommand starts the stdio bridge for an ACP agent without HTTP MCP; empty
	// leaves that agent without the bridge.
	StdioCommand []string
}

// Launch is how a definition's CLI is started. It is host-owned configuration:
// never take it from a team tool or a chat message.
type Launch struct {
	// Command and Args replace the definition's program and protocol arguments
	// (tests run fixtures this way; users point at their own install).
	Command string
	Args    []string
	// Env merges over the minimal environment.
	Env     map[string]string
	Account *Account
	guest   *sandbox.Execution
}

// OpenOptions opens one CLI conversation.
type OpenOptions struct {
	Cwd       string
	ResumeID  string // the native session to resume; empty starts a new one
	Preset    Preset
	Model     string
	Effort    string
	StrictACP bool
	// Instructions are the team's instructions: Claude Code appends them to its
	// system prompt, Codex takes them as a new thread's developer instructions. An
	// ACP agent reads them in its first prompt (the Runner's replay).
	Instructions string
	MCP          *MCP
	// Ephemeral asks for a conversation the CLI does not keep (Codex).
	Ephemeral bool
	// OnDiagnostic receives the protocol's notable moments (a process exit, a
	// discarded prompt) for the host's log.
	OnDiagnostic func(text string, fields map[string]any)
	// The host interprets Claude's tool receipts as evidence of the turn outcome.
	toolOutcomes bool
}

// Capabilities says what a Session can do.
type Capabilities struct {
	Steer     bool // input joins the running turn
	Interrupt bool
	Resume    bool
	Question  bool // the CLI asks questions as well as permissions
	TeamTools bool
}

// rawEvent is what a protocol engine reports; Session turns it into Events.
type rawEvent struct {
	Event
	turn    string // the protocol's turn: a Codex turn id, a Claude prompt uuid
	reason  string // done: completed, interrupted, max-tokens
	request *pendingRequest
	err     error
	dead    bool // the CLI process is gone
}

type pendingRequest struct {
	Request
	reply func(answer *Answer) error // nil answer withdraws the request
}

// native is one conversation as a protocol speaks it.
type native interface {
	nativeID() string
	// prompt writes a turn's input. bind receives the protocol's turn id as soon as
	// it is known (before the write for Claude, from the reply for Codex).
	prompt(ctx context.Context, input []Input, effort string, bind func(string)) error
	steer(ctx context.Context, input []Input, expected string) error
	canSteer() bool
	cancel(ctx context.Context) error
	// release lets go of the conversation: its process (Claude) or its place in the
	// shared process (Codex, ACP). force kills.
	release(ctx context.Context, force bool) error
	dead() bool
	// remember snapshots the process tree before a stop.
	remember()
}

// protocol is one wire protocol's engine for one CLI launch.
type protocol interface {
	open(ctx context.Context, o OpenOptions, push func(rawEvent)) (native, error)
	// sessions counts the conversations still open.
	sessions() int
	close(ctx context.Context, force bool) error
}

// Engine is one CLI launch: a definition, how it starts and as whom. A Codex
// app-server or ACP agent process is shared by every conversation the engine
// opens; Claude Code runs a process per conversation.
type Engine struct {
	Def    Definition
	Launch Launch
	proto  protocol
}

// NewEngine prepares an engine; nothing starts until a conversation opens.
func NewEngine(def Definition, launch Launch) (*Engine, error) {
	e := &Engine{Def: def, Launch: launch}
	switch def.Kind {
	case KindClaude:
		e.proto = newClaudeProto(e)
	case KindCodex:
		e.proto = newCodexProto(e)
	case KindACP:
		e.proto = newACPProto(e, "")
	default:
		return nil, fmt.Errorf("unsupported agent kind %q", def.Kind)
	}
	return e, nil
}

// executable resolves the program to start.
func (e *Engine) executable() (string, []string, error) {
	command := e.Launch.Command
	args := e.Launch.Args
	if command == "" {
		args = e.Def.Args
		for _, name := range append([]string{e.Def.Command}, e.Def.Commands...) {
			if path := FindExecutable(name); path != "" {
				command = path
				break
			}
		}
		if command == "" {
			return "", nil, coded(CodeMissing, e.Def.Name+" is not installed")
		}
	} else if found := FindExecutable(command); found != "" {
		command = found
	} else {
		return "", nil, coded(CodeMissing, e.Def.Name+" is not installed: "+command)
	}
	return command, slices.Clone(args), nil
}

func (e *Engine) env(extra map[string]string) ([]string, error) {
	merged := map[string]string{}
	for key, value := range e.Launch.Env {
		merged[key] = value
	}
	for key, value := range extra {
		merged[key] = value
	}
	return Environment(e.Def.Kind, e.Def.Env, merged, e.Launch.Account)
}

// Close stops the engine's processes.
func (e *Engine) Close(ctx context.Context) error { return e.close(ctx, false) }

func (e *Engine) close(ctx context.Context, force bool) error {
	err := e.proto.close(ctx, force)
	if e.Launch.guest != nil {
		err = errors.Join(err, e.Launch.guest.Close())
	}
	return err
}

// Sessions counts the engine's open conversations.
func (e *Engine) Sessions() int { return e.proto.sessions() }

// Session is one conversation on a CLI, one turn at a time. Events reach the
// OnEvent callback in order, from one goroutine; it may call back into the
// Session.
type Session struct {
	engine     *Engine
	ownsEngine bool
	kind       Kind
	native     native
	caps       Capabilities
	redact     redactor
	signIn     string
	raw        *queue[rawEvent]
	out        *queue[Event]
	onEvent    func(Event)
	stop       context.CancelFunc

	mu           sync.Mutex
	nativeIDNow  string
	active       *activeTurn
	configuring  bool
	closed       bool
	lost         error
	interactions map[string]*pendingRequest
	delivered    chan struct{}
}

type activeTurn struct {
	id     string
	native string
	early  []rawEvent
	seen   bool
	cause  *turns.Cause
	usages int
}

// Open starts an engine of its own and opens one conversation on it; closing the
// Session stops the engine.
func Open(ctx context.Context, def Definition, launch Launch, o OpenOptions, onEvent func(Event)) (*Session, error) {
	engine, err := NewEngine(def, launch)
	if err != nil {
		if launch.guest != nil {
			err = errors.Join(err, launch.guest.Close())
		}
		return nil, err
	}
	session, err := engine.Open(ctx, o, onEvent)
	if err != nil {
		_ = engine.close(context.Background(), true)
		return nil, err
	}
	session.ownsEngine = true
	return session, nil
}

// Open opens a conversation on the engine.
func (e *Engine) Open(ctx context.Context, o OpenOptions, onEvent func(Event)) (*Session, error) {
	if o.StrictACP && e.Def.Kind != KindACP {
		return nil, errors.New("strict routing requires an ACP agent")
	}
	if o.Cwd == "" || !filepath.IsAbs(o.Cwd) {
		return nil, errors.New("a local workspace directory is required")
	}
	if e.Launch.guest == nil {
		if info, err := os.Stat(o.Cwd); err != nil || !info.IsDir() {
			return nil, errors.New("a local workspace directory is required")
		}
	}
	if o.MCP != nil {
		endpoint, err := url.Parse(o.MCP.URL)
		if err != nil || endpoint.Scheme != "http" || !slices.Contains([]string{"127.0.0.1", "::1", "localhost"}, endpoint.Hostname()) || o.MCP.Token == "" {
			return nil, errors.New("the team tool endpoint must be an authenticated HTTP loopback service")
		}
	}
	s := &Session{engine: e, kind: e.Def.Kind, signIn: e.Def.SignIn, raw: newQueue[rawEvent](), out: newQueue[Event](),
		onEvent: onEvent, interactions: map[string]*pendingRequest{}, delivered: make(chan struct{})}
	if o.MCP != nil {
		s.redact.secrets = []string{o.MCP.Token}
	}
	n, err := e.proto.open(ctx, o, s.raw.push)
	if err != nil {
		return nil, err
	}
	s.native = n
	s.nativeIDNow = n.nativeID()
	if s.nativeIDNow == "" {
		s.nativeIDNow = o.ResumeID
	}
	s.caps = Capabilities{
		Steer:     s.kind != KindACP,
		Interrupt: true,
		Resume:    true,
		Question:  s.kind != KindACP,
		TeamTools: o.MCP != nil,
	}
	if a, ok := n.(*acpSession); ok {
		s.caps.Resume = a.proto.caps.load
		s.caps.TeamTools = o.MCP != nil && a.proto.mcpMode() != "none"
	}
	pumpCtx, stop := context.WithCancel(context.Background())
	s.stop = stop
	go s.pump(pumpCtx)
	go s.deliver()
	return s, nil
}

// NativeID is the CLI's own id for the conversation, which a later Open resumes.
func (s *Session) NativeID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nativeIDNow
}

// Capabilities says what the Session can do.
func (s *Session) Capabilities() Capabilities { return s.caps }

// Kind is the Session's protocol.
func (s *Session) Kind() Kind { return s.kind }

// Running reports whether a turn is open.
func (s *Session) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active != nil
}

// Dead reports whether the CLI is gone; the conversation can be resumed by a new
// Session.
func (s *Session) Dead() bool {
	s.mu.Lock()
	lost := s.lost != nil
	s.mu.Unlock()
	return lost || s.native.dead()
}

func (s *Session) pump(ctx context.Context) {
	for {
		event, ok := s.raw.next(ctx)
		if !ok {
			return
		}
		s.receive(event)
	}
}

func (s *Session) deliver() {
	defer close(s.delivered)
	for {
		event, ok := s.out.next(context.Background())
		if !ok {
			return
		}
		if s.onEvent != nil {
			s.onEvent(event)
		}
	}
}

// emit queues an event for delivery; callers hold s.mu, so wire order is kept.
func (s *Session) emit(e Event) {
	s.out.push(s.redact.event(e))
}

func (s *Session) receive(event rawEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.receiveLocked(event)
}

func (s *Session) receiveLocked(event rawEvent) {
	if s.closed {
		if event.request != nil {
			go func() { _ = event.request.reply(nil) }()
		}
		return
	}
	switch event.Type {
	case EventTool:
		if event.Tool != nil && event.Tool.Late {
			e := event.Event
			e.NativeTurnID = event.turn
			s.emit(e)
			return
		}
	case EventSession:
		s.nativeIDNow = event.NativeID
		s.emit(Event{Type: EventSession, NativeID: event.NativeID})
		return
	case EventBackground, EventTasks, EventCompaction, EventContext:
		// What the CLI does by itself, and the state of its process: not tied to
		// the turn's native id.
		e := event.Event
		if s.active != nil && e.Type != EventBackground {
			e.TurnID = s.active.id
		}
		s.emit(e)
		return
	}
	if event.dead && event.Type == EventDone {
		s.lost = event.err
	}
	turn := s.active
	if turn == nil {
		if event.request != nil {
			go func() { _ = event.request.reply(nil) }()
		}
		if s.lost != nil && event.dead {
			s.emit(Event{Type: EventDisconnected, Failure: Classify(s.lost, s.signIn)})
		}
		return
	}
	// Codex reports a turn's first notifications in the batch with turn/start's
	// answer: they wait until the answer names the turn.
	if s.kind == KindCodex && turn.native == "" && event.turn != "" {
		turn.early = append(turn.early, event)
		return
	}
	if event.turn != "" && turn.native != "" && event.turn != turn.native {
		if event.request != nil {
			go func() { _ = event.request.reply(nil) }()
		}
		return
	}
	switch event.Type {
	case EventDone:
		if event.err != nil {
			status := "failed"
			if event.dead {
				status = "lost"
			}
			failure := Classify(event.err, s.signIn)
			s.finishLocked(turn, Event{Type: EventDone, Status: status, Failure: failure,
				End: ptr(EndOf("failed", nil, failure, ""))})
			return
		}
		status := event.reason
		if status != "interrupted" && status != "max-tokens" {
			status = "completed"
		}
		end := EndOf(status, turn.cause, nil, event.Detail)
		done := Event{Type: EventDone, Status: status, End: &end, Usage: event.Usage, Detail: event.Detail}
		if event.Usage != nil {
			done.UsageID = "result"
		}
		s.finishLocked(turn, done)
	case EventUsage:
		turn.usages++
		e := event.Event
		e.TurnID = turn.id
		if e.UsageID == "" {
			e.UsageID = fmt.Sprint(turn.usages)
		}
		s.emit(e)
	case EventRequest:
		s.interactions[event.request.ID] = event.request
		req := event.request.Request
		s.emit(Event{Type: EventRequest, TurnID: turn.id, NativeTurnID: turn.native, Request: &req})
	case EventText, EventThought, EventTool:
		if !turn.seen {
			turn.seen = true
			s.emit(Event{Type: EventStarted, TurnID: turn.id, NativeTurnID: turn.native})
		}
		e := event.Event
		e.TurnID = turn.id
		e.NativeTurnID = turn.native
		s.emit(e)
	case EventStarted, EventAccepted, EventRetry:
		if event.Type == EventStarted {
			if turn.seen {
				return
			}
			turn.seen = true
		}
		e := event.Event
		e.TurnID = turn.id
		e.NativeTurnID = turn.native
		s.emit(e)
	}
}

func (s *Session) finishLocked(turn *activeTurn, done Event) {
	if s.active != turn {
		return
	}
	s.active = nil
	s.dismissLocked()
	done.TurnID = turn.id
	done.NativeTurnID = turn.native
	s.emit(done)
}

func (s *Session) dismissLocked() {
	for id, item := range s.interactions {
		delete(s.interactions, id)
		go func() { _ = item.reply(nil) }()
	}
}

func ptr[T any](v T) *T { return &v }

// ErrBusy: a turn is running or settings are being applied.
var ErrBusy = errors.New("a turn is already running or settings are being applied")

// ErrTurnEnded: the turn a call names is no longer running.
var ErrTurnEnded = errors.New("the selected turn is no longer running")

// ErrSteerUnsupported: the CLI takes one prompt at a time.
var ErrSteerUnsupported = errors.New("in-turn input is unavailable for this agent")

// ErrSteerRefused: the CLI refused the steer (its turn ended meanwhile). The input
// was not delivered; it belongs to a turn of its own.
var ErrSteerRefused = errors.New("the agent refused the steer: its turn has ended")

// ErrInteractionEnded: the request was answered, withdrawn or its turn ended.
var ErrInteractionEnded = errors.New("this interaction has already ended")

// Start opens a turn with the given input. It returns once the input is written
// (Claude Code), accepted with a turn id (Codex) or submitted (ACP); the turn's
// output and end arrive as events.
func (s *Session) Start(ctx context.Context, turnID string, input []Input, effort string) error {
	_, err := s.StartNamed(ctx, turnID, input, effort)
	return err
}

// StartNamed is Start that also returns the protocol's id of the turn, once the CLI
// named it (Codex): "" when it did not.
func (s *Session) StartNamed(ctx context.Context, turnID string, input []Input, effort string) (string, error) {
	return s.startNamed(ctx, turnID, input, effort, nil)
}

func (s *Session) startNamed(ctx context.Context, turnID string, input []Input, effort string, beforePrompt func(context.Context) error) (string, error) {
	if turnID == "" || len(input) == 0 {
		return "", errors.New("a turn id and a prompt are required")
	}
	s.mu.Lock()
	if s.closed || s.lost != nil || s.native.dead() {
		s.mu.Unlock()
		return "", coded(CodeExit, "the agent disconnected; reopen its session")
	}
	if s.active != nil || s.configuring {
		s.mu.Unlock()
		return "", ErrBusy
	}
	turn := &activeTurn{id: turnID}
	s.active = turn
	s.mu.Unlock()
	named := ""
	bind := func(id string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.kind == KindCodex {
			named = id
		}
		if s.closed || s.active != turn || id == "" {
			return
		}
		turn.native = id
		if s.kind == KindCodex {
			s.emit(Event{Type: EventAccepted, TurnID: turn.id, NativeTurnID: id})
			early := turn.early
			turn.early = nil
			for _, event := range early {
				s.receiveLocked(event)
			}
		}
	}
	var err error
	if acp, ok := s.native.(*acpSession); ok && acp.strict {
		err = acp.promptStrict(ctx, input, beforePrompt)
	} else if beforePrompt != nil {
		err = errors.New("a durable ACP dispatch requires a strict ACP session")
	} else {
		err = s.native.prompt(ctx, input, effort, bind)
	}
	if err != nil {
		s.mu.Lock()
		failure := Classify(err, s.signIn)
		if !s.closed {
			s.finishLocked(turn, Event{Type: EventDone, Status: "failed", Failure: failure, End: ptr(EndOf("failed", nil, failure, ""))})
		}
		s.mu.Unlock()
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return named, nil
}

// SteerNative steers input into the running turn only while the CLI still runs the
// native turn expected (a Bot inbox delivery, which must not land in a later turn):
// ErrSteerRefused when it does not, or when the CLI refuses it.
func (s *Session) SteerNative(ctx context.Context, turnID, expected string, input []Input) error {
	s.mu.Lock()
	turn, err := s.assertTurnLocked(turnID)
	if err != nil {
		s.mu.Unlock()
		return ErrSteerRefused
	}
	if s.kind != KindCodex || expected == "" || turn.native != expected || !s.native.canSteer() {
		s.mu.Unlock()
		return ErrSteerRefused
	}
	s.mu.Unlock()
	if err := s.native.steer(ctx, input, expected); err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) {
			return fmt.Errorf("%w: %s", ErrSteerRefused, rpcErr.Message)
		}
		return err
	}
	return nil
}

// NativeTurn is the protocol's id of the running turn, "" when it has none yet.
func (s *Session) NativeTurn(turnID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil || s.active.id != turnID {
		return ""
	}
	return s.active.native
}

// Steer adds input to the running turn. Codex takes it into its live turn (or
// refuses with ErrSteerRefused); Claude Code joins it to the prompt that still
// waits; an ACP agent cannot take it (ErrSteerUnsupported).
func (s *Session) Steer(ctx context.Context, turnID string, input []Input) error {
	s.mu.Lock()
	turn, err := s.assertTurnLocked(turnID)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if !s.caps.Steer {
		s.mu.Unlock()
		return ErrSteerUnsupported
	}
	expected := turn.native
	if s.kind == KindCodex && (expected == "" || !s.native.canSteer()) {
		s.mu.Unlock()
		return ErrSteerRefused
	}
	s.mu.Unlock()
	if err := s.native.steer(ctx, input, expected); err != nil {
		var rpcErr *RPCError
		if s.kind == KindCodex && errors.As(err, &rpcErr) {
			return fmt.Errorf("%w: %s", ErrSteerRefused, rpcErr.Message)
		}
		return err
	}
	return nil
}

func (s *Session) assertTurnLocked(turnID string) (*activeTurn, error) {
	if s.closed || s.lost != nil || s.active == nil || s.active.id != turnID {
		return nil, ErrTurnEnded
	}
	return s.active, nil
}

// Interrupt asks the CLI to stop the running turn. The turn ends when the CLI says
// it has (EventDone, aborted with cause).
func (s *Session) Interrupt(ctx context.Context, turnID string, cause turns.Cause) error {
	s.mu.Lock()
	turn, err := s.assertTurnLocked(turnID)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if s.kind == KindCodex && (turn.native == "" || !s.native.canSteer()) {
		s.mu.Unlock()
		return errors.New("the selected Codex turn is no longer active")
	}
	turn.cause = &cause
	s.mu.Unlock()
	if err := s.native.cancel(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	if s.active == turn {
		s.dismissLocked()
	}
	s.mu.Unlock()
	return nil
}

// Respond answers a request of the running turn.
func (s *Session) Respond(ctx context.Context, requestID string, answer Answer) error {
	s.mu.Lock()
	item := s.interactions[requestID]
	if item == nil || s.active == nil {
		s.mu.Unlock()
		return ErrInteractionEnded
	}
	if answer.Cancel {
		delete(s.interactions, requestID)
		s.mu.Unlock()
		return item.reply(nil)
	}
	resolved := answer
	switch item.Kind {
	case RequestPermission:
		option, err := selectOption(item.Options, answer.Decision)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		resolved.Decision = option
	case RequestQuestion:
		answers, err := answerQuestions(item.Questions, answer)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		resolved.Answers = answers
	}
	delete(s.interactions, requestID)
	s.mu.Unlock()
	return item.reply(&resolved)
}

// Pending lists the open requests of the running turn.
func (s *Session) Pending() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, 0, len(s.interactions))
	for _, item := range s.interactions {
		out = append(out, item.Request)
	}
	return out
}

func selectOption(options []Option, decision string) (string, error) {
	for _, option := range options {
		if option.ID == decision {
			return option.ID, nil
		}
	}
	kind := map[string]string{"allow": "allow_once", "deny": "reject_once"}[decision]
	for _, option := range options {
		if kind != "" && option.Kind == kind {
			return option.ID, nil
		}
	}
	return "", errors.New("choose one of the options offered by the agent")
}

func answerQuestions(questions []Question, answer Answer) (map[string][]string, error) {
	out := map[string][]string{}
	for _, q := range questions {
		values := answer.Answers[q.ID]
		if len(values) == 0 && len(questions) == 1 && answer.Decision != "" {
			values = []string{answer.Decision}
		}
		if len(values) == 0 {
			return nil, errors.New("missing answer to " + q.ID)
		}
		for _, value := range values {
			if value == "" {
				return nil, errors.New("missing answer to " + q.ID)
			}
		}
		out[q.ID] = values
	}
	return out, nil
}

// Close ends the conversation: a running turn is asked to stop for a moment, then
// the CLI lets go of it (Claude Code's process exits; a shared process keeps
// running for the engine's other conversations). The native session survives on
// the CLI's side for a later resume.
func (s *Session) Close(ctx context.Context) error {
	return s.closeFor(ctx, TextSessionClosed, CodeInterrupted)
}

// ForceClose kills the CLI process tree at once.
func (s *Session) ForceClose(ctx context.Context) error {
	_, err := s.close(ctx, true, TextSessionClosed, CodeInterrupted, "")
	return err
}

// closeFor closes with the reason a running turn ends with.
func (s *Session) closeFor(ctx context.Context, detail, code string) error {
	_, err := s.close(ctx, false, detail, code, "")
	return err
}

func (s *Session) close(ctx context.Context, force bool, detail, code, expectedTurn string) (bool, error) {
	s.mu.Lock()
	turn := s.active
	if expectedTurn != "" && (s.closed || turn == nil || turn.id != expectedTurn || turn.cause != nil) {
		s.mu.Unlock()
		return false, nil
	}
	if s.closed {
		s.mu.Unlock()
		if s.engine.Launch.guest != nil {
			return true, s.engine.Launch.guest.Close()
		}
		return true, nil
	}
	// Claim the outcome before asking the CLI to cancel. Its resulting
	// "interrupted" notice must not replace Godbot's timeout or shutdown reason.
	s.closed = true
	s.mu.Unlock()
	if turn != nil && !force {
		s.native.remember()
		cancelCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_ = s.native.cancel(cancelCtx)
		cancel()
	}
	err := s.native.release(ctx, force)
	if s.ownsEngine {
		if closeErr := s.engine.close(ctx, force); err == nil {
			err = closeErr
		}
	}
	s.mu.Lock()
	if turn != nil {
		failure := &llm.Failure{Code: code, Message: detail}
		s.finishLocked(turn, Event{Type: EventDone, Status: "interrupted", Detail: detail, Failure: failure,
			End: &turns.EndReason{Kind: turns.EndError, Error: failure}})
	}
	s.dismissLocked()
	s.mu.Unlock()
	s.stop()
	// What is queued still reaches OnEvent; Close may run inside it, so it does not
	// wait for that.
	s.out.close()
	return true, err
}

// Delivered is closed once every event of a closed Session has reached OnEvent.
func (s *Session) Delivered() <-chan struct{} { return s.delivered }

// tasker is a native session whose process runs background tasks (Claude Code).
type tasker interface {
	backgroundTasks() []BackgroundTask
	taskOutput(ctx context.Context, taskID string) (TaskOutput, error)
	stopTask(ctx context.Context, taskID string) error
}

// ErrTaskEnded: the background task is no longer listed (bot/stale). Its text is
// the channel's reply, word for word.
//
//lint:ignore ST1005 the fixed reply text of SEM-SUB-006
var ErrTaskEnded = errors.New("That background task has ended")

// Tasks lists the background tasks the CLI process runs, oldest first. They end
// with the process.
func (s *Session) Tasks() []BackgroundTask {
	t, ok := s.native.(tasker)
	if !ok || s.Dead() {
		return nil
	}
	return t.backgroundTasks()
}

func (s *Session) listed(taskID string, output bool) (tasker, bool) {
	t, ok := s.native.(tasker)
	if !ok || s.Dead() {
		return nil, false
	}
	for _, task := range t.backgroundTasks() {
		if task.ID == taskID && (!output || task.Output) {
			return t, true
		}
	}
	return nil, false
}

// TaskOutput reads the end of a listed shell's or Monitor's output through the
// CLI's own control request; no model turn runs. A task no longer listed gives
// ErrTaskEnded.
func (s *Session) TaskOutput(ctx context.Context, taskID string) (TaskOutput, error) {
	t, ok := s.listed(taskID, true)
	if !ok {
		return TaskOutput{}, ErrTaskEnded
	}
	return t.taskOutput(ctx, taskID)
}

// StopTask stops a listed background task; the CLI tells its model it was
// stopped. A task no longer listed gives ErrTaskEnded.
func (s *Session) StopTask(ctx context.Context, taskID string) error {
	t, ok := s.listed(taskID, false)
	if !ok {
		return ErrTaskEnded
	}
	return t.stopTask(ctx, taskID)
}
