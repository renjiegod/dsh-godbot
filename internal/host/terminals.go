// A Bot's native terminal, adapted from Godbot 0.2.71 src/host/bot-terminals.js,
// terminal-launch.js, team-runtime/terminal-lease.js and terminal-history.js. See
// THIRD_PARTY_NOTICES.

package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/sandbox"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

// The routes whose CLI the owner can take over in a terminal, and the program each
// runs (terminal-launch.js commands).
var terminalCommands = map[string]string{"local-claude-code": "claude", "local-codex-cli": "codex", "local-antigravity": "agy"}

var (
	nativeUUID   = regexp.MustCompile(`^[a-fA-F\d]{8}(?:-[a-fA-F\d]{4}){3}-[a-fA-F\d]{12}$`)
	effortLevels = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true}
	codexEffort  = regexp.MustCompile(`^[a-z][a-z\d_-]{0,63}$`)
	terminalMode = map[string]map[string]string{
		"workspace-write":    {"codex": "workspace-write", "claude": "acceptEdits", "agy": "accept-edits"},
		"danger-full-access": {"codex": "danger-full-access", "claude": "bypassPermissions"},
	}
)

const (
	terminalHistoryMessages   = 80
	terminalHistoryCharacters = 64 * 1024
	terminalMessageCharacters = 16 * 1024
	terminalBusy              = "请先结束当前任务、队列或审批，再接管原生会话。"
	terminalOccupied          = "该 Bot 的原生会话正在终端中使用。"
)

// botTerminals holds the native terminals of the team's Bot chats: one terminal
// per chat, which holds the chat (its lease) while it runs. A chat message that
// arrives meanwhile waits in its turn until the terminal is handed back.
type botTerminals struct {
	r *Runtime

	mu               sync.Mutex
	byChat           map[string]*terminalEntry
	opening          map[string]chan struct{}
	claims           map[string]*terminalClaim // by chat part
	stopping         bool
	updateActivityAt time.Time
}

type terminalClaim struct{ done chan struct{} }

type terminalEntry struct {
	key, id                string
	agent, cwd, nativeID   string
	botID, sessionID       string
	term                   *cli.NativeTerminal
	lease                  *terminalLease
	requestedWork, workRef string
	release                sync.Mutex
	cleanup                func() error
	released               chan struct{}
}

// terminalLease is a chat held by its terminal (terminal-lease.js
// claimTeamTerminal): the native session it resumes and how.
type terminalLease struct {
	part, route, cwd, nativeID string
	model, effort, preset      string
	claim                      *terminalClaim
	sandbox                    *sandbox.Target
	stillCurrent               func() bool
}

func newBotTerminals(r *Runtime) *botTerminals {
	return &botTerminals{r: r, byChat: map[string]*terminalEntry{}, opening: map[string]chan struct{}{}, claims: map[string]*terminalClaim{}}
}

func chatKey(botID, sessionID string) string { return botID + "\x00" + sessionID }

// status is whether a chat's terminal runs now.
func (b *botTerminals) status(botID, sessionID string) object {
	b.mu.Lock()
	entry := b.byChat[chatKey(botID, sessionID)]
	b.mu.Unlock()
	if entry == nil {
		return object{"active": false, "closing": false}
	}
	info := entry.term.Info()
	return object{"active": info.Exit == nil, "closing": info.Closing}
}

// activeChats are the chats whose terminal runs now (bot-terminals.js activeChats).
func (b *botTerminals) activeChats() map[string]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]bool{}
	for _, entry := range b.byChat {
		if !entry.term.Exited() {
			out[entry.sessionID] = true
		}
	}
	return out
}

// holds reports a chat its terminal holds.
func (b *botTerminals) holds(part string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.claims[part] != nil
}

