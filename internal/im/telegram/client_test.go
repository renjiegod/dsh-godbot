package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fixtureToken = "9:loopback_fixture_only"

func fixture(t *testing.T, handle func(http.ResponseWriter, *http.Request, string, map[string]json.RawMessage)) *Client {
	t.Helper()
	const prefix = "/fixture/bot" + fixtureToken + "/"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, prefix) || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected Bot API request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var params map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
			t.Error("invalid fixture request JSON")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		handle(w, r, strings.TrimPrefix(r.URL.Path, prefix), params)
	}))
	t.Cleanup(server.Close)
	c, err := New(Config{Endpoint: server.URL + "/fixture/", Token: fixtureToken, HTTP: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func writeAPI(w http.ResponseWriter, result string) {
	_, _ = fmt.Fprint(w, "{\"ok\":true,\"result\":"+result+"}")
}

func TestLoopbackTelegramMapsFrozenTextAndActions(t *testing.T) {
	const groupKey = "-1009988776655"
	const directID = "9007199254740993"
	var polls atomic.Int32
	var acknowledgements atomic.Int32
	c := fixture(t, func(w http.ResponseWriter, _ *http.Request, method string, params map[string]json.RawMessage) {
		switch method {
		case "getMe":
			writeAPI(w, `{"id":9007199254740997,"username":"review_bot"}`)
		case "getUpdates":
			if string(params["timeout"]) != "50" || string(params["allowed_updates"]) != `["message","callback_query"]` {
				t.Error("poll changed frozen request shape")
			}
			if polls.Add(1) == 2 {
				if string(params["offset"]) != "17" {
					t.Errorf("wrong acknowledgement offset: %s", params["offset"])
				}
				writeAPI(w, "[]")
				return
			}
			if string(params["offset"]) != "10" {
				t.Errorf("wrong starting offset: %s", params["offset"])
			}
			writeAPI(w, `[
				{"update_id":15,"callback_query":{"id":"fixture-click","data":"approve:1","from":{"id":9007199254740993,"first_name":"Pat","last_name":"Lee"},"message":{"message_id":73,"chat":{"id":-1009988776655,"type":"supergroup","title":"Fixture group"}}}},
				{"update_id":9,"message":{"message_id":9,"chat":{"id":7,"type":"private"},"text":"already consumed"}},
				{"update_id":10,"message":{"message_id":71,"chat":{"id":9007199254740993,"type":"private"},"from":{"id":9007199254740993,"username":"fixture_user"},"text":"  Keep direct spacing  "}},
				{"update_id":11,"message":{"message_id":72,"chat":{"id":-1009988776655,"type":"supergroup","title":"Fixture group"},"from":{"id":42,"first_name":"Pat","last_name":"Lee"},"caption":"📎  @review_bot   caption","photo":[{"file_id":"not-fetched"}]}},
				{"update_id":12,"message":{"message_id":81,"chat":{"id":-1009988776655,"type":"supergroup"},"from":{"id":42},"text":"reply without a mention","reply_to_message":{"from":{"id":9007199254740997,"is_bot":true,"username":"review_bot"}}}},
				{"update_id":13,"message":{"message_id":82,"chat":{"id":-1009988776655,"type":"supergroup"},"from":{"id":42},"text":"/review@REVIEW_BOT"}},
				{"update_id":13,"message":{"message_id":83,"chat":{"id":-1009988776655,"type":"supergroup"},"text":"duplicate"}},
				{"update_id":16,"callback_query":{"id":"inline-without-chat","data":"skip"}}
			]`)
		case "answerCallbackQuery":
			if string(params["callback_query_id"]) != `"fixture-click"` {
				t.Error("callback identity changed")
			}
			acknowledgements.Add(1)
			writeAPI(w, "true")
		case "sendMessage":
			var text string
			if string(params["chat_id"]) != `"-1009988776655"` ||
				json.Unmarshal(params["text"], &text) != nil || text != "< literal > & text" ||
				params["parse_mode"] != nil || string(params["reply_markup"]) != `{"inline_keyboard":[[{"callback_data":"approve:1","text":"Approve"}],[{"callback_data":"reject:1","text":"Reject"}]]}` {
				t.Errorf("unexpected plain send payload: %v", params)
			}
			writeAPI(w, `{"message_id":134}`)
		default:
			t.Errorf("unexpected Telegram command %q", method)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	ctx := t.Context()
	account, err := c.Check(ctx)
	if err != nil || account != (Account{ID: "9007199254740997", Name: "@review_bot"}) {
		t.Fatalf("check: %+v %v", account, err)
	}
	batch, err := c.Poll(ctx, 10, account)
	if err != nil || batch.NextOffset != 17 || len(batch.Updates) != 5 || acknowledgements.Load() != 0 {
		t.Fatalf("first batch: %+v %v", batch, err)
	}
	direct, group, reply, command, action := batch.Updates[0].Message, batch.Updates[1].Message,
		batch.Updates[2].Message, batch.Updates[3].Message, batch.Updates[4].Action
	if direct == nil || direct.Chat != (Chat{Key: directID, Kind: "direct", Title: "@fixture_user"}) ||
		direct.Sender != (Sender{ID: directID, Name: "@fixture_user"}) || direct.MessageID != 71 ||
		direct.Text != "  Keep direct spacing  " || direct.Mentioned {
		t.Fatalf("direct message: %+v", direct)
	}
	if group == nil || group.Chat != (Chat{Key: groupKey, Kind: "group", Title: "Fixture group"}) ||
		group.Sender.Name != "Pat Lee" || group.Text != "📎 caption" || !group.Mentioned || !group.HasMedia ||
		reply == nil || !reply.Mentioned || command == nil || !command.Mentioned {
		t.Fatalf("group message or targeting: %+v, %+v, %+v", group, reply, command)
	}
	if action == nil || action.Chat.Key != groupKey || action.Sender.ID != directID || action.Sender.Name != "Pat Lee" ||
		action.CallbackID != "fixture-click" || action.Data != "approve:1" || action.MessageID != 73 {
		t.Fatalf("callback: %+v", action)
	}
	if err := c.AckCallback(ctx, action.CallbackID); err != nil || acknowledgements.Load() != 1 {
		t.Fatalf("callback acknowledgement: count=%d err=%v", acknowledgements.Load(), err)
	}
	if next, err := c.Poll(ctx, batch.NextOffset, account); err != nil || next.NextOffset != 17 || len(next.Updates) != 0 {
		t.Fatalf("empty poll changed its cursor: %+v %v", next, err)
	}
	if id, err := c.SendText(ctx, groupKey, "< literal > & text", []Button{{"Approve", "approve:1"}, {"Reject", "reject:1"}}); err != nil || id != 134 {
		t.Fatalf("send: id=%d err=%v", id, err)
	}
}

func TestLoopbackTelegramRetryLimitsAndUncertainEffects(t *testing.T) {
	t.Run("bounded read recovery", func(t *testing.T) {
		var requests atomic.Int32
		c := fixture(t, func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]json.RawMessage) {
			switch requests.Add(1) {
			case 1:
				_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":2}}`)
			case 2:
				w.WriteHeader(http.StatusBadGateway)
			default:
				writeAPI(w, "[]")
			}
		})
		var waits []time.Duration
		c.wait = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
		batch, err := c.Poll(t.Context(), 37, Account{})
		if err != nil || batch.NextOffset != 37 || requests.Load() != 3 ||
			!slices.Equal(waits, []time.Duration{2 * time.Second, 500 * time.Millisecond}) {
			t.Fatalf("poll recovery: %+v, calls=%d, waits=%v, %v", batch, requests.Load(), waits, err)
		}
	})
	for _, tc := range []struct {
		name, payload  string
		code, requests int
	}{
		{"bounded outage", "", 502, maxReadTries},
		{"another poll is terminal", "", 409, 1},
		{"long retry-after is returned", `{"ok":false,"error_code":429,"parameters":{"retry_after":3600}}`, 429, 1},
		{"invalid cursor batch", `{"ok":true,"result":[{"update_id":9223372036854775807}]}`, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			c := fixture(t, func(w http.ResponseWriter, _ *http.Request, _ string, _ map[string]json.RawMessage) {
				requests.Add(1)
				if tc.payload == "" {
					w.WriteHeader(tc.code)
				}
				_, _ = fmt.Fprint(w, tc.payload)
			})
			c.wait = func(context.Context, time.Duration) error { return nil }
			batch, err := c.Poll(t.Context(), 81, Account{})
			var fault *APIError
			if !errors.As(err, &fault) || fault.Status != tc.code || fault.Unknown || batch.NextOffset != 81 || requests.Load() != int32(tc.requests) {
				t.Fatalf("read failure: %+v, calls=%d, %v", batch, requests.Load(), err)
			}
			if tc.code == 429 && fault.RetryAfter != 3600 {
				t.Fatal("long retry-after was not preserved")
			}
		})
	}

	t.Run("effect is never automatically retried", func(t *testing.T) {
		var requests atomic.Int32
		c := fixture(t, func(w http.ResponseWriter, _ *http.Request, method string, params map[string]json.RawMessage) {
			requests.Add(1)
			if method != "sendMessage" {
				t.Error("unexpected method")
			}
			switch string(params["text"]) {
			case `"unknown network"`:
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
			case `"unknown upstream"`:
				w.WriteHeader(http.StatusBadGateway)
			case `"unknown confirmation"`:
				writeAPI(w, `{"text":"no message id"}`)
			case `"unknown malformed rejection"`:
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprintf(w, "{\"ok\":false,\"error_code\":429,\"parameters\":{\"retry_after\":7},\"description\":%q}", "do not log "+fixtureToken)
			}
		})
		for _, reason := range []string{"unknown network", "unknown upstream", "unknown confirmation", "unknown malformed rejection", "explicit rejection"} {
			_, err := c.SendText(t.Context(), "-1001", reason, nil)
			var fault *APIError
			wantUnknown := strings.HasPrefix(reason, "unknown")
			if !errors.As(err, &fault) || fault.Unknown != wantUnknown || fault.Rejected == wantUnknown || strings.Contains(err.Error(), fixtureToken) ||
				!wantUnknown && (fault.Status != 429 || fault.RetryAfter != 7) {
				t.Fatalf("%s: %+v", reason, err)
			}
		}
		if requests.Load() != 5 {
			t.Fatalf("effect retried: %d requests", requests.Load())
		}
	})
}

func TestLoopbackTelegramStopsRequestsWithoutFollowingRedirects(t *testing.T) {
	for _, bad := range []Config{
		{Token: fixtureToken},
		{Endpoint: "https://127.0.0.1:4412", Token: fixtureToken},
		{Endpoint: "http://localhost:4412", Token: fixtureToken},
		{Endpoint: "http://198.51.100.2:4412", Token: fixtureToken},
		{Endpoint: "http://127.0.0.1:4412", Token: "1:fixture/token"},
		{Endpoint: "http://127.0.0.1:4412?target=ignored", Token: fixtureToken},
	} {
		if _, err := New(bad); !errors.Is(err, ErrInvalid) {
			t.Fatal("unexpectedly allowed an ambiguous endpoint or token")
		}
	}
	var redirected atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer other.Close()
	pollStarted := make(chan struct{})
	c := fixture(t, func(w http.ResponseWriter, r *http.Request, method string, _ map[string]json.RawMessage) {
		if method == "getUpdates" {
			close(pollStarted)
			<-r.Context().Done()
			return
		}
		http.Redirect(w, r, other.URL+"/should-not-be-called", http.StatusTemporaryRedirect)
	})
	if _, err := c.Check(t.Context()); err == nil || redirected.Load() != 0 {
		t.Fatal("a Bot API redirect was followed")
	}
	if _, err := c.SendText(t.Context(), "1", strings.Repeat("📨", 2049), nil); !errors.Is(err, ErrInvalid) {
		t.Fatal("the plain-text UTF-16 limit was skipped")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.Poll(ctx, 1, Account{})
		done <- err
	}()
	select {
	case <-pollStarted:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("the request never reached the local fixture")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("poll after cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the long poll ignored cancellation")
	}
}
