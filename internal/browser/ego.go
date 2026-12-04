package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrEgoTaken = errors.New("the owner has taken control of this Ego Browser task")

// Ego owns one task space and its initial page in the installed browser. The
// host serializes its calls with the same lock it uses for Chromium.
type Ego struct {
	executable string
	name       string
	space      int
	closed     bool
}

func FindEgoExecutable() string {
	if path, err := exec.LookPath("ego-browser"); err == nil && filepath.IsAbs(path) {
		return path
	}
	if home, err := os.UserHomeDir(); err == nil {
		path := filepath.Join(home, ".local", "bin", "ego-browser")
		if executable(path) {
			return path
		}
	}
	return ""
}

func LaunchEgo(ctx context.Context, executable string) (*Ego, error) {
	if executable == "" {
		return nil, errors.New("请先安装 Ego Browser")
	}
	e := &Ego{executable: executable, name: "Godbot " + uuid.NewString()}
	err := e.run(ctx, "open", nil, &e.space)
	if err != nil || e.space <= 0 {
		// Cancellation can land after task creation but before the receipt.
		// Close can still locate our new space by its unique name.
		e.space = 0
		_ = e.Close()
		if err == nil {
			err = errors.New("Ego Browser returned an invalid task space")
		}
		return nil, err
	}
	return e, nil
}

func (e *Ego) Alive() bool { return !e.closed }

func (e *Ego) Close() error {
	if e.closed {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := e.run(ctx, "close", nil, nil)
	if err == nil || errors.Is(err, ErrEgoTaken) || errors.Is(err, ErrDisconnected) {
		e.closed = true
		return nil
	}
	return err
}

func (e *Ego) Page(ctx context.Context, text bool) (Page, error) {
	var page Page
	err := e.run(ctx, "page", text, &page)
	return page, err
}

func (e *Ego) Navigate(ctx context.Context, raw string) error {
	u, err := webAddress(raw)
	if err != nil {
		return err
	}
	return e.run(ctx, "navigate", u.String(), nil)
}

func (e *Ego) Screenshot(ctx context.Context) (string, error) {
	var output string
	err := e.run(ctx, "screenshot", nil, &output)
	return output, err
}

func (e *Ego) Click(ctx context.Context, x, y float64) error {
	if !(x >= 0 && x < 1 && y >= 0 && y < 1) {
		return errors.New("点击位置超出浏览器画面")
	}
	return e.run(ctx, "click", [2]float64{x, y}, nil)
}

func (e *Ego) Text(ctx context.Context, text string) error {
	if text == "" || len(text) > 8192 {
		return errors.New("请输入 1 到 8192 字节的内容")
	}
	return e.run(ctx, "text", text, nil)
}

func (e *Ego) Key(ctx context.Context, name string) error {
	if _, ok := keys[name]; !ok && name != "Shift+Tab" {
		if len(name) != 1 || !strings.Contains("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", name) {
			return errors.New("不支持此按键")
		}
	}
	return e.run(ctx, "key", name, nil)
}

func (e *Ego) Scroll(ctx context.Context, delta float64) error {
	if math.IsNaN(delta) || math.Abs(delta) > 2000 {
		return errors.New("滚动距离超出范围")
	}
	return e.run(ctx, "scroll", delta, nil)
}

func (e *Ego) run(ctx context.Context, operation string, args, target any) error {
	if e.closed {
		return ErrDisconnected
	}
	request, err := json.Marshal(fields{"operation": operation, "name": e.name, "space": e.space, "args": args})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.executable, "nodejs")
	cmd.Env = browserEnvironment(os.Environ())
	cmd.Stdin = strings.NewReader("const request = " + string(request) + ";\n" + egoScript)
	cmd.WaitDelay = time.Second
	// The CLI may send console output to stderr. Read only our structured
	// response and keep all other CLI diagnostics out of tool results.
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// External error messages can include the page URL or owner input.
	if err != nil {
		return fmt.Errorf("Ego Browser %s failed. Check that Ego Browser is running", operation)
	}
	const prefix = "GODBOT_EGO "
	var body []byte
	for line := range bytes.SplitSeq(output, []byte("\n")) {
		if value, ok := bytes.CutPrefix(line, []byte(prefix)); ok {
			body = value
			break
		}
	}
	var reply struct {
		Error  string
		Result json.RawMessage
	}
	if json.Unmarshal(body, &reply) != nil {
		return errors.New("Ego Browser returned an invalid response")
	}
	switch reply.Error {
	case "missing":
		e.closed = true
		return ErrDisconnected
	case "taken":
		return ErrEgoTaken
	case "address":
		return errors.New("请输入 HTTP 或 HTTPS 网页地址")
	case "switch":
		return errors.New("页面正在切换")
	case "":
		if target == nil {
			return nil
		}
		if len(reply.Result) > 0 && json.Unmarshal(reply.Result, target) == nil {
			return nil
		}
		return errors.New("Ego Browser returned an invalid response")
	default:
		return fmt.Errorf("Ego Browser %s failed", operation)
	}
}