// waitForChat holds a turn of a chat while its terminal holds it; the turn goes on
// once the terminal is handed back (local-agents.js agent/pre-step).
func (b *botTerminals) waitForChat(ctx context.Context, part string) error {
	waited := false
	for {
		b.mu.Lock()
		claim := b.claims[part]
		stopping := b.stopping
		b.mu.Unlock()
		if waited && stopping {
			return refused("Godbot 团队已关闭。")
		}
		if claim == nil {
			return nil
		}
		waited = true
		select {
		case <-claim.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (b *botTerminals) reserve(part string) (*terminalClaim, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopping || b.claims[part] != nil {
		return nil, refused(terminalOccupied)
	}
	claim := &terminalClaim{done: make(chan struct{})}
	b.claims[part] = claim
	return claim, nil
}

func (b *botTerminals) releaseClaim(part string, claim *terminalClaim) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.claims[part] == claim {
		delete(b.claims, part)
		if b.r != nil {
			b.updateActivityAt = b.r.cfg.Now()
		}
		close(claim.done)
	}
}

// --- taking a chat over ------------------------------------------------------------

type terminalOwner struct {
	route, nativeID, cwd   string
	model, effort          string
	sandboxKind, sandboxID string
	sandboxBinding         sandbox.Binding
}

// owner checks that the chat is a writable Bot's own current chat on a CLI with a
// native session of its own (claimTeamTerminal checkOwner).
func (b *botTerminals) owner(botID, part string) (terminalOwner, error) {
	var out terminalOwner
	var err error
	b.r.read(func(st *teamState) {
		bot := st.bot(botID)
		owner := st.idx.owners[part]
		if bot == nil || currentPart(bot) != part || owner.BotID != botID || owner.Kind != turns.PrivateChat {
			err = refused("请选择当前可写的 Bot 私聊。")
			return
		}
		if routingConfigOf(bot).Mode == "auto" {
			err = refused("Native terminal takeover requires a fixed Agent route.")
			return
		}
		ref := firstString(bot["model"], bot["appliedModel"])
		route, model := splitRef(ref)
		sessions := obj(obj(st.fields["localAgents"])["sessions"])
		record := obj(sessions[part])
		terminalRoute := route
		if sandboxBound(bot) || sandboxBound(record) {
			kind, id, tag := sandbox.RouteInfo(route)
			binding := sandboxBindingOf(bot["sandboxBinding"])
			if kind != "antigravity" || id != str(bot["accountProfileId"]) || id != str(record["accountProfileId"]) ||
				kind != str(bot["sandboxKind"]) || binding != sandboxBindingOf(record["sandboxBinding"]) ||
				(tag != "" && tag != binding.Tag()) {
				err = refused("The terminal requires the current sandbox account and workspace binding")
				return
			}
			out.sandboxKind, out.sandboxID, out.sandboxBinding = kind, id, binding
			terminalRoute = sandbox.BaseRoute(kind)
		}
		if terminalCommands[terminalRoute] == "" || (record != nil && str(record["route"]) != route) {
			err = refused("Bot 的原生 Agent 已切换，无法接管此会话。")
			return
		}
		id := str(record["cliSessionId"])
		if record == nil || !nativeUUID.MatchString(id) || !filepath.IsAbs(str(record["cwd"])) {
			err = refused("该 Bot 尚未建立原生会话，请先在聊天中发送一条消息。")
			return
		}
		for key, raw := range sessions {
			if other := obj(raw); key != part && str(other["cliSessionId"]) == id && str(other["route"]) == route {
				err = refused("该原生会话同时绑定了其他聊天，无法独占接管。")
				return
			}
		}
		out.route, out.nativeID, out.cwd, out.model, out.effort = terminalRoute, id, str(record["cwd"]), model, str(bot["effort"])
	})
	return out, err
}

func (b *botTerminals) preset(part string) (string, error) {
	preset := teamView{b.r}.PermissionPreset(part)
	if preset == "read-only" {
		return "", refused("此 Bot 使用宿主强制的只读工作区。")
	}
	if preset != "workspace-write" && preset != "danger-full-access" {
		return "", refused("交互终端无法维持此会话的权限设置。")
	}
	return preset, nil
}

// idle checks that nothing runs or waits in the chat: no turn, queued input,
// approval, question or switch, and no turn of the CLI's own.
func (b *botTerminals) idle(ctx context.Context, part string) error {
	r := b.r
	if _, running := r.engine.Turn(part); running {
		return refused(terminalBusy)
	}
	if nextStep, nextTurn, err := r.engine.Pending(ctx, part); err != nil || len(nextStep) > 0 || len(nextTurn) > 0 {
		return refused(terminalBusy)
	}
	for _, raw := range r.approvalsView() {
		if str(obj(raw)["sessionId"]) == part {
			return refused(terminalBusy)
		}
	}
	busy := false
	r.read(func(st *teamState) {
		busy = obj(st.fields["questions"])[part] != nil || obj(st.fields["switching"])[part] != nil
	})
	runner := r.local.exec.Runner()
	if busy || runner.BackgroundTurn(part) || runner.NativeBusy(part) {
		return refused(terminalBusy)
	}
	return nil
}

func realDir(dir string) (string, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return "", errors.New("not absolute")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(real); err != nil || !info.IsDir() {
		return "", errors.New("not a folder")
	}
	return real, nil
}

// claim takes a chat over for its terminal: the chat must be idle, its folder the
// native session's, its CLI process closed (the session stays for the terminal to
// resume); the chat's next turn waits until the terminal is handed back.
func (b *botTerminals) claim(ctx context.Context, botID, part string) (*terminalLease, error) {
	claim, err := b.reserve(part)
	if err != nil {
		return nil, err
	}
	lease, err := b.take(ctx, botID, part, claim)
	if err != nil {
		b.releaseClaim(part, claim)
		return nil, err
	}
	return lease, nil
}

func (b *botTerminals) take(ctx context.Context, botID, part string, claim *terminalClaim) (*terminalLease, error) {
	r := b.r
	owner, err := b.owner(botID, part)
	if err != nil {
		return nil, err
	}
	if _, err := b.preset(part); err != nil {
		return nil, err
	}
	if err := b.idle(ctx, part); err != nil {
		return nil, err
	}
	selected, err1 := realDir(r.cwdFor(part))
	bound, err2 := realDir(owner.cwd)
	if err1 != nil || err2 != nil || selected != bound {
		return nil, refused("Bot 当前工作目录与原生会话不一致。")
	}
	runner := r.local.exec.Runner()
	if runner.Live(part) {
		if err := runner.CloseVerified(ctx, part, cli.TextSessionClosed); err != nil {
			return nil, refused("Could not confirm the sandbox chat released its native session")
		}
		if r.cfg.Diag != nil {
			r.cfg.Diag.Note(turns.Diagnostic{Level: "info", Source: "local-agent", SessionID: part,
				Text: "The native session's CLI process closed for the owner's terminal (terminal-handoff)", Cause: "terminal-handoff"})
		}
	}
	latest, err := b.owner(botID, part)
	if err != nil || latest != owner {
		return nil, refused(terminalBusy)
	}
	preset, err := b.preset(part)
	if err != nil {
		return nil, err
	}
	if err := r.change(ctx, func(st *teamState) error {
		record := obj(obj(obj(st.fields["localAgents"])["sessions"])[part])
		if record == nil || str(record["cliSessionId"]) != owner.nativeID {
			return refused(terminalBusy)
		}
		record["terminalSessionId"] = owner.nativeID
		st.touch("localAgents")
		return nil
	}); err != nil {
		return nil, err
	}
	if err := b.idle(ctx, part); err != nil {
		return nil, err
	}
	lease := &terminalLease{part: part, route: owner.route, cwd: bound, nativeID: owner.nativeID, model: owner.model,
		effort: owner.effort, preset: preset, claim: claim}
	if owner.sandboxID != "" {
		target, err := b.sandboxTarget(ctx, owner)
		if err != nil {
			return nil, err
		}
		lease.sandbox = target
	}
	lease.stillCurrent = func() bool {
		now, err := b.owner(botID, part)
		if err != nil || now != owner {
			return false
		}
		if p, err := b.preset(part); err != nil || p != preset {
			return false
		}
		dir, err := realDir(r.cwdFor(part))
		if err != nil || dir != bound {
			return false
		}
		if lease.sandbox != nil {
			_, err := b.sandboxTarget(r.ctx, owner)
			return err == nil
		}
		return true
	}
	return lease, nil
}

func (b *botTerminals) sandboxTarget(ctx context.Context, owner terminalOwner) (*sandbox.Target, error) {
	enabled, err := b.r.local.sandboxSettings(ctx)
	if err != nil || !enabled {
		return nil, refused("Sandbox accounts are disabled")
	}
	account, err := sandbox.Read(owner.sandboxID)
	if err != nil {
		return nil, refused("The sandbox account is unavailable")
	}
	pin, err := account.Select(owner.sandboxKind, owner.cwd)
	if err != nil || pin.Binding != owner.sandboxBinding {
		return nil, refused("The sandbox workspace binding changed")
	}
	return &sandbox.Target{Account: account, Kind: owner.sandboxKind, Binding: pin.Binding, Lima: b.r.limaScope()}, nil
}

// launch is how the terminal starts the Bot's CLI on its native session
// (terminal-launch.js buildTerminalLaunch): resumed, with the Bot's model,
// effort and the permission mode its preset stands for.
func (b *botTerminals) launch(lease *terminalLease) (path string, args []string, env []string, err error) {
	args, err = terminalArgsFor(lease)
	if err != nil {
		return "", nil, nil, err
	}
	command := terminalCommands[lease.route]
	def, ok := cli.Lookup(lease.route, nil)
	if !ok {
		return "", nil, nil, refused("当前 Agent 不支持原生终端。")
	}
	for _, name := range append([]string{def.Command}, def.Commands...) {
		if path = cli.FindExecutable(name); path != "" {
			break
		}
	}
	if path == "" || strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)) != command {
		return "", nil, nil, refused("本机未找到 " + command + " CLI。")
	}
	extra := map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"}
	for key, value := range b.r.local.launch().Env {
		extra[key] = value
	}
	env, err = cli.Environment(def.Kind, def.Env, extra, nil)
	if err != nil {
		return "", nil, nil, err
	}
	return path, args, env, nil
}

