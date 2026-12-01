package team

import (
	"context"
	"encoding/json"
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

func (s *Service) publishLive() {
	if s.config.Publish != nil {
		_ = s.config.Publish("live", object{})
	}
}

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
	if !caller.IsOwner() {
		switch request.Endpoint {
		case "bot-goal-get":
			return Failure("bot/refused", "A profile owner must read the Bot goal.")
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
	return s.repo.read(ctx, func(v *readView) Reply {
		v.resolvePath = s.config.ResolvePath
		v.keyPresent = s.config.KeyPresent
		return s.endpoint(v, caller, request.Endpoint, body)
	})
}

func (s *Service) RPC(ctx context.Context, method string, args json.RawMessage) Reply {
	method = strings.TrimPrefix(method, "godbot/")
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
	case "dispatch", "machine", "machineHost", "terminalStatus", "terminalOpen", "terminalRead",
		"terminalWrite", "terminalResize", "terminalClose", "claudeReportSession", "claudeStats":
		return Failure("bot/read-only", readOnlyReason)
	default:
		return Failure("bot/not-found", "Unknown Godbot RPC method.")
	}
}

func (s *Service) endpoint(v *readView, caller Caller, endpoint string, body object) Reply {
	switch endpoint {
	case "state":
		return Success(s.state(v, body))
	case "hello":
		return Success(s.hello(v, body))
	case "notices":
		return Success(s.noticesSince(body))
	case "chat":
		return chat(v, body)
	case "earlier":
		return earlier(v, body)
	case "room-chat":
		return roomChat(v, body)
	case "board-view", "board-item", "board-runs", "board-artifacts", "board-discussion", "board-comment-file":
		return board(v, endpoint, body)
	case "group-rows", "group-rows-many", "room-progress":
		return groupRows(v, endpoint, body)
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
		return s.execution(v, endpoint, body)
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
	default:
		return Failure("bot/read-only", readOnlyReason)
	}
}

func (s *Service) snapshot(v *readView) Reply {
	v.keyPresent = s.config.KeyPresent
	ws := v.workspace()
	bots := []object{}
	for _, bot := range ws.all("bots") {
		bots = append(bots, selectKeys(bot, "id", "sessionId", "name", "role", "accountProfileId"))
	}
	rooms := projectRooms(v, ws)
	tasks := v.records("tasks")
	teams := v.records("teams")
	main := first(stringsOf(ws.fields["mainBotIds"]))
	models, defaultModel := v.catalog()
	return Success(object{
		"buildId": s.config.BuildID, "clientSha256": s.config.ClientSHA256, "version": s.config.Version,
		"workspaceRuntime": object{"mode": "standalone", "version": s.config.Version},
		"workspace":        first(teams), "teamId": ws.fields["workspaceId"],
		"mainBotId": textOrNil(main), "bots": bots, "rooms": rooms, "tasks": tasks, "messages": v.records("messages"),
		"dshModels": models, "dshDefault": textOrNil(defaultModel), "readOnly": readOnlyReason,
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
	return object{
		"api": api, "apiMin": apiVersion, "apiMax": apiVersion, "boot": s.boot, "seq": s.notices.cursor(),
		"revision": v.revision(), "readOnly": readOnlyReason, "memory": v.memoryEnabled(),
		"plugin": object{"name": "dsh-godbot", "version": s.config.Version}, "capabilities": capabilities,
		"feed": "api/godbot/team/feed", "rpc": object{"call": "godbotTeam/call", "feed": "godbotTeam/feed"},
	}
}

func textOrNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}
