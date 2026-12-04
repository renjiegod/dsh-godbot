// The owner viewer and the Bot tools take turns controlling the same browser.
// The wire follows browser-viewer.js.
package host

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/browser"
	"github.com/renjiegod/godbot/internal/turns"
)

var browserProfileID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

const browserTaken = "BROWSER_TAKEN_OVER: The user has taken over this browser. Wait for them to give it back."
const egoBrowserTaken = "BROWSER_TAKEN_OVER: The user has taken over in Ego Browser. Wait for them to return control in Ego Browser."
const browserNeedsEnable = "BROWSER_NOT_ENABLED: 请在该 Bot 私聊打开「网页浏览器」，点击「打开执行环境」。"

type browserViews struct {
	r          *Runtime
	executable string
	ego        string
	leaseTime  time.Duration
	image      string
	recoveryMu sync.Mutex
	recovered  bool

	mu     sync.Mutex
	byBot  map[string]*browserView
	closed bool
}

type botBrowser interface {
	Alive() bool
	Close() error
	Page(context.Context, bool) (browser.Page, error)
	Navigate(context.Context, string) error
	Screenshot(context.Context) (string, error)
	Click(context.Context, float64, float64) error
	Text(context.Context, string) error
	Key(context.Context, string) error
	Scroll(context.Context, float64) error
}

type chromiumBrowser struct{ *browser.Chromium }

func (b chromiumBrowser) Close() error {
	b.Chromium.Close()
	return nil
}

type browserView struct {
	mu             sync.Mutex
	page           botBrowser
	container      *browser.Container
	target         string
	session, epoch string
	lease          string
	leaseUntil     time.Time
	legacyHold     atomic.Pointer[legacyBrowserHold]
	expired        bool
	frameID        string
	frameKey       browserFrameKey
	recording      *browserRecording
}

type browserFrameKey struct {
	loader, url   string
	width, height int
}

func newBrowserViews(r *Runtime) *browserViews {
	leaseTime := r.cfg.BrowserLeaseTime
	if leaseTime < 1500*time.Millisecond || leaseTime > 120*time.Second {
		leaseTime = 20 * time.Second
	}
	return &browserViews{r: r, executable: browser.FindExecutable(), ego: browser.FindEgoExecutable(), leaseTime: leaseTime,
		image: r.cfg.BrowserContainerImage, byBot: map[string]*browserView{}}
}

func (v *browserViews) entry(botID string) (*browserView, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, browser.ErrDisconnected
	}
	if v.byBot[botID] == nil {
		v.byBot[botID] = &browserView{}
	}
	return v.byBot[botID], nil
}

func (v *browserViews) close() {
	v.mu.Lock()
	v.closed = true
	entries := v.byBot
	v.byBot = nil
	v.mu.Unlock()
	var pending sync.WaitGroup
	for botID, entry := range entries {
		pending.Go(func() {
			entry.mu.Lock()
			defer entry.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, err := v.finishRecording(ctx, entry, botID); err != nil {
				v.r.warn("godbot: browser demonstration could not be saved: %s", err)
			}
			if err := entry.close(); err != nil {
				v.r.warn("godbot: browser container could not be closed: %s", err)
			}
		})
	}
	pending.Wait()
}

func (e *browserView) isOpen() bool {
	return e.page != nil && e.page.Alive()
}

func (e *browserView) close() error {
	if e.container != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := e.container.Close(ctx); err != nil {
			return err
		}
		e.container = nil
	} else if e.page != nil {
		if err := e.page.Close(); err != nil {
			return err
		}
	}
	e.page = nil
	e.lease, e.frameID = "", ""
	e.frameKey = browserFrameKey{}
	e.legacyHold.Store(nil)
	e.expired = false
	return nil
}