// terminalArgsFor is the CLI's arguments for the terminal: the native session
// resumed, its model and effort, and the mode its preset stands for.
func terminalArgsFor(lease *terminalLease) (args []string, err error) {
	command := terminalCommands[lease.route]
	if command == "" {
		return nil, refused("当前 Agent 不支持原生终端。")
	}
	if lease.nativeID != "" && !nativeUUID.MatchString(lease.nativeID) {
		return nil, refused("恢复原生会话需要该 Bot 绑定的完整会话 UUID。")
	}
	if lease.nativeID != "" {
		switch command {
		case "codex":
			args = append(args, "resume", lease.nativeID)
		case "agy":
			args = append(args, "--conversation", lease.nativeID)
		default:
			args = append(args, "--resume", lease.nativeID)
		}
	}
	// A shared Codex daemon may keep the thread's writer after its TUI exits.
	if command == "codex" {
		args = append(args, "--no-daemon")
	}
	option := func(value string) (string, error) {
		if value == "" || value == "default" {
			return "", nil
		}
		if strings.TrimSpace(value) != value || strings.HasPrefix(value, "-") || len(value) > 256 || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return "", refused("Invalid native terminal option")
		}
		return value, nil
	}
	model, err := option(lease.model)
	if err != nil {
		return nil, err
	}
	effort, err := option(lease.effort)
	if err != nil {
		return nil, err
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		if (command == "codex" && !codexEffort.MatchString(effort)) || (command != "codex" && !effortLevels[effort]) {
			return nil, refused("该 CLI 不支持此推理强度。")
		}
		if command == "codex" {
			args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(effort))
		} else {
			args = append(args, "--effort", effort)
		}
	}
	if mode := terminalMode[lease.preset][command]; mode != "" {
		full := lease.preset == "danger-full-access"
		switch command {
		case "codex":
			approval := "on-request"
			if full {
				approval = "never"
			}
			args = append(args, "--sandbox", mode, "--ask-for-approval", approval)
		case "claude":
			args = append(args, "--permission-mode", mode)
		default:
			args = append(args, "--mode", mode)
		}
	}
	return args, nil
}

