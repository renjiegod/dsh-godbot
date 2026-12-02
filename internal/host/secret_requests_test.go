package host

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

func TestSecretApprovalCommitsItsCardAndScopeTogether(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	if err := r.bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	other, err := r.createBot(ctx, botOptions{name: "Separate Bot"})
	if err != nil {
		t.Fatal(err)
	}
	const name = "TEST_APPROVAL"
	const credential = "fixture-value-for-approval-only"
	if err := r.setSecret(ctx, name, credential, "Fixture"); err != nil {
		t.Fatal(err)
	}
	var owner, part string
	otherID := str(other["id"])
	if err := r.change(ctx, func(st *teamState) error {
		owner = st.mainBotIDs()[0]
		part = currentPart(st.bot(owner))
		st.fields["secretRequests"] = object{
			owner:   []object{{"id": "wanted", "name": name, "status": "pending", "sessionId": part}},
			otherID: []object{{"id": "other", "name": name, "status": "pending"}},
		}
		st.touch("secretRequests")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkScope := func(session string, allowed bool) {
		t.Helper()
		values, err := (hostSecrets{r}).Usable(ctx, session)
		if err != nil || len(values) > 1 ||
			(allowed && (len(values) != 1 || values[0].Name != name || values[0].Value != credential)) ||
			(!allowed && len(values) != 0) {
			t.Fatalf("unexpected credential visibility for the fixture session (allowed=%v): %v", allowed, err)
		}
	}
	call := func(caller team.Caller, fault string) team.Reply {
		t.Helper()
		got, handled := r.Write(ctx, caller, "secret-allow", object{"requestId": "wanted", "botId": otherID})
		if !handled || (fault == "" && !got.OK) || (fault != "" && (got.Error == nil || got.Error.Code != fault)) {
			t.Fatalf("secret approval: %+v, expected error %q", got, fault)
		}
		return got
	}
	persistedCard := func(id string) secretCard {
		t.Helper()
		state, err := loadState(ctx, r.home)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range secretCards(state.fields["secretRequests"]) {
			if item.id == id {
				return item
			}
		}
		t.Fatalf("request %s missing", id)
		return secretCard{}
	}
	var unlocked json.RawMessage
	if err := r.home.Write(ctx, func(tx *store.WriteTx) error {
		var err error
		unlocked, err = tx.Settings("secrets")
		if err != nil {
			return err
		}
		return tx.PutSettings("secrets", json.RawMessage(`{"version":2,"encrypted":true}`))
	}); err != nil {
		t.Fatal(err)
	}
	if got := call(team.BrowserOwner, "bot/refused"); got.Error.Message != errSecretsLocked.Error() {
		t.Fatal("a locked vault did not give its explicit refusal")
	}
	if status := persistedCard("wanted").row["status"]; status != "pending" {
		t.Fatalf("the locked vault settled the card: %s", status)
	}
	if err := r.home.Write(ctx, func(tx *store.WriteTx) error { return tx.PutSettings("secrets", unlocked) }); err != nil {
		t.Fatal(err)
	}
	if _, err := r.home.Main.Exec(`CREATE TRIGGER fail_secret_approval BEFORE UPDATE ON settings
		WHEN OLD.name = 'secrets' BEGIN SELECT RAISE(FAIL, 'fixture refused credential scope'); END`); err != nil {
		t.Fatal(err)
	}
	call(team.RemotePeer, "bot/refused")
	call(team.BrowserOwner, "bot/internal")
	checkScope(part, false)
	if status := persistedCard("wanted").row["status"]; status != "pending" {
		t.Fatalf("a failed scope write still settled the card: %s", status)
	}
	if _, err := r.home.Main.Exec("DROP TRIGGER fail_secret_approval"); err != nil {
		t.Fatal(err)
	}

	approved := call(team.PhoneOwner, "")
	value, err := json.Marshal(approved.Value)
	if err != nil || bytes.Contains(value, []byte(credential)) {
		t.Fatal("secret approval returned credential data")
	}
	metadata := obj(*approved.Value)
	if scope, valid := metadata["scope"].(secrets.Scope); !valid || scope.All || len(scope.Bots) != 1 || scope.Bots[0] != owner {
		t.Fatal("approval added a Bot other than the one on the request")
	}
	checkScope(part, true)
	checkScope(currentPart(other), false)
	if status := persistedCard("wanted").row["status"]; status != "allowed" {
		t.Fatalf("saved approval status = %s", status)
	}
	if status := persistedCard("other").row["status"]; status != "pending" {
		t.Fatalf("another Bot's card changed status: %s", status)
	}
	call(team.BrowserOwner, "bot/refused")
	checkScope(part, true)
	var raw string
	if err := r.home.Main.QueryRow("SELECT data FROM settings WHERE name = 'secrets'").Scan(&raw); err != nil ||
		bytes.Contains([]byte(raw), []byte(credential)) {
		t.Fatal("credential left its vault during approval")
	}
}
