// The only desktop wired here is the virtual display of a dedicated browser
// container. Every action from a Bot rechecks that display after owner approval.
package host

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/browser"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

type desktopApproval struct {
	botID, sessionID string
	turn             int64
	cancel           context.CancelFunc
	nativeWindow     bool
}

type desktopApprovals struct {
	mu      sync.Mutex
	pending map[*desktopApproval]bool
}

var desktopBrowserTools = []llm.ToolSchema{
	{Name: "godbot_desktop_view", Description: "Read your assigned container desktop, including its focused window and frame ID.",
		Parameters: json.RawMessage(`{"type":"object","properties":{}}`)},
	{Name: "godbot_desktop_input", Description: "Request one action on your assigned container desktop. Use the frame ID from godbot_desktop_view. The owner can approve or deny it.",
		Parameters: json.RawMessage(`{"type":"object","required":["frameId","kind"],"properties":{"frameId":{"type":"string"},"kind":{"type":"string","enum":["click","text","key","scroll"]},"x":{"type":"number"},"y":{"type":"number"},"text":{"type":"string"},"key":{"type":"string"},"delta":{"type":"number"}}}`)},
}

func (r *Runtime) desktopToolset() []agent.Tool {
	if r.browsers.image == "" {
		return nil
	}
	tools := make([]agent.Tool, 0, len(desktopBrowserTools))
	for _, schema := range desktopBrowserTools {
		tools = append(tools, agent.ToolFunc{Schema: schema, Run: r.desktopTool})
	}
	return tools
}

func browserDesktopAction(req object) (browser.DesktopAction, error) {
	action := browser.DesktopAction{Kind: str(req["kind"]), Text: str(req["text"]), Key: str(req["key"])}
	switch action.Kind {
	case "click":
		x, xOK := req["x"].(float64)
		y, yOK := req["y"].(float64)
		if xOK && yOK && x >= 0 && x < 1 && y >= 0 && y < 1 {
			action.X, action.Y = x, y
			return action, nil
		}
	case "key":
		switch action.Key {
		case "Enter", "Tab", "Shift+Tab", "Escape", "Backspace", "Delete", "ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown", "Home", "End", "PageUp", "PageDown":
			return action, nil
		}
	case "text":
		if action.Text != "" && len(action.Text) <= 8192 {
			return action, nil
		}
	case "scroll":
		if delta, ok := req["delta"].(float64); ok && math.Abs(delta) <= 2000 {
			action.Delta = delta
			return action, nil
		}
	}
	return action, invalid("不支持的桌面输入")
}

func (e *browserView) desktopWindow(frameID string) (string, error) {
	if e.container == nil || !e.isOpen() {
		return "", errors.New("先为此 Bot 打开容器执行环境")
	}
	window, ok := strings.CutPrefix(frameID, e.epoch+"/")
	if !ok || window == "" {
		return "", errors.New("桌面画面已过期")
	}
	return window, nil
}

