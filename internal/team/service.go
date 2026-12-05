package team

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const readOnlyReason = "This Godbot workspace is open read-only."

// ReadOnlyReason is why this host cannot write the team yet.
const ReadOnlyReason = readOnlyReason
const apiVersion = 1

type Config struct {
	Context            context.Context
	Version            string
	BuildID            string
	ClientSHA256       string
	Now                func() time.Time
	BrowserViews       bool
	External           ExternalReads
	DisableUpdateCheck bool
	Changes            WorkspaceChanges
	ResolvePath        func(path string) string
	KeyPresent         func(ref string) bool
	Publish            func(event string, value any) error
	// Diagnostics keeps this host's warnings (nil: in memory only); OS is the os fact
	// as Node spells it; IssuesURL is offered in the report (empty: null, as 0.2.71).
	Diagnostics *Diagnostics
	OS          string
	IssuesURL   string
	// Phone is the phone link (nil: phone settings stay read-only).
	Phone PhoneLink
	// TestHooks enables endpoints that exist only for tests (GODBOT_TEST=1).
	TestHooks bool
	// Writer runs the team on a writable host (internal/host). Nil keeps the
	// workspace read-only: every endpoint outside the frozen read set is refused
	// with bot/read-only.
	Writer Writer
}

// Writer is a writable host's side of the team channel: the write endpoints, the
// live fields of work in progress, and the RPC methods only a running team has.
type Writer interface {
	// Write serves one write endpoint. handled false leaves the answer to the read
	// path (the team view after set-main, the providers view after a provider
	// change, the models key after a catalog refresh).
	Write(ctx context.Context, caller Caller, endpoint string, body map[string]any) (reply Reply, handled bool)
	// Live returns the live fields that differ from an idle team's.
	Live() map[string]any
	// RPC serves the methods of a running team; handled false falls back.
	RPC(ctx context.Context, method string, args json.RawMessage) (reply Reply, handled bool)
	// KeyPresent reports a provider credential reference that resolves.
	KeyPresent(ref string) bool
}

// NativeHistory is optional on a Writer: the turns a conversation's local agent
// CLI recorded itself (Claude Code's transcript, Codex's thread/read), which the
// work process of a turn missing from the execution history is read from, as the
// JS host's ExecutionHistory.nativeTurns did.
type NativeHistory interface {
	NativeTurns(ctx context.Context, sessionID string) []NativeTurn
}

// LiveAttempts is optional on a Writer: what a session's model request (or local
// agent turn) under way said so far, which a chat read shows as the step's
// unsaved message (mobile-tool-timeline.js withLiveAttempt).
type LiveAttempts interface {
	LiveAttempt(sessionID string) (LiveAttempt, bool)
}

// LiveAttempt is an attempt under way: its turn and step, when it started, and its
// text and reasoning blocks so far.
type LiveAttempt struct {
	Turn, Step, Time int64
	Content          []map[string]any
}

// RunningTurns is optional on a Writer: the turn a session runs now, which a work
// process read while it runs reports as running (execution-history.js turnRunning).
type RunningTurns interface {
	TurnRunning(sessionID string, turn int64) bool
}

// NativeTurn is one turn a CLI recorded: when it started and its rows (input,
// text and tool, the execution history's shape).
type NativeTurn struct {
	StartedAt time.Time
	Events    []map[string]any
}

// BoardLive is optional on a Writer: what a work item's detail holds only on a
// host that runs the team (work-board.js detailFor with readOnly false): its
// actions, the questions and approvals its execution waits on, whether review is
// blocked. The read path draws the rest from the stored board.
type BoardLive interface {
	BoardDetail(item map[string]any) map[string]any
	// Runs completes a card's runs (board-runs) with their live state: the turn
	// running now, whether a run can be stopped or retried.
	Runs(id string, runs []map[string]any) []map[string]any
	// ActiveRuns is board-discussion's activeRuns: per Bot, the run a comment can
	// join or restart.
	ActiveRuns(id string) map[string]any
}

