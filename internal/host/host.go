// Package host runs a writable Godbot team (plan step P2.6): it builds the turn
// engine (internal/turns) and the built-in agent loop (internal/agent) over a
// home's session store, implements the interfaces they ask of the host against
// the stored team state (turns.Team and turns.Hooks; agent.Parts, Routes, Prompts
// and Attachments), routes models from the imported model configuration with
// keys from internal/secrets, keeps the approval cards, and serves the team
// channel's write endpoints (send, stop-chat, approval-answer, answer-question,
// the provider endpoints and the set-* family) for internal/team.
//
// The team state is state.json as the JS host kept it: loaded once from
// godbot.db's team_fields and entities, changed in memory and written back with
// a new revision, exactly what the read path serves. From P4.1 the engine keeps
// the persistent Bot inbox, request identities and the work tree itself, through
// durableStore; group chats run in team.Rounds over the rooms and their books
// (groups.go); the execution history and the pair ledger are later steps, and
// the hooks the engine asks for them answer as an empty team would.
package host

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/computer"
	"github.com/renjiegod/godbot/internal/computercontrol"
	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/relayaccount"
	"github.com/renjiegod/godbot/internal/schedule"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
	"github.com/renjiegod/godbot/internal/update"
	"github.com/renjiegod/godbot/internal/workbench"
)

// LocalComputerService is the lifecycle of an explicitly configured headless
// Computer Host running separately from the web process.
type LocalComputerService interface {
	Status() (computer.ServiceStatus, error)
	Enable(context.Context, string) error
	Disable(context.Context) error
	CancelDisable() error
	Run(context.Context, func(error))
}

// Config wires a Runtime.
type Config struct {
	Home *store.Home
	// BrowserLeaseTime overrides the default owner browser control timeout.
	BrowserLeaseTime time.Duration
	// BrowserContainerImage enables a dedicated browser on the local Docker daemon.
	BrowserContainerImage string
	// RemotePrivateOrigins admits specific HTTP or private DNS/IP AG-UI origins.
	RemotePrivateOrigins []string
	// ComputerHostHome identifies a local headless target for status and pairing.
	ComputerHostHome string
	// ComputerService enables lifecycle operations for the configured home.
	ComputerService LocalComputerService
	AccountPhone    *link.Phone
	// Publish sends a feed event (the SSE hub).
	Publish func(event string, value any) error
	// Diag is the host's diagnostics log; nil keeps nothing.
	Diag turns.Diagnostics
	// Keys resolves provider credential references; nil resolves none.
	Keys Keys
	// Tools builds the toolset model-routed Bots are offered, given the runtime
	// (its approval cards, its team). Nil offers internal/tools.Set over the team
	// (toolset.go); tests pass fixture tools here.
	Tools func(r *Runtime) agent.Toolset
	// Sandbox confines Bots' shell commands (tools.DetectRunner); zero runs them
	// unconfined.
	Sandbox tools.SandboxRunner
	// LookupEnv reads the environment (DEEPSEEK_BASE_URL); nil uses os.LookupEnv.
	LookupEnv func(name string) (string, bool)
	// HTTPClient is the model providers' client; nil uses the default.
	HTTPClient *http.Client
	// WorkDir is the folder a Bot without its own works in; empty uses the
	// home's workspace folder.
	WorkDir string
	// UserHome is the user's home folder, hidden in diagnostics.
	UserHome string
	// Vault keeps the values of team secrets the host writes (connector
	// credentials); nil uses the Keys' vault when Keys is VaultKeys.
	Vault *secrets.Vault
	// ConnectorHTTP sends the connectors' requests (MCP servers, OAuth); nil
	// uses connectors.NewHTTPClient (tests reach loopback fakes).
	ConnectorHTTP *http.Client
	// telegramAccountTransport routes Telegram API requests to isolated tests.
	// The default connects to the fixed Telegram HTTPS origin.
	telegramAccountTransport http.RoundTripper
	// weixinTransport routes isolated iLink tests without changing the API origin.
	weixinTransport http.RoundTripper
	// MCPBridge is the command that starts the stdio MCP bridge (`godbot mcp
	// --bridge`), through which an ACP agent without Streamable HTTP MCP reaches
	// its team tools; empty leaves such an agent without them.
	MCPBridge []string

	Now   func() time.Time
	NewID func() string
	// ResumeDelay is how long after a start interrupted work resumes (3 s).
	ResumeDelay time.Duration
	// HeldBackDelay is the custodian's delay for kept input (3 s).
	HeldBackDelay time.Duration

	// Runs starts the Bot task and workflow runs routines, webhooks, GitHub events
	// and the automation API ask for; nil runs them on the host's work board.
	Runs schedule.Runs
	// GitHubAPI is the GitHub REST root GitHub event sources poll (tests point it
	// at a loopback fake); empty uses https://api.github.com.
	GitHubAPI string
	// AutomationListen is a fixed loopback address for the automation API;
	// empty starts it on first use, on the port it used before.
	AutomationListen string
	// ShareListener is the already-bound address of the dedicated share site.
	ShareListener string
	// CommitGate is the e2e crash probe's gate file (schedule.Config.CommitGate).
	CommitGate string
}

