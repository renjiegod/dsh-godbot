package app

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

func TestFrozenFeedAuthAndPayload(t *testing.T) {
	worker := seedBot{id: "bot-worker", name: "Worker", model: lead.model}
	h := newG2Host(t, lead, worker)
	h.start()
	feed := h.base + "/api/godbot/team/feed"
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	request := func(client *http.Client, origin string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, feed, nil)
		if err != nil {
			t.Fatal(err)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	for _, test := range []struct {
		client *http.Client
		origin string
		status int
	}{
		{http.DefaultClient, "", http.StatusUnauthorized},
		{h.client, "https://foreign.invalid", http.StatusForbidden},
	} {
		response := request(test.client, test.origin)
		response.Body.Close()
		if response.StatusCode != test.status {
			t.Fatalf("feed authentication HTTP %d, want %d", response.StatusCode, test.status)
		}
	}
	response := request(h.client, h.base)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("authorized feed: %s, %s", response.Status, response.Header.Get("Content-Type"))
	}
	scanner := bufio.NewScanner(response.Body)
	frame := func() (string, map[string]any) {
		t.Helper()
		var name string
		var data map[string]any
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" && name != "" {
				return name, data
			}
			if value, ok := strings.CutPrefix(line, "event: "); ok {
				name = value
			}
			if value, ok := strings.CutPrefix(line, "data: "); ok {
				if err := json.Unmarshal([]byte(value), &data); err != nil {
					t.Fatal(err)
				}
			}
		}
		t.Fatalf("feed ended while waiting for %s: %v", name, scanner.Err())
		return "", nil
	}
	if name, _ := frame(); name != "hello" {
		t.Fatal("the feed did not start with hello")
	}
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if strings.Contains(call.LastUserInput(), "wire-delegated-group") {
			return "group reply shown in the group"
		}
		return "bot response on the direct feed"
	})
	const requestID = "direct-feed-request"
	h.call("send", map[string]any{"sessionId": lead.id, "text": "direct message on the feed", "requestId": requestID}, nil)
	for _, expected := range []struct{ kind, text string }{{"user", "direct message on the feed"}, {"bot", "bot response on the direct feed"}} {
		for {
			name, data := frame()
			if name != "message" {
				continue
			}
			item, _ := data["item"].(map[string]any)
			if item["text"] != expected.text {
				continue
			}
			wantKeys := 4
			if expected.kind == "bot" {
				wantKeys++
				if _, ok := item["turn"].(float64); !ok {
					t.Fatalf("assistant item has no turn: %v", item)
				}
			}
			if data["botId"] != lead.id || data["sessionId"] != lead.id || len(data) != 3 || len(item) != wantKeys ||
				item["kind"] != expected.kind || item["seq"] == nil || item["time"] == nil {
				t.Fatalf("wrong %s message event: %v", expected.kind, data)
			}
			break
		}
	}
	var chat struct {
		Items []struct{ Kind, RequestID string }
	}
	h.call("chat", map[string]any{"botId": lead.id, "includeRequestIds": true}, &chat)
	if !slices.ContainsFunc(chat.Items, func(item struct{ Kind, RequestID string }) bool {
		return item.Kind == "user" && item.RequestID == requestID
	}) {
		t.Fatal("the opt-in chat response did not echo the message request ID")
	}
	var group struct {
		ID string `json:"id"`
	}
	h.call("create-room", map[string]any{"name": "Feed room", "members": []string{lead.id, worker.id}}, &group)
	h.call("send", map[string]any{"sessionId": group.ID, "text": "wire-delegated-group"}, nil)
	for {
		name, data := frame()
		if name == "message" {
			item, _ := data["item"].(map[string]any)
			if data["sessionId"] == group.ID || item["text"] == "group reply shown in the group" || item["text"] == "wire-delegated-group" {
				t.Fatalf("the group leaked onto the direct-chat feed: %v", data)
			}
		}
		if name == "room" {
			if len(data) != 1 || data["roomId"] != group.ID {
				t.Fatalf("unexpected group feed payload: %v", data)
			}
			break
		}
	}
}
