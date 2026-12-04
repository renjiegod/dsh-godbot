// Agent loop adapted from @deepseek-ai/dsh-agent-loop, @deepseek-ai/dsh-tools,
// @deepseek-ai/dsh-llm-retry, @deepseek-ai/dsh-subagent,
// @deepseek-ai/dsh-tool-subagent and @deepseek-ai/dsh-compaction-basic 0.2.2-rc.5
// (MIT). See THIRD_PARTY_NOTICES.

// Package agent is Godbot's built-in agent loop: the turns.Executor that runs the
// steps of a model-routed Bot's turns (plan step P2.3). Within one step it
// assembles the request (system prompt with the Bot's identity, memory and team
// sections and the runtime facts; files and offloaded images projected to text),
// calls the model through the turn engine's failover path, records the stream
// in the session log, runs the step's tool calls (at most ten at a time, results
// in model order) and recovers from request errors with dsh-llm-retry's
// recorded retries. Subagents run as child sessions of the same engine.
//
// The context custodian (custodian.go) keeps a Bot's long conversation within its
// model's window the way Godbot's parts.js does: at a turn's end past the check
// line, or before a step past the hard line, the context steward decides between
// a checkpoint in place and a move to a fresh part with a handoff package.
//
// The rules are contracts/semantics/turns.md §2, subagents.md and compaction.md;
// the cases are the internal/agent rows of internal/semspec.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// DefaultMaxParallelToolCalls is dsh's DEFAULT_MAX_PARALLEL_TOOL_CALLS: how many
// parallel-safe tool calls of one step run at once.
const DefaultMaxParallelToolCalls = 10

// Log is the session event store: the loop reads a session's log for its model
// view and appends outside a step (checkpoints, subagent sessions, fresh parts).
type Log interface {
	Read(ctx context.Context, sessionID string, from int64) ([]session.Event, error)
	Append(ctx context.Context, sessionID string, drafts ...session.Draft) ([]session.Event, error)
	Create(ctx context.Context, header session.Header) error
}

var _ Log = (*session.DB)(nil)

// Engine is what the loop asks of the turn engine (*turns.Engine).
type Engine interface {
	Followup(ctx context.Context, sessionID string, m turns.Message) error
	Steer(ctx context.Context, sessionID string, m turns.Message) error
	Inject(ctx context.Context, sessionID string, m turns.Message) error
	Send(ctx context.Context, sessionID string, m turns.Message, target turns.Target, wake bool) error
	Prepend(ctx context.Context, sessionID string, target turns.Target, m turns.Message) error
	Remove(ctx context.Context, sessionID, messageID string) (bool, error)
	Pending(ctx context.Context, sessionID string) (nextStep, nextTurn []turns.Message, err error)
	Running(sessionID string) bool
	BackgroundWork(sessionID string) bool
	WaitIdle(ctx context.Context, sessionID string) error
	SubagentSettledNotice(ctx context.Context, parentID string, notice turns.Message, teardown bool) error
	SubagentStarted(child, parent string)
	SubagentEnded(child string)
	TakeOverTurn(sessionID string) turns.SwitchedTurn
	Carried(sessionID string) bool
}

var _ Engine = (*turns.Engine)(nil)

// Route is the model a session's step calls and what the loop knows of it.
type Route struct {
	Provider        string
	Model           string
	ReasoningEffort string
	// MaxTokens is the route's own output cap; zero leaves the model's default.
	MaxTokens int
	// Info is the model's catalog entry: window, default output cap, input
	// modalities and whether it reads a later system message (in-history).
	Info llm.ModelInfo
	// Retry is the provider's retry policy; nil retries nothing.
	Retry *llm.RetryPolicy
}

// Ref is provider/model.
func (r Route) Ref() string { return r.Provider + "/" + r.Model }

// reserve is the room a reply needs: the route's cap, else the model's default.
func (r Route) reserve() int {
	if r.MaxTokens > 0 {
		return r.MaxTokens
	}
	return r.Info.DefaultMaxTokens
}

