package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/im/telegram"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
)

type loopbackTelegramPoll struct {
	offset int64
	answer chan string
	done   chan struct{}
}

type loopbackTelegramSend struct {
	ChatID string `json:"chat_id"`
	Text   string `json:"text"`
	answer chan string
}

func newTelegramLoopback(t *testing.T, token string) (http.RoundTripper, <-chan loopbackTelegramPoll, *atomic.Int64, <-chan loopbackTelegramSend) {
	t.Helper()
	polls := make(chan loopbackTelegramPoll, 16)
	checks := new(atomic.Int64)
	sends := make(chan loopbackTelegramSend, 16)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		const prefix = "/bot"
		if !strings.HasPrefix(req.URL.Path, prefix+token+"/") || req.Method != http.MethodPost {
			t.Error("unexpected request at the loopback Telegram provider")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(req.URL.Path, prefix+token+"/") {
		case "getMe":
			checks.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":123456789,"is_bot":true,"username":"loopback_fixture"}}`))
		case "getUpdates":
			var args struct {
				Offset int64
			}
			if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
				t.Error("could not decode loopback poll")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			poll := loopbackTelegramPoll{args.Offset, make(chan string, 1), make(chan struct{})}
			defer close(poll.done)
			select {
			case polls <- poll:
			case <-req.Context().Done():
				return
			}
			select {
			case reply := <-poll.answer:
				if reply == "conflict" {
					w.WriteHeader(http.StatusConflict)
					_, _ = fmt.Fprint(w, `{"ok":false,"error_code":409}`)
				} else {
					_, _ = fmt.Fprintf(w, `{"ok":true,"result":%s}`, reply)
				}
			case <-req.Context().Done():
			}
		case "sendMessage":
			send := loopbackTelegramSend{answer: make(chan string, 1)}
			if err := json.NewDecoder(req.Body).Decode(&send); err != nil {
				t.Error("could not decode loopback reply")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			select {
			case sends <- send:
			case <-req.Context().Done():
				return
			}
			select {
			case answer := <-send.answer:
				switch answer {
				case "lost":
					w.WriteHeader(http.StatusBadGateway)
				case "refused":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprint(w, `{"ok":false,"error_code":400}`)
				default:
					_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%s}}`, answer)
				}
			case <-req.Context().Done():
			}
		default:
			t.Error("unexpected Telegram API method")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(provider.Close)
	target, err := url.Parse(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	return registrationTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Host != "api.telegram.org" || req.URL.RawQuery != "" {
			return nil, errors.New("unexpected Telegram provider origin")
		}
		loopback := req.Clone(req.Context())
		loopback.URL.Scheme, loopback.URL.Host = target.Scheme, target.Host
		loopback.Host = target.Host
		return provider.Client().Transport.RoundTrip(loopback)
	}), polls, checks, sends
}

func TestTelegramIMOwnerHTTPPollingAndPrivateRouting(t *testing.T) {
	ctx := t.Context()
	transport, polls, checks, sends := newTelegramLoopback(t, fixtureOldIMToken)
	first := telegramIMFixture(t, transport)
	cfg := first.cfg
	const migrated = "im_11223344"
	const migratedSecret = "987654321:synthetic-previous-installation"
	migratedName := imSecretName(migrated, "telegram", "TOKEN")
	seedIMRemoval(t, first, object{migrated: object{
		"id": migrated, "platform": "telegram", "botId": fixtureTelegramBotA, "enabled": true,
		"account": object{"id": "987654321", "name": "@previous"}, "secrets": object{"token": migratedName},
	}}, nil)
	if err := first.setSecret(ctx, migratedName, migratedSecret, "Telegram IM bot"); err != nil {
		t.Fatal(err)
	}
	first.Close()
	cfg.LookupEnv = func(string) (string, bool) { return "", false }
	cfg.HTTPClient = &http.Client{Transport: registrationTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("the isolated fixture has no external model")
	})}
	open := func() *Runtime {
		t.Helper()
		r, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := open()
	service := telegramIMTeam(r)
	post := telegramIMBrowser(t, service)
	request := func(endpoint string, body object) team.Request {
		return team.Request{Endpoint: endpoint, Payload: mustJSON(body)}
	}
	result := func(req team.Request, code string) any {
		t.Helper()
		resp := post(true, req)
		if resp.Code != http.StatusOK || bytes.Contains(resp.Body.Bytes(), []byte(fixtureOldIMToken)) {
			t.Fatalf("%s returned an unexpected HTTP result", req.Endpoint)
		}
		var response team.Reply
		if err := json.Unmarshal(resp.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if code != "" {
			if response.OK || response.Error == nil || response.Error.Code != code {
				t.Fatalf("%s wanted %s, got %+v", req.Endpoint, code, response.Error)
			}
			return nil
		}
		if !response.OK || response.Value == nil {
			t.Fatalf("%s failed: %+v", req.Endpoint, response.Error)
		}
		return *response.Value
	}
	waitPoll := func(offset int64) loopbackTelegramPoll {
		t.Helper()
		select {
		case poll := <-polls:
			if poll.offset != offset {
				t.Fatalf("poll offset = %d, want %d", poll.offset, offset)
			}
			return poll
		case <-time.After(5 * time.Second):
			t.Fatalf("no Telegram poll from offset %d", offset)
			return loopbackTelegramPoll{}
		}
	}
	until := func(description string, ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			if ready() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", description)
	}
	add := request("im-add", object{"platform": "telegram", "botId": fixtureTelegramBotA,
		"fields": object{"token": fixtureOldIMToken}})
	select {
	case <-polls:
		t.Fatal("opening a migrated profile implicitly activated a Telegram poller")
	case <-time.After(100 * time.Millisecond):
	}
	if post(false, add).Code != http.StatusUnauthorized || checks.Load() != 0 {
		t.Fatal("anonymous registration could contact the provider")
	}
	if reply := service.Call(ctx, team.RemotePeer, add); reply.OK || reply.Error == nil || reply.Error.Code != "bot/forbidden" {
		t.Fatal("non-owner registration was not denied")
	}
	conn := obj(result(add, ""))
	id := str(conn["id"])
	if !imConnectionID.MatchString(id) || conn["enabled"] != true {
		t.Fatal("normal owner action did not configure an enabled connection")
	}
	state := func() object { return obj(result(request("state", object{}), "")) }
	status := func() string { return str(obj(obj(state()["imStatus"])[id])["state"]) }
	connection := func() object {
		for _, conn := range objects(obj(state()["im"])["connections"]) {
			if str(conn["id"]) == id {
				return conn
			}
		}
		return nil
	}
	poll := waitPoll(0)
	if status() != "connecting" {
		t.Fatal("a successful getMe alone must not make polling ready")
	}
	poll.answer <- `[{"update_id":100,"message":{"message_id":51,"from":{"id":42,"first_name":"Isolated user"},"chat":{"id":42,"type":"private"},"text":"unapproved content"}}]`
	poll = waitPoll(101)
	until("provider-confirmed readiness and projected pairing request", func() bool {
		return status() == "ready" && len(objects(connection()["requests"])) == 1
	})
	change := func(endpoint string, args object, code string) any {
		t.Helper()
		args["id"] = id
		return result(request(endpoint, args), code)
	}
	change("im-pair", object{"senderId": "42", "allow": true}, "")
	select {
	case sent := <-sends:
		if sent.ChatID != "42" || sent.Text != "Connected — you can talk to "+fixtureTelegramBotA+" now." {
			t.Fatalf("unexpected welcome destination or text: %+v", sent)
		}
		sent.answer <- "407"
	case <-time.After(5 * time.Second):
		t.Fatal("the Telegram provider received no welcome after approval")
	}
	change("im-pair", object{"senderId": "42", "allow": true}, "bot/refused")
	change("im-chat", object{"chatKey": "42", "target": object{"botId": fixtureTelegramBotB}}, "")
	// Reject the dispatch acknowledgement after Prompt accepts the delivery.
	// Explicit retry can finish the same operation in the same Bot part.
	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER hold_telegram_dispatch_ack
		BEFORE DELETE ON records WHEN OLD.collection LIKE 'telegram-direct-deliveries/%'
		BEGIN SELECT RAISE(ABORT,'isolated dispatch acknowledgement failure'); END`); err != nil {
		t.Fatal(err)
	}
	const example = "route this Telegram private message"
	poll.answer <- fmt.Sprintf(`[
		{"update_id":101,"message":{"message_id":52,"from":{"id":42},"chat":{"id":42,"type":"private"},"text":%q}},
		{"update_id":101,"message":{"message_id":53,"from":{"id":42},"chat":{"id":42,"type":"private"},"text":"duplicate must disappear"}},
		{"update_id":102,"message":{"message_id":54,"from":{"id":42},"chat":{"id":-52,"type":"supergroup"},"text":"group must not route"}}
	]`, example+" "+fixtureOldIMToken)

	countUserMessages := func(bot string) int {
		events, err := r.Sessions().Read(ctx, bot, 0)
		if err != nil && !errors.Is(err, session.ErrNotFound) {
			t.Fatal(err)
		}
		count := 0
		for _, event := range events {
			if event.Type != session.TypeUserMessage {
				continue
			}
			if bytes.Contains(event.Data, []byte(fixtureOldIMToken)) || bytes.Contains(event.Data, []byte("unapproved content")) ||
				bytes.Contains(event.Data, []byte("group must not route")) || bytes.Contains(event.Data, []byte("duplicate must disappear")) {
				t.Fatal("private Bot history contains unauthorized data")
			}
			if bytes.Contains(event.Data, []byte(example)) && bytes.Contains(event.Data, []byte("im:telegram:")) {
				count++
			}
		}
		return count
	}
	until("one user message in the explicitly routed Bot history", func() bool {
		return countUserMessages(fixtureTelegramBotB) == 1
	})
	if countUserMessages(fixtureTelegramBotA) != 0 {
		t.Fatal("chat override was not honored")
	}
	until("the failed dispatch acknowledgement", func() bool { return status() == "error" })
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER hold_telegram_dispatch_ack"); err != nil {
		t.Fatal(err)
	}
	change("im-retry", object{}, "")
	poll = waitPoll(103)
	if countUserMessages(fixtureTelegramBotB) != 1 {
		t.Fatal("retry dispatched the same message into the Bot twice")
	}
	clean := func(poll loopbackTelegramPoll) {
		t.Helper()
		select {
		case <-poll.done:
		case <-time.After(5 * time.Second):
			t.Fatal("stopped worker did not cancel its long poll")
		}
	}
	change("im-update", object{"enabled": false}, "")
	clean(poll)
	until("cleared readiness", func() bool { return status() == "" })
	r.Close()
	r = open()
	service = telegramIMTeam(r)
	post = telegramIMBrowser(t, service)
	disabled := connection()
	if disabled["enabled"] != false || status() != "" {
		t.Fatal("disabled connection was not preserved after restart")
	}
	providerChecks := checks.Load()
	for range 2 {
		if got := change("im-retry", object{}, ""); got != true {
			t.Fatalf("retrying a disabled connection returned %v, want true", got)
		}
	}
	select {
	case <-polls:
		t.Fatal("retry started polling a disabled connection")
	case <-time.After(100 * time.Millisecond):
	}
	if checks.Load() != providerChecks || status() != "" || !bytes.Equal(mustJSON(disabled), mustJSON(connection())) {
		t.Fatal("retry contacted the provider or changed the disabled connection")
	}
	change("im-update", object{"enabled": true}, "")
	poll = waitPoll(103)
	poll.answer <- "conflict"
	until("provider conflict", func() bool {
		status := obj(obj(state()["imStatus"])[id])
		return status["state"] == "error" && strings.Contains(str(status["error"]), "active poll or webhook")
	})
	change("im-retry", object{}, "")
	poll = waitPoll(103)
	change("im-unpair", object{"senderId": "42"}, "")
	poll.answer <- `[{"update_id":103,"message":{"message_id":55,"from":{"id":42},"chat":{"id":42,"type":"private"},"text":"revoked route"}}]`
	poll = waitPoll(104)
	if countUserMessages(fixtureTelegramBotB) != 1 || len(objects(connection()["paired"])) != 0 {
		t.Fatal("revocation or one-time routing did not survive restart")
	}
	inbox, err := telegram.NewInbox(r.home, id, fixtureSameAccount)
	if err != nil {
		t.Fatal(err)
	}
	if offset, err := inbox.Cursor(ctx); err != nil || offset != 104 {
		t.Fatalf("committed Telegram cursor = %d, %v", offset, err)
	}
	change("im-remove", object{}, "")
	clean(poll)
	if connection() != nil || status() != "" {
		t.Fatal("removed connection still appears active")
	}
	if _, found := r.secretValue(imSecretName(id, "telegram", "TOKEN")); found {
		t.Fatal("removed connection retained its credential")
	}
	if offset, err := inbox.Cursor(ctx); err != nil || offset != 0 {
		t.Fatalf("removed connection left a Telegram cursor = %d, %v", offset, err)
	}
}