// Runtime is a writable team host.
type Runtime struct {
	clusterOwnerMu sync.Mutex
	clusterLink    ClusterLink
	telegramIM     *telegramWorkers
	weixinLogin    weixinLoginAttempts
	cfg            Config
	home           *store.Home
	db             *session.DB
	files          *session.Attachments
	engine         *turns.Engine
	updateDrain    sync.RWMutex
	updateDraining bool
	updater        *update.Controller
	loop           *agent.Executor
	models         *gatewaySwitch
	tools          agent.Toolset
	// set is the tools.Set when the host offers its own toolset.
	set           *tools.Set
	toolApprovals *tools.Approvals
	memory        *memoryStore
	goals         *botGoals
	learning      *learningStore
	// local runs the Bots on local agent CLIs (P3); history keeps their turns'
	// execution events.
	local   *localAgents
	history *execHistory
	changes *changeReviews
	// terminals are the Bot chats' native terminals (the owner taking a CLI's
	// session over).
	terminals *botTerminals
	natives   nativeCache
	sides     sideRuntime
	// connectors mounts the MCP connectors (P6).
	connectors       *connectorHub
	browsers         *browserViews
	computers        *computercontrol.Controller
	workbenches      *workbench.Controller
	relayAccount     *relayaccount.Manager
	relayAccountMu   sync.Mutex
	desktopApprovals desktopApprovals
	windowPolicy     nativeWindowPolicy // guarded by mu
	windowControlMu  sync.Mutex         // serializes owner takeover and settlement
	secretStore      secretCache
	remoteMu         sync.Mutex // serializes agent registration with credential rotation
	agentSessionsMu  sync.Mutex // serializes Agent archive and removal operations
	// sched is the one scheduler: conversation schedules, routines, GitHub polls
	// and the automation API (P4.4).
	sched   *schedule.Scheduler
	creates setupCreates

	mu      sync.Mutex
	st      *teamState
	catalog *llm.Catalog
	keysMu  sync.Mutex
	present map[string]bool // KeyPresent's answers
	staged  map[string]stagedImage
	running map[string]string // the tool each session runs now, for activity

	feed feedState
	// conversations moves when the conversation lists may read differently
	// (team.ConversationClock): a saved team or a committed user message.
	conversations atomic.Int64
	// ctxCache is the runtime contexts each session last had.
	ctxCache contextCache

	// Group chats (P4.1): their rounds and the books they are written in.
	rounds      *team.Rounds
	ledger      *ledger
	roomGoalsMu sync.Mutex

	// The work board and workflows (P4.3); teamService answers board-item after a
	// board write, as the read path draws it.
	board       *board
	teamService *team.Service

	// budgets is the usage policy, its receipts and the work held at a limit (P4.6).
	budgets *budgets

	ctx    context.Context
	cancel context.CancelFunc
	closed bool
}