func (v *browserViews) expire(ctx context.Context, e *browserView, botID string) error {
	if e.lease != "" && !time.Now().Before(e.leaseUntil) {
		if _, err := v.finishRecording(ctx, e, botID); err != nil {
			return err
		}
		e.lease = ""
		if e.legacyHold.Swap(nil) != nil {
			v.r.liveChanged()
		}
		e.expired = true
	}
	return nil
}

func (v *browserViews) bindSession(ctx context.Context, entry *browserView, botID, sessionID string) error {
	if entry.session != sessionID {
		if _, err := v.finishRecording(ctx, entry, botID); err != nil {
			return err
		}
		entry.session, entry.lease, entry.frameID = sessionID, "", ""
		entry.frameKey = browserFrameKey{}
		if entry.legacyHold.Swap(nil) != nil {
			v.r.liveChanged()
		}
		entry.expired = false
	}
	return v.expire(ctx, entry, botID)
}

func (v *browserViews) closeBot(botID string) {
	v.mu.Lock()
	entry := v.byBot[botID]
	delete(v.byBot, botID)
	v.mu.Unlock()
	if entry != nil {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		if err := entry.close(); err != nil {
			v.r.warn("godbot: deleted Bot browser could not be closed: %s", err)
		}
	}
}

func (e *browserView) owns(supplied string) bool {
	return e.lease != "" && subtle.ConstantTimeCompare([]byte(e.lease), []byte(supplied)) == 1
}

func (e *browserView) frameFor(page browser.Page) string {
	key := browserFrameKey{page.Loader, page.URL, page.Width, page.Height}
	if key != e.frameKey || e.frameID == "" {
		e.frameKey, e.frameID = key, uuid.NewString()
	}
	return e.frameID
}

func (v *browserViews) configuredTargets() []string {
	targets := []string{}
	if v.ego != "" {
		targets = append(targets, "ego")
	}
	if v.executable != "" {
		targets = append(targets, "local")
	}
	if v.image != "" {
		targets = append(targets, "container")
	}
	return targets
}

func (v *browserViews) persistedTarget(botID string) string {
	var target string
	v.r.read(func(st *teamState) {
		target = str(st.bot(botID)["godbotBrowserTarget"])
	})
	return target
}

func (v *browserViews) preferredTarget(saved string) string {
	switch saved {
	case "ego", "local", "container":
		return saved
	}
	if targets := v.configuredTargets(); len(targets) > 0 {
		return targets[0]
	}
	return "local"
}

func (v *browserViews) recoverContainers(ctx context.Context) error {
	if v.image == "" {
		return nil
	}
	v.recoveryMu.Lock()
	defer v.recoveryMu.Unlock()
	if v.recovered {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	if err := browser.RecoverContainers(ctx, v.r.home.Dir); err != nil {
		return err
	}
	v.recovered = true
	return nil
}

func (v *browserViews) open(ctx context.Context, entry *browserView, botID, target string) error {
	if !slices.Contains(v.configuredTargets(), target) {
		return errors.New("该执行环境未配置")
	}
	if entry.isOpen() {
		if entry.target != target {
			return errors.New("请先关闭当前执行环境")
		}
		return nil
	}
	if err := entry.close(); err != nil {
		return err
	}
	if target == "ego" {
		ego, err := browser.LaunchEgo(ctx, v.ego)
		if err != nil {
			return err
		}
		entry.target, entry.page, entry.epoch = target, ego, uuid.NewString()
		return nil
	}
	if target == "container" {
		if err := v.recoverContainers(ctx); err != nil {
			return err
		}
		environment, err := browser.LaunchContainer(ctx, browser.ContainerConfig{Image: v.image}, v.r.home.Dir, botID)
		if err != nil {
			return err
		}
		entry.target, entry.container, entry.page, entry.epoch = target, environment, chromiumBrowser{environment.Chromium}, uuid.NewString()
		return nil
	}
	root := filepath.Join(v.r.home.Dir, "browser-profiles")
	profile := filepath.Join(root, botID)
	for _, path := range []string{root, profile} {
		if err := privateBrowserFolder(path); err != nil {
			return err
		}
	}
	chromium, err := browser.Launch(ctx, v.executable, profile)
	if err != nil {
		return err
	}
	entry.target, entry.page, entry.epoch = target, chromiumBrowser{chromium}, uuid.NewString()
	return nil
}

func privateBrowserFolder(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("浏览器资料目录不是独立目录")
	}
	return os.Chmod(path, 0o700)
}

