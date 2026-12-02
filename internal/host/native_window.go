package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/computer"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/tools"
	"github.com/renjiegod/godbot/internal/turns"
)

const nativeWindowToolName = "godbot_observe_local_window"
const nativeWindowOwnerID = "godbot-native-window-owner"
const nativeWindowHoldNote = "The user is operating the computer."
const nativeWindowBusy = "The local Mac companion is busy. Try again from a new owner message."

type botWindowObserver interface {
	BotWindowObservationConfigured() bool
	CheckBotWindowObservation(context.Context) error
	ObserveBotWindow(context.Context, computer.BotWindowObservationRequest) (computer.BotWindowObservationResult, error)
}

type nativeWindowPolicy struct {
	global uint64
	bots   map[string]uint64
	holds  map[string]string
}

func (p *nativeWindowPolicy) revoke(botID string) {
	if botID == "" {
		p.global++
		return
	}
	if p.bots == nil {
		p.bots = map[string]uint64{}
	}
	p.bots[botID]++
}

type nativeWindowPermit struct {
	botID       string
	global, bot uint64
}

func (r *Runtime) nativeWindowObserver() botWindowObserver {
	observer, _ := r.cfg.ComputerService.(botWindowObserver)
	if observer == nil || !observer.BotWindowObservationConfigured() {
		return nil
	}
	return observer
}

func nativeWindowOwner(ctx context.Context, caller team.Caller) bool {
	return caller == team.BrowserOwner || caller == team.PhoneOwner && team.PhoneDevice(ctx) != ""
}

func nativeWindowOwnerInput(inputs []turns.Message) bool {
	for _, input := range inputs {
		var source turns.Source
		var principal object
		if json.Unmarshal(input.Source, &source) != nil || source.Kind != turns.KindUser ||
			json.Unmarshal(source.Principal, &principal) != nil || str(principal["userId"]) != nativeWindowOwnerID {
			return false
		}
	}
	return len(inputs) != 0
}

// The built-in model loop can return an image to its current tool call. This
// tool does not appear in the external agents' MCP catalog.
func (r *Runtime) nativeWindowTools(step *turns.Step) []agent.Tool {
	permit := r.nativeWindowPermit(step.SessionID)
	if permit.botID == "" || r.nativeWindowObserver() == nil || !nativeWindowOwnerInput(step.Messages) {
		return nil
	}
	gateway := r.models.snapshot()
	var claimed atomic.Bool
	return []agent.Tool{agent.ToolFunc{Schema: llm.ToolSchema{
		Name:        nativeWindowToolName,
		Description: "Ask the owner to pick one local Mac window and share one frame in this conversation. The owner separately approves in the local app.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}, Run: func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
		if call.SessionID != step.SessionID || call.Turn != step.Turn || call.Step != step.Number {
			return agent.ToolResult{}, refused("Local window observation requires the original owner message.")
		}
		if !claimed.CompareAndSwap(false, true) {
			return agent.ToolResult{}, refused("Only one local observation can be requested from an owner message.")
		}
		return r.observeNativeWindow(ctx, call, permit, gateway)
	}}}
}

// Read policy and current part under the same state lock.
func (r *Runtime) nativeWindowBot(sessionID string) string {
	return r.nativeWindowPermit(sessionID).botID
}

func (r *Runtime) nativeWindowPermit(sessionID string) nativeWindowPermit {
	var permit nativeWindowPermit
	r.read(func(st *teamState) {
		owner := st.idx.owners[sessionID]
		if owner.Kind != turns.PrivateChat || owner.Background || !browserProfileID.MatchString(owner.BotID) ||
			r.windowPolicy.holds[owner.BotID] != "" || !yes(obj(st.fields["computer"])["enabled"]) {
			return
		}
		bot := st.bot(owner.BotID)
		if bot != nil && yes(bot["private"]) && currentPart(bot) == sessionID && str(obj(bot["computer"])["level"]) != "off" {
			permit = nativeWindowPermit{botID: owner.BotID, global: r.windowPolicy.global, bot: r.windowPolicy.bots[owner.BotID]}
		}
	})
	return permit
}

