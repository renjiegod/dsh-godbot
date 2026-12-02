package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/renjiegod/godbot/internal/store"
)

const (
	fixtureConnection = "telegram-test"
	fixtureAccount    = "99"
	fixtureDispatch   = "fixture-turn-admission"
)

func changeRoute(ctx context.Context, home *store.Home, paired, enabled bool, group Target) error {
	conn := routeConnection{ID: fixtureConnection, Account: struct{ ID string }{fixtureAccount}, Platform: "telegram", BotID: "test-bot", Enabled: enabled,
		Chats: map[string]routeChat{"11": {Kind: "direct"}, "-77": {Kind: "group", Target: &group}, "-88": {Kind: "group"}}}
	if paired {
		conn.Paired = []struct{ ID string }{{"11"}}
	}
	raw, err := json.Marshal(map[string]any{"connections": map[string]routeConnection{fixtureConnection: conn}})
	if err != nil {
		return err
	}
	return home.Write(ctx, func(tx *store.WriteTx) error {
		for kind, names := range map[string][]string{"bots": {"test-bot"}, "rooms": {"test-room", "other-room"}} {
			for _, id := range names {
				if err := tx.PutEntity(kind, id, json.RawMessage("{}")); err != nil {
					return err
				}
			}
		}
		return tx.SetField("im", raw)
	})
}

