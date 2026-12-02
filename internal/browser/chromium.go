// Package browser owns the isolated Chromium instance for each Bot.
package browser

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	Width  = 1200
	Height = 760
)

var ErrDisconnected = errors.New("浏览器连接已断开，请重新打开")

type fields = map[string]any

// Chromium speaks CDP over the launched process's pipe or a dedicated container
// transport. Each instance belongs to a single Bot.
type Chromium struct {
	input   *os.File
	output  *os.File
	wire    *bufio.Reader
	socket  *websocket.Conn
	nextID  int
	session string

	proc   *os.Process
	exited chan struct{}
	done   sync.Once
}

func FindExecutable() string {
	if selected := os.Getenv("GODBOT_BROWSER_EXECUTABLE"); filepath.IsAbs(selected) && executable(selected) {
		return selected
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	if runtime.GOOS == "darwin" {
		for _, path := range []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		} {
			if executable(path) {
				return path
			}
		}
	}
	return ""
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func Launch(ctx context.Context, executable, profile string) (*Chromium, error) {
	if executable == "" {
		return nil, errors.New("请先安装 Chromium 或 Google Chrome")
	}
	if runtime.GOOS == "windows" {
		return nil, errors.New("当前系统不能通过专用管道启动 Chromium")
	}
	childRead, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer childRead.Close()
	read, childWrite, err := os.Pipe()
	if err != nil {
		write.Close()
		return nil, err
	}
	defer childWrite.Close()
	args := []string{"--headless", "--remote-debugging-pipe", "--no-first-run", "--no-default-browser-check",
		"--disable-background-networking", "--disable-component-update", "--disable-extensions",
		"--disable-sync", "--user-data-dir=" + profile}
	if os.Getenv("GODBOT_TEST") == "1" && runtime.GOOS == "darwin" {
		// Test profiles never consult the interactive user's Keychain.
		args = append(args, "--use-mock-keychain")
	}
	cmd := exec.Command(executable, append(args, "about:blank")...)
	cmd.ExtraFiles = []*os.File{childRead, childWrite}
	cmd.Env = browserEnvironment(os.Environ())
	if err := cmd.Start(); err != nil {
		write.Close()
		read.Close()
		return nil, err
	}
	c := &Chromium{input: write, output: read, wire: bufio.NewReader(read), proc: cmd.Process, exited: make(chan struct{})}
	childRead.Close()
	childWrite.Close()
	go func() {
		_ = cmd.Wait()
		close(c.exited)
	}()
	if err := c.attach(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// The browser only needs platform paths, locale, and display configuration.
// Provider credentials and secrets from the Go host do not enter this process.
func browserEnvironment(environ []string) []string {
	var result []string
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "HOME", "USER", "LOGNAME", "PATH", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL", "XDG_RUNTIME_DIR", "DISPLAY", "WAYLAND_DISPLAY":
			result = append(result, entry)
		}
	}
	return result
}

func (c *Chromium) attach(ctx context.Context) error {
	var targets struct {
		TargetInfos []struct {
			ID   string `json:"targetId"`
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"targetInfos"`
	}
	if err := c.command(ctx, "", "Target.getTargets", nil, &targets); err != nil {
		return err
	}
	id := ""
	for _, target := range targets.TargetInfos {
		if target.Type == "page" && target.URL == "about:blank" {
			id = target.ID
			break
		}
	}
	if id == "" {
		var created struct{ TargetID string }
		if err := c.command(ctx, "", "Target.createTarget", fields{"url": "about:blank"}, &created); err != nil {
			return err
		}
		id = created.TargetID
	}
	var attached struct{ SessionID string }
	if err := c.command(ctx, "", "Target.attachToTarget", fields{"targetId": id, "flatten": true}, &attached); err != nil {
		return err
	}
	if attached.SessionID == "" {
		return ErrDisconnected
	}
	c.session = attached.SessionID
	// Disable downloads to the machine. A separate download API must admit files
	// into the Bot's workspace before enabling them.
	if err := c.command(ctx, "", "Browser.setDownloadBehavior", fields{"behavior": "deny"}, nil); err != nil {
		return err
	}
	return c.call(ctx, "Emulation.setDeviceMetricsOverride",
		fields{"width": Width, "height": Height, "deviceScaleFactor": 1, "mobile": false}, nil)
}

func (c *Chromium) call(ctx context.Context, method string, params fields, result any) error {
	return c.command(ctx, c.session, method, params, result)
}

func (c *Chromium) command(ctx context.Context, session, name string, params fields, target any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(15 * time.Second)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if c.socket == nil {
		_ = c.input.SetWriteDeadline(deadline)
		_ = c.output.SetReadDeadline(deadline)
		// Each instance's caller serializes CDP work. Wake blocked pipe IO when
		// that caller is cancelled, even if the context has a later deadline.
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			_ = c.input.SetWriteDeadline(time.Now())
			_ = c.output.SetReadDeadline(time.Now())
			close(done)
		})
		defer func() {
			if !stop() {
				<-done
			}
		}()
	}
	c.nextID++
	id := c.nextID
	req := fields{"id": id, "method": name}
	if session != "" {
		req["sessionId"] = session
	}
	if params != nil {
		req["params"] = params
	}
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if c.socket == nil {
		_, err = c.input.Write(append(data, 0))
	} else {
		err = c.socket.Write(ctx, websocket.MessageText, data)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s: %w", name, ErrDisconnected)
	}
	for {
		message, err := c.message(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%s: %w", name, ErrDisconnected)
		}
		var response struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Code int }
		}
		if json.Unmarshal(message, &response) != nil || response.ID != id {
			continue
		}
		if response.Error != nil {
			// Do not report arbitrary browser output, URLs, or owner input.
			return fmt.Errorf("Chromium %s failed (%d)", name, response.Error.Code)
		}
		if target != nil {
			return json.Unmarshal(response.Result, target)
		}
		return nil
	}
}

const maxMessage = 4 << 20

func (c *Chromium) message(ctx context.Context) ([]byte, error) {
	if c.socket != nil {
		_, data, err := c.socket.Read(ctx)
		return data, err
	}
	var data []byte
	for {
		part, err := c.wire.ReadSlice(0)
		if len(data)+len(part) > maxMessage {
			return nil, errors.New("Chromium produced an oversized response")
		}
		data = append(data, part...)
		if err == nil {
			return data[:len(data)-1], nil
		}
		if err != bufio.ErrBufferFull {
			return nil, err
		}
	}
}

func (c *Chromium) Alive() bool {
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

func (c *Chromium) Close() {
	c.done.Do(func() {
		if c.socket != nil {
			_ = c.socket.CloseNow()
			return
		}
		if c.Alive() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = c.command(ctx, "", "Browser.close", nil, nil)
			cancel()
		}
		_ = c.input.Close()
		_ = c.output.Close()
		select {
		case <-c.exited:
		case <-time.After(2 * time.Second):
			_ = c.proc.Kill()
			<-c.exited
		}
	})
}