// writeAnswers are write endpoints whose answer the read path draws once the
// writer changed the team. A read-only host refuses them like any other write.
var writeAnswers = map[string]bool{
	"background-stop": true,
	"add-agent":       true, "agent-session": true, "agent-adopt": true, "agent-archive": true, "agent-rename": true, "remove-agent": true,
	"im-add": true, "im-chat": true, "im-remove": true, "im-retry": true, "im-unpair": true,
	"im-login-start": true, "im-login-wait": true, "im-update": true,
	"set-main": true, "provider-key": true, "provider-add": true, "provider-models-save": true, "provider-remove": true,
	"delete-room": true, "section-delete": true, "section-order": true, "private-release": true,
	"goal-draft": true, "goal-control": true, "task-note": true, "task-cancel": true,
	"computer-set-enabled": true,
	"view-reply":           true, "dismiss-view": true,
	"set-agent-route": true,
}

type Service struct {
	repo           *Repository
	config         Config
	boot           string
	liveRun        string
	liveMu         sync.Mutex
	liveSeq        uint64
	liveDigest     [32]byte
	activityLoaded atomic.Bool
	historyMu      sync.Mutex
	historyLoading bool
	history        *historyView
	stars          starReceipt
	secrets        secretMemory
	notices        noticeRing
	avatarMu       sync.Mutex
}

func NewService(repo *Repository, config Config) *Service {
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Context == nil {
		config.Context = context.Background()
	}
	if config.Diagnostics == nil {
		config.Diagnostics = OpenDiagnostics("")
	}
	s := &Service{repo: repo, config: config, boot: uuid.NewString(), liveRun: uuid.NewString()}
	repo.onError = func(err error) {
		config.Diagnostics.Warn("could not read the Godbot data store: "+err.Error(), "store")
	}
	return s
}

// writable reports a host that runs the team.
func (s *Service) writable() bool { return s.config.Writer != nil }

// readOnlyValue is the readOnly field: why this host cannot change the team, or
// null when it can.
func (s *Service) readOnlyValue() any {
	if s.writable() {
		return nil
	}
	return readOnlyReason
}