func (r *Runtime) nativeWindowControl(ctx context.Context, caller team.Caller, endpoint string, body object) team.Reply {
	if !nativeWindowOwner(ctx, caller) {
		return team.Failure("bot/refused", "Local window control requires the profile owner.")
	}
	botID := str(body["botId"])
	if !browserProfileID.MatchString(botID) {
		return reply(nil, invalid("Unknown Bot."))
	}
	outcome := str(body["outcome"])
	callID := str(body["callId"])
	takeover := endpoint == "computer-takeover" || endpoint == "computer-hold-answer" && outcome == "takeover"
	canTakeover := takeover && r.nativeWindowObserver() != nil
	r.windowControlMu.Lock()
	defer r.windowControlMu.Unlock()

	var sessionID, holdID string
	r.read(func(st *teamState) {
		bot := st.bot(botID)
		if bot == nil || !yes(bot["private"]) {
			return
		}
		sessionID = currentPart(bot)
		holdID = r.windowPolicy.holds[botID]
		eligible := yes(obj(st.fields["computer"])["enabled"]) && str(obj(bot["computer"])["level"]) != "off"
		if canTakeover && eligible && holdID == "" && sessionID != "" && callID == "" {
			if r.windowPolicy.holds == nil {
				r.windowPolicy.holds = map[string]string{}
			}
			holdID = r.cfg.NewID()
			r.windowPolicy.holds[botID] = holdID
			// Invalidate a frame already acquired by the outgoing tool, including
			// when the owner returns control before the model reads the frame.
			r.windowPolicy.revoke(botID)
		}
	})
	if sessionID == "" {
		return reply(nil, refused("Local window control requires a private Bot chat."))
	}
	if endpoint == "computer-hold-answer" && callID != "" && callID != holdID {
		return team.Success(false)
	}
	if takeover {
		if holdID == "" {
			return reply(nil, refused("Local window observation is unavailable for this Bot."))
		}
		r.cancelNativeWindows(botID)
		r.liveChanged()
		return team.Success(true)
	}
	if holdID == "" {
		return team.Success(false)
	}
	if err := r.ensureSession(ctx, sessionID); err != nil {
		return reply(nil, err)
	}
	if endpoint == "computer-handback" {
		const message = "The user handed the computer back. Look at the app again before you go on."
		if err := r.engine.Prompt(ctx, turns.PromptRequest{RequestID: "computer-handback:" + holdID,
			SessionID: sessionID, Mode: turns.ModeQueue, Content: []llm.Block{llm.Text(message)}}); err != nil {
			return reply(nil, err)
		}
	} else {
		settled, message := "done", "The user finished this step and gave the computer back. Look at the app again before you go on."
		if outcome == "skip" {
			settled, message = "skipped", "The user skipped this step and took the computer back. Do not retry it. Do what you can without it, or tell the user you cannot."
		}
		text := jsStringify(object{"kind": "answer_to_pending_handoff", "tool": "computer_handoff",
			"callId": holdID, "reason": "takeover", "note": nativeWindowHoldNote, "outcome": settled, "message": message})
		source := turns.Source{Kind: turns.KindQuestionReply, CallID: holdID, Outcome: "answered"}
		if err := r.engine.Followup(ctx, sessionID, turns.Message{Role: llm.RoleUser,
			Content: []llm.Block{llm.Text(text)}, Source: mustJSON(source)}); err != nil {
			return reply(nil, err)
		}
	}
	r.mu.Lock()
	delete(r.windowPolicy.holds, botID)
	r.mu.Unlock()
	r.liveChanged()
	return team.Success(true)
}

