package browser

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type DesktopFrame struct {
	Data, Window, Title string
}

type DesktopAction struct {
	Kind, Text, Key string
	X, Y, Delta     float64
}

const desktopFrameScript = `set -eu
window=$(xdotool getactivewindow)
directory=$(mktemp -d)
trap 'rm -rf "$directory"' EXIT
scrot -q 45 "$directory/frame.jpg"
title=$(xdotool getwindowname "$window" | tr -d '\r\n')
test "$(xdotool getactivewindow)" = "$window"
printf '%s\n%s\n' "$window" "$title"
base64 "$directory/frame.jpg"`

func (c *Container) DesktopFrame(ctx context.Context) (DesktopFrame, error) {
	raw, err := c.desktopExec(ctx, "", "sh", "-c", desktopFrameScript)
	if err != nil {
		return DesktopFrame{}, errors.New("容器桌面无法读取当前画面")
	}
	fields := strings.SplitN(raw, "\n", 3)
	if len(fields) != 3 || !desktopWindowID(fields[0]) {
		return DesktopFrame{}, errors.New("容器桌面画面无效")
	}
	data := strings.Join(strings.Fields(fields[2]), "")
	rawImage, err := base64.StdEncoding.DecodeString(data)
	if err != nil || len(rawImage) < 3 || rawImage[0] != 0xff || rawImage[1] != 0xd8 || rawImage[2] != 0xff {
		return DesktopFrame{}, errors.New("容器桌面画面无效")
	}
	title := []rune(strings.TrimSpace(fields[1]))
	if len(title) > 300 {
		title = title[:300]
	}
	return DesktopFrame{Data: data, Window: fields[0], Title: string(title)}, nil
}

const desktopInputScript = `set -eu
test "$(xdotool getactivewindow)" = "$1" || exit 3
shift
exec xdotool "$@"`

func (c *Container) DesktopInput(ctx context.Context, expectedWindow string, action DesktopAction) error {
	if !desktopWindowID(expectedWindow) {
		return errors.New("桌面窗口编号无效")
	}
	args, stdin := desktopCommand(action)
	if len(args) == 0 {
		return errors.New("不支持的桌面输入")
	}
	_, err := c.desktopExec(ctx, stdin, append([]string{"sh", "-c", desktopInputScript, "desktop", expectedWindow}, args...)...)
	if err == nil {
		return nil
	}
	var failure *exec.ExitError
	if errors.As(err, &failure) && failure.ExitCode() == 3 {
		return errors.New("桌面窗口已切换，请刷新画面")
	}
	return errors.New("容器桌面输入失败")
}

func desktopWindowID(raw string) bool {
	id, err := strconv.ParseUint(raw, 10, 32)
	return err == nil && id != 0
}

var desktopKeys = map[string]string{
	"Enter": "Return", "Tab": "Tab", "Shift+Tab": "shift+Tab", "Escape": "Escape", "Backspace": "BackSpace", "Delete": "Delete",
	"ArrowUp": "Up", "ArrowDown": "Down", "ArrowLeft": "Left", "ArrowRight": "Right", "Home": "Home", "End": "End",
	"PageUp": "Prior", "PageDown": "Next",
}

func desktopCommand(action DesktopAction) ([]string, string) {
	switch action.Kind {
	case "click":
		if action.X >= 0 && action.X < 1 && action.Y >= 0 && action.Y < 1 {
			x, y := int(action.X*Width), int(action.Y*Height)
			return []string{"mousemove", strconv.Itoa(x), strconv.Itoa(y), "click", "1"}, ""
		}
	case "key":
		if key, allowed := desktopKeys[action.Key]; allowed {
			return []string{"key", "--clearmodifiers", key}, ""
		}
	case "scroll":
		if magnitude := math.Abs(action.Delta); magnitude <= 2000 {
			button := "5"
			if action.Delta < 0 {
				button = "4"
			}
			return []string{"click", "--repeat", strconv.Itoa(max(1, int(math.Ceil(magnitude/120)))), button}, ""
		}
	case "text":
		if len(action.Text) <= 8192 {
			return []string{"type", "--clearmodifiers", "--delay", "0", "--file", "-"}, action.Text
		}
	}
	return nil, ""
}

// The capture is a bounded read from the selected Docker exec. The input stays
// on stdin and never appears in the process list or diagnostics.
func (c *Container) desktopExec(ctx context.Context, input string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := c.docker.process(ctx, append([]string{"exec", "-i", c.instance}, args...)...)
	cmd.Stdin = strings.NewReader(input)
	output, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	const limit = 2 << 20
	data, readErr := io.ReadAll(io.LimitReader(output, limit+1))
	if readErr != nil || len(data) > limit {
		cancel()
		_ = cmd.Wait()
		return "", errors.New("容器桌面输出无效")
	}
	if err := cmd.Wait(); err != nil {
		return "", err
	}
	return string(data), nil
}