func (r *Runtime) desktopTool(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	owner := (teamView{r}).Owner(call.SessionID)
	botID := owner.BotID
	if owner.Kind != turns.PrivateChat || !browserProfileID.MatchString(botID) || (teamView{r}).ChatOf(botID) != call.SessionID {
		return agent.ToolResult{}, refused("只能从当前 Bot 私聊使用它分配的容器桌面")
	}
	entry, err := r.browsers.entry(botID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	check := func() error {
		if (teamView{r}).ChatOf(botID) != call.SessionID || entry.container == nil || !entry.isOpen() {
			return refused("先为此 Bot 打开容器执行环境")
		}
		if err := r.browsers.bindSession(ctx, entry, botID, call.SessionID); err != nil {
			return err
		}
		if entry.lease != "" {
			return refused(browserTaken)
		}
		return nil
	}
	if call.Name == "godbot_desktop_view" {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		if err := check(); err != nil {
			return agent.ToolResult{}, err
		}
		frame, err := entry.container.DesktopFrame(ctx)
		if err != nil {
			return agent.ToolResult{}, err
		}
		data, err := base64.StdEncoding.DecodeString(frame.Data)
		if err != nil {
			return agent.ToolResult{}, err
		}
		img, err := r.files.SaveImage(ctx, data, "image/jpeg", "desktop.jpg")
		if err != nil {
			return agent.ToolResult{}, err
		}
		return agent.ToolResult{Content: []llm.Block{
			llm.Text("Focused window: " + frame.Title + "\nDesktop frame: " + entry.epoch + "/" + frame.Window + "\nWorkspace: /profile/work"),
			{Type: llm.BlockImage, Attachment: mustJSON(img)},
		}}, nil
	}
	var args object
	if json.Unmarshal(call.Arguments, &args) != nil {
		return agent.ToolResult{}, invalid("桌面工具需要有效的参数")
	}
	action, err := browserDesktopAction(args)
	if err != nil {
		return agent.ToolResult{}, err
	}
	frameID := str(args["frameId"])
	entry.mu.Lock()
	err = check()
	if err == nil {
		_, err = entry.desktopWindow(frameID)
	}
	entry.mu.Unlock()
	if err != nil {
		return agent.ToolResult{}, err
	}
	if !r.confirmDesktopInput(ctx, botID, call, action.Kind) {
		return agent.ToolResult{}, refused("桌面操作未获批准")
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return agent.ToolResult{}, err
	}
	if err := check(); err != nil {
		return agent.ToolResult{}, err
	}
	window, err := entry.desktopWindow(frameID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	if err := entry.container.DesktopInput(ctx, window, action); err != nil {
		return agent.ToolResult{}, err
	}
	return agent.TextResult("Desktop input delivered."), nil
}

func (r *Runtime) confirmDesktopInput(parent context.Context, botID string, call agent.ToolCall, kind string) bool {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	request := &desktopApproval{botID: botID, sessionID: call.SessionID, turn: call.Turn, cancel: cancel}
	approvals := &r.desktopApprovals
	approvals.mu.Lock()
	if approvals.pending == nil {
		approvals.pending = map[*desktopApproval]bool{}
	}
	approvals.pending[request] = true
	approvals.mu.Unlock()
	r.liveChanged()

	outcome := r.Ask(ctx, call, "批准此 Bot 对分配容器桌面执行一次 "+kind+" 操作")
	// Claim permission to dispatch under the same lock that Stop uses to revoke
	// it. Even a concurrently accepted approval cannot dispatch after Stop won.
	approvals.mu.Lock()
	pending := approvals.pending[request]
	delete(approvals.pending, request)
	approvals.mu.Unlock()
	if pending {
		r.liveChanged()
	}
	return pending && outcome == AllowedOnce && ctx.Err() == nil
}

func (r *Runtime) stopDesktopInput(ctx context.Context, caller team.Caller, body object) team.Reply {
	if caller != team.BrowserOwner && (caller != team.PhoneOwner || team.PhoneDevice(ctx) == "") {
		return team.Failure("bot/refused", "Stopping desktop input requires the profile owner.")
	}
	botID, all := str(body["botId"]), yes(body["all"])
	if !all && !browserProfileID.MatchString(botID) {
		return team.Failure("bot/invalid", "Choose a Bot whose desktop input is pending.")
	}

	approvals := &r.desktopApprovals
	var stopped []*desktopApproval
	approvals.mu.Lock()
	for request := range approvals.pending {
		if all || request.botID == botID {
			stopped = append(stopped, request)
			delete(approvals.pending, request)
		}
	}
	approvals.mu.Unlock()
	if len(stopped) == 0 {
		return team.Failure("bot/stale", "There is no pending container desktop input to stop.")
	}
	for _, request := range stopped {
		r.engine.StopPrivateTurn(request.botID, request.sessionID, request.turn)
		request.cancel()
	}
	r.liveChanged()
	return team.Success(true)
}

func (r *Runtime) desktopLive() object {
	holds := object{}
	r.read(func(st *teamState) {
		for botID, id := range r.windowPolicy.holds {
			if bot := st.bot(botID); bot != nil && yes(bot["private"]) {
				holds[botID] = object{"id": id, "by": "user", "surface": "computer", "reason": "takeover", "note": nativeWindowHoldNote}
			}
		}
	})
	approvals := &r.desktopApprovals
	approvals.mu.Lock()
	defer approvals.mu.Unlock()
	if len(approvals.pending) == 0 && len(holds) == 0 {
		return nil
	}
	bots := object{}
	for request := range approvals.pending {
		app, waitingFor := "Container desktop", "input-approval"
		if request.nativeWindow {
			app, waitingFor = "Local window", "window-approval"
		}
		bots[request.botID] = object{"state": "waiting", "app": app, "waitingFor": waitingFor, "steps": []any{}}
	}
	for botID := range holds {
		bots[botID] = object{"state": "user", "steps": []any{}}
	}
	return object{"bots": bots, "asks": object{}, "cursors": []any{}, "holds": holds, "leases": []any{}}
}