// Routes resolves models.
type Routes interface {
	// Route is the model a session's next step calls (the Bot's model, a
	// subagent's override, the session's selection).
	Route(ctx context.Context, sessionID string) (Route, error)
	// Resolve describes one provider/model, for a session's last route and the
	// routes a checkpoint falls back to.
	Resolve(ctx context.Context, provider, model string) (Route, error)
}

// Persona is what the system prompt says of a session's owner.
type Persona struct {
	Name         string
	Role         string
	Instructions string
	Main         bool // a Main Bot (Team Lead)
	InGroup      bool // a member of at least one group
	LocalAgent   bool // runs on a local agent CLI
	// Relay marks a group's own session, which only relays.
	Relay bool
}

// Prompts supplies the per-session facts of the system prompt.
type Prompts interface {
	// Persona returns the Bot (or group) a session belongs to; ok is false for a
	// session outside the team, which gets the harness prompt alone.
	Persona(sessionID string) (Persona, bool)
	// Memory is the frozen memory section of a Bot session ("" for none).
	Memory(sessionID string) string
	// Cwd is the folder the session works in.
	Cwd(sessionID string) string
}

// MCPPrompts is optional on Prompts: the system prompt's MCP section (dsh order
// MCP_SERVERS, after the Bot and its memory): the connector servers the resource
// tools reach and each server's own instructions ("" for none).
type MCPPrompts interface {
	MCPServers(sessionID string) string
}

// Attachments resolves the attachments a request carries.
type Attachments interface {
	// Image reads an image attachment's request bytes.
	Image(ctx context.Context, ref session.ImageRef) (llm.Image, error)
	// FilePath is the read-only path of a stored file ("" when the execution
	// environment cannot read it).
	FilePath(ref session.FileRef) string
	// ImagePath is the read-only path of a stored image ("" when none).
	ImagePath(ref session.ImageRef) string
}

// Config wires a loop.
type Config struct {
	Log    Log
	Routes Routes
	// Models opens the auxiliary calls outside a step (the steward, the handoff
	// note, an idle checkpoint): the same gateway the engine's turns.Models is.
	Models turns.Models
	Tools  Toolset // optional
	// ImageTools adds tools to built-in model steps that accept images.
	// Native agent CLIs and their MCP catalogs use the regular toolset.
	ImageTools func(*turns.Step) []Tool
	Prompts    Prompts     // optional
	Files      Attachments // optional
	// BeforeTool observes an admitted call before its body starts.
	BeforeTool func(context.Context, ToolCall)
	// Parts is the team's record of conversation parts. Without it no session is
	// a Bot's and the custodian leaves everything to dsh's own compaction.
	Parts Parts
	Diag  turns.Diagnostics // optional

	// MaxParallelToolCalls bounds parallel-safe calls per step (10).
	MaxParallelToolCalls int
	// MaxSubagentDepth (1) and MaxActiveSubagents (8) bound delegation.
	MaxSubagentDepth   int
	MaxActiveSubagents int
	// CheckRatio and CheckTokens tune the check line (config.checkRatio,
	// config.checkTokens; 0 takes the defaults).
	CheckRatio  float64
	CheckTokens int
	// HeldBackDelay is how long after Start kept input is handed on (3 s).
	HeldBackDelay time.Duration
	// TimeZone names the zone the runtime facts and handoff stamps use.
	TimeZone *time.Location
	// Platform is the runtime fact "Platform" ("" leaves it out).
	Platform string
	// LocalContext reads the context of a part that runs on a local agent CLI
	// (rt.localAgentContext): how full the CLI's own context is and how often it
	// condensed it. ok false for a part a model runs.
	LocalContext func(sessionID string) (LocalContext, bool)
	// AgentOwnsContext keeps host compaction and automatic part switching out
	// of a conversation whose context is owned by an external routed session.
	AgentOwnsContext func(sessionID string) bool
	// LocalAsk runs a steward or note request in a separate read-only CLI session.
	LocalAsk func(ctx context.Context, sessionID, system, prompt string) (string, error)

	Now    func() time.Time
	NewID  func() string
	Random func() float64
	// Live receives each model attempt's frames as they stream (dsh
	// agent/assistant-stream), including progress before a reply arrives.
	Live func(Frame)
	// Sleep waits out a retry delay; it returns false when ctx ends first.
	Sleep func(ctx context.Context, d time.Duration) bool
	// AfterFunc schedules the custodian's timers; time.AfterFunc by default.
	AfterFunc func(time.Duration, func()) turns.Timer
}

