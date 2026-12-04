package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/renjiegod/godbot/internal/browser"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

func TestBotBrowserProfilesAndControl(t *testing.T) {
	if browser.FindExecutable() == "" {
		t.Skip("Chromium or Google Chrome is required")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Isolated account</title><style>input{position:absolute;top:16px;left:16px;width:650px;height:50px}</style>
<input aria-label="Account"><output style="position:absolute;top:95px"></output><script>
const field=document.querySelector('input'), display=document.querySelector('output');
field.value=localStorage.getItem('fixture')||'';display.textContent=field.value||'guest';
field.oninput=()=>{localStorage.setItem('fixture',field.value);display.textContent=field.value};
</script>`)
	}))
	defer site.Close()
	second := seedBot{id: "bot-browser-second", name: "Second screen", model: lead.model}
	h := newG2Host(t, lead, second)
	h.start()
	var dispatched sync.Map
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		for _, marker := range []string{"fixture-read-a", "fixture-read-b", "fixture-refused-takeover", "fixture-persistent-a"} {
			if strings.Contains(call.LastUserInput(), marker) {
				if _, repeated := dispatched.LoadOrStore(marker, true); repeated {
					break
				}
				if marker == "fixture-refused-takeover" {
					return []map[string]any{fakemessages.ToolUse("", "browser_press", map[string]any{"key": "X"})}
				}
				return []map[string]any{fakemessages.ToolUse("", "browser_snapshot", map[string]any{})}
			}
		}
		return "fixture completed"
	})
	partA, partB := h.part(lead.id), h.part(second.id)
	type state struct {
		Open    bool
		Lease   string
		FrameID string
		Control string
		Data    string
	}
	call := func(botID, sessionID, action string, req map[string]any) (state, reply) {
		t.Helper()
		if req == nil {
			req = map[string]any{}
		}
		req["botId"], req["sessionId"], req["action"] = botID, sessionID, "browser."+action
		var out state
		result := h.rpc("dispatch", map[string]any{"request": req}, &out)
		return out, result
	}
	must := func(botID, part, action string, req map[string]any) state {
		t.Helper()
		out, result := call(botID, part, action, req)
		if !result.OK {
			t.Fatalf("browser.%s: %+v", action, result.Error)
		}
		return out
	}
	deny := func(botID, part, action string, req map[string]any) {
		t.Helper()
		if _, result := call(botID, part, action, req); result.OK {
			t.Fatalf("browser.%s unexpectedly authorized", action)
		}
	}
	deny(lead.id, partB, "status", nil)
	deny(lead.id, partB, "open", nil)
	for _, bot := range []struct{ id, part, text string }{
		{lead.id, partA, "account-fixture-first"}, {second.id, partB, "account-fixture-second"},
	} {
		must(bot.id, bot.part, "open", map[string]any{"target": "local"})
		lease := must(bot.id, bot.part, "take", nil).Lease
		deny(bot.id, bot.part, "take", nil)
		observed := must(bot.id, bot.part, "frame", nil)
		if observed.Control != "other" || observed.Lease != "" || len(observed.Data) < 100 {
			t.Fatalf("observer control=%q lease=%q frame length=%d", observed.Control, observed.Lease, len(observed.Data))
		}
		deny(bot.id, bot.part, "input", map[string]any{"frameId": observed.FrameID, "kind": "navigate", "url": site.URL})
		deny(bot.id, bot.part, "input", map[string]any{"lease": lease, "frameId": observed.FrameID, "kind": "navigate", "url": "file:///tmp/fixture"})
		must(bot.id, bot.part, "input", map[string]any{"lease": lease, "frameId": observed.FrameID, "kind": "navigate", "url": site.URL})
		next := must(bot.id, bot.part, "frame", map[string]any{"lease": lease})
		if next.Control != "mine" || next.FrameID == observed.FrameID {
			t.Fatalf("fresh frame received control=%q id=%q", next.Control, next.FrameID)
		}
		deny(bot.id, bot.part, "input", map[string]any{"lease": lease, "frameId": observed.FrameID, "kind": "text", "text": "discard"})
		must(bot.id, bot.part, "input", map[string]any{"lease": lease, "frameId": next.FrameID, "kind": "click", "x": .12, "y": .05})
		must(bot.id, bot.part, "input", map[string]any{"lease": lease, "frameId": next.FrameID, "kind": "text", "text": bot.text})
		if bot.id == lead.id {
			h.call("send", map[string]any{"sessionId": partA, "text": "fixture-refused-takeover"}, nil)
			until(t, "the tool refuses to type while the owner holds the browser", func() bool {
				return browserFixtureResult(h, partA, "taken over", "") && !h.state().PartsRunning[partA]
			})
		}
		must(bot.id, bot.part, "release", map[string]any{"lease": lease})
		deny(bot.id, bot.part, "input", map[string]any{"lease": lease, "frameId": next.FrameID, "kind": "text", "text": "discard"})
	}
	for _, bot := range []struct{ part, marker, own, other string }{
		{partA, "fixture-read-a", "account-fixture-first", "account-fixture-second"},
		{partB, "fixture-read-b", "account-fixture-second", "account-fixture-first"},
	} {
		h.call("send", map[string]any{"sessionId": bot.part, "text": bot.marker}, nil)
		until(t, "each model snapshot sees only its own profile", func() bool {
			return browserFixtureResult(h, bot.part, bot.own, bot.other) && !h.state().PartsRunning[bot.part]
		})
	}
	old := must(lead.id, partA, "take", nil)
	h.restart()
	if must(lead.id, partA, "status", nil).Open {
		t.Fatal("restart left the old viewer open")
	}
	deny(lead.id, partA, "input", map[string]any{"lease": old.Lease, "kind": "text", "text": "discard"})
	must(lead.id, partA, "open", nil)
	lease := must(lead.id, partA, "take", nil).Lease
	frame := must(lead.id, partA, "frame", map[string]any{"lease": lease})
	must(lead.id, partA, "input", map[string]any{"lease": lease, "frameId": frame.FrameID, "kind": "navigate", "url": site.URL})
	must(lead.id, partA, "release", map[string]any{"lease": lease})
	before := len(h.events(partA))
	h.call("send", map[string]any{"sessionId": partA, "text": "fixture-persistent-a"}, nil)
	until(t, "browser profile retains its own data after reopening", func() bool {

		events := h.events(partA)
		for _, event := range events[before:] {
			payload := string(event.Data)
			if event.Type == "tool/result" && strings.Contains(payload, "account-fixture-first") && !strings.Contains(payload, "account-fixture-second") {
				return true
			}
		}
		return false
	})
}

func browserFixtureResult(h *g2Host, part, want, reject string) bool {
	for _, event := range h.events(part) {
		value := string(event.Data)
		if event.Type == "tool/result" && strings.Contains(value, want) && (reject == "" || !strings.Contains(value, reject)) {
			return true
		}
	}
	return false
}

func TestBotUsesEgoBrowserByDefault(t *testing.T) {
	if os.Getenv("GODBOT_TEST_EGO_BROWSER") != "1" {
		t.Skip("set GODBOT_TEST_EGO_BROWSER=1 to use the desktop Ego Browser")
	}
	if browser.FindEgoExecutable() == "" {
		t.Fatal("Ego Browser CLI is required")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<title>Ego fixture page</title><h1>Read by the Godbot Ego tool</h1>")
	}))
	defer site.Close()
	h := newG2Host(t)
	h.start()
	part := h.part(lead.id)
	var dispatched sync.Map
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		for _, marker := range []string{"ego-before-open", "ego-after-open", "ego-during-takeover"} {
			if !strings.Contains(input, marker) {
				continue
			}
			if _, repeated := dispatched.LoadOrStore(marker, true); !repeated {
				return []map[string]any{fakemessages.ToolUse("", "browser_open", map[string]any{"url": site.URL})}
			}
		}
		return "fixture completed"
	})
	type response struct {
		Target, Lease, Control, Data string
		Open                         bool
		Targets                      []string
	}
	dispatch := func(action, lease string) response {
		t.Helper()
		var out response
		result := h.rpc("dispatch", map[string]any{"request": map[string]any{
			"action": "browser." + action, "botId": lead.id, "sessionId": part, "lease": lease,
		}}, &out)
		if !result.OK {
			t.Fatalf("browser.%s: %+v", action, result.Error)
		}
		return out
	}
	send := func(marker, want string) {
		t.Helper()
		h.call("send", map[string]any{"sessionId": part, "text": marker}, nil)
		until(t, want, func() bool {
			return browserFixtureResult(h, part, want, "") && !h.state().PartsRunning[part]
		})
	}
	if status := dispatch("status", ""); status.Target != "ego" || status.Open || len(status.Targets) == 0 || status.Targets[0] != "ego" {
		t.Fatalf("new Bot should select Ego before opening: %+v", status)
	}
	send("ego-before-open", "BROWSER_NOT_ENABLED")
	if opened := dispatch("open", ""); !opened.Open || opened.Target != "ego" {
		t.Fatalf("opening the default target must start Ego: %+v", opened)
	}
	send("ego-after-open", "Read by the Godbot Ego tool")
	lease := dispatch("take", "").Lease
	if frame := dispatch("frame", lease); lease == "" || frame.Control != "mine" || frame.Target != "ego" || len(frame.Data) < 100 {
		t.Fatalf("viewer could not take over or render Ego: lease=%t control=%q target=%q bytes=%d", lease != "", frame.Control, frame.Target, len(frame.Data))
	}
	send("ego-during-takeover", "BROWSER_TAKEN_OVER")
	dispatch("release", lease)
	dispatch("close", "")
	if status := dispatch("status", ""); status.Open || status.Target != "ego" {
		t.Fatalf("closing must retain the selected target: %+v", status)
	}
}