// sendRequestID is the channel's check of a send's request id (SEM-REQ-006,
// core/channel.js:919): a well-formed id passes through as the message's rpcId;
// anything else is replaced with a new UUID.
var sendRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,160}$`)

func normalizeSend(body object) {
	if id, ok := body["requestId"].(string); ok && sendRequestID.MatchString(id) {
		return
	}
	body["requestId"] = uuid.NewString()
}

func (s *Service) publishLive() {
	if s.config.Publish != nil {
		_ = s.config.Publish("live", object{})
	}
}

// BootID identifies this lifetime of the HTTP owner and its feed.
func (s *Service) BootID() string { return s.boot }

func (s *Service) FeedHello(ctx context.Context) (FeedCursor, error) {
	cursor := FeedCursor{API: apiVersion, Boot: s.boot, Seq: s.notices.cursor()}
	reply := s.repo.read(ctx, func(v *readView) Reply {
		cursor.Revision = v.revision()
		return Success(nil)
	})
	if !reply.OK {
		return FeedCursor{}, storeError{}
	}
	return cursor, nil
}

type storeError struct{}

func (storeError) Error() string { return "could not read Godbot data store" }

func (s *Service) Call(ctx context.Context, caller Caller, request Request) Reply {
	var body object
	if len(request.Payload) != 0 {
		if err := decodeStored(string(request.Payload), &body); err != nil {
			return Failure("bot/invalid", "A team payload must be an object.")
		}
	}
	if caller != BrowserOwner && strings.HasPrefix(request.Endpoint, "phone-") {
		return Failure("bot/refused", "Phone settings require the profile browser.")
	}
	if caller == RemotePeer && request.Endpoint == "folder-pick" {
		return Failure("bot/refused", "Choosing a folder requires the profile browser.")
	}
	phoneDelegation := caller == PhoneOwner && PhoneDevice(ctx) != "" && s.writable()
	phoneChat := phoneDelegation && request.Endpoint == "chat"
	if !s.writable() || (caller != BrowserOwner && !phoneChat) {
		delete(body, "includeDelegated")
	} else if phoneChat && body != nil {
		// Android chat clients use the owner view without sending the Web opt-in.
		if _, specified := body["includeDelegated"]; !specified {
			body["includeDelegated"] = true
		}
	}
	if caller != BrowserOwner {
		delete(body, "showReasoning")
		delete(body, "backgroundEvents")
	}
	if !caller.IsOwner() {
		if _, changesRoute := body["agentRouting"]; request.Endpoint == "update-bot" && changesRoute {
			return Failure("bot/refused", "Agent routing settings require the profile owner.")
		}
		delete(body, "agentRouting")
		switch request.Endpoint {
		case "set-agent-route":
			return Failure("bot/refused", "Agent routing settings require the profile owner.")
		case "secret-unlock", "secret-encrypt", "secret-decrypt":
			return Failure("bot/refused", "Secret settings require the profile owner.")
		case "bot-goal-get":
			return Failure("bot/refused", "A profile owner must read the Bot goal.")
		case "changes-check", "changes-summary", "changes-diff":
			return Failure("bot/refused", "Workspace change review requires the profile owner.")
		case "bot-skills":
			return Failure("bot/refused", "Bot skill settings require the profile owner.")
		case "board-view", "board-item", "board-runs", "board-artifacts", "board-discussion", "board-comment-file":
			return Failure("bot/refused", "Work board access requires the profile owner.")
		case "chat-tool", "turn-process":
			if str(body["scope"]) == "delegated" {
				return Failure("bot/refused", "Tool details require the profile owner.")
			}
		}
	}
	switch request.Endpoint {
	case "avatar-import", "avatar-delete":
		if !s.writable() {
			return Failure("bot/read-only", readOnlyReason)
		}
		if !caller.IsOwner() {
			return Failure("bot/refused", "Avatar settings require the profile owner.")
		}
		return s.editAvatars(request.Endpoint, body)
	case "phone-set", "phone-pair", "phone-pair-cancel", "phone-remove":
		// Host settings, not team state: the link decides whether it may write them.
		if s.config.Phone == nil {
			return Failure("bot/read-only", readOnlyReason)
		}
		view, fault := s.config.Phone.Endpoint(ctx, request.Endpoint, body)
		if fault != nil {
			return Reply{Error: fault}
		}
		return Success(view)
	case "test-notice":
		// GODBOT_TEST=1 only: a notice as a running turn would record it (P2 and P4
		// produce them), for the phone link's feed and push tests.
		if !s.config.TestHooks || caller != BrowserOwner {
			return Failure("bot/read-only", readOnlyReason)
		}
		if notice := s.Notify(body); notice != nil {
			return Success(notice)
		}
		return Failure("bot/invalid", "Unknown notice kind.")
	}
	if w := s.config.Writer; w != nil {
		if body == nil {
			body = object{}
		}
		if request.Endpoint == "send" {
			normalizeSend(body)
		}
		if reply, handled := w.Write(ctx, caller, request.Endpoint, body); handled {
			return reply
		}
	} else if writeAnswers[request.Endpoint] {
		return Failure("bot/read-only", readOnlyReason)
	}
	return s.configuredRead(ctx, func(v *readView) Reply {
		return s.endpoint(v, caller, request.Endpoint, body, phoneDelegation)
	})
}

func (s *Service) configuredRead(ctx context.Context, read func(*readView) Reply) Reply {
	return s.repo.read(ctx, func(v *readView) Reply {
		v.resolvePath = s.config.ResolvePath
		v.keyPresent = s.keyPresent
		if native, ok := s.config.Writer.(NativeHistory); ok {
			v.nativeTurns = func(sessionID string) []NativeTurn { return native.NativeTurns(ctx, sessionID) }
		}
		if live, ok := s.config.Writer.(BoardLive); ok {
			v.boardLive = live
		}
		if running, ok := s.config.Writer.(RunningTurns); ok {
			v.turnRunning = running.TurnRunning
		}
		if live, ok := s.config.Writer.(LiveAttempts); ok {
			v.liveAttempt = live.LiveAttempt
		}
		return read(v)
	})
}

// keyPresent reports a provider key the catalog's needsKey marks read.
func (s *Service) keyPresent(ref string) bool {
	if s.config.KeyPresent != nil && s.config.KeyPresent(ref) {
		return true
	}
	return s.config.Writer != nil && s.config.Writer.KeyPresent(ref)
}

func (s *Service) RPC(ctx context.Context, method string, args json.RawMessage) Reply {
	method = strings.TrimPrefix(method, "godbot/")
	if method == "dispatch" {
		var body struct {
			Request object `json:"request"`
			Args    struct {
				Request object `json:"request"`
			} `json:"args"`
		}
		if decodeStored(string(args), &body) == nil {
			req := body.Request
			if req == nil {
				req = body.Args.Request
			}
			if str(req["action"]) == "execution.history" {
				if str(req["scope"]) == "inline" && str(req["toolId"]) != "" {
					return s.configuredRead(ctx, func(v *readView) Reply { return v.inlineToolDetail(req, s.writable()) })
				}
				if yes(req["onlyTools"]) && req["toolId"] == nil {
					return s.configuredRead(ctx, func(v *readView) Reply { return v.executionToolLists(req, s.writable()) })
				}
				if _, ok := integer(req["turn"]); ok && str(req["scope"]) == "" {
					return s.configuredRead(ctx, func(v *readView) Reply { return v.numberedExecution(req) })
				}
			}
		}
	}
	if w := s.config.Writer; w != nil {
		if reply, handled := w.RPC(ctx, method, args); handled {
			return reply
		}
	}
	if method == "godbotTeam/call" {
		var request Request
		if err := json.Unmarshal(args, &request); err != nil || request.Endpoint == "" {
			return Failure("bot/invalid", "A team endpoint is required.")
		}
		return s.Call(ctx, BrowserOwner, request)
	}
	switch method {
	case "snapshot":
		return s.repo.read(ctx, s.snapshot)
	case "slashCommands":
		// Imported sessions have no active DSH process providing session commands.
		return Success([]any{})
	case "dispatch", "clusterManage", "machine", "machineHost", "terminalStatus", "terminalOpen", "terminalRead",
		"terminalWrite", "terminalResize", "terminalClose", "claudeReportSession", "claudeStats":
		if s.writable() {
			return Failure("bot/unavailable", "This Godbot host does not run "+method+" yet.")
		}
		return Failure("bot/read-only", readOnlyReason)
	default:
		return Failure("bot/not-found", "Unknown Godbot RPC method.")
	}
}

func (s *Service) endpoint(v *readView, caller Caller, endpoint string, body object, phoneDelegation bool) Reply {
	switch endpoint {
	case "state":
		return Success(s.state(v, body))
	case "hello":
		return Success(s.hello(v, body))
	case "notices":
		return Success(s.noticesSince(body))
	case "chat":
		return chat(v, body, caller.IsOwner())
	case "earlier":
		return earlier(v, body, caller.IsOwner())
	case "room-chat":
		return roomChat(v, body)
	case "board-view", "board-item", "board-runs", "board-artifacts", "board-discussion", "board-comment-file":
		return board(v, endpoint, body)
	case "group-rows", "group-rows-many", "room-progress":
		reader, _ := s.config.Writer.(groupRoundStatusReader)
		return groupRows(v, endpoint, body, reader)
	case "group-search":
		if !s.writable() {
			return Failure("bot/read-only", readOnlyReason)
		}
		return groupSearch(v, body)
	case "bot-deliveries":
		return botDeliveries(v.workspace(), body)
	case "exchange", "exchange-text":
		return exchange(v, endpoint, body)
	case "bot-goal-get":
		return botGoal(v, body)
	case "bot-skills":
		return botSkills(v, str(body["botId"]))
	case "memory-view":
		return s.memory(v, body)
	case "schedules":
		return s.schedules(v)
	case "usage", "usage-summary":
		return s.usage(v, endpoint, body)
	case "changes-check", "changes-summary", "changes-diff":
		return s.changes(v, endpoint, body)
	case "thinking":
		return thinking(v, body)
	case "chat-tool", "turn-process", "turn-restart", "background-output", "run-stats":
		return s.execution(v, endpoint, body, phoneDelegation)
	case "file-text":
		return fileText(v, obj(body["file"]))
	case "file-download":
		return download(v, body)
	case "image":
		return imageRead(v, body)
	case "markdown-image":
		return markdownImage(v, body)
	case "avatar-library":
		return avatarLibrary(v, body)
	case "avatar":
		return avatar(v.workspace(), str(body["botId"]))
	case "models":
		catalog, defaultModel := v.catalog()
		return Success(object{"modelsKey": modelsKey(catalog, defaultModel)})
	case "efforts":
		return efforts(v, str(body["ref"]))
	case "providers", "provider-models", "local-agents", "local-agent-models", "repo-stars",
		"secret-store", "secret-unlock", "update-check", "update-install", "update-settings", "dsh-update-install",
		"diagnostics", "diagnostics-log", "diagnostics-clear", "approval-answer", "computer-system-status",
		"computer-shot", "browser-frame", "browser-wait", "browser-result":
		return s.auxiliary(v, caller, endpoint, body)
	case "computer-set-enabled":
		return Success(computerView(v.workspace()))
	case "set-main", "remove-agent", "delete-room", "section-delete", "section-order", "private-release",
		"goal-draft", "goal-control", "task-note", "task-cancel":
		// Reached only after the writer changed the team: the answer is its view.
		return Success(s.teamView(v))
	case "provider-key", "provider-add", "provider-models-save", "provider-remove":
		return Success(providersView(v, s.writable()))
	default:
		if s.writable() {
			return Failure("bot/unavailable", "This Godbot host does not run "+endpoint+" yet.")
		}
		return Failure("bot/read-only", readOnlyReason)
	}
}

// teamView is core/channel.js view(): the team without the live fields.
func (s *Service) teamView(v *readView) object {
	answer := s.state(v, object{})
	live := s.liveView(v, v.workspace(), s.conversationHistory(v.revision()))
	for field := range live {
		delete(answer, field)
	}
	delete(answer, "liveKey")
	return answer
}

func (s *Service) snapshot(v *readView) Reply {
	v.keyPresent = s.keyPresent
	ws := v.workspace()
	bots := []object{}
	for _, bot := range ws.all("bots") {
		if !s.writable() {
			bots = append(bots, selectKeys(bot, "id", "sessionId", "name", "role", "accountProfileId"))
			continue
		}
		// A running team's members (bot-task-workspace.js botMember): every Bot
		// but a private one, with the part its own chat goes on in.
		if yes(bot["private"]) {
			continue
		}
		member := object{"id": bot["id"], "teamId": firstNonEmpty(str(ws.fields["workspaceId"]), "godbot-workspace"), "name": bot["name"],
			"role": firstNonEmpty(str(bot["role"]), ""), "sessionId": firstNonEmpty(str(bot["sessionId"]), str(bot["id"])),
			"accountProfileId": nil}
		if model := firstNonEmpty(str(bot["model"]), str(bot["appliedModel"])); model != "" {
			member["model"] = model
		}
		if dir := str(bot["workDir"]); dir != "" {
			member["cwd"] = dir
		}
		if profile, ok := bot["accountProfileId"]; ok {
			member["accountProfileId"] = profile
		}
		bots = append(bots, member)
	}
	rooms := projectRooms(v, ws)
	tasks := v.records("tasks")
	messages := v.records("messages")
	teams := v.records("teams")
	main := first(stringsOf(ws.fields["mainBotIds"]))
	models, defaultModel := v.catalog()
	var workspace, teamID any = first(teams), ws.fields["workspaceId"]
	if s.writable() {
		// A running team is the one Bot team (bot-task-workspace.js team): its lead is
		// the first public Main Bot, else the first public Bot.
		lead := any(nil)
		for _, id := range stringsOf(ws.fields["mainBotIds"]) {
			if slices.ContainsFunc(bots, func(b object) bool { return str(b["id"]) == id }) {
				lead = id
				break
			}
		}
		if lead == nil && len(bots) > 0 {
			lead = bots[0]["id"]
		}
		workspace = object{"id": "godbot-workspace", "name": "Bot 团队", "leadId": lead, "stopped": false}
		teamID = "godbot-workspace"
		foreignTeam := func(row object) bool { return row["teamId"] != teamID }
		tasks = slices.DeleteFunc(tasks, foreignTeam)
		messages = slices.DeleteFunc(messages, foreignTeam)
	}
	return Success(object{
		"buildId": s.config.BuildID, "clientSha256": s.config.ClientSHA256, "version": s.config.Version,
		"workspaceRuntime": object{"mode": "standalone", "version": s.config.Version},
		"workspace":        workspace, "teamId": teamID,
		"mainBotId": textOrNil(main), "bots": bots, "rooms": rooms, "tasks": tasks, "messages": messages,
		"dshModels": models, "dshDefault": textOrNil(defaultModel), "readOnly": s.snapshotReadOnly(),
	})
}

// Frozen advertised names are used by existing mobile clients when rendering
// stored history. The read-only reason accompanies the capability negotiation.
var capabilities = []string{
	"state", "state-avatar-refs", "avatar", "chat", "room-chat", "send", "send-images", "feed",
	"feed-room", "notices", "questions", "views", "approvals", "stop-member-work", "memory",
	"memory-edit", "section-context", "bot-failover", "usage-summary", "local-agent-usage",
	"unified-automation", "work-board-v1", "work-board-management-v1", "work-board-discussion-v1",
	"work-board-lifecycle-v1", "stop-chat", "bot-goals", "bot-deliveries", "row-meta", "chat-steps",
	"chat-inline-tools", "delegated-tool-details", "link-feed", "images", "image-preview",
	"file-download", "markdown-image", "file-download-chunks", "write-state", "local-agent-login",
	"member-work", "rpc",
}

func (s *Service) hello(v *readView, body object) object {
	var api any = apiVersion
	if offered, ok := body["api"].([]any); ok {
		api = nil
		for _, n := range offered {
			if i, ok := integer(n); ok && i == apiVersion {
				api = apiVersion
				break
			}
		}
	}
	advertised := capabilities
	if s.writable() {
		advertised = slices.Clone(capabilities)
		for index, capability := range advertised {
			if capability == "bot-failover" {
				advertised[index] = "agent-routing"
			}
		}
	}
	return object{
		"api": api, "apiMin": apiVersion, "apiMax": apiVersion, "boot": s.boot, "seq": s.notices.cursor(),
		"revision": v.revision(), "readOnly": s.readOnlyValue(), "memory": v.memoryEnabled(),
		"plugin": object{"name": "dsh-godbot", "version": s.config.Version}, "capabilities": advertised,
		"feed": "api/godbot/team/feed", "rpc": object{"call": "godbotTeam/call", "feed": "godbotTeam/feed"},
	}
}

// snapshotReadOnly is the snapshot's readOnly: the reason on a read-only host,
// false on one that runs the team (the JS host's bot-task snapshot).
func (s *Service) snapshotReadOnly() any {
	if s.writable() {
		return false
	}
	return readOnlyReason
}

func textOrNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}
