package host

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
)

func TestTelegramIMWelcomeRecoversAfterRestart(t *testing.T) {
	ctx := t.Context()
	transport, polls, _, sends := newTelegramLoopback(t, fixtureOldIMToken)
	r := telegramIMFixture(t, transport)
	cfg := r.cfg
	id := registerFixtureTelegramIM(t, telegramIMTeam(r))
	if err := r.change(ctx, func(st *teamState) error {
		im := obj(st.fields["im"])
		connection := obj(obj(im["connections"])[id])
		var requests []any
		for _, chat := range []string{"42", "43", "44", "46"} {
			requests = append(requests, object{"id": chat, "name": "Synthetic contact " + chat, "chatKey": chat,
				"chatKind": "direct", "at": r.now()})
		}
		connection["requests"] = requests
		st.touch("im")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	post := telegramIMBrowser(t, telegramIMTeam(r))
	teamCall := func(authenticated bool, endpoint, chat string, allow bool) (int, team.Reply) {
		t.Helper()
		res := post(authenticated, team.Request{Endpoint: endpoint, Payload: mustJSON(object{"id": id, "senderId": chat, "allow": allow})})
		var reply team.Reply
		if authenticated {
			if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &reply) != nil {
				t.Fatalf("%s got HTTP %d", endpoint, res.Code)
			}
		}
		return res.Code, reply
	}
	ok := func(endpoint, chat string, allow bool) {
		t.Helper()
		if _, reply := teamCall(true, endpoint, chat, allow); !reply.OK || reply.Value == nil || *reply.Value != true {
			t.Fatalf("%s(%s) failed: %+v", endpoint, chat, reply.Error)
		}
	}
	if status, _ := teamCall(false, "im-pair", "42", true); status != http.StatusUnauthorized {
		t.Fatalf("anonymous pair got HTTP %d", status)
	}
	if _, err := r.home.Main.ExecContext(ctx, `CREATE TRIGGER hold_telegram_welcome
		BEFORE INSERT ON records WHEN NEW.collection LIKE 'telegram-direct-outbox/%'
		BEGIN SELECT RAISE(ABORT,'isolated welcome queue failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, reply := teamCall(true, "im-pair", "42", true); reply.OK {
		t.Fatal("failed welcome enqueue accepted the pairing")
	}
	if _, err := r.home.Main.ExecContext(ctx, "DROP TRIGGER hold_telegram_welcome"); err != nil {
		t.Fatal(err)
	}
	ok("im-pair", "42", true)
	ok("im-pair", "43", false)
	ok("im-pair", "44", true)
	ok("im-unpair", "44", false)
	ok("im-pair", "46", true)
	if _, reply := teamCall(true, "im-pair", "42", true); reply.Error == nil || reply.Error.Code != "bot/refused" {
		t.Fatal("consumed pairing request could be approved again")
	}
	if work, err := r.home.ReadRecords(ctx, telegramOutboxRecords(id)); err != nil || len(work) != 3 {
		t.Fatalf("wanted records for three approvals, got %d, %v", len(work), err)
	}

	restart := func() {
		t.Helper()
		r.Close()
		var err error
		r, err = Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		post = telegramIMBrowser(t, telegramIMTeam(r))
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case poll := <-polls:
			poll.answer <- "[]"
		case <-time.After(5 * time.Second):
			t.Fatal("Telegram worker did not resume polling")
		}
		select {
		case <-polls:
		case <-time.After(5 * time.Second):
			t.Fatal("Telegram worker did not complete the first poll")
		}
	}
	restart()
	got := map[string]bool{}
	for range 2 {
		select {
		case sent := <-sends:
			if (sent.ChatID != "42" && sent.ChatID != "46") || got[sent.ChatID] ||
				sent.Text != "Connected — you can talk to "+fixtureTelegramBotA+" now." {
				t.Fatalf("unexpected provider send: %+v", sent)
			}
			got[sent.ChatID] = true
			if sent.ChatID == "42" {
				sent.answer <- "407"
			} else {
				sent.answer <- "lost"
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing queued welcome after host restart")
		}
	}
	receipt := func(chat string) telegramSendReceipt {
		t.Helper()
		raw, found, err := r.home.ReadRecord(ctx, telegramSendReceipts(id), chat)
		if err != nil {
			t.Fatal(err)
		}
		var value telegramSendReceipt
		if found && json.Unmarshal(raw, &value) != nil {
			t.Fatal("could not decode welcome receipt")
		}
		return value
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (receipt("42").State == "" || receipt("44").State == "" || receipt("46").State == "") {
		time.Sleep(15 * time.Millisecond)
	}
	if sent, revoked, unknown := receipt("42"), receipt("44"), receipt("46"); sent.State != "sent" || sent.MessageID != 407 ||
		revoked.State != "revoked" || unknown.State != "unknown" || receipt("43").State != "" {
		t.Fatalf("unexpected welcome receipts, sent=%+v revoked=%+v unknown=%+v", sent, revoked, unknown)
	}
	if events, err := r.Sessions().Read(ctx, fixtureTelegramBotA, 0); len(events) != 0 || err != nil && !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("welcome created a Bot turn or event: %d, %v", len(events), err)
	}

	restart()
	ok("im-retry", "", false)
	select {
	case sent := <-sends:
		t.Fatalf("retry duplicated a completed, revoked, denied, or unconfirmed welcome: %+v", sent)
	case <-time.After(150 * time.Millisecond):
	}
	if confirmed := receipt("46"); confirmed.State != "unknown" || confirmed.MessageID != 0 {
		t.Fatalf("restart or retry changed the unknown provider result: %+v", confirmed)
	}
}
