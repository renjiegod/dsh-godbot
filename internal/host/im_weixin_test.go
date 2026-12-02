package host

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/im/weixin"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
)

const (
	fixtureWeixinToken   = "isolated-ilink-synthetic-credential"
	fixtureWeixinRenewed = "isolated-ilink-replacement-credential"
	fixtureWeixinBot     = "fixture-bot@im.wechat"
	fixtureWeixinOwner   = "fixture-scanner@im.wechat"
	fixtureWeixinCode    = "opaque +/=?test-only"
	fixtureWeixinQRImage = "fixture:ilink-qr-code"
)

type weixinFixturePoll struct {
	cursor string
	token  string
	answer chan string
	done   chan struct{}
}

type weixinFixtureSend struct {
	recipient, token, clientID, text string
	answer                           chan string
}

type weixinFixture struct {
	transport http.RoundTripper
	mode      atomic.Int32
	qrs       atomic.Int32
	waits     atomic.Int32
	starts    atomic.Int32
	polls     chan weixinFixturePoll
	sends     chan weixinFixtureSend
}

func newWeixinFixture(t *testing.T) *weixinFixture {
	t.Helper()
	fixture := &weixinFixture{polls: make(chan weixinFixturePoll, 16), sends: make(chan weixinFixtureSend, 16)}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("iLink-App-Id") != "bot" || req.Header.Get("iLink-App-ClientVersion") != "132102" {
			t.Error("iLink client identity changed")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path == "/ilink/bot/get_bot_qrcode" || req.URL.Path == "/ilink/bot/get_qrcode_status" {
			if req.Header.Get("Authorization") != "" || req.Header.Get("X-WECHAT-UIN") != "" {
				t.Error("QR request carried a session credential")
			}
			if req.URL.Path == "/ilink/bot/get_bot_qrcode" {
				var body struct {
					Tokens []string `json:"local_token_list"`
				}
				if req.Method != http.MethodPost || req.URL.Query().Get("bot_type") != "3" ||
					json.NewDecoder(req.Body).Decode(&body) != nil || body.Tokens == nil || len(body.Tokens) != 0 {
					t.Error("invalid QR start request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				fixture.qrs.Add(1)
				switch fixture.mode.Load() {
				case 6:
					_, _ = fmt.Fprintf(w, `{"qrcode":%q,"qrcode_img_content":%q}`, fixtureWeixinCode, strings.Repeat("甲", 778))
				case 7:
					_, _ = fmt.Fprintf(w, `{"qrcode":%q}`, strings.Repeat("x", 2332))
				default:
					_, _ = fmt.Fprintf(w, `{"qrcode":%q,"qrcode_img_content":%q}`, fixtureWeixinCode, fixtureWeixinQRImage)
				}
				return
			}
			if req.Method != http.MethodGet || req.URL.Query().Get("qrcode") != fixtureWeixinCode {
				t.Error("invalid QR status request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fixture.waits.Add(1)
			switch fixture.mode.Load() {
			case 0:
				_, _ = fmt.Fprint(w, `{"status":"wait"}`)
			case 1:
				_, _ = fmt.Fprint(w, `{"status":"scaned_but_redirect"}`)
			case 2:
				_, _ = fmt.Fprintf(w, `{"status":"confirmed","ilink_bot_id":%q,"ilink_user_id":%q,"baseurl":"https://other.invalid/","bot_token":%q}`, fixtureWeixinBot, fixtureWeixinOwner, fixtureWeixinToken)
			case 3:
				_, _ = fmt.Fprintf(w, `{"status":"confirmed","ilink_bot_id":%q,"ilink_user_id":%q,"baseurl":"https://ilinkai.weixin.qq.com","bot_token":%q}`, fixtureWeixinBot, fixtureWeixinOwner, fixtureWeixinToken)
			case 4:
				_, _ = fmt.Fprint(w, `{"status":"invalid"}`)
			case 5:
				w.Header().Set("Location", "https://other.invalid/")
				w.WriteHeader(http.StatusTemporaryRedirect)
			case 8:
				_, _ = fmt.Fprintf(w, `{"status":"confirmed","ilink_bot_id":%q,"ilink_user_id":"not-the-scanner","bot_token":%q}`, fixtureWeixinBot, fixtureWeixinRenewed)
			case 9:
				_, _ = fmt.Fprintf(w, `{"status":"confirmed","ilink_bot_id":%q,"ilink_user_id":%q,"bot_token":%q}`, fixtureWeixinBot, fixtureWeixinOwner, fixtureWeixinRenewed)
			}
			return
		}
		encoded, err := base64.StdEncoding.DecodeString(req.Header.Get("X-WECHAT-UIN"))
		_, numeric := strconv.ParseUint(string(encoded), 10, 32)
		token, bearer := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		if !bearer || (token != fixtureWeixinToken && token != fixtureWeixinRenewed) ||
			req.Header.Get("AuthorizationType") != "ilink_bot_token" || err != nil || numeric != nil || req.Method != http.MethodPost {
			t.Error("running iLink request did not carry the frozen authentication")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct {
			Info struct {
				Version string `json:"channel_version"`
			} `json:"base_info"`
			Cursor *string         `json:"get_updates_buf"`
			Send   json.RawMessage `json:"msg"`
		}
		if json.NewDecoder(req.Body).Decode(&body) != nil || body.Info.Version != "godbot" {
			t.Error("runtime request missing base_info")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.URL.Path {
		case "/ilink/bot/msg/notifystart":
			fixture.starts.Add(1)
			_, _ = fmt.Fprint(w, `{"errcode":0}`)
		case "/ilink/bot/getupdates":
			if body.Cursor == nil || fixture.starts.Load() == 0 {
				t.Error("iLink must open the session before polling")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			poll := weixinFixturePoll{cursor: *body.Cursor, token: token, answer: make(chan string, 1), done: make(chan struct{})}
			defer close(poll.done)
			select {
			case fixture.polls <- poll:
			case <-req.Context().Done():
				return
			}
			select {
			case out := <-poll.answer:
				_, _ = fmt.Fprint(w, out)
			case <-req.Context().Done():
			}
		case "/ilink/bot/sendmessage":
			var message struct {
				From  string `json:"from_user_id"`
				To    string `json:"to_user_id"`
				ID    string `json:"client_id"`
				Type  int    `json:"message_type"`
				State int    `json:"message_state"`
				Token string `json:"context_token"`
				Items []struct {
					Type int                   `json:"type"`
					Text struct{ Text string } `json:"text_item"`
				} `json:"item_list"`
			}
			if json.Unmarshal(body.Send, &message) != nil || message.From != "" || message.Type != 2 || message.State != 2 ||
				len(message.Items) != 1 || message.Items[0].Type != 1 || message.Token == "" {
				t.Error("invalid iLink private text envelope")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			sent := weixinFixtureSend{recipient: message.To, token: message.Token, clientID: message.ID,
				text: message.Items[0].Text.Text, answer: make(chan string, 1)}
			select {
			case fixture.sends <- sent:
			case <-req.Context().Done():
				return
			}
			select {
			case out := <-sent.answer:
				if out == "lost" {
					w.WriteHeader(http.StatusBadGateway)
				} else {
					_, _ = fmt.Fprint(w, out)
				}
			case <-req.Context().Done():
			}
		default:
			t.Error("unexpected iLink request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(provider.Close)
	target, err := url.Parse(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	fixture.transport = registrationTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Host != "ilinkai.weixin.qq.com" {
			t.Error("unexpected iLink egress")
			return nil, errors.New("fixture requires a fixed HTTPS origin")
		}
		local := req.Clone(req.Context())
		local.URL.Scheme, local.URL.Host = target.Scheme, target.Host
		local.Host = target.Host
		return provider.Client().Transport.RoundTrip(local)
	})
	return fixture
}

func TestWeixinOwnerQRAndDirectPollingOnLoopback(t *testing.T) {
	ctx := t.Context()
	fixture := newWeixinFixture(t)
	setup := telegramIMFixture(t, nil)
	cfg := setup.cfg
	cfg.weixinTransport = fixture.transport
	cfg.LookupEnv = func(string) (string, bool) { return "", false }
	cfg.HTTPClient = &http.Client{Transport: registrationTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("the isolated fixture has no external model")
	})}
	setup.Close()
	open := func() (*Runtime, *team.Service) {
		t.Helper()
		r, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		return r, telegramIMTeam(r)
	}
	r, svc := open()
	post := telegramIMBrowser(t, svc)
	payload := func(endpoint string, args object) team.Request {
		return team.Request{Endpoint: endpoint, Payload: mustJSON(args)}
	}
	receive := func(response *httptest.ResponseRecorder) team.Reply {
		t.Helper()
		var data team.Reply
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &data) != nil ||
			bytes.Contains(response.Body.Bytes(), []byte(fixtureWeixinToken)) || bytes.Contains(response.Body.Bytes(), []byte(fixtureWeixinRenewed)) {
			t.Fatal("invalid HTTP response or leaked credential")
		}
		return data
	}
	call := func(endpoint string, args object, code string) any {
		t.Helper()
		result := receive(post(true, payload(endpoint, args)))
		if code != "" {
			if result.OK || result.Error == nil || result.Error.Code != code {
				t.Fatalf("%s wanted %s, got %+v", endpoint, code, result.Error)
			}
			return nil
		}
		if !result.OK || result.Value == nil {
			t.Fatalf("%s failed: %+v", endpoint, result.Error)
		}
		return *result.Value
	}
	pollAt := func(cursor string) weixinFixturePoll {
		t.Helper()
		select {
		case poll := <-fixture.polls:
			if poll.cursor != cursor {
				t.Fatalf("iLink poll cursor = %q, want %q", poll.cursor, cursor)
			}
			return poll
		case <-time.After(7 * time.Second):
			t.Fatalf("no iLink poll at cursor %q", cursor)
			return weixinFixturePoll{}
		}
	}
	until := func(description string, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(7 * time.Second)
		for time.Now().Before(deadline) {
			if condition() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", description)
	}
	startBody := object{"platform": "weixin", "botId": fixtureTelegramBotA}
	if post(false, payload("im-login-start", startBody)).Code != http.StatusUnauthorized {
		t.Fatal("unauthenticated QR action")
	}
	remote := svc.Call(ctx, team.RemotePeer, payload("im-login-start", startBody))
	if remote.OK || remote.Error == nil || remote.Error.Code != "bot/forbidden" || fixture.qrs.Load() != 0 {
		t.Fatal("remote non-owner could open a QR attempt")
	}
	for _, device := range []string{"fixture-paired-phone-a", "fixture-paired-phone-b"} {
		result := svc.Call(team.WithPhoneDevice(ctx, device), team.PhoneOwner, payload("im-login-start", startBody))
		if result.OK || result.Error == nil || result.Error.Code != "bot/forbidden" || fixture.qrs.Load() != 0 {
			t.Fatal("linked phone could open browser-only QR login")
		}
	}
	for _, mode := range []int32{6, 7} {
		fixture.mode.Store(mode)
		call("im-login-start", startBody, "bot/refused")
	}
	fixture.mode.Store(0)
	start := obj(call("im-login-start", startBody, ""))
	login := str(start["loginId"])
	if !weixinLoginID.MatchString(login) || start["qr"] != fixtureWeixinQRImage || start["botId"] != fixtureTelegramBotA {
		t.Fatal("QR public response does not match the frozen contract")
	}
	wait := object{"loginId": login, "botId": fixtureTelegramBotA}
	if result := obj(call("im-login-wait", object{"loginId": login, "botId": fixtureTelegramBotB}, "")); result["status"] != "expired" {
		t.Fatal("a different Bot could consume the QR attempt")
	}
	for _, device := range []string{"fixture-paired-phone-a", "fixture-paired-phone-b"} {
		result := svc.Call(team.WithPhoneDevice(ctx, device), team.PhoneOwner, payload("im-login-wait", wait))
		if result.OK || result.Error == nil || result.Error.Code != "bot/forbidden" || fixture.waits.Load() != 0 {
			t.Fatal("linked phone could consume the browser's QR attempt")
		}
	}
	if result := obj(call("im-login-wait", wait, "")); result["status"] != "waiting" {
		t.Fatal("wrong waiting status")
	}
	fixture.mode.Store(1)
	if result := obj(call("im-login-wait", wait, "")); result["status"] != "scanned" {
		t.Fatal("wrong scanned status")
	}
	fixture.mode.Store(5)
	call("im-login-wait", wait, "bot/refused")
	fixture.mode.Store(2)
	call("im-login-wait", wait, "bot/refused")
	if fixture.starts.Load() != 0 {
		t.Fatal("invalid confirmation activated an iLink connection")
	}

	fixture.mode.Store(3)
	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER fail_weixin_confirmation BEFORE INSERT ON records
		WHEN NEW.collection='weixin-login-receipts' BEGIN SELECT RAISE(ABORT,'isolated confirmation failure'); END`); err != nil {
		t.Fatal(err)
	}
	call("im-login-wait", wait, "bot/internal")
	if items, err := cfg.Vault.Items(); err != nil || len(items) != 0 || fixture.starts.Load() != 0 {
		t.Fatal("failed confirmation left an active connection or orphaned credential")
	}
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER fail_weixin_confirmation"); err != nil {
		t.Fatal(err)
	}
	before := fixture.waits.Load()
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- post(true, payload("im-login-wait", wait)) }()
	}
	var id string
	for range 2 {
		result := receive(<-results)
		if !result.OK || result.Value == nil || obj(*result.Value)["status"] != "done" {
			t.Fatalf("retry confirmation failed: %+v", result.Error)
		}
		got := str(obj(*result.Value)["id"])
		if !imConnectionID.MatchString(got) || id != "" && got != id {
			t.Fatal("concurrent confirmation created a second connection")
		}
		id = got
	}
	if fixture.waits.Load() != before {
		t.Fatal("confirmed provider exchange was repeated during durable retry")
	}
	state := func() object { return obj(call("state", object{}, "")) }
	conn := func() object {
		for _, row := range objects(obj(state()["im"])["connections"]) {
			if str(row["id"]) == id {
				return row
			}
		}
		return nil
	}
	phase := func() string { return str(obj(obj(state()["imStatus"])[id])["state"]) }
	row := conn()
	if row == nil || row["enabled"] != true || row["platform"] != "weixin" || row["botId"] != fixtureTelegramBotA ||
		len(objects(row["paired"])) != 1 || objects(row["paired"])[0]["id"] != fixtureWeixinOwner ||
		obj(obj(row["chats"])[fixtureWeixinOwner])["kind"] != "direct" {
		t.Fatal("confirmation did not create the enabled scanner-owned private route")
	}
	if len(strs(row["secrets"])) != 1 || strs(row["secrets"])[0] != "token" || obj(row["settings"])["baseUrl"] != strings.TrimSuffix(weixin.Origin, "/") {
		t.Fatal("normal state has an invalid credential projection")
	}
	poll := pollAt("")
	if phase() != "connecting" {
		t.Fatal("QR confirmation alone must not signal readiness")
	}
	poll.answer <- "{}"
	until("invalid poll error", func() bool { return phase() == "error" })
	call("im-retry", object{"id": id}, "")
	poll = pollAt("")
	poll.answer <- fmt.Sprintf(`{"msgs":[],"get_updates_buf":%q}`, fixtureWeixinToken)
	until("credential-bearing cursor rejected", func() bool {
		_, found, err := r.home.ReadRecord(ctx, weixinCursors, id)
		return phase() == "error" && err == nil && !found
	})
	call("im-retry", object{"id": id}, "")
	poll = pollAt("")
	poll.answer <- `{"msgs":[],"get_updates_buf":"stable+cursor/1"}`
	poll = pollAt("stable+cursor/1")
	if phase() != "ready" {
		t.Fatal("validated committed getupdates did not make the connection ready")
	}

	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER fail_weixin_dispatch_ack BEFORE DELETE ON records
		WHEN OLD.collection LIKE 'weixin-pending/%' BEGIN SELECT RAISE(ABORT,'isolated message acknowledgement failure'); END`); err != nil {
		t.Fatal(err)
	}
	const directive = "route this one private WeChat message"
	message := func(sender, recipient, id, text string) string {
		return fmt.Sprintf(`{"from_user_id":%q,"to_user_id":%q,"client_id":%q,"item_list":[{"type":1,"text_item":{"text":%q}}]}`, sender, recipient, id, text)
	}
	authorized := message(fixtureWeixinOwner, fixtureWeixinBot, "fixture-id-12", directive+" "+fixtureWeixinToken)
	unauthorized := message("outsider", fixtureWeixinBot, "fixture-unpaired", "unapproved sender input")
	badRoute := message(fixtureWeixinOwner, "another-bot", "fixture-recipient", "wrong recipient input")
	poll.answer <- fmt.Sprintf(`{"get_updates_buf":"opaque cursor ?#2","msgs":[%s,%s,%s]}`, authorized, unauthorized, badRoute)
	count := func() int {
		events, err := r.db.Read(ctx, fixtureTelegramBotA, 0)
		if err != nil && !errors.Is(err, session.ErrNotFound) {
			t.Fatal(err)
		}
		count := 0
		for _, event := range events {
			if event.Type != session.TypeUserMessage {
				continue
			}
			for _, absent := range []string{fixtureWeixinToken, "unapproved sender input", "wrong recipient input", "revoked owner input"} {
				if strings.Contains(string(event.Data), absent) {
					t.Fatal("private Bot history included an unauthorized field")
				}
			}
			if bytes.Contains(event.Data, []byte(directive)) && bytes.Contains(event.Data, []byte("im:weixin:")) {
				count++
			}
		}
		return count
	}
	until("one admitted private message", func() bool { return count() == 1 && phase() == "error" })
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER fail_weixin_dispatch_ack"); err != nil {
		t.Fatal(err)
	}
	unconfirmed := obj(call("im-login-start", startBody, ""))
	r.Close()
	r, svc = open()
	post = telegramIMBrowser(t, svc)
	unconfirmedWait := object{"loginId": unconfirmed["loginId"], "botId": fixtureTelegramBotA}
	if result := obj(call("im-login-wait", unconfirmedWait, "")); result["status"] != "expired" {
		t.Fatal("an unconfirmed in-memory QR challenge survived shutdown")
	}
	if result := obj(call("im-login-wait", wait, "")); result["status"] != "done" || result["id"] != id || fixture.waits.Load() != before {
		t.Fatal("confirmation receipt was not reusable after reopen")
	}
	poll = pollAt("opaque cursor ?#2")
	poll.answer <- fmt.Sprintf(`{"get_updates_buf":"three","msgs":[%s]}`, authorized)
	poll = pollAt("three")
	if count() != 1 || phase() != "ready" {
		t.Fatal("reopened isolated host dropped or duplicated the original message")
	}
	stage := func(marker string) {
		t.Helper()
		batch := weixin.Batch{Messages: []weixin.Message{{ID: marker, Sender: fixtureWeixinOwner, Recipient: fixtureWeixinBot, Text: marker}}}
		if err := r.telegramIM.stageWeixin(ctx, id, fixtureWeixinBot, "three", batch); err != nil {
			t.Fatal(err)
		}
		if pending, err := r.home.ReadRecords(ctx, weixinPending(id)); err != nil || len(pending) != 1 {
			t.Fatal("fixture did not durably stage a message before Bot admission")
		}
	}
	noStale := func(marker string) {
		t.Helper()
		if pending, err := r.home.ReadRecords(ctx, weixinPending(id)); err != nil || len(pending) != 0 {
			t.Fatal("stale pending route survived restart cleanup")
		}
		for _, bot := range []string{fixtureTelegramBotA, fixtureTelegramBotB} {
			events, err := r.db.Read(ctx, bot, 0)
			if err != nil && !errors.Is(err, session.ErrNotFound) {
				t.Fatal(err)
			}
			for _, event := range events {
				if bytes.Contains(event.Data, []byte(marker)) {
					t.Fatal("a Bot received a stale durable private message")
				}
			}
		}
	}
	stage("pending-before-rebind")
	call("im-chat", object{"id": id, "chatKey": fixtureWeixinOwner, "target": object{"botId": fixtureTelegramBotB}}, "")
	r.Close()
	r, svc = open()
	post = telegramIMBrowser(t, svc)
	poll = pollAt("three")
	noStale("pending-before-rebind")
	stage("pending-before-unpair")
	call("im-unpair", object{"id": id, "senderId": fixtureWeixinOwner}, "")
	r.Close()
	r, svc = open()
	post = telegramIMBrowser(t, svc)
	poll = pollAt("three")
	noStale("pending-before-unpair")
	poll.answer <- fmt.Sprintf(`{"get_updates_buf":"four","msgs":[%s]}`,
		message(fixtureWeixinOwner, fixtureWeixinBot, "revoked", "revoked owner input"))
	poll = pollAt("four")
	if count() != 1 {
		t.Fatal("a revoked scanner still routed private messages")
	}
	poll.answer <- `{"errcode":-14}`
	until("iLink session expiry", func() bool {
		status := obj(obj(state()["imStatus"])[id])
		return status["state"] == "error" && strings.Contains(str(status["error"]), "scan the QR code again")
	})
	select {
	case <-fixture.polls:
		t.Fatal("an expired account resumed without an explicit retry")
	case <-time.After(80 * time.Millisecond):
	}
	oldItems, err := cfg.Vault.Items()
	if err != nil || len(oldItems) != 1 {
		t.Fatal("initial WeChat credential was missing")
	}
	call("im-update", object{"id": id, "enabled": false}, "")
	startRenewal := func(bot string) object {
		t.Helper()
		start := obj(call("im-login-start", object{"platform": "weixin", "botId": bot}, ""))
		return object{"loginId": start["loginId"], "botId": bot}
	}
	fixture.mode.Store(8)
	call("im-login-wait", startRenewal(fixtureTelegramBotA), "bot/forbidden")
	fixture.mode.Store(9)
	call("im-login-wait", startRenewal(fixtureTelegramBotB), "bot/refused")
	renewal := startRenewal(fixtureTelegramBotA)
	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER fail_weixin_renewal BEFORE INSERT ON records
		WHEN NEW.collection='weixin-login-receipts' BEGIN SELECT RAISE(ABORT,'isolated renewal failure'); END`); err != nil {
		t.Fatal(err)
	}
	call("im-login-wait", renewal, "bot/internal")
	if items, err := cfg.Vault.Items(); err != nil || len(items) != 1 || items[0] != oldItems[0] {
		t.Fatal("failed renewal replaced the original vault item")
	}
	if result := obj(call("im-login-wait", wait, "")); result["status"] != "done" || result["id"] != id {
		t.Fatal("failed renewal displaced the original confirmation")
	}
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER fail_weixin_renewal"); err != nil {
		t.Fatal(err)
	}
	renewalAttempts := fixture.waits.Load()
	if result := obj(call("im-login-wait", renewal, "")); result["status"] != "done" || result["id"] != id {
		t.Fatal("same scanner did not renew the existing connection")
	}
	if fixture.waits.Load() != renewalAttempts {
		t.Fatal("retry after failed renewal exchanged the QR with provider again")
	}
	if result := obj(call("im-login-wait", wait, "")); result["status"] != "expired" {
		t.Fatal("the superseded QR receipt was not retired")
	}
	updated := conn()
	chat := obj(obj(updated["chats"])[fixtureWeixinOwner])
	if updated["enabled"] != false || updated["botId"] != fixtureTelegramBotA || len(objects(updated["paired"])) != 0 ||
		obj(chat["target"])["botId"] != fixtureTelegramBotB {
		t.Fatal("renewal overwrote disabled, revoked or per-chat binding state")
	}
	items, err := cfg.Vault.Items()
	if err != nil || len(items) != 1 || items[0] == oldItems[0] {
		t.Fatal("renewal did not retire the old vault reference")
	}
	if val, found, err := cfg.Vault.Get(items[0]); err != nil || !found || val != fixtureWeixinRenewed {
		t.Fatal("replacement token was not saved to the native vault")
	}
	select {
	case <-fixture.polls:
		t.Fatal("renewal enabled a paused connection")
	case <-time.After(80 * time.Millisecond):
	}
	call("im-update", object{"id": id, "enabled": true}, "")
	poll = pollAt("four")
	if poll.token != fixtureWeixinRenewed {
		t.Fatal("the worker restarted with the retired credential")
	}
	poll.answer <- `{"errcode":-14}`
	until("expired enabled connection", func() bool { return phase() == "error" })
	activeRenewal := startRenewal(fixtureTelegramBotA)
	if result := obj(call("im-login-wait", activeRenewal, "")); result["status"] != "done" || result["id"] != id {
		t.Fatal("renewal of an expired enabled connection failed")
	}
	poll = pollAt("four")
	poll.answer <- `{"msgs":[],"get_updates_buf":"four"}`
	poll = pollAt("four")
	if phase() != "ready" || conn()["enabled"] != true {
		t.Fatal("renewal did not resume the enabled connection")
	}
	for _, device := range []string{"fixture-paired-phone-a", "fixture-paired-phone-b"} {
		result := svc.Call(team.WithPhoneDevice(ctx, device), team.PhoneOwner, payload("im-login-wait", activeRenewal))
		if result.OK || result.Error == nil || result.Error.Code != "bot/forbidden" {
			t.Fatal("linked phone could read a durable browser QR result")
		}
	}
	call("im-update", object{"id": id, "enabled": false}, "")
	select {
	case <-poll.done:
	case <-time.After(5 * time.Second):
		t.Fatal("disabling WeChat did not cancel its poll")
	}
	call("im-remove", object{"id": id}, "")
	if result := obj(call("im-login-wait", activeRenewal, "")); result["status"] != "expired" || conn() != nil {
		t.Fatal("removed WeChat connection was still accessible")
	}
	if items, err := cfg.Vault.Items(); err != nil || len(items) != 0 {
		t.Fatal("removed WeChat connection retained a credential")
	}
	if _, found, err := r.home.ReadRecord(ctx, weixinCursors, id); err != nil || found {
		t.Fatal("removed WeChat connection retained its provider cursor")
	}
	fixture.mode.Store(4)
	next := obj(call("im-login-start", startBody, ""))
	if result := obj(call("im-login-wait", object{"loginId": next["loginId"], "botId": fixtureTelegramBotA}, "")); result["status"] != "expired" {
		t.Fatal("provider-invalid QR did not expire")
	}
}