// --- the terminals ------------------------------------------------------------------

type terminalRequest struct {
	TerminalID string  `json:"terminalId"`
	BotID      string  `json:"botId"`
	SessionID  string  `json:"sessionId"`
	MemberID   any     `json:"memberId"`
	Agent      string  `json:"agent"`
	WorkItemID string  `json:"workItemId"`
	Restart    bool    `json:"restart"`
	Cols       *int    `json:"cols"`
	Rows       *int    `json:"rows"`
	Cursor     *int    `json:"cursor"`
	WaitMs     *int    `json:"waitMs"`
	Data       *string `json:"data"`
}

// open opens the chat's terminal, or the one it has (bot-terminals.js open).
func (b *botTerminals) open(ctx context.Context, req terminalRequest) (object, error) {
	if req.MemberID != nil || req.BotID == "" || req.SessionID == "" {
		return nil, refused("请选择当前 Bot 的私聊。")
	}
	key := chatKey(req.BotID, req.SessionID)
	for {
		b.mu.Lock()
		if b.stopping {
			b.mu.Unlock()
			return nil, refused("请选择当前 Bot 的私聊。")
		}
		wait := b.opening[key]
		if wait == nil {
			done := make(chan struct{})
			b.opening[key] = done
			b.mu.Unlock()
			defer func() {
				b.mu.Lock()
				delete(b.opening, key)
				b.updateActivityAt = b.r.cfg.Now()
				b.mu.Unlock()
				close(done)
			}()
			break
		}
		b.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	b.mu.Lock()
	previous := b.byChat[key]
	b.mu.Unlock()
	if previous != nil && !previous.lease.stillCurrent() && !previous.term.Exited() {
		b.close(previous.id)
		previous = nil
	}
	if previous != nil {
		info := previous.term.Info()
		reattach := !req.Restart || req.TerminalID != previous.id
		if reattach {
			if info.Closing {
				return nil, refused("终端正在交还控制权。")
			}
			current := firstString(previous.workRef, previous.requestedWork)
			if req.WorkItemID != "" && current != req.WorkItemID {
				return nil, refused("请先交还当前终端，再打开指定工作项。")
			}
			view := previous.view(info, true)
			view["stale"] = req.Agent != previous.agent
			return view, nil
		}
		if info.Exit == nil {
			return nil, refused("请先交还正在运行的终端。")
		}
		b.close(previous.id)
	} else if req.Restart && req.TerminalID != "" {
		return nil, refused("终端已关闭，请重新打开当前聊天的终端。")
	}
	cols, rows := 80, 24
	if req.Cols != nil {
		cols = *req.Cols
	}
	if req.Rows != nil {
		rows = *req.Rows
	}
	if cols < 1 || cols > 500 || rows < 1 || rows > 250 {
		return nil, refused("Invalid terminal dimensions")
	}
	if req.WorkItemID != "" {
		if err := b.r.board.terminalWork(req.WorkItemID, req.BotID, req.SessionID); err != nil {
			return nil, err
		}
	}
	lease, err := b.claim(ctx, req.BotID, req.SessionID)
	if err != nil {
		return nil, err
	}
	if req.Agent != lease.route {
		b.releaseClaim(lease.part, lease.claim)
		return nil, refused("Bot 的运行引擎已改变，请重新打开终端。")
	}
	var path, dir string
	var args, env []string
	var cleanup func() error
	var abort func() error
	dir = lease.cwd
	if lease.sandbox != nil {
		nativeArgs, planErr := terminalArgsFor(lease)
		if planErr != nil {
			b.releaseClaim(lease.part, lease.claim)
			return nil, planErr
		}
		cmd, stop, planErr := lease.sandbox.Terminal(ctx, nativeArgs)
		if planErr != nil || !lease.stillCurrent() {
			if stop != nil {
				if err := stop(false); err != nil {
					b.r.warn("could not release the sandbox terminal lease")
				}
			}
			b.releaseClaim(lease.part, lease.claim)
			return nil, refused("The sandbox terminal binding could not be verified")
		}
		path, args, env, dir = cmd.Path, cmd.Args[1:], cmd.Env, cmd.Dir
		cleanup = func() error { return stop(true) }
		abort = func() error { return stop(false) }
	} else {
		path, args, env, err = b.launch(lease)
		if err != nil {
			b.releaseClaim(lease.part, lease.claim)
			return nil, err
		}
	}
	entry := &terminalEntry{key: key, id: uuid.NewString(), agent: lease.route, cwd: lease.cwd, nativeID: lease.nativeID,
		botID: req.BotID, sessionID: req.SessionID, lease: lease, requestedWork: req.WorkItemID, cleanup: cleanup, released: make(chan struct{})}
	trust := ""
	if lease.route == "local-claude-code" {
		trust = lease.cwd
	}
	term, err := cli.StartNativeTerminal(cli.NativeTerminalOptions{Path: path, Args: args, Dir: dir, Env: env,
		Cols: cols, Rows: rows, TrustFolder: trust, OnExit: func() { go b.release(entry) }})
	if err != nil {
		if abort != nil {
			if err := abort(); err != nil {
				b.r.warn("could not release the sandbox terminal lease")
			}
		}
		b.releaseClaim(lease.part, lease.claim)
		return nil, refused("原生终端无法启动：" + err.Error())
	}
	entry.term = term
	b.mu.Lock()
	stopping := b.stopping
	if !stopping {
		b.byChat[key] = entry
	}
	b.mu.Unlock()
	if stopping {
		term.Close()
		b.release(entry)
		return nil, refused("Godbot 正在关闭。")
	}
	b.r.liveChanged()
	return entry.view(term.Info(), false), nil
}

func (e *terminalEntry) view(info cli.TerminalInfo, reused bool) object {
	out := object{"terminalId": e.id, "cols": info.Cols, "rows": info.Rows, "cursor": info.Cursor, "exit": info.Exit,
		"closing": info.Closing, "agent": e.agent, "cwd": e.cwd, "nativeId": e.nativeID, "reused": reused}
	if e.lease.sandbox != nil {
		out["accountProfileId"], out["guestCwd"] = e.lease.sandbox.Account.ID, e.lease.sandbox.Binding.GuestCwd
	}
	if work := firstString(e.workRef, e.requestedWork); work != "" {
		out["workItemId"] = work
	}
	return out
}

func (b *botTerminals) entry(id string) *terminalEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, entry := range b.byChat {
		if entry.id == id {
			return entry
		}
	}
	return nil
}