// Open loads a home's team and builds its engine. Call Start to run it.
func Open(ctx context.Context, cfg Config) (*Runtime, error) {
	if cfg.Home == nil {
		return nil, errors.New("host: a writable runtime needs a home")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.NewID == nil {
		cfg.NewID = uuid.NewString
	}
	if cfg.Keys == nil {
		cfg.Keys = noKeys{}
	}
	if cfg.WorkDir == "" {
		var imported string
		err := cfg.Home.Main.QueryRowContext(ctx, "SELECT value FROM meta WHERE key='teamWorkFolder'").Scan(&imported)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read the imported team workspace: %w", err)
		}
		cfg.WorkDir = filepath.Join(cfg.Home.Dir, "workspace")
		if filepath.IsAbs(imported) {
			cfg.WorkDir = filepath.Clean(imported)
		}
	}
	if cfg.LookupEnv == nil {
		cfg.LookupEnv = os.LookupEnv
	}
	if keys, ok := cfg.Keys.(VaultKeys); ok && cfg.Vault == nil {
		cfg.Vault = keys.Vault
	}
	st, err := loadState(ctx, cfg.Home)
	if err != nil {
		return nil, fmt.Errorf("load the team: %w", err)
	}
	r := &Runtime{cfg: cfg, home: cfg.Home, st: st, staged: map[string]stagedImage{}, running: map[string]string{}, changes: newChangeReviews()}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.telegramIM = newTelegramWorkers(r)
	r.weixinLogin.active = make(map[string]*weixinLogin)
	if err := r.recoverSecretLayout(ctx); err != nil {
		r.warn("godbot: the team secret vault is waiting for recovery")
	} else if err := r.recoverIMRemovals(ctx); err != nil {
		r.warn("godbot: removed IM data is waiting for cleanup")
	}
	if err := r.recoverWeixinContexts(ctx, ""); err != nil {
		r.warn("godbot: WeChat context cleanup is pending")
	}
	r.computers = computercontrol.New(r.ctx, r.home.Dir)
	r.workbenches = workbench.New(r.home.Dir)
	if cfg.AccountPhone != nil {
		account, err := relayaccount.New(r.home.Dir)
		if err != nil {
			r.warn("godbot: could not read the relay account")
		} else {
			r.relayAccount = account
			r.computers.Account, r.workbenches.Account = account.Session, account.Session
			r.applyRelayAccount(account.Session())
		}
	}
	r.db = session.NewStore(cfg.Home, session.WithClock(cfg.Now))
	r.files = session.NewAttachments(cfg.Home)
	r.memory = newMemoryStore(r)
	r.goals = newBotGoals(r)
	r.learning = &learningStore{r: r}
	r.ledger = &ledger{dir: filepath.Join(cfg.Home.Dir, "ledger")}
	r.rounds = team.NewRounds(team.RoundsConfig{Store: roomStore{r}, Engine: roundEngine{r}, Now: cfg.Now, NewID: cfg.NewID,
		Warn: r.warn, Language: r.uiLanguage, WorkspaceReview: r.changes.groupLine})
	r.toolApprovals = r.newApprovals()
	r.connectors = newConnectorHub(r)
	r.browsers = newBrowserViews(r)
	r.models = &gatewaySwitch{}
	if err := r.reloadModels(ctx); err != nil {
		return nil, err
	}
	var models turns.Models = r.models
	if cfg.Tools != nil {
		r.tools = cfg.Tools(r)
	} else {
		r.set = r.newToolSet()
		r.tools = r.set
		// Stored secret values leave every model request (secrets.js llm/stream).
		models = tools.RedactModels{Models: r.models, Secrets: hostSecrets{r}}
	}
	// A Bot's own model round shows which connector tools it was offered
	// (connector-tools.js llm/stream).
	models = observedModels{models: models, connectors: r.connectors}
	// A Bot in a section carries its section on every conversation request
	// (memory.js llm/stream).
	models = sectionModels{r: r, models: models}
	// A turn that fails over to a local agent route reaches its CLI through the
	// local agents' executor; every other route goes to the model gateway.
	viaLocal := &localModels{models: models}
	models = viaLocal
	// A Bot whose route's quota ran out goes on with its usage policy's backup route
	// (usage-policy.js llm/stream, prepended: it sees every conversation request).
	r.budgets = newBudgets(r)
	models = budgetModels{r: r, models: models}
	r.loop = agent.New(agent.Config{
		Log:              r.db,
		Routes:           routes{r},
		Models:           models,
		Tools:            r.tools,
		ImageTools:       r.nativeWindowTools,
		BeforeTool:       r.beforeWorkspaceTool,
		Prompts:          prompts{r},
		Files:            files{r},
		Parts:            parts{r},
		Diag:             cfg.Diag,
		Now:              cfg.Now,
		NewID:            cfg.NewID,
		Live:             r.onFrame,
		HeldBackDelay:    cfg.HeldBackDelay,
		Platform:         platformFact(),
		LocalContext:     r.localContext,
		AgentOwnsContext: r.agentOwnsContext,
		LocalAsk: func(ctx context.Context, sessionID, system, prompt string) (string, error) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(r.ctx, cancel)
			defer stop()
			return r.local.exec.Ask(ctx, sessionID, system, prompt)
		},
	})
	r.history = newExecHistory(r)
	r.local = newLocalAgents(r)
	r.terminals = newBotTerminals(r)
	viaLocal.local = r.local
	r.engine = turns.New(turns.Config{
		Log:         r.db,
		Journal:     turns.SettingsJournal{Home: cfg.Home},
		Team:        teamView{r},
		Executor:    routedExecutor{r},
		Models:      models,
		Hooks:       hooks{r: r},
		Diag:        cfg.Diag,
		Notify:      r.onNotice,
		Observe:     r.onEvent,
		Now:         cfg.Now,
		NewID:       cfg.NewID,
		ResumeDelay: cfg.ResumeDelay,
		Home:        cfg.UserHome,
		Store:       durableStore{r},
		ResultsDir:  filepath.Join(cfg.Home.Dir, "handoff-results"),
		CheckOnly:   r.checkIn,

		CheckSessionAttach:   r.checkArchivedAgentSession,
		QueueInsteadOfSteer:  r.automaticAgentRoute,
		PromptMayHaveRun:     r.agentPromptMayHaveRun,
		RetireLegacyFailover: true,
	})
	r.loop.Attach(r.engine)
	r.sched = r.newScheduler()
	r.board = newBoard(r)
	return r, nil
}

