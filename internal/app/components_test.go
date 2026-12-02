package app

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// A published card follows both its Bot grant and each data-function grant.
// A saved answer stays tied to the displayed blueprint across a host restart.
func TestPublishedComponentGrantsAndViewReply(t *testing.T) {
	h := newG2Host(t)
	h.start()
	const name = "release-review"
	const actionID = "approval"
	action := func(op string, fields map[string]any, out any) reply {
		fields["action"] = "components." + op
		fields["name"] = name
		return h.rpc("dispatch", map[string]any{"request": fields}, out)
	}
	must := func(op string, fields map[string]any) {
		t.Helper()
		if result := action(op, fields, nil); !result.OK {
			t.Fatalf("components.%s: %+v", op, result.Error)
		}
	}
	must("save", map[string]any{"template": map[string]any{
		"title": "Release review", "parameters": map[string]string{"evidence": "string"}, "functions": []string{"bot-status"},
		"view": map[string]any{"type": "stack", "children": []map[string]any{
			{"type": "text", "text": "{{bot_name}} · {{evidence}}"},
			{"type": "confirm", "id": actionID, "confirmLabel": "Approve release"},
		}},
	}})
	must("publish", map[string]any{})
	must("grants", map[string]any{"bots": []string{lead.id}, "functions": []string{}})

	var used sync.Map
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		input := call.LastUserInput()
		if strings.Contains(input, "answer_to_pending_view") && strings.Contains(input, "confirmed") {
			return "review accepted by fixture"
		}
		for _, marker := range []string{"verify-without-grant", "verify-with-grant"} {
			if strings.Contains(input, marker) {
				if _, seen := used.LoadOrStore(marker, true); !seen {
					return []map[string]any{fakemessages.ToolUse("", "show_component", map[string]any{
						"name": name, "values": map[string]string{"evidence": "isolated fixture"},
					})}
				}
			}
		}
		return "fixture fallback"
	})
	part := h.part(lead.id)
	type view struct {
		ID    string
		Title string
		View  json.RawMessage
	}
	state := func() view {
		var state struct{ Views map[string]view }
		h.call("state", nil, &state)
		return state.Views[part]
	}
	send := func(text string) {
		h.call("send", map[string]any{"sessionId": part, "text": text}, nil)
	}
	send("verify-without-grant")
	until(t, "the denied card returns an explicit tool error", func() bool {
		for _, event := range h.events(part) {
			if event.Type == "tool/result" && bytes.Contains(event.Data, []byte("组件没有数据函数授权")) {
				return true
			}
		}
		return false
	})
	if pending := state(); pending.ID != "" {
		t.Fatalf("denied component opened a card: %+v", pending)
	}
	must("grants", map[string]any{"bots": []string{lead.id}, "functions": []string{"bot-status"}})
	send("verify-with-grant")
	var pending view
	until(t, "the authorized card is rendered with Bot data", func() bool {
		pending = state()
		return pending.ID != "" && strings.Contains(string(pending.View), lead.name+" · isolated fixture")
	})

	h.restart()
	if current := state(); current.ID != pending.ID || !bytes.Equal(current.View, pending.View) {
		t.Fatalf("card after restart: %+v", current)
	}
	response := map[string]any{"sessionId": part, "viewId": pending.ID,
		"action": actionID, "values": map[string]any{"confirmed": "true"}}
	if invalid := h.try("view-reply", response); invalid.OK || state().ID != pending.ID {
		t.Fatalf("invalid answer consumed the card: %+v", invalid)
	}
	response["values"] = map[string]any{"confirmed": true}
	h.call("view-reply", response, nil)
	if duplicate := h.try("view-reply", response); duplicate.OK || duplicate.Error == nil || duplicate.Error.Code != "bot/stale" {
		t.Fatalf("the same card was answered twice: %+v", duplicate)
	}
	until(t, "the Bot received the accepted card", func() bool {
		for _, item := range h.chat(lead.id, nil) {
			if strings.Contains(item.Text, "review accepted by fixture") {
				return true
			}
		}
		return false
	})
}
