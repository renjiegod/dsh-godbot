package host

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/im/weixin"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

func TestWeixinOwnerPrivateRepliesAndContextVault(t *testing.T) {
	ctx := t.Context()
	fixture := newWeixinFixture(t)
	setup := telegramIMFixture(t, nil)
	if err := setup.change(ctx, func(st *teamState) error {
		st.fields["mainBotIds"] = []any{fixtureTelegramBotA}
		st.touch("mainBotIds")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	const firstToken = "isolated-first-wechat-context"
	const secondToken = "isolated-second-wechat-context"
	const revokedToken = "isolated-revoked-wechat-context"
	const disabledToken = "isolated-disabled-wechat-context"
	const uncertainToken = "isolated-uncertain-wechat-context"
	const editedToken = "isolated-edited-wechat-context"
	const removedToken = "isolated-removed-wechat-context"
	const recoverToken = "isolated-canceled-wechat-context"
	const deletedToken = "isolated-deleted-bot-wechat-context"
	credentials := []string{fixtureWeixinToken, firstToken, secondToken, revokedToken, disabledToken, uncertainToken, editedToken, removedToken, recoverToken, deletedToken}
	noSecrets := func(data []byte) bool {
		for _, token := range credentials {
			if bytes.Contains(data, []byte(token)) {
				return false
			}
		}
		return true
	}
	cfg := setup.cfg
	cfg.weixinTransport = fixture.transport
	cfg.LookupEnv = func(string) (string, bool) { return "", false }
	cfg.Keys = VaultKeys{Home: cfg.Home, Vault: cfg.Vault, Env: func(name string) (string, bool) {
		return "isolated-model-key", name == "DEEPSEEK_API_KEY"
	}}
	warnings := make(chan struct{}, 1)
	cfg.Diag = weixinTestDiagnostics{inspect: func(d turns.Diagnostic) {
		if !noSecrets([]byte(d.Text)) {
			t.Error("a context credential entered the diagnostic log")
		}
		if d.Text == "godbot: private WeChat replies are waiting for recovery" {
			select {
			case warnings <- struct{}{}:
			default:
			}
		}
	}}
	setup.Close()
	type pause struct{ started, resume chan struct{} }
	pauses := map[string]pause{
		"fixture-route-revoked":   {make(chan struct{}, 1), make(chan struct{})},
		"fixture-route-disabled":  {make(chan struct{}, 1), make(chan struct{})},
		"fixture-web-blocker":     {make(chan struct{}, 1), make(chan struct{})},
		"fixture-journal-blocker": {make(chan struct{}, 1), make(chan struct{})},
	}
	resumeRevoked := sync.OnceFunc(func() { close(pauses["fixture-route-revoked"].resume) })
	resumeDisabled := sync.OnceFunc(func() { close(pauses["fixture-route-disabled"].resume) })
	defer resumeRevoked()
	defer resumeDisabled()
	resumeWeb := sync.OnceFunc(func() { close(pauses["fixture-web-blocker"].resume) })
	defer resumeWeb()
	resumeJournal := sync.OnceFunc(func() { close(pauses["fixture-journal-blocker"].resume) })
	defer resumeJournal()
	cfg.HTTPClient = &http.Client{Transport: registrationTransport(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if !noSecrets(raw) {
			t.Error("credentials entered a model request")
		}
		var input struct {
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		prompt := ""
		for i := len(input.Messages) - 1; i >= 0; i-- {
			if input.Messages[i].Role == "user" {
				prompt = string(input.Messages[i].Content)
				break
			}
		}
		for marker, gate := range pauses {
			if !strings.Contains(prompt, marker) {
				continue
			}
			select {
			case gate.started <- struct{}{}:
			default:
			}
			select {
			case <-gate.resume:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		answer := "visible second answer"
		if strings.Contains(prompt, "fixture-route-first") {
			answer = strings.Repeat("😀", 900) + "visible continuation"
		}
		return isolatedWeixinModelReply(answer), nil
	})}

	open := func() (*Runtime, func(bool, team.Request) *httptest.ResponseRecorder) {
		t.Helper()
		r, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		return r, telegramIMBrowser(t, telegramIMTeam(r))
	}
	r, post := open()
	call := func(endpoint string, data object) object {
		t.Helper()
		response := post(true, team.Request{Endpoint: endpoint, Payload: mustJSON(data)})
		var reply team.Reply
		if response.Code != http.StatusOK || !noSecrets(response.Body.Bytes()) || json.Unmarshal(response.Body.Bytes(), &reply) != nil ||
			!reply.OK || reply.Value == nil {
			t.Fatalf("normal iLink owner endpoint %s failed or exposed credentials", endpoint)
		}
		return obj(*reply.Value)
	}
	takePoll := func(cursor string) weixinFixturePoll {
		t.Helper()
		select {
		case poll := <-fixture.polls:
			if poll.cursor != cursor {
				t.Fatalf("iLink offset %q, expected %q", poll.cursor, cursor)
			}
			return poll
		case <-time.After(7 * time.Second):
			t.Fatal("no iLink poll")
			return weixinFixturePoll{}
		}
	}
	takeSend := func(token, text, reply string) string {
		t.Helper()
		select {
		case send := <-fixture.sends:
			if send.recipient != fixtureWeixinOwner || send.token != token || send.text != text ||
				!regexp.MustCompile(`^godbot-[a-f0-9]{16}$`).MatchString(send.clientID) {
				t.Fatal("iLink sent to a different route, leaked text, or lost the client ID")
			}
			send.answer <- reply
			return send.clientID
		case <-time.After(7 * time.Second):
			t.Fatal("no private iLink response")
			return ""
		}
	}
	noSend := func() {
		t.Helper()
		select {
		case <-fixture.sends:
			t.Fatal("unexpected retry or stale iLink response")
		case <-time.After(125 * time.Millisecond):
		}
	}
	waitFor := func(label string, ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(7 * time.Second)
		for time.Now().Before(deadline) {
			if ready() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("no %s", label)
	}
	insert := func(poll weixinFixturePoll, cursor, messageID, token, text string) {
		poll.answer <- fmt.Sprintf(`{"get_updates_buf":%q,"msgs":[{"from_user_id":%q,"to_user_id":%q,"client_id":%q,"context_token":%q,"item_list":[{"type":1,"text_item":{"text":%q}}]}]}`,
			cursor, fixtureWeixinOwner, fixtureWeixinBot, messageID, token, text)
	}
	fixture.mode.Store(3)
	start := call("im-login-start", object{"platform": "weixin", "botId": fixtureTelegramBotA})
	done := call("im-login-wait", object{"loginId": start["loginId"], "botId": fixtureTelegramBotA})
	id := str(done["id"])
	if !imConnectionID.MatchString(id) {
		t.Fatal("QR confirmation did not start the scanner-owned chat")
	}
	state := func() object { return obj(obj(call("state", object{})["imStatus"])[id]) }
	checkReceipt := func(expected string, confirmed, total int) weixinSendReceipt {
		t.Helper()
		var receipt weixinSendReceipt
		waitFor(expected+" receipt", func() bool {
			data, exists, err := r.home.ReadRecord(ctx, weixinSendReceipts(id), fixtureWeixinOwner)
			return err == nil && exists && noSecrets(data) && json.Unmarshal(data, &receipt) == nil &&
				receipt.State == expected && receipt.Confirmed == confirmed && receipt.Total == total
		})
		return receipt
	}
	insert(takePoll(""), "first", "reply-first", firstToken, "fixture-route-first "+firstToken)
	poll := takePoll("first")
	part1 := takeSend(firstToken, strings.Repeat("😀", 900), `{"ret":0}`)
	part2 := takeSend(firstToken, "visible continuation", "{}")
	if part1 == part2 {
		t.Fatal("two independent text segments shared a client ID")
	}
	first := checkReceipt("unknown", 1, 2)
	waitFor("uncertain result in owner state", func() bool {
		return state()["state"] == "error" && obj(state()["weixinReply"])["state"] == "unknown"
	})
	waitFor("retired unknown context", func() bool {
		items, err := cfg.Vault.Items()
		return err == nil && len(items) == 1
	})
	r.Close()
	r, post = open()
	takePoll("first").answer <- `{"ret":0,"get_updates_buf":"first"}`
	poll = takePoll("first")
	waitFor("unknown result after reopen", func() bool { return obj(state()["weixinReply"])["state"] == "unknown" })
	call("im-retry", object{"id": id})
	noSend()

	insert(poll, "second", "reply-second", secondToken, "fixture-route-second")
	poll = takePoll("second")
	failedID := takeSend(secondToken, "visible second answer", `{"ret":42,"errmsg":"isolated refusal"}`)
	failed := checkReceipt("failed", 0, 1)
	if failed.RequestID == first.RequestID {
		t.Fatal("different private turns share a receipt")
	}
	call("im-retry", object{"id": id})
	sentID := takeSend(secondToken, "visible second answer", `{"errcode":0}`)
	sent := checkReceipt("sent", 1, 1)
	if sentID != failedID || sent.ClientID != sentID {
		t.Fatal("explicit retry changed the admitted client identity or did not confirm")
	}

	insert(poll, "third", "reply-third", revokedToken, "fixture-route-revoked")
	poll = takePoll("third")
	select {
	case <-pauses["fixture-route-revoked"].started:
	case <-time.After(7 * time.Second):
		t.Fatal("Bot did not start the private reply")
	}
	var ref string
	waitFor("encrypted pending reply context", func() bool {
		rows, err := r.home.ReadRecords(ctx, weixinReplies(id))
		if err != nil || len(rows) != 1 || !noSecrets(rows[0].Data) {
			return false
		}
		var link weixinReply
		if json.Unmarshal(rows[0].Data, &link) != nil {
			return false
		}
		ref = link.TokenRef
		token, found, err := cfg.Vault.Get(ref)
		return err == nil && found && token == revokedToken
	})
	if disk, err := os.ReadFile(cfg.Vault.Path); err != nil || !noSecrets(disk) {
		t.Fatal("plaintext context entered the vault file")
	}
	call("im-chat", object{"id": id, "chatKey": fixtureWeixinOwner, "target": object{"botId": fixtureTelegramBotB}})
	call("im-chat", object{"id": id, "chatKey": fixtureWeixinOwner, "target": object{"botId": fixtureTelegramBotA}})
	resumeRevoked()
	checkReceipt("revoked", 0, 0)
	noSend()

	insert(poll, "fourth", "reply-fourth", disabledToken, "fixture-route-disabled")
	poll = takePoll("fourth")
	select {
	case <-pauses["fixture-route-disabled"].started:
	case <-time.After(7 * time.Second):
		t.Fatal("Bot did not start the to-be-disabled reply")
	}
	call("im-update", object{"id": id, "enabled": false})
	waitFor("reply token removed while still disabled", func() bool {
		replies, err := r.home.ReadRecords(ctx, weixinReplies(id))
		items, vaultErr := cfg.Vault.Items()
		return err == nil && len(replies) == 0 && vaultErr == nil && len(items) == 1
	})
	resumeDisabled()
	noSend()
	// A process stop between staging a context and SQLite publishing the
	// reply leaves an encrypted value owned only by the recovery marker.
	orphan := newWeixinContextRef(id)
	if err := r.stageWeixinContexts(ctx, id, map[string]string{orphan: disabledToken}); err != nil {
		t.Fatal(err)
	}
	r.Close()
	r, post = open()
	if _, found, err := cfg.Vault.Get(orphan); err != nil || found {
		t.Fatal("an interrupted native context write did not recover")
	}
	noSend()
	call("im-update", object{"id": id, "enabled": true})
	takePoll("fourth").answer <- `{"ret":0,"get_updates_buf":"fourth"}`
	poll = takePoll("fourth")
	waitFor("old reply revoked across disable and reopen", func() bool {
		rows, err := r.home.ReadRecords(ctx, weixinReplies(id))
		return err == nil && len(rows) == 0
	})
	noSend()

	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER fail_weixin_reply_ack BEFORE INSERT ON records
		WHEN NEW.collection LIKE 'weixin-private-reply-receipts/%' AND json_extract(NEW.data,'$.state')='sent'
		BEGIN SELECT RAISE(ABORT,'isolated reply acknowledgement failure'); END`); err != nil {
		t.Fatal(err)
	}
	insert(poll, "fifth", "reply-fifth", uncertainToken, "fixture-ack-failure")
	takePoll("fifth")
	takeSend(uncertainToken, "visible second answer", `{"ret":0}`)
	select {
	case <-warnings:
	case <-time.After(7 * time.Second):
		t.Fatal("provider ret:0 did not reach the actual SQL receipt failpoint")
	}
	var interruptedRef string
	waitFor("durable outbound claim", func() bool {
		rows, err := r.home.ReadRecords(ctx, weixinReplies(id))
		if err != nil || len(rows) != 1 {
			return false
		}
		var pending weixinReply
		if json.Unmarshal(rows[0].Data, &pending) != nil {
			return false
		}
		interruptedRef = pending.TokenRef
		return pending.State == "sending"
	})
	r.Close()
	if _, err := cfg.Home.Main.ExecContext(ctx, "DROP TRIGGER fail_weixin_reply_ack"); err != nil {
		t.Fatal(err)
	}
	r, post = open()
	takePoll("fifth").answer <- `{"ret":0,"get_updates_buf":"fifth"}`
	poll = takePoll("fifth")
	checkReceipt("unknown", 0, 1)
	waitFor("retired encrypted context for a failed acknowledgement", func() bool {
		_, found, err := cfg.Vault.Get(interruptedRef)
		return err == nil && !found
	})
	call("im-retry", object{"id": id})
	noSend()

	rpc := imTestOwnerRPC(t, r, noSecrets)
	rpc("session/prompt", object{"requestId": "isolated-web-blocker", "sessionId": fixtureTelegramBotA,
		"mode": "queue", "content": []object{{"type": "text", "text": "fixture-web-blocker"}}})
	select {
	case <-pauses["fixture-web-blocker"].started:
	case <-time.After(7 * time.Second):
		t.Fatal("Web Bot did not become busy")
	}
	insert(poll, "sixth", "reply-sixth", editedToken, "fixture-original-wechat-input")
	poll = takePoll("sixth")
	insert(poll, "seventh", "reply-seventh", removedToken, "fixture-remove-wechat-input")
	poll = takePoll("seventh")
	queued := obj(rpc("session/state", object{"sessionId": fixtureTelegramBotA})["queue"])
	items := objects(queued["nextTurn"])
	if len(items) != 2 {
		t.Fatal("expected two waiting iLink inputs in the normal Web state")
	}
	editedRequest := str(obj(items[0]["source"])["rpcId"])
	if !strings.HasPrefix(editedRequest, "im:weixin:") {
		t.Fatal("waiting iLink input has no request identity")
	}
	rpc("session/updateQueue", object{"sessionId": fixtureTelegramBotA, "itemId": items[0]["id"],
		"action": object{"kind": "edit", "content": []object{{"type": "text", "text": "fixture-web-edited-input"}}}})
	rpc("session/updateQueue", object{"sessionId": fixtureTelegramBotA, "itemId": items[1]["id"],
		"action": object{"kind": "remove"}})
	checkReceipt("canceled", 0, 0)
	waitFor("removed reply context erased before busy turn ends", func() bool {
		rows, err := r.home.ReadRecords(ctx, weixinReplies(id))
		vaultItems, vaultErr := cfg.Vault.Items()
		return err == nil && len(rows) == 1 && rows[0].ID == editedRequest && vaultErr == nil && len(vaultItems) == 2
	})
	resumeWeb()
	editedReceipt := checkReceipt("no-reply", 0, 0)
	if editedReceipt.RequestID != editedRequest {
		t.Fatal("queue edit replaced the expected original request identity")
	}
	events, err := r.db.Read(ctx, fixtureTelegramBotA, 0)
	if err != nil {
		t.Fatal(err)
	}
	var editedWasRead bool
	for _, event := range events {
		if event.Type == "user/message" && bytes.Contains(event.Data, []byte("fixture-web-edited-input")) &&
			bytes.Contains(event.Data, []byte(editedRequest)) {
			editedWasRead = true
		}
	}
	if !editedWasRead {
		t.Fatal("Web edit did not enter the executed Bot turn")
	}
	noSend()
	rpc("session/prompt", object{"requestId": "isolated-journal-blocker", "sessionId": fixtureTelegramBotA,
		"mode": "queue", "content": []object{{"type": "text", "text": "fixture-journal-blocker"}}})
	select {
	case <-pauses["fixture-journal-blocker"].started:
	case <-time.After(7 * time.Second):
		t.Fatal("could not start the cancellation recovery fixture")
	}
	insert(poll, "eighth", "reply-eighth", recoverToken, "fixture-durable-wechat-removal")
	takePoll("eighth")
	items = objects(obj(rpc("session/state", object{"sessionId": fixtureTelegramBotA})["queue"])["nextTurn"])
	if len(items) != 1 {
		t.Fatal("expected one request to cancel")
	}
	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER fail_weixin_cancel_receipt BEFORE INSERT ON records
		WHEN NEW.collection LIKE 'weixin-private-reply-receipts/%' AND json_extract(NEW.data,'$.state')='canceled'
		BEGIN SELECT RAISE(ABORT,'isolated cancellation acknowledgement failure'); END`); err != nil {
		t.Fatal(err)
	}
	rpc("session/updateQueue", object{"sessionId": fixtureTelegramBotA, "itemId": items[0]["id"],
		"action": object{"kind": "remove"}})
	if rows, err := r.home.ReadRecords(ctx, weixinReplies(id)); err != nil || len(rows) != 1 {
		t.Fatal("the simulated interrupted cleanup did not leave a durable reply")
	}
	r.Close()
	resumeJournal()
	if _, err := cfg.Home.Main.ExecContext(ctx, "DROP TRIGGER fail_weixin_cancel_receipt"); err != nil {
		t.Fatal(err)
	}
	r, post = open()
	takePoll("eighth")
	checkReceipt("canceled", 0, 0)
	waitFor("reconciled encrypted canceled context without a successful provider poll", func() bool {
		items, err := cfg.Vault.Items()
		return err == nil && len(items) == 1
	})
	noSend()

	// Keep the provider's poll unanswered while exercising the precise ordering
	// where the first eligibility check has observed the Bot but the claim has
	// not yet been written. Deletion uses the normal authenticated roster path.
	call("im-chat", object{"id": id, "chatKey": fixtureWeixinOwner, "target": object{"botId": fixtureTelegramBotB}})
	client, account, err := r.telegramIM.weixinConnection(id)
	if err != nil {
		t.Fatal(err)
	}
	batch := weixin.Batch{Messages: []weixin.Message{{
		ID: "deleted-bot", Sender: fixtureWeixinOwner, Recipient: account,
		Text: "held before claiming the reply", ContextToken: deletedToken,
	}}}
	if err := r.telegramIM.stageWeixin(ctx, id, account, "eighth", batch); err != nil {
		t.Fatal(err)
	}
	outbox, err := r.home.ReadRecords(ctx, weixinReplies(id))
	if err != nil || len(outbox) != 1 {
		t.Fatal("expected one staged reply before deleting its Bot")
	}
	var stale weixinReply
	if err := json.Unmarshal(outbox[0].Data, &stale); err != nil || !r.telegramIM.weixinReplyAllowed(id, account, stale) {
		t.Fatal("staged reply did not pass the initial eligibility check")
	}
	response := post(true, team.Request{Endpoint: "delete-bot", Payload: mustJSON(object{"id": fixtureTelegramBotB})})
	var deletion team.Reply
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &deletion) != nil || !deletion.OK {
		t.Fatal("could not delete the non-main Bot before the reply claim")
	}
	sending := stale
	sending.State, sending.Total = "sending", 1
	if allowed, claimed, err := r.claimWeixinReply(ctx, id, account, outbox[0].Data, sending); allowed || claimed || err != nil {
		t.Fatal("durable claim accepted a reply whose Bot was deleted after the initial check")
	}
	if data, found, err := r.home.ReadRecord(ctx, weixinReplies(id), stale.RequestID); err != nil || !found || !bytes.Equal(data, outbox[0].Data) {
		t.Fatal("denied claim changed the persisted reply")
	}
	if more, err := r.telegramIM.flushWeixinReply(ctx, id, account, stale.RequestID, client); err != nil || more {
		t.Fatal("the deleted Bot's reply remained eligible")
	}
	checkReceipt("revoked", 0, 0)
	if _, found, err := cfg.Vault.Get(stale.TokenRef); err != nil || found {
		t.Fatal("deleted Bot's reply context was retained")
	}
	noSend()

	for _, token := range credentials {
		var plaintext int
		if err := r.home.Main.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM records WHERE instr(data,?)>0)
			+ (SELECT count(*) FROM session_events WHERE instr(line,?)>0)`, token, token).Scan(&plaintext); err != nil || plaintext != 0 {
			t.Fatal("plaintext credential persisted in SQLite or session history")
		}
	}
}

func isolatedWeixinModelReply(answer string) *http.Response {
	var body strings.Builder
	for _, event := range []string{
		`{"type":"message_start","message":{"id":"fixture","type":"message","role":"assistant","content":[],"usage":{"input_tokens":10,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"this reasoning stays in the Bot turn"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"isolated-signature"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		fmt.Sprintf(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":%q}}`, answer),
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		`{"type":"message_stop"}`,
	} {
		var header struct{ Type string }
		_ = json.Unmarshal([]byte(event), &header)
		fmt.Fprintf(&body, "event: %s\ndata: %s\n\n", header.Type, event)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(body.String()))}
}

type weixinTestDiagnostics struct{ inspect func(turns.Diagnostic) }

func (d weixinTestDiagnostics) Note(value turns.Diagnostic) { d.inspect(value) }
func (d weixinTestDiagnostics) Clean(value string) string   { return value }

func imTestOwnerRPC(t *testing.T, runtime *Runtime, noSecrets func([]byte) bool) func(string, object) object {
	t.Helper()
	const address = "127.0.0.1:32762"
	handler, login, err := httpapi.New(address, telegramIMTeam(runtime), httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	auth := httptest.NewRecorder()
	handler.ServeHTTP(auth, httptest.NewRequestWithContext(t.Context(), http.MethodGet, login, nil))
	cookies := auth.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("could not establish the Web test owner")
	}
	return func(method string, data object) object {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+address+"/api/godbot/rpc/"+method,
			bytes.NewReader(mustJSON(object{"request": data})))
		req.Header.Set("Origin", "http://"+address)
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookies[0])
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var response team.Reply
		if rec.Code != http.StatusOK || !noSecrets(rec.Body.Bytes()) || json.Unmarshal(rec.Body.Bytes(), &response) != nil ||
			!response.OK || response.Value == nil {
			t.Fatalf("normal Web RPC %s failed", method)
		}
		return obj(*response.Value)
	}
}

func TestWeixinCancellationHistoryDistinguishesQueueMovement(t *testing.T) {
	const id = "im:weixin:fixture"
	incoming := turns.Message{ID: "fixture", Content: []llm.Block{llm.Text("original")},
		Source: mustJSON(turns.Source{Kind: turns.KindUser, RPCID: id})}
	edit := incoming
	edit.Content = []llm.Block{llm.Text("edited")}
	splice := func(target, outcome string, removed int, inserted ...turns.Message) session.Event {
		return session.Event{Type: session.TypeInboxSpliced, Data: mustJSON(object{
			"target": target, "start": 0, "outcome": outcome, "removedCount": removed, "inserted": inserted,
		})}
	}
	start := splice("next-turn", "", 0, incoming)
	removed := splice("next-turn", "canceled", 1)
	if !weixinCanceledInHistory([]session.Event{start, removed}, id) {
		t.Fatal("durable user queue removal was not recognized")
	}
	if weixinCanceledInHistory([]session.Event{start, removed, splice("next-step", "", 0, incoming)}, id) {
		t.Fatal("steering an input was treated as a permanent cancellation")
	}
	if weixinCanceledInHistory([]session.Event{start, splice("next-turn", "canceled", 1, edit)}, id) {
		t.Fatal("editing a queued input was treated as a permanent cancellation")
	}
	if weixinCanceledInHistory([]session.Event{start, splice("next-turn", "", 1)}, id) {
		t.Fatal("a regular claim was treated as a cancellation")
	}
}