// SetTeam gives the runtime the team service that reads its board.
func (r *Runtime) SetTeam(service *team.Service) { r.teamService = service }

// Start runs the engine: it reads what the last run left in the inflight
// document and schedules its recovery, and hands on input the custodian kept.
func (r *Runtime) Start(ctx context.Context) error {
	if err := r.bootstrap(ctx); err != nil {
		return fmt.Errorf("create the first Main Bot: %w", err)
	}
	if err := r.recoverSideChats(ctx); err != nil {
		return err
	}
	if err := r.migrateAgentRouting(ctx); err != nil {
		return fmt.Errorf("prepare Agent routing migration: %w", err)
	}
	if err := r.recoverAgentRoutes(); err != nil {
		return fmt.Errorf("recover Agent routing: %w", err)
	}
	if err := r.engine.Start(ctx); err != nil {
		return err
	}
	r.loop.Start()
	// The board picks up the deliveries a restart left before the scheduler can
	// start new runs on it.
	r.board.start()
	if err := r.sched.Start(ctx); err != nil {
		return err
	}
	// Work a limit held before the stop is looked at again (BotBudget changed).
	r.budgets.changed()
	go r.local.scan()
	r.connectors.start()
	r.telegramIM.start()
	r.goals.start()
	if managed := r.cfg.ComputerService; managed != nil {
		go managed.Run(r.ctx, func(err error) {
			r.warn("godbot: pending Computer Host stop failed: %s", err)
		})
	}
	go func() {
		if err := r.browsers.recoverContainers(r.ctx); err != nil {
			r.warn("godbot: browser container recovery failed: %s", err)
		}
	}()
	go func() {
		// A memory change an interruption left half done is finished first.
		if err := r.memory.lib.Recover(); err != nil {
			r.warn("godbot: memory recovery failed: %s", err)
		}
	}()
	return nil
}

