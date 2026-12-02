package host

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

func TestTelegramIMOwnerHTTPPrivateReplyConfirmationAndRevocation(t *testing.T) {
	ctx := t.Context()
	transport, polls, _, sends := newTelegramLoopback(t, fixtureOldIMToken)
	setup := telegramIMFixture(t, transport)
	if err := setup.change(ctx, func(st *teamState) error {
		st.fields["mainBotIds"] = []any{fixtureTelegramBotA}
		st.touch("mainBotIds")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg := setup.cfg
	setup.Close()
	cfg.LookupEnv = func(string) (string, bool) { return "", false }
	cfg.Keys = VaultKeys{Home: cfg.Home, Vault: cfg.Vault, Env: func(name string) (string, bool) {
		return "isolated-model-key", name == "DEEPSEEK_API_KEY"
	}}
	type modelGate struct {
		paused chan struct{}
		resume chan struct{}
	}
	gates := map[string]modelGate{
		"private-revoked":  {make(chan struct{}, 1), make(chan struct{})},
		"private-rebound":  {make(chan struct{}, 1), make(chan struct{})},
		"private-web-busy": {make(chan struct{}, 1), make(chan struct{})},
		"private-failed":   {make(chan struct{}, 1), make(chan struct{})},
	}
	releaseRevoked := sync.OnceFunc(func() { close(gates["private-revoked"].resume) })
	releaseRebound := sync.OnceFunc(func() { close(gates["private-rebound"].resume) })
	defer releaseRevoked()
	defer releaseRebound()
	releaseWeb := sync.OnceFunc(func() { close(gates["private-web-busy"].resume) })
	defer releaseWeb()
	releaseFailed := sync.OnceFunc(func() { close(gates["private-failed"].resume) })
	defer releaseFailed()
	cfg.HTTPClient = &http.Client{Transport: registrationTransport(func(req *http.Request) (*http.Response, error) {
		var input struct {
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
			return nil, err
		}
		prompt := ""
		for i := len(input.Messages) - 1; i >= 0; i-- {
			if msg := input.Messages[i]; msg.Role == "user" {
				prompt = string(msg.Content)
				break
			}
		}
		for marker, gate := range gates {
			if !strings.Contains(prompt, marker) {
				continue
			}
			select {
			case gate.paused <- struct{}{}:
			default:
			}
			select {
			case <-gate.resume:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		reply := "isolated final assistant text"
		if strings.Contains(prompt, "private-failed") {
			reply = "isolated definitive refusal"
		}
		var body strings.Builder
		for _, event := range []string{
			`{"type":"message_start","message":{"id":"fixture","type":"message","role":"assistant","content":[],"usage":{"input_tokens":10,"output_tokens":0}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"private reasoning stays local"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"isolated-signature"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			fmt.Sprintf(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":%q}}`, reply),
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
			`{"type":"message_stop"}`,
		} {
			var head struct{ Type string }
			_ = json.Unmarshal([]byte(event), &head)
			fmt.Fprintf(&body, "event: %s\ndata: %s\n\n", head.Type, event)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(body.String()))}, nil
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
	call := func(endpoint string, body object) any {
		t.Helper()
		w := post(true, team.Request{Endpoint: endpoint, Payload: mustJSON(body)})
		var saved team.Reply
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.Value == nil || !saved.OK {
			t.Fatalf("owner call %s failed: %+v", endpoint, saved.Error)
		}
		if bytes.Contains(w.Body.Bytes(), []byte(fixtureOldIMToken)) {
			t.Fatal("owner reply exposed a credential")
		}
		return *saved.Value
	}
	pollAt := func(offset int64) loopbackTelegramPoll {
		t.Helper()
		select {
		case slot := <-polls:
			if slot.offset != offset {
				t.Fatalf("getUpdates offset %d, want %d", slot.offset, offset)
			}
			return slot
		case <-time.After(7 * time.Second):
			t.Fatalf("missing getUpdates at %d", offset)
			return loopbackTelegramPoll{}
		}
	}
	respond := func(poll loopbackTelegramPoll, updateID int64, text string) {
		poll.answer <- fmt.Sprintf(`[{"update_id":%d,"message":{"message_id":%d,"from":{"id":42},"chat":{"id":42,"type":"private"},"text":%q}}]`, updateID, updateID, text)
	}
	var debugID string
	waitSend := func(text, answer string) {
		t.Helper()
		select {
		case sent := <-sends:
			if sent.ChatID != "42" || sent.Text != text {
				t.Fatalf("sendMessage delivered unexpected target or text: %+v", sent)
			}
			sent.answer <- answer
		case <-time.After(7 * time.Second):
			events, _ := r.db.Read(ctx, fixtureTelegramBotA, 0)
			for _, event := range events {
				if event.Type == "turn/end" {
					t.Logf("last fixture result: %s", event.Data)
				}
			}
			for _, collection := range []string{telegramOutboxRecords(debugID), telegramSendReceipts(debugID)} {
				rows, _ := r.home.ReadRecords(ctx, collection)
				for _, row := range rows {
					t.Logf("%s: %s", collection, row.Data)
				}
			}
			t.Fatal("no sendMessage from completed private Bot turn")
		}
	}
	waitUntil := func(description string, predicate func() bool) {
		t.Helper()
		deadline := time.Now().Add(7 * time.Second)
		for time.Now().Before(deadline) {
			if predicate() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", description)
	}
	noSend := func() {
		t.Helper()
		select {
		case <-sends:
			t.Fatal("provider saw an unauthorized or repeated sendMessage")
		case <-time.After(175 * time.Millisecond):
		}
	}
	id := str(obj(call("im-add", object{"platform": "telegram", "botId": fixtureTelegramBotA,
		"fields": object{"token": fixtureOldIMToken}}))["id"])
	debugID = id
	conn := func() object {
		view := obj(call("state", object{}))
		for _, row := range objects(obj(view["im"])["connections"]) {
			if str(row["id"]) == id {
				return row
			}
		}
		return nil
	}
	view := func() object {
		return obj(obj(obj(call("state", object{}))["imStatus"])[id])
	}
	expectStatus := func(status string, messageID int64) {
		t.Helper()
		waitUntil(status+" send receipt", func() bool {
			raw, found, err := r.home.ReadRecord(ctx, telegramSendReceipts(id), "42")
			if err != nil {
				t.Fatal(err)
			}
			var receipt telegramSendReceipt
			if !found || json.Unmarshal(raw, &receipt) != nil || receipt.State != status || receipt.MessageID != messageID {
				return false
			}
			return regexp.MustCompile(`^im:telegram:[0-9a-f]{64}$`).MatchString(receipt.RequestID)
		})
	}
	respond(pollAt(0), 200, "waiting for owner approval")
	poll := pollAt(201)
	if len(objects(conn()["requests"])) != 1 {
		t.Fatal("pairing request did not arrive")
	}
	noSend()
	call("im-pair", object{"id": id, "senderId": "42", "allow": true})
	waitSend("Connected — you can talk to "+fixtureTelegramBotA+" now.", "405")
	respond(poll, 201, "private-unknown")
	pollAt(202)
	waitSend("isolated final assistant text", "lost")
	expectStatus("unknown", 0)
	waitUntil("unknown owner UI status", func() bool { return str(view()["state"]) == "error" && obj(view()["lastReply"])["state"] == "unknown" })
	r.Close()
	r, post = open()
	pollAt(202).answer <- "[]"
	poll = pollAt(202)
	waitUntil("restored unknown reply", func() bool { return obj(view()["lastReply"])["state"] == "unknown" })
	call("im-retry", object{"id": id})
	noSend()

	legacyLink := func() {
		t.Helper()
		err := r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
			rows, err := tx.Records(telegramOutboxRecords(id))
			if err != nil {
				return err
			}
			if len(rows) != 1 {
				return fmt.Errorf("expected one Telegram reply before model completion")
			}
			var link telegramReplyLink
			if err := json.Unmarshal(rows[0].Data, &link); err != nil {
				return err
			}
			link.AdmissionHash = ""
			return tx.PutRecord(telegramOutboxRecords(id), rows[0].ID, mustJSON(link))
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	respond(poll, 202, "private-failed")
	poll = pollAt(203)
	select {
	case <-gates["private-failed"].paused:
	case <-time.After(7 * time.Second):
		t.Fatal("could not observe the original idle-start Telegram turn")
	}
	legacyLink()
	releaseFailed()
	waitSend("isolated definitive refusal", "refused")
	expectStatus("failed", 0)
	call("im-retry", object{"id": id})
	waitSend("isolated definitive refusal", "771")
	expectStatus("sent", 771)
	waitUntil("confirmed provider message ID in owner status", func() bool {
		receipt := obj(view()["lastReply"])
		return receipt["state"] == "sent" && fmt.Sprint(receipt["messageId"]) == "771"
	})

	respond(poll, 203, "private-rebound")
	poll = pollAt(204)
	select {
	case <-gates["private-rebound"].paused:
	case <-time.After(7 * time.Second):
		t.Fatal("fixture reply did not reach the model")
	}
	call("im-chat", object{"id": id, "chatKey": "42", "target": object{"botId": fixtureTelegramBotB}})
	call("im-chat", object{"id": id, "chatKey": "42", "target": object{"botId": fixtureTelegramBotA}})
	releaseRebound()
	expectStatus("revoked", 0)
	noSend()

	respond(poll, 204, "private-revoked")
	poll = pollAt(205)
	select {
	case <-gates["private-revoked"].paused:
	case <-time.After(7 * time.Second):
		t.Fatal("fixture reply did not reach the model")
	}
	call("im-unpair", object{"id": id, "senderId": "42"})
	releaseRevoked()
	waitUntil("durable revocation", func() bool {
		pending, err := r.home.ReadRecords(ctx, telegramOutboxRecords(id))
		return err == nil && len(pending) == 0
	})
	expectStatus("revoked", 0)
	noSend()

	respond(poll, 205, "private-repair-request")
	poll = pollAt(206)
	call("im-pair", object{"id": id, "senderId": "42", "allow": true})
	waitSend("Connected — you can talk to "+fixtureTelegramBotA+" now.", "406")
	rpc := imTestOwnerRPC(t, r, func(raw []byte) bool { return !bytes.Contains(raw, []byte(fixtureOldIMToken)) })
	rpc("session/prompt", object{"requestId": "telegram-web-blocker", "sessionId": fixtureTelegramBotA,
		"mode": "queue", "content": []object{{"type": "text", "text": "private-web-busy"}}})
	select {
	case <-gates["private-web-busy"].paused:
	case <-time.After(7 * time.Second):
		t.Fatal("could not hold the Bot for a real queue edit")
	}
	respond(poll, 206, "private-telegram-original")
	poll = pollAt(207)
	state := rpc("session/state", object{"sessionId": fixtureTelegramBotA})
	queued := objects(obj(state["queue"])["nextTurn"])
	if len(queued) != 1 || !strings.HasPrefix(str(obj(queued[0]["source"])["rpcId"]), "im:telegram:") {
		t.Fatal("private Telegram input did not enter the ordinary Web queue")
	}
	legacyLink()
	rpc("session/updateQueue", object{"sessionId": fixtureTelegramBotA, "itemId": queued[0]["id"],
		"action": object{"kind": "edit", "content": []object{{"type": "text", "text": "fixture-web-edit-telegram"}}}})
	releaseWeb()
	expectStatus("no-reply", 0)
	noSend()
	call("im-remove", object{"id": id})
	select {
	case <-poll.done:
	case <-time.After(5 * time.Second):
		t.Fatal("removed reply channel left its poll active")
	}
	if receipts, err := r.home.ReadRecords(ctx, telegramSendReceipts(id)); err != nil || len(receipts) != 0 {
		t.Fatal("removed reply channel retained its public delivery receipts")
	}
}

func TestTelegramPrivateAnswerNeverCrossesOtherInputs(t *testing.T) {
	const id = "im:telegram:fixture"
	event := func(kind string, payload object) session.Event {
		return session.Event{Type: kind, Data: mustJSON(payload)}
	}
	start := event(session.TypeTurnStart, object{"turn": 1})
	input := []llm.Block{llm.Text("original")}
	ours := event(session.TypeUserMessage, object{"source": object{"kind": "user", "rpcId": id}, "content": input})
	edited := event(session.TypeUserMessage, object{"source": object{"kind": "user", "rpcId": id}, "content": []llm.Block{llm.Text("edited")}})
	context := event(session.TypeUserMessage, object{"source": object{"kind": "runtime-context"}})
	web := event(session.TypeUserMessage, object{"source": object{"kind": "user", "rpcId": "web-steer"}})
	reply := event(session.TypeAssistantMessage, object{"turn": 1, "message": object{"content": []object{
		{"type": "reasoning", "text": "reasoning"}, {"type": "text", "text": "answer"},
	}}})
	complete := event(session.TypeTurnEnd, object{"turn": 1, "reason": object{"kind": "completed"}})
	abort := event(session.TypeTurnEnd, object{"turn": 1, "reason": object{"kind": "aborted"}})
	for _, test := range []struct {
		name    string
		events  []session.Event
		text    string
		settled bool
	}{
		{"private with host context", []session.Event{start, context, ours, reply, complete}, "answer", true},
		{"edited queue input", []session.Event{start, context, edited, reply, complete}, "", true},
		{"Web input before answer", []session.Event{start, context, ours, web, reply, complete}, "", true},
		{"Web input after answer", []session.Event{start, context, ours, reply, web, complete}, "", true},
		{"aborted answer", []session.Event{start, ours, reply, abort}, "", true},
		{"still running", []session.Event{start, ours, reply}, "", false},
		{"unrelated completed turn", []session.Event{start, web, reply, complete}, "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			text, settled := imPrivateAnswer(test.events, id, imBlockDigest(input))
			if text != test.text || settled != test.settled {
				t.Fatalf("reply %q, settled %v", text, settled)
			}
		})
	}
}