// LocalContext is a local agent CLI's context as the custodian reads it.
type LocalContext struct {
	Used        int // tokens in the CLI's context, 0 when it has not said
	Size        int // its window, 0 when it has not said
	Compactions int // how often it condensed the context on its own
}

// Frame is one live frame of a model attempt (dsh AssistantStreamFrame).
type Frame struct {
	SessionID string
	AttemptID string
	Turn      int64
	Step      int64
	Type      string     // start, chunk, retry or end
	Chunk     *llm.Chunk // with chunk
	// Outcome, with end: the event type the attempt settled as, or "abandoned".
	Outcome string
}

// Executor is the built-in agent loop. It implements turns.Executor,
// turns.PreStepper and turns.TurnStopper; Attach gives it the engine it runs in.
type Executor struct {
	cfg    Config
	engine Engine

	mu     sync.Mutex
	logged map[string]bool // sessions whose request/header this process wrote
	// overflow retries of dsh's compaction per session (maxOverflowRetries).
	overflowed map[string]int
	toolImages map[string]*nextToolImages

	subs *subagents
	cust *custodian

	// running counts background work (idle checks, switches) still going.
	running  atomic.Int64
	attempts atomic.Int64
}

// background runs f on its own goroutine, counted until it returns.
func (x *Executor) background(f func()) {
	x.running.Add(1)
	go func() {
		defer x.running.Add(-1)
		f()
	}()
}

var (
	_ turns.Executor   = (*Executor)(nil)
	_ turns.PreStepper = (*Executor)(nil)
)

// New returns a loop over cfg.
func New(cfg Config) *Executor {
	if cfg.MaxParallelToolCalls <= 0 {
		cfg.MaxParallelToolCalls = DefaultMaxParallelToolCalls
	}
	if cfg.MaxSubagentDepth <= 0 {
		cfg.MaxSubagentDepth = 1
	}
	if cfg.MaxActiveSubagents <= 0 {
		cfg.MaxActiveSubagents = 8
	}
	if cfg.HeldBackDelay == 0 {
		cfg.HeldBackDelay = 3 * time.Second
	}
	if cfg.TimeZone == nil {
		cfg.TimeZone = time.Local
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.NewID == nil {
		cfg.NewID = uuid.NewString
	}
	if cfg.Random == nil {
		cfg.Random = rand.Float64
	}
	if cfg.Sleep == nil {
		cfg.Sleep = func(ctx context.Context, d time.Duration) bool {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-timer.C:
				return true
			}
		}
	}
	if cfg.AfterFunc == nil {
		cfg.AfterFunc = func(d time.Duration, f func()) turns.Timer { return time.AfterFunc(d, f) }
	}
	x := &Executor{cfg: cfg, logged: map[string]bool{}, overflowed: map[string]int{}}
	x.subs = newSubagents(x)
	x.cust = newCustodian(x)
	return x
}

// Attach gives the loop the engine its sessions run in. Call it before the
// engine starts its first turn.
func (x *Executor) Attach(engine Engine) { x.engine = engine }

func (x *Executor) now() int64 { return x.cfg.Now().UnixMilli() }