// Close stops every running turn as disposed (recovery picks them up at the next
// start) and stops the feed.
func (r *Runtime) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.mu.Unlock()
	r.telegramIM.close()
	r.sides.close()
	r.goals.close()
	r.rounds.Close()
	r.sched.Close()
	r.board.close()
	r.terminals.dispose()
	r.engine.Close()
	r.changes.close()
	r.browsers.close()
	r.computers.Close()
	r.workbenches.Close()
	// The receipts the last turns metered are written before the store closes.
	r.budgets.close()
	r.local.close()
	r.connectors.close()
	if r.set != nil {
		r.set.Jobs().Close()
	}
	r.cancel()
	r.feed.stop()
}

// ConversationVersion is team.ConversationClock.
func (r *Runtime) ConversationVersion() int64 { return r.conversations.Load() }

// Engine is the turn engine (tests and the e2e driver read its notes).
func (r *Runtime) Engine() *turns.Engine { return r.engine }

// Sessions is the session store.
func (r *Runtime) Sessions() *session.DB { return r.db }

func (r *Runtime) now() int64 { return r.cfg.Now().UnixMilli() }

func (r *Runtime) warn(format string, args ...any) {
	if r.cfg.Diag != nil {
		r.cfg.Diag.Note(turns.Diagnostic{Level: "warn", Source: "godbot", Text: fmt.Sprintf(format, args...)})
	}
}

// saveLocked writes what changed under r.mu and announces the new revision.
func (r *Runtime) saveLocked(ctx context.Context, effects ...func(*store.WriteTx) error) error {
	saved, err := r.st.commit(ctx, r.home, effects...)
	if err != nil {
		return err
	}
	if saved {
		r.announceTeamSaved()
	}
	return nil
}

func (r *Runtime) announceTeamSaved() {
	r.conversations.Add(1)
	r.publish("revision", map[string]any{"revision": r.st.revision})
	if r.board != nil {
		r.board.teamSaved()
	}
}

// replaceTeamFieldLocked commits a field replacement under r.mu. A failed save
// keeps the previous configuration available to running sessions.
func (r *Runtime) replaceTeamFieldLocked(ctx context.Context, field string, value any, effects ...func(*store.WriteTx) error) error {
	st := r.st
	previous, present := st.fields[field]
	wasDirty := st.dirtyFields[field]
	st.fields[field] = value
	st.touch(field)
	if err := r.saveLocked(ctx, effects...); err != nil {
		if present {
			st.fields[field] = previous
		} else {
			delete(st.fields, field)
		}
		if !wasDirty {
			delete(st.dirtyFields, field)
		}
		return err
	}
	return nil
}

// change runs f on the team state and saves it.
func (r *Runtime) change(ctx context.Context, f func(st *teamState) error, effects ...func(*store.WriteTx) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	err := f(r.st)
	if err == nil {
		err = r.saveLocked(ctx, effects...)
	}
	if err != nil {
		// A refused change leaves nothing half-applied in memory.
		reloaded, loadErr := loadState(context.WithoutCancel(ctx), r.home)
		if loadErr != nil {
			return errors.Join(err, fmt.Errorf("reload team after failed change: %w", loadErr))
		}
		r.st = reloaded
	}
	return err
}

// read runs f on the team state.
func (r *Runtime) read(f func(st *teamState)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r.st)
}

// ensureSession creates a session row for a part the team names but no log
// holds yet (a Bot created by a seeded or imported team before its first turn).
func (r *Runtime) ensureSession(ctx context.Context, id string) error {
	var exists int
	if err := r.home.Main.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE id = ?", id).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}
	// Only a part the team names is started here; any other id is no session.
	var live bool
	r.read(func(st *teamState) { _, live = st.idx.places[id] })
	if !live {
		return refusal{"bot/not-found", "Unknown conversation"}
	}
	cwd := r.cwdFor(id)
	err := r.db.Create(ctx, session.Header{ID: id, Cwd: cwd})
	if errors.Is(err, session.ErrExists) {
		return nil
	}
	if err != nil {
		return err
	}
	if cwd != "" {
		_ = os.MkdirAll(cwd, 0o700)
	}
	r.seedPermission(ctx, id, teamView{r}.PermissionPreset(id))
	return nil
}