// write types into a terminal. The first input of a terminal opened for a work
// item starts that item there.
func (b *botTerminals) write(id, data string) (any, error) {
	entry := b.entry(id)
	if entry == nil {
		return nil, refused("Terminal session does not exist")
	}
	if entry.requestedWork != "" && entry.workRef == "" && !entry.term.Exited() && len(data) <= 256*1024 &&
		strings.ContainsFunc(data, func(r rune) bool { return r > 0x20 }) && !cli.DeviceReply(data) {
		ref, err := b.r.board.startTerminal(entry.id, entry.nativeID, entry.sessionID, entry.botID, entry.requestedWork)
		if err != nil {
			return nil, err
		}
		if ref != nil {
			entry.workRef = str(ref["workItemId"])
		}
	}
	if err := entry.term.Write(data); err != nil {
		return nil, refused(err.Error())
	}
	if entry.workRef != "" {
		return object{"written": true, "workItemId": entry.workRef}, nil
	}
	return true, nil
}

func (b *botTerminals) read(ctx context.Context, id string, cursor, waitMs int) (any, error) {
	entry := b.entry(id)
	if entry == nil {
		return nil, refused("Terminal session does not exist")
	}
	if cursor < 0 || waitMs < 0 {
		return nil, refused("Invalid terminal output cursor")
	}
	read, err := entry.term.Read(ctx, id, cursor, time.Duration(waitMs)*time.Millisecond)
	if err != nil {
		return nil, err
	}
	return read, nil
}