// Inputs are JSON data. The caller cannot choose a TaskSpace, a Page, or a
// script. Matching the unique launch name also protects a reused numeric ID.
const egoScript = `
const { operation, name, space, args } = request;
const send = (reply) => console.log("GODBOT_EGO " + JSON.stringify(reply));

function webPage(raw) {
  if (raw === "about:blank") return true;
  try {
    const url = new URL(raw);
    return ["http:", "https:"].includes(url.protocol) && !url.username && !url.password && raw.length <= 4000;
  } catch {
    return false;
  }
}

async function run() {
  const found = (await listTaskSpaces()).find((item) =>
    item.name === name && item.createdBy === "agent" && (!space || item.id === space)
  );
  if (operation === "open") {
    if (found) return { error: "failed" };
    const task = await taskSpace(name);
    await task.page("p1").goto("about:blank");
    return { result: task.spaceId };
  }
  if (!found) return { error: "missing" };
  if (found.ownership !== "agent") return { error: "taken" };
  const task = await taskSpace(found.id);
  if (task.ownership !== "agent" || task.name !== name) return { error: "taken" };
  if (operation === "close") {
    await task.finish({ keep: [] });
    return {};
  }
  const page = (await task.pages()).find((item) => item.label === "p1");
  if (!page) {
    await task.finish({ keep: [] });
    return { error: "missing" };
  }
  if (operation === "navigate") {
    await page.goto(args, { timeout: 15000 });
    return webPage(await page.url()) ? {} : { error: "address" };
  }
  if (!webPage(await page.url())) return { error: "address" };
  switch (operation) {
    case "page": {
      const { frameTree: { frame } } = await page.cdp("Page.getFrameTree");
      const content = await page.evaluate((withText) => ({
        url: location.href,
        title: document.title.slice(0, 300),
        text: withText ? (document.body?.innerText ?? "").slice(0, 12000) : "",
        width: innerWidth,
        height: innerHeight,
      }), args);
      if (!webPage(content.url)) return { error: "address" };
      if (content.url !== frame.url + (frame.urlFragment ?? "")) return { error: "switch" };
      return { result: { ...content, loader: frame.loaderId } };
    }
    case "screenshot": {
      const { data } = await page.cdp("Page.captureScreenshot", {
        format: "jpeg", quality: 38, fromSurface: true,
      });
      if (!data || data.length > 4 * 1024 * 1024) return { error: "failed" };
      return { result: data };
    }
    case "click": {
      const [width, height] = await page.evaluate(() => [innerWidth, innerHeight]);
      await page.mouse.click(Math.floor(args[0] * width), Math.floor(args[1] * height));
      return {};
    }
    case "text":
      await page.keyboard.insertText(args);
      return {};
    case "key":
      await page.keyboard.press(args);
      return {};
    case "scroll": {
      const [width, height] = await page.evaluate(() => [innerWidth, innerHeight]);
      await page.mouse.move(Math.floor(width / 2), Math.floor(height / 2));
      await page.mouse.wheel(0, args);
      return {};
    }
    default:
      return { error: "failed" };
  }
}

try {
  send(await run());
} catch {
  // An SDK operation also checks ownership. If control changed after our
  // initial read, return the same result as a take-over between operations.
  const task = space && (await listTaskSpaces().catch(() => [])).find((item) => item.id === space && item.name === name);
  send({ error: task && task.ownership !== "agent" ? "taken" : "failed" });
}
`