// presetOf is the permission preset a fresh part of place starts on: its
// group's, else its Bot's, else the default.
func (r *Runtime) presetOf(place agent.Place) string {
	var preset string
	r.read(func(st *teamState) { preset = presetForPlace(st, place) })
	if preset == "" {
		preset = r.defaultPreset()
	}
	return preset
}

func presetForPlace(st *teamState, place agent.Place) string {
	return firstString(st.room(place.RoomID)["permission"], st.bot(place.BotID)["permission"])
}

// seedPermission pins a fresh session's permission facts (dsh
// pinInitialPermission): the preset's permission/preset, sandbox/mode and
// approval/policy events, so the tools read its sandbox from the log.
func (r *Runtime) seedPermission(ctx context.Context, id, preset string) {
	if r.set == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if live, found := r.st.idx.places[id]; found {
		preset = presetForPlace(r.st, live)
		if preset == "" {
			preset = r.defaultPreset()
		}
	}
	appendTo := func(ctx context.Context, drafts ...session.Draft) ([]session.Event, error) {
		return r.db.Append(ctx, id, drafts...)
	}
	presets := r.set.Presets()
	err := presets.Seed(ctx, id, appendTo)
	if _, known := presets.Resolve(preset); err == nil && known == nil {
		err = presets.Set(ctx, id, preset, appendTo)
	}
	if err != nil {
		r.warn("godbot: the permission preset of %s was not recorded: %s", id, err)
	}
}

// applySessionPreset records sandbox and approval changes in the same
// transaction as the Bot or group's new permission.
func (r *Runtime) applySessionPreset(ctx context.Context, tx *store.WriteTx, id, preset string) error {
	if r.set == nil || preset == "" {
		return nil
	}
	return r.db.AppendPermissions(ctx, tx, id, func(events []session.Event) ([]session.Draft, error) {
		return r.set.Presets().PermissionDrafts(events, preset)
	})
}

// registerPart makes a new live part inherit the latest roster preset, even if
// the user's permission changed between preparing the session and publishing it.
func (r *Runtime) registerPart(ctx context.Context, id string, register func(st *teamState) error, effects ...func(*store.WriteTx) error) error {
	if r.set == nil {
		return r.change(ctx, register, effects...)
	}
	fallback := r.defaultPreset()
	var preset string
	effects = append(effects, func(tx *store.WriteTx) error {
		return r.applySessionPreset(ctx, tx, id, preset)
	})
	return r.change(ctx, func(st *teamState) error {
		if err := register(st); err != nil {
			return err
		}
		st.reindex()
		if place, ok := st.idx.places[id]; ok {
			preset = firstString(presetForPlace(st, place), fallback)
			if _, err := r.set.Presets().Resolve(preset); err != nil {
				// Preserve the imported session's settings for an unavailable preset.
				preset = ""
			}
		}
		return nil
	}, effects...)
}

// cwdFor is the folder a team session works in.
func (r *Runtime) cwdFor(id string) string {
	var place agent.Place
	var ok bool
	r.read(func(st *teamState) {
		place, ok = st.idx.places[id]
		if !ok {
			place, ok = st.idx.past[id]
		}
	})
	if ok {
		if dir := r.workDir(place); dir != "" {
			return dir
		}
	}
	return r.cfg.WorkDir
}

// workDir is the folder a place works in.
func (r *Runtime) workDir(place agent.Place) string {
	var dir string
	r.read(func(st *teamState) { dir = r.placeFolder(st, place) })
	return dir
}

func (r *Runtime) placeFolder(st *teamState, place agent.Place) string {
	if place.RoomID != "" {
		room := st.room(place.RoomID)
		if dir := str(room["workDir"]); dir != "" {
			return dir
		}
		if picked, ok := obj(room["memberDirs"])[place.BotID]; place.BotID != "" && ok {
			return firstString(picked, r.workspaceFolder(st))
		}
	}
	return firstString(st.bot(place.BotID)["workDir"], r.workspaceFolder(st))
}