func (b *botTerminals) resize(id string, cols, rows int) error {
	entry := b.entry(id)
	if entry == nil {
		return refused("Terminal session does not exist")
	}
	if err := entry.term.Resize(cols, rows); err != nil {
		return refused(err.Error())
	}
	return nil
}

// release hands a chat back once its terminal ended: a work item it ran waits for
// the Bot's report, and the chat's waiting turn goes on.
func (b *botTerminals) release(entry *terminalEntry) bool {
	entry.release.Lock()
	defer entry.release.Unlock()
	select {
	case <-entry.released:
		return true
	default:
	}
	if entry.cleanup != nil {
		if err := entry.cleanup(); err != nil {
			b.r.warn("could not confirm sandbox terminal cleanup")
			return false
		}
	}
	if entry.workRef != "" {
		b.r.board.endTerminal(entry.id)
	}
	b.releaseClaim(entry.lease.part, entry.lease.claim)
	close(entry.released)
	b.r.liveChanged()
	return true
}

func (b *botTerminals) closeSandboxPart(part string) bool {
	var terminalID string
	b.mu.Lock()
	for _, entry := range b.byChat {
		if entry.sessionID == part && entry.lease.sandbox != nil {
			terminalID = entry.id
			break
		}
	}
	b.mu.Unlock()
	return terminalID == "" || b.close(terminalID)
}