func (x *Executor) warn(format string, args ...any) {
	if x.cfg.Diag != nil {
		x.cfg.Diag.Note(turns.Diagnostic{Level: "warn", Source: "godbot", Text: fmt.Sprintf(format, args...)})
	}
}

func (x *Executor) note(d turns.Diagnostic) {
	if x.cfg.Diag != nil {
		x.cfg.Diag.Note(d)
	}
}

// Notify takes the engine's Agent notifications (turns.Config.Notify): an idle
// session runs the custodian's end-of-turn check and settles a subagent. It
// never calls the engine itself; the work runs on its own goroutine.
func (x *Executor) Notify(n turns.Notice) {
	if n.Kind != "status" || n.Status != "idle" {
		return
	}
	x.background(func() {
		ctx := context.Background()
		x.mu.Lock()
		delete(x.overflowed, n.SessionID)
		x.mu.Unlock()
		x.subs.idle(ctx, n.SessionID)
		x.cust.idle(ctx, n.SessionID)
	})
}

// Start schedules the hand-on of input that switches kept when the host stopped
// (compaction.md §6.7). Call it after the engine started.
func (x *Executor) Start() { x.cust.start() }

// NoteCutOffTurn is the engine's report of each turn that ended (turns.Hooks
// observer): a turn cut off without text, or far below the output limit, counts
// toward a cutoff switch.
func (x *Executor) NoteCutOffTurn(sessionID string, withoutText, premature bool) {
	x.cust.noteCutOff(sessionID, withoutText, premature)
}

// route is the model a session's next step calls: a subagent's own, else the
// host's selection.
func (x *Executor) route(ctx context.Context, sessionID string) (Route, error) {
	if route, ok, err := x.SubagentRoute(ctx, sessionID); ok {
		return route, err
	}
	return x.cfg.Routes.Route(ctx, sessionID)
}

// read reads a session's whole log.
func (x *Executor) read(ctx context.Context, sessionID string) ([]session.Event, error) {
	return x.cfg.Log.Read(ctx, sessionID, 0)
}

func mustJSON(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

// Gateway opens model streams over a catalog's routes (turns.Models).
type Gateway struct {
	Catalog *llm.Catalog

	mu      sync.Mutex
	clients map[string]llm.Client
}

// Stream opens one model call on the request's provider route.
func (g *Gateway) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	g.mu.Lock()
	client := g.clients[req.Provider]
	g.mu.Unlock()
	if client == nil {
		var err error
		if client, err = g.Catalog.Client(req.Provider); err != nil {
			return nil, err
		}
		g.mu.Lock()
		if g.clients == nil {
			g.clients = map[string]llm.Client{}
		}
		g.clients[req.Provider] = client
		g.mu.Unlock()
	}
	return client.Stream(ctx, req)
}

// CatalogRoutes resolves routes from a catalog: a session's route is what
// Select returns for it.
type CatalogRoutes struct {
	Catalog *llm.Catalog
	// Select names the provider, model and effort a session runs on.
	Select func(sessionID string) (provider, model, effort string, maxTokens int, err error)
}

// Route resolves a session's selection.
func (c CatalogRoutes) Route(ctx context.Context, sessionID string) (Route, error) {
	provider, model, effort, maxTokens, err := c.Select(sessionID)
	if err != nil {
		return Route{}, err
	}
	route, err := c.Resolve(ctx, provider, model)
	route.ReasoningEffort, route.MaxTokens = effort, maxTokens
	return route, err
}

// Resolve describes a provider/model through the catalog.
func (c CatalogRoutes) Resolve(ctx context.Context, provider, model string) (Route, error) {
	info, err := c.Catalog.Resolve(ctx, provider, model)
	if err != nil {
		return Route{}, err
	}
	route := Route{Provider: provider, Model: model, Info: info}
	if p, ok := c.Catalog.Provider(provider); ok && p.Retry.Mode != "" {
		policy := p.Retry
		route.Retry = &policy
	}
	return route, nil
}