func TestSQLiteTelegramInboxResumesAndAdmitsOnce(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	home, err := store.OpenHome(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()
	group := Target{RoomID: "test-room"}
	if err := changeRoute(ctx, home, true, true, group); err != nil {
		t.Fatal(err)
	}
	var polls atomic.Int32
	client := fixture(t, func(w http.ResponseWriter, _ *http.Request, method string, params map[string]json.RawMessage) {
		switch method {
		case "getMe":
			writeAPI(w, `{"id":99,"username":"inbox_bot"}`)
		case "getUpdates":
			polls.Add(1)
			switch string(params["offset"]) {
			case "0":
				writeAPI(w, `[
					{"update_id":10,"message":{"message_id":1,"from":{"id":71,"first_name":"Unpaired"},"chat":{"id":71,"type":"private"},"text":"unpaired text must never persist"}},
					{"update_id":11,"message":{"message_id":2,"from":{"id":71,"first_name":"Unpaired"},"chat":{"id":71,"type":"private"},"text":"second private input must never persist"}},
					{"update_id":12,"message":{"message_id":3,"from":{"id":11},"chat":{"id":-77,"type":"supergroup"},"text":"quiet group message"}},
					{"update_id":13,"message":{"message_id":4,"from":{"id":11},"chat":{"id":11,"type":"private"},"text":"  authorized direct input  "}},
					{"update_id":14,"message":{"message_id":5,"from":{"id":11},"chat":{"id":-77,"type":"supergroup"},"text":"@inbox_bot authorized group input"}},
					{"update_id":15,"message":{"message_id":6,"from":{"id":11},"chat":{"id":-88,"type":"supergroup"},"text":"@inbox_bot no default for groups"}},
					{"update_id":16,"callback_query":{"id":"controls-not-dispatched","data":"a:example:allow","from":{"id":11},"message":{"message_id":7,"chat":{"id":-77,"type":"supergroup"}}}},
					{"update_id":17,"message":{"message_id":8,"from":{"id":11},"chat":{"id":11,"type":"private"},"text":"/stop@inbox_bot"}},
					{"update_id":18,"message":{"message_id":9,"from":{"id":11},"chat":{"id":11,"type":"private"},"caption":"requires attachment","photo":[{"file_id":"fixture"}]}},
					{"update_id":19,"message":{"message_id":10,"from":{"id":11},"chat":{"id":12,"type":"private"},"text":"new direct chat is undiscovered"}}
				]`)
			case "20":
				writeAPI(w, `[
					{"update_id":13,"message":{"message_id":4,"from":{"id":11},"chat":{"id":11,"type":"private"},"text":"duplicate"}},
					{"update_id":20,"message":{"message_id":11,"from":{"id":11},"chat":{"id":11,"type":"private"},"text":"another pending message"}}
				]`)
			default:
				t.Errorf("unexpected cursor %s", params["offset"])
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Errorf("inbox made an outgoing %s call", method)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	account, err := client.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	inbox, err := NewInbox(home, fixtureConnection, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := home.Main.ExecContext(ctx, "CREATE TRIGGER fixture_fail_cursor BEFORE INSERT ON records WHEN NEW.collection = 'telegram-cursors' BEGIN SELECT RAISE(ABORT,'fixture cursor crash'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := inbox.Receive(ctx, client, account); err == nil {
		t.Fatal("a failed cursor transaction claimed success")
	}
	if offset, err := inbox.Cursor(ctx); err != nil || offset != 0 {
		t.Fatalf("cursor after rolled-back batch: %d %v", offset, err)
	}
	for _, collection := range []string{inbox.updateCollection(), inbox.pairingCollection()} {
		if rows, err := home.ReadRecords(ctx, collection); err != nil || len(rows) != 0 {
			t.Fatal("a partial inbox or pairing batch survived rollback")
		}
	}
	if _, err := home.Main.ExecContext(ctx, "DROP TRIGGER fixture_fail_cursor"); err != nil {
		t.Fatal(err)
	}
	first, err := inbox.Receive(ctx, client, account)
	if err != nil {
		t.Fatal(err)
	}
	var states []Disposition
	for _, row := range first {
		states = append(states, row.State)
		if row.State != Pending && row.Text != "" {
			t.Fatalf("non-dispatchable update retained its text: %d", row.UpdateID)
		}
	}
	wantStates := []Disposition{NeedsPairing, NeedsPairing, Ignored, Pending, Pending, Unbound, NeedsControl, NeedsControl, NeedsMedia, Unbound}
	if !slices.Equal(states, wantStates) {
		t.Fatalf("routing dispositions %v, expected %v", states, wantStates)
	}
	pairs, err := home.ReadRecords(ctx, inbox.pairingCollection())
	if err != nil || len(pairs) != 1 || pairs[0].ID != "71" || strings.Contains(string(pairs[0].Data), "must never persist") {
		t.Fatal("pairing is not a single metadata-only request per sender")
	}
	if _, err := inbox.stage(ctx, 0, Batch{NextOffset: 20}, false, nil); !errors.Is(err, ErrStaleCursor) {
		t.Fatal("an overlapping old reader could replace the cursor")
	}
	if err := home.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.OpenHome(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	home = reopened
	inbox, err = NewInbox(home, fixtureConnection, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	queue, err := inbox.Pending(ctx)
	if err != nil || len(queue) != 2 || queue[0] != first[3] || queue[1] != first[4] ||
		queue[0].Target.BotID != "test-bot" || queue[0].Text != "authorized direct input" ||
		queue[1].Target != group || queue[1].Text != "authorized group input" {
		t.Fatalf("reopened pending bindings: %+v %v", queue, err)
	}
	if offset, err := inbox.Cursor(ctx); err != nil || offset != 20 {
		t.Fatalf("persisted cursor = %d %v", offset, err)
	}
	later, err := inbox.Receive(ctx, client, account)
	if err != nil || len(later) != 1 || later[0].UpdateID != 20 || later[0].State != Pending || polls.Load() != 3 {
		t.Fatalf("resumed read did not start at the durable cursor: %+v %v", later, err)
	}

	direct := queue[0].RequestID
	failedDispatch := errors.New("fixture admission failed")
	if _, err := inbox.Admit(ctx, direct, func(tx *store.WriteTx, row Receipt) error {
		if err := putRecord(tx, fixtureDispatch, row.RequestID, row); err != nil {
			return err
		}
		return failedDispatch
	}); !errors.Is(err, failedDispatch) {
		t.Fatal("failed admission did not roll back")
	}
	if _, found, err := home.ReadRecord(ctx, fixtureDispatch, direct); err != nil || found {
		t.Fatal("a failed dispatch left transaction-external evidence")
	}
	var callbackCalls atomic.Int32
	retry := func(tx *store.WriteTx, row Receipt) error {
		callbackCalls.Add(1)
		return putRecord(tx, fixtureDispatch, row.RequestID, row)
	}
	type outcome struct {
		state Disposition
		err   error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			state, err := inbox.Admit(ctx, direct, retry)
			results <- outcome{state, err}
		}()
	}
	for range 2 {
		if got := <-results; got.err != nil || got.state != Admitted {
			t.Fatalf("concurrent admission returned %+v", got)
		}
	}
	records, err := home.ReadRecords(ctx, fixtureDispatch)
	if err != nil || len(records) != 1 || callbackCalls.Load() != 1 || records[0].ID != direct {
		t.Fatalf("exactly one durable admission expected: %+v %v", records, err)
	}
	if err := changeRoute(ctx, home, true, true, Target{RoomID: "other-room"}); err != nil {
		t.Fatal(err)
	}
	if got, err := inbox.Admit(ctx, queue[1].RequestID, retry); err != nil || got != Revoked {
		t.Fatalf("old group binding was admitted after rebinding: %s %v", got, err)
	}
	if err := changeRoute(ctx, home, false, true, group); err != nil {
		t.Fatal(err)
	}
	if got, err := inbox.Admit(ctx, later[0].RequestID, retry); err != nil || got != Revoked || callbackCalls.Load() != 1 {
		t.Fatalf("unpaired sender was admitted: %s %v", got, err)
	}
	if pending, err := inbox.Pending(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("pending inbox not settled: %+v %v", pending, err)
	}
	if err := changeRoute(ctx, home, true, false, group); err != nil {
		t.Fatal(err)
	}
	if _, err := inbox.Receive(ctx, client, account); !errors.Is(err, ErrRoutingUnavailable) || polls.Load() != 3 {
		t.Fatal("a disabled connection polled the transport")
	}
}