// close ends a terminal and hands its chat back.
func (b *botTerminals) close(id string) bool {
	entry := b.entry(id)
	if entry == nil {
		return true
	}
	entry.term.Close()
	if !b.release(entry) {
		return false
	}
	b.mu.Lock()
	if b.byChat[entry.key] == entry {
		delete(b.byChat, entry.key)
	}
	b.mu.Unlock()
	return true
}

func (b *botTerminals) closeSession(sessionID string) {
	b.mu.Lock()
	var ids []string
	for _, entry := range b.byChat {
		if entry.sessionID == sessionID {
			ids = append(ids, entry.id)
		}
	}
	b.mu.Unlock()
	for _, id := range ids {
		b.close(id)
	}
}

// dispose ends every terminal as the host stops.
func (b *botTerminals) dispose() {
	b.mu.Lock()
	b.stopping = true
	ids := make([]string, 0, len(b.byChat))
	for _, entry := range b.byChat {
		ids = append(ids, entry.id)
	}
	b.mu.Unlock()
	for _, id := range ids {
		b.close(id)
	}
	b.mu.Lock()
	for part, claim := range b.claims {
		delete(b.claims, part)
		close(claim.done)
	}
	b.mu.Unlock()
}

// history is what the chat's native session said, for the terminal's
// conversation view (terminal-history.js boundTerminalHistory): the CLI's own
// record where it keeps one, else the Bot chat's lines.
func (b *botTerminals) history(ctx context.Context, id string) (object, error) {
	entry := b.entry(id)
	active := func() bool {
		if entry == nil {
			return false
		}
		b.mu.Lock()
		current := b.byChat[entry.key] == entry && !b.stopping
		b.mu.Unlock()
		info := entry.term.Info()
		return current && info.Exit == nil && !info.Closing && entry.lease.stillCurrent()
	}
	if !active() {
		return nil, refused("请先打开当前 Bot 的原生会话。")
	}
	messages := []any{}
	remaining := terminalHistoryCharacters
	add := func(id, role, text string) bool {
		if strings.TrimSpace(text) == "" {
			return false
		}
		if b.r.cfg.Diag != nil {
			text = b.r.cfg.Diag.Clean(text)
		}
		size := min(remaining, terminalMessageCharacters)
		if units := []rune(text); len(units) > size {
			text = string(units[:size-1]) + "…"
		}
		messages = append(messages, object{"id": id, "role": role, "text": text})
		remaining -= len([]rune(text))
		return remaining <= 0 || len(messages) == terminalHistoryMessages
	}
	source := "bot"
	if entry.agent == "local-claude-code" || entry.agent == "local-codex-cli" {
		turns := b.r.NativeTurns(ctx, entry.sessionID)
	native:
		for t := len(turns) - 1; t >= 0; t-- {
			events := turns[t].Events
			for i := len(events) - 1; i >= 0; i-- {
				kind := str(events[i]["type"])
				if kind != "input" && kind != "text" {
					continue
				}
				role := "assistant"
				if kind == "input" {
					role = "user"
				}
				if add(strconv.Itoa(t)+"/"+strconv.Itoa(i), role, str(events[i]["text"])) {
					break native
				}
			}
		}
		if len(messages) > 0 {
			source = "native"
		}
	}
	if source == "bot" {
		events, err := b.r.db.Read(ctx, entry.sessionID, 0)
		if err != nil {
			return nil, refused("暂时无法读取此 Bot 的对话记录。")
		}
		for i := len(events) - 1; i >= 0; i-- {
			event := events[i]
			if event.Type != "user/message" && event.Type != "assistant/message" {
				continue
			}
			var data struct {
				Content []map[string]any `json:"content"`
				Source  struct {
					Kind string `json:"kind"`
				} `json:"source"`
				Message struct {
					Content []map[string]any `json:"content"`
					Source  struct {
						Kind string `json:"kind"`
					} `json:"source"`
				} `json:"message"`
			}
			if json.Unmarshal(event.Data, &data) != nil {
				continue
			}
			content := data.Content
			if len(content) == 0 {
				content = data.Message.Content
			}
			role := "assistant"
			if event.Type == "user/message" {
				kind := firstString(data.Source.Kind, data.Message.Source.Kind)
				if kind != "" && kind != "user" {
					continue
				}
				role = "user"
			}
			if add(strconv.FormatInt(event.Seq, 10), role, textBlocks(content)) {
				break
			}
		}
	}
	if !active() {
		return nil, refused("原生会话已交还或关闭。")
	}
	for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
		messages[i], messages[j] = messages[j], messages[i]
	}
	return object{"source": source, "messages": messages}, nil
}

