package browser

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"strings"
	"time"
)

type Page struct {
	Loader string
	URL    string
	Title  string
	Text   string
	Width  int
	Height int
}

func (c *Chromium) Page(ctx context.Context, text bool) (Page, error) {
	var tree struct {
		FrameTree struct {
			Frame struct {
				LoaderID string
				URL      string
			}
		}
	}
	if err := c.call(ctx, "Page.getFrameTree", nil, &tree); err != nil {
		return Page{}, err
	}
	page := Page{Loader: tree.FrameTree.Frame.LoaderID, URL: tree.FrameTree.Frame.URL, Width: Width, Height: Height}
	if page.URL != "about:blank" {
		if _, err := webAddress(page.URL); err != nil {
			return Page{}, err
		}
	}
	const titleSource = "({title: document.title.slice(0, 300)})"
	const textSource = "({title: document.title.slice(0, 300), text: (document.body?.innerText || '').slice(0, 12000)})"
	source := titleSource
	if text {
		source = textSource
	}
	var content struct{ Title, Text string }
	if err := c.evaluate(ctx, source, &content); err != nil {
		return Page{}, err
	}
	page.Title, page.Text = content.Title, content.Text
	return page, nil
}

func (c *Chromium) evaluate(ctx context.Context, source string, target any) error {
	var response struct {
		Result struct {
			Value json.RawMessage
		}
		ExceptionDetails json.RawMessage
	}
	args := fields{"expression": source, "returnByValue": true, "silent": true}
	if err := c.call(ctx, "Runtime.evaluate", args, &response); err != nil {
		return err
	}
	if len(response.ExceptionDetails) != 0 || len(response.Result.Value) == 0 {
		return errors.New("页面正在切换")
	}
	return json.Unmarshal(response.Result.Value, target)
}

func webAddress(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || len(raw) > 4000 {
		return nil, errors.New("请输入 HTTP 或 HTTPS 网页地址")
	}
	return u, nil
}

func (c *Chromium) Navigate(ctx context.Context, raw string) error {
	u, err := webAddress(raw)
	if err != nil {
		return err
	}
	var nav struct{ ErrorText, LoaderID string }
	if err := c.call(ctx, "Page.navigate", fields{"url": u.String()}, &nav); err != nil {
		return err
	}
	if nav.ErrorText != "" {
		return errors.New("BROWSER_NAVIGATION_FAILED: 无法打开所选网页")
	}
	if nav.LoaderID == "" { // Same-document navigation.
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()
	for {
		var ready struct{ State, Location string }
		err := c.evaluate(ctx, "({state: document.readyState, location: location.href})", &ready)
		if err == nil && ready.State != "loading" && ready.Location != "about:blank" {
			if _, err := webAddress(ready.Location); err != nil {
				return err
			}
			// A previous document can survive briefly while navigation commits.
			if page, err := c.Page(ctx, false); err == nil && page.Loader == nav.LoaderID {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (c *Chromium) Screenshot(ctx context.Context) (string, error) {
	var result struct{ Data string }
	if err := c.call(ctx, "Page.captureScreenshot", fields{"format": "jpeg", "quality": 38, "fromSurface": true}, &result); err != nil {
		return "", err
	}
	return result.Data, nil
}

func (c *Chromium) Click(ctx context.Context, x, y float64) error {
	if !(x >= 0 && x < 1 && y >= 0 && y < 1) {
		return errors.New("点击位置超出浏览器画面")
	}
	p := fields{"x": math.Floor(x * Width), "y": math.Floor(y * Height), "button": "left", "clickCount": 1, "type": "mousePressed"}
	if err := c.call(ctx, "Input.dispatchMouseEvent", p, nil); err != nil {
		return err
	}
	p["type"] = "mouseReleased"
	return c.call(ctx, "Input.dispatchMouseEvent", p, nil)
}

func (c *Chromium) Text(ctx context.Context, text string) error {
	if text == "" || len(text) > 8192 {
		return errors.New("请输入 1 到 8192 字节的内容")
	}
	return c.call(ctx, "Input.insertText", fields{"text": text}, nil)
}

type key struct {
	code       int
	name, text string
}

var keys = map[string]key{
	"Enter": {13, "Enter", "\r"}, "Tab": {9, "Tab", ""}, "Escape": {27, "Escape", ""},
	"Backspace": {8, "Backspace", ""}, "Delete": {46, "Delete", ""},
	"ArrowLeft": {37, "ArrowLeft", ""}, "ArrowUp": {38, "ArrowUp", ""},
	"ArrowRight": {39, "ArrowRight", ""}, "ArrowDown": {40, "ArrowDown", ""},
	"Home": {36, "Home", ""}, "End": {35, "End", ""},
	"PageUp": {33, "PageUp", ""}, "PageDown": {34, "PageDown", ""},
}

func (c *Chromium) Key(ctx context.Context, name string) error {
	modifiers := 0
	if name == "Shift+Tab" {
		modifiers = 8
		name = "Tab"
	}
	k, ok := keys[name]
	if !ok {
		if len(name) != 1 || !strings.Contains("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", name) {
			return errors.New("不支持此按键")
		}
		k = key{code: int(strings.ToUpper(name)[0]), name: name, text: name}
	}
	args := fields{"type": "keyDown", "key": k.name, "text": k.text, "windowsVirtualKeyCode": k.code, "modifiers": modifiers}
	if err := c.call(ctx, "Input.dispatchKeyEvent", args, nil); err != nil {
		return err
	}
	delete(args, "text")
	args["type"] = "keyUp"
	return c.call(ctx, "Input.dispatchKeyEvent", args, nil)
}

func (c *Chromium) Scroll(ctx context.Context, delta float64) error {
	if math.IsNaN(delta) || math.Abs(delta) > 2000 {
		return errors.New("滚动距离超出范围")
	}
	return c.call(ctx, "Input.dispatchMouseEvent",
		fields{"type": "mouseWheel", "x": Width / 2, "y": Height / 2, "deltaX": 0, "deltaY": delta}, nil)
}