func (r *Runtime) observeNativeWindow(parent context.Context, call agent.ToolCall, permit nativeWindowPermit, gateway *agent.Gateway) (agent.ToolResult, error) {
	observer, botID := r.nativeWindowObserver(), permit.botID
	if observer == nil || gateway == nil || botID == "" || call.Turn < 1 || call.Step < 1 || call.CallID == "" {
		return agent.ToolResult{}, refused("Local window observation requires an enabled, currently active Bot private chat.")
	}
	var args object
	if json.Unmarshal(call.Arguments, &args) != nil || args == nil || len(args) != 0 {
		return agent.ToolResult{}, invalid("The local window observation tool takes no arguments.")
	}
	action := tools.Action{SessionID: call.SessionID, BotID: botID, Name: call.Name, ReadOnly: true,
		Origin: r.engine.CurrentOrigin(call.SessionID)}
	allowed := func() bool {
		return parent.Err() == nil && r.nativeWindowPermit(call.SessionID) == permit && r.models.snapshot() == gateway &&
			tools.Decide(r.executionPolicies(), action).Decision != "deny"
	}
	if !allowed() {
		return agent.ToolResult{}, refused("Local window observation was cancelled.")
	}
	if err := observer.CheckBotWindowObservation(parent); err != nil {
		if !allowed() {
			return agent.ToolResult{}, refused("Local window observation was cancelled.")
		}
		if errors.Is(err, computer.ErrBotWindowObservationBusy) {
			return agent.ToolResult{}, refused(nativeWindowBusy)
		}
		return agent.ToolResult{}, refused("The matching local Mac companion is unavailable.")
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	request := &desktopApproval{botID: botID, sessionID: call.SessionID, turn: call.Turn, cancel: cancel, nativeWindow: true}
	pending := &r.desktopApprovals
	pending.mu.Lock()
	if ctx.Err() != nil || !allowed() {
		pending.mu.Unlock()
		return agent.ToolResult{}, refused("Local window observation was cancelled.")
	}
	if pending.pending == nil {
		pending.pending = map[*desktopApproval]bool{}
	}
	pending.pending[request] = true
	pending.mu.Unlock()
	r.liveChanged()
	defer func() {
		pending.mu.Lock()
		delete(pending.pending, request)
		pending.mu.Unlock()
		r.liveChanged()
	}()

	const why = "允许此 Bot 请求读取一个本机窗口。在 Mac 上选窗并批准后，这一帧只发给本次调用的 Bot 模型，所有者的聊天记录只保留文字回复。"
	outcome := r.Ask(ctx, call, why)
	if outcome == Cancelled || ctx.Err() != nil || !allowed() {
		return agent.ToolResult{}, refused("Local window observation was cancelled.")
	}
	if outcome != AllowedOnce {
		return agent.ToolResult{}, refused("Local window observation was not approved.")
	}
	frame, err := observer.ObserveBotWindow(ctx, computer.BotWindowObservationRequest{
		BotID: botID, SessionID: call.SessionID, CallID: call.CallID, Turn: call.Turn, Step: call.Step,
	})
	defer clear(frame.PNG)
	if ctx.Err() != nil {
		return agent.ToolResult{}, refused("Local window observation was cancelled.")
	}
	if errors.Is(err, computer.ErrBotWindowObservationBusy) {
		if !allowed() {
			return agent.ToolResult{}, refused("Local window observation was cancelled.")
		}
		return agent.ToolResult{}, refused(nativeWindowBusy)
	}
	if errors.Is(err, computer.ErrBotWindowObservationUnavailable) {
		return agent.ToolResult{}, refused("The matching local Mac companion is unavailable.")
	}
	if err != nil {
		return agent.ToolResult{}, refused("No local window was shared.")
	}

	pending.mu.Lock()
	defer pending.mu.Unlock()
	if !pending.pending[request] || ctx.Err() != nil || !allowed() {
		return agent.ToolResult{}, refused("Local window observation was cancelled.")
	}
	mediaType, size, err := session.DetectImage(frame.PNG)
	if err != nil || mediaType != "image/png" || size.Width != frame.Width || size.Height != frame.Height {
		return agent.ToolResult{}, refused("The local companion returned an invalid window image.")
	}
	return agent.ToolResult{
		Content: []llm.Block{llm.Text("Use the attached frame only for this answer. If no image is attached, the window observation was not delivered.")},
		NextImage: &agent.ToolImage{
			Image:   llm.Image{MediaType: mediaType, Data: bytes.Clone(frame.PNG), Width: frame.Width, Height: frame.Height},
			Allowed: allowed,
		},
	}, nil
}

func (r *Runtime) cancelNativeWindows(botID string) {
	pending := &r.desktopApprovals
	pending.mu.Lock()
	cancelled := false
	for request := range pending.pending {
		if request.nativeWindow && (botID == "" || request.botID == botID) {
			delete(pending.pending, request)
			request.cancel()
			cancelled = true
		}
	}
	pending.mu.Unlock()
	if cancelled {
		r.liveChanged()
	}
}