// --- the RPC methods -------------------------------------------------------------------

// terminalArgs reads a terminal method's request: {request} from a script, the
// shared client's {args: {request}}.
func terminalArgs(args json.RawMessage) (terminalRequest, error) {
	var body struct {
		Request *terminalRequest `json:"request"`
		Args    struct {
			Request *terminalRequest `json:"request"`
		} `json:"args"`
	}
	if err := json.Unmarshal(args, &body); err != nil {
		return terminalRequest{}, invalid("A terminal request is required.")
	}
	if body.Request != nil {
		return *body.Request, nil
	}
	if body.Args.Request != nil {
		return *body.Args.Request, nil
	}
	return terminalRequest{}, nil
}

// terminalRPC serves the native terminal methods (dsh-remote.js terminalStatus …
// terminalClose).
func (r *Runtime) terminalRPC(ctx context.Context, method string, args json.RawMessage) team.Reply {
	req, err := terminalArgs(args)
	if err != nil {
		return reply(nil, err)
	}
	b := r.terminals
	switch method {
	case "terminalStatus":
		return team.Success(b.status(req.BotID, req.SessionID))
	case "terminalOpen":
		return reply(b.open(ctx, req))
	case "terminalRead":
		cursor, wait := 0, 0
		if req.Cursor != nil {
			cursor = *req.Cursor
		}
		if req.WaitMs != nil {
			wait = *req.WaitMs
		}
		return reply(b.read(ctx, req.TerminalID, cursor, wait))
	case "terminalWrite":
		if req.Data == nil {
			return reply(nil, refused("Invalid terminal input"))
		}
		return reply(b.write(req.TerminalID, *req.Data))
	case "terminalResize":
		if req.Cols == nil || req.Rows == nil {
			return reply(nil, refused("Invalid terminal dimensions"))
		}
		return reply(true, b.resize(req.TerminalID, *req.Cols, *req.Rows))
	default:
		return team.Success(b.close(req.TerminalID))
	}
}