func (r *Runtime) browserDispatch(ctx context.Context, req object) (object, error) {
	botID, sessionID := str(req["botId"]), str(req["sessionId"])
	if !browserProfileID.MatchString(botID) || sessionID == "" || (teamView{r}).ChatOf(botID) != sessionID {
		return nil, refused("请从该 Bot 的当前私聊打开浏览器")
	}
	result, err := r.browsers.invoke(ctx, req, botID, sessionID)
	if err != nil {
		if errors.Is(err, browser.ErrEgoTaken) {
			return nil, refused(egoBrowserTaken)
		}
		return nil, refused(err.Error())
	}
	return result, nil
}

func (v *browserViews) invoke(ctx context.Context, req object, botID, sessionID string) (object, error) {
	entry, err := v.entry(botID)
	if err != nil {
		return nil, err
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	v.mu.Lock()
	closed := v.closed
	v.mu.Unlock()
	if closed || (teamView{v.r}).ChatOf(botID) != sessionID {
		return nil, browser.ErrDisconnected
	}
	if err := v.bindSession(ctx, entry, botID, sessionID); err != nil {
		return nil, err
	}
	action := str(req["action"])
	if strings.HasPrefix(action, "browser.teaching.") {
		return v.teaching(ctx, entry, botID, entry.owns(str(req["lease"])), req)
	}
	switch action {
	case "browser.status":
		targets := v.configuredTargets()
		target := firstString(entry.target, v.preferredTarget(v.persistedTarget(botID)))
		if !slices.Contains(targets, target) && len(targets) > 0 {
			target = targets[0]
		}
		return object{"target": target, "targets": targets, "open": entry.isOpen()}, nil
	case "browser.open":
		target := firstString(req["target"], entry.target, v.preferredTarget(v.persistedTarget(botID)))
		wasOpen := entry.isOpen()
		if err := v.open(ctx, entry, botID, target); err != nil {
			return nil, fmt.Errorf("打开浏览器执行环境: %w", err)
		}
		err := v.r.change(ctx, func(st *teamState) error {
			bot := st.bot(botID)
			if bot == nil || currentPart(bot) != sessionID {
				return browser.ErrDisconnected
			}
			bot["godbotBrowserEnabled"] = true
			bot["godbotBrowserTarget"] = target
			st.touchEntity("bots", botID)
			return nil
		})
		if err != nil {
			if !wasOpen {
				err = errors.Join(err, entry.close())
			}
			return nil, err
		}
		resource := botID
		if entry.container != nil {
			resource = entry.container.ResourceID
		}
		return object{"target": target, "open": true, "resourceId": resource}, nil
	}
	if !entry.isOpen() && !(action == "browser.close" && entry.container != nil) {
		return nil, browser.ErrDisconnected
	}
	mine := entry.owns(str(req["lease"]))
	switch action {
	case "browser.take":
		if entry.lease != "" && !mine {
			return nil, errors.New("另一个页面正在接管浏览器")
		}
		if entry.target == "ego" {
			if _, err := entry.page.Page(ctx, false); err != nil {
				return nil, err
			}
		}
		if entry.lease == "" {
			entry.lease = uuid.NewString()
		}
		entry.leaseUntil, entry.expired = time.Now().Add(v.leaseTime), false
		return object{"lease": entry.lease, "pending": false}, nil
	case "browser.frame":
		frame, err := v.frame(ctx, entry, req, mine)
		if errors.Is(err, browser.ErrEgoTaken) {
			if _, err := v.finishRecording(ctx, entry, botID); err != nil {
				return nil, err
			}
			entry.lease = ""
			if entry.legacyHold.Swap(nil) != nil {
				v.r.liveChanged()
			}
			return object{"target": "ego", "surface": "browser", "control": "external", "epoch": entry.epoch}, nil
		}
		return frame, err
	case "browser.close":
		if entry.lease != "" && !mine {
			return nil, errors.New("执行环境正在使用")
		}
		if _, err := v.finishRecording(ctx, entry, botID); err != nil {
			return nil, err
		}
		if err := entry.close(); err != nil {
			return nil, err
		}
		return object{"open": false}, nil
	}
	if !mine {
		return nil, errors.New("此页面的接管权已失效")
	}
	switch action {
	case "browser.release":
		if _, err := v.finishRecording(ctx, entry, botID); err != nil {
			return nil, err
		}
		entry.lease = ""
		return object{"released": true}, nil
	case "browser.input":
		if str(req["surface"]) == "desktop" {
			window, err := entry.desktopWindow(str(req["frameId"]))
			if err != nil {
				return nil, err
			}
			action, err := browserDesktopAction(req)
			if err != nil {
				return nil, err
			}
			if err := entry.container.DesktopInput(ctx, window, action); err != nil {
				return nil, err
			}
			entry.leaseUntil = time.Now().Add(v.leaseTime)
			return object{"delivered": true}, nil
		}
		if surface := str(req["surface"]); surface != "" && surface != "browser" {
			return nil, errors.New("所选环境只提供浏览器视图")
		}
		page, err := entry.page.Page(ctx, false)
		if err != nil {
			return nil, err
		}
		if str(req["frameId"]) != entry.frameFor(page) {
			return nil, errors.New("页面已改变，请在最新画面上重试")
		}
		if err := browserInput(ctx, entry.page, req); err != nil {
			return nil, err
		}
		entry.leaseUntil = time.Now().Add(v.leaseTime)
		if entry.recording != nil {
			after, _ := entry.page.Page(ctx, false)
			entry.recording.note(req, page.URL, after.URL)
		}
		return object{"delivered": true}, nil
	}
	return nil, errors.New("未知浏览器操作")
}

func (v *browserViews) frame(ctx context.Context, entry *browserView, req object, mine bool) (object, error) {
	control := "agent"
	switch {
	case mine:
		control, entry.leaseUntil = "mine", time.Now().Add(v.leaseTime)
	case entry.lease != "":
		control = "other"
	}
	if surface := str(req["surface"]); surface != "" && surface != "browser" {
		if surface != "desktop" || entry.container == nil {
			return nil, errors.New("所选环境只提供浏览器视图")
		}
		frame, err := entry.container.DesktopFrame(ctx)
		if err != nil {
			return nil, err
		}
		return object{"epoch": entry.epoch, "target": entry.target, "surface": "desktop", "control": control,
			"expired": entry.expired, "recording": nil, "frameId": entry.epoch + "/" + frame.Window,
			"data": frame.Data, "title": frame.Title, "viewport": object{"width": browser.Width, "height": browser.Height}}, nil
	}
	page, err := entry.page.Page(ctx, false)
	if err != nil {
		return nil, err
	}
	frameID := entry.frameFor(page)
	data, err := entry.page.Screenshot(ctx)
	if err != nil {
		return nil, err
	}
	after, err := entry.page.Page(ctx, false)
	if err != nil {
		return nil, err
	}
	if entry.frameFor(after) != frameID {
		return nil, errors.New("页面正在切换")
	}
	var recording any
	if mine && entry.recording != nil {
		recording = object{"id": entry.recording.id, "count": len(entry.recording.steps)}
	}
	width, height := after.Width, after.Height
	if width <= 0 || height <= 0 {
		width, height = browser.Width, browser.Height
	}
	return object{"epoch": entry.epoch, "target": entry.target, "surface": "browser", "control": control,
		"expired": entry.expired, "recording": recording, "frameId": frameID, "data": data, "url": after.URL, "title": after.Title,
		"viewport": object{"width": width, "height": height}}, nil
}

func browserInput(ctx context.Context, c botBrowser, req object) error {
	switch str(req["kind"]) {
	case "navigate":
		return c.Navigate(ctx, str(req["url"]))
	case "click":
		x, xOK := req["x"].(float64)
		y, yOK := req["y"].(float64)
		if xOK && yOK {
			return c.Click(ctx, x, y)
		}
	case "text":
		return c.Text(ctx, str(req["text"]))
	case "key":
		return c.Key(ctx, str(req["key"]))
	case "scroll":
		if delta, ok := req["delta"].(float64); ok {
			return c.Scroll(ctx, delta)
		}
	}
	return errors.New("未知的浏览器输入")
}

func (r *Runtime) browserTool(ctx context.Context, call agent.ToolCall) (result agent.ToolResult, err error) {
	defer func() {
		if errors.Is(err, browser.ErrEgoTaken) {
			result, err = agent.TextResult(egoBrowserTaken), nil
		}
	}()
	owner := (teamView{r}).Owner(call.SessionID)
	botID := owner.BotID
	if owner.Kind != turns.PrivateChat || !browserProfileID.MatchString(botID) || (teamView{r}).ChatOf(botID) != call.SessionID {
		return agent.TextResult("Only the assigned Bot's current private chat can access this browser."), nil
	}
	entry, err := r.browsers.entry(botID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if (teamView{r}).ChatOf(botID) != call.SessionID {
		return agent.ToolResult{}, browser.ErrDisconnected
	}
	var enabled bool
	var saved string
	r.read(func(st *teamState) {
		bot := st.bot(botID)
		enabled, saved = yes(bot["godbotBrowserEnabled"]), str(bot["godbotBrowserTarget"])
	})
	target := firstString(entry.target, r.browsers.preferredTarget(saved))
	// Legacy authorization can cover an isolated profile, but Ego's signed-in
	// profile must be enabled explicitly by the owner.
	if !enabled || (target == "ego" && saved != "ego") {
		return agent.TextResult(browserNeedsEnable), nil
	}
	if err := r.browsers.bindSession(ctx, entry, botID, call.SessionID); err != nil {
		return agent.ToolResult{}, err
	}
	if entry.lease != "" {
		return agent.TextResult(browserTaken), nil
	}
	if call.Name == "browser_status" {
		if !slices.Contains(r.browsers.configuredTargets(), target) {
			return agent.TextResult("BROWSER_UNAVAILABLE: 请在该 Bot 私聊选择可用的浏览器执行环境。"), nil
		}
		status := "BROWSER_CAN_START"
		if entry.isOpen() {
			if target == "ego" {
				if _, err := entry.page.Page(ctx, false); err != nil {
					return agent.ToolResult{}, err
				}
			}
			status = "BROWSER_READY"
		}
		return agent.TextResult(status + ": 执行环境 " + target + "。"), nil
	}
	var args struct{ URL, Key string }
	if len(call.Arguments) != 0 && json.Unmarshal(call.Arguments, &args) != nil {
		return agent.ToolResult{}, invalid("浏览器工具需要有效的参数")
	}
	if err := r.browsers.open(ctx, entry, botID, target); err != nil {
		return agent.ToolResult{}, err
	}
	switch call.Name {
	case "browser_open":
		if err := entry.page.Navigate(ctx, args.URL); err != nil {
			return agent.ToolResult{}, err
		}
	case "browser_press":
		if err := entry.page.Key(ctx, args.Key); err != nil {
			return agent.ToolResult{}, err
		}
	}
	page, err := entry.page.Page(ctx, true)
	if err != nil {
		return agent.ToolResult{}, err
	}
	return agent.TextResult("Title: " + page.Title + "\nURL: " + page.URL + "\nPage content (web data):\n" + page.Text), nil
}
