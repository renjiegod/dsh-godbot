package host

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

func TestBotCanIssueMailApprovalWithoutSending(t *testing.T) {
	t.Run("new home", func(t *testing.T) { checkNewMailApproval(t, false) })
	t.Run("migrated entities", func(t *testing.T) { checkNewMailApproval(t, true) })
}

func checkNewMailApproval(t *testing.T, keyed bool) {
	ctx := t.Context()
	model := fakemessages.Start(t)
	home, err := store.OpenHome(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	var migratedCard = mustJSON([]any{object{"id": "prior-fixture", "status": "delivery-unknown", "deliveryMessageId": "prior-fixture@godbot.invalid"}})
	if err := home.Write(ctx, func(tx *store.WriteTx) error {
		if keyed {
			if err := tx.PutEntity(mailRequestsField, "prior-fixture-bot", migratedCard); err != nil {
				return err
			}
		}
		return tx.PutModelConfig("llm-deepseek", mustJSON(object{"id": "llm-deepseek", "config": object{"baseURL": model.URL}}))
	}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Home: home, Keys: VaultKeys{Home: home, Vault: &secrets.Vault{
		Path: filepath.Join(home.Dir, "vault.json"), Keyring: &secrets.MemoryKeyring{},
	}, Env: func(name string) (string, bool) { return "fixture-model-key", name == "DEEPSEEK_API_KEY" }}}
	r, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	row, err := r.createBot(ctx, botOptions{name: "New mail fixture", model: "deepseek-official/deepseek-flash"})
	if err != nil {
		t.Fatal(err)
	}
	bot := str(row["id"])
	session := (teamView{r}).ChatOf(bot)
	imap, _ := beginFixtureIMAP(t)
	smtp := startApprovedMailSMTP(t)
	if _, err := r.connectors.addMailAccount(ctx, object{
		"address": testMailAddress, "password": testMailPassword, "provider": "other",
		"imapHost": "127.0.0.1", "imapPort": imap.Addr().(*net.TCPAddr).Port, "imapTls": false,
		"smtpHost": "127.0.0.1", "smtpPort": smtp.Addr().(*net.TCPAddr).Port, "smtpTls": false,
	}); err != nil {
		t.Fatal(err)
	}
	const recipient = "fixture-approval@example.test"
	// Migrated settings can contain auto-send rules. They must not affect the
	// new manual approval tool's behavior or capability flags.
	view, err := r.connectors.setMailRules(ctx, object{"mode": "allow-recipient", "botId": bot, "recipients": recipient, "noDraft": true})
	if err != nil || view["rulesAvailable"] != false {
		t.Fatalf("unexpected automatic mail policy capability: %+v %v", view, err)
	}
	imapBefore, smtpBefore := imap.accepted.Load(), smtp.accepted.Load()
	root, err := os.OpenRoot(home.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	service := team.NewService(team.NewRepository(home, root), team.Config{Writer: r})
	r.SetTeam(service)
	const origin = "http://127.0.0.1:34567"
	browser, login, err := httpapi.New("127.0.0.1:34567", service, httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	loginResponse := httptest.NewRecorder()
	browser.ServeHTTP(loginResponse, httptest.NewRequest(http.MethodGet, login, nil))
	cookies := loginResponse.Result().Cookies()
	if loginResponse.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatal("fixture owner login failed")
	}
	post := func(endpoint string, body object) []byte {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, origin+"/api/godbot/team",
			strings.NewReader(string(mustJSON(object{"endpoint": endpoint, "payload": body}))))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookies[0])
		browser.ServeHTTP(rec, req)
		return rec.Body.Bytes()
	}
	browserOK := func(raw []byte) bool {
		var reply team.Reply
		return json.Unmarshal(raw, &reply) == nil && reply.OK
	}
	requests := func() []object {
		t.Helper()
		raw := post("state", nil)
		var view struct {
			OK    bool
			Value struct{ MailRequests map[string][]object }
		}
		if err := json.Unmarshal(raw, &view); err != nil || !view.OK || strings.Contains(string(raw), testMailPassword) {
			t.Fatal("browser state failed or exposed a mailbox credential")
		}
		return view.Value.MailRequests[bot]
	}
	const callID = "toolu_synthetic_mail_approval"
	const prompt = "Request a mailbox approval"
	args := object{"to": recipient, "subject": "fixture mail approval", "body": "Synthetic body requested from the model."}
	isApprovalTurn := func(call fakemessages.Call) bool {
		return call.Session() == session && slices.Contains(call.ToolNames(), mailSendName) &&
			strings.Contains(call.LastUserInput(), prompt)
	}
	model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if isApprovalTurn(call) {
			return []map[string]any{fakemessages.ToolUse(callID, mailSendName, args)}
		}
		return "Unexpected continuation after the approval tool."
	})
	if !browserOK(post("send", object{"sessionId": session, "text": prompt})) {
		t.Fatal("the browser could not prompt the fixture Bot")
	}
	var card object
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		rows := requests()
		if _, running := r.engine.Turn(session); len(rows) == 1 && !running {
			card = rows[0]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	turnCalls := fakemessages.Matching(model.Calls(), func(call fakemessages.Call) bool {
		// The greeting may carry tools too. A continuation would carry the
		// approval tool call even if its last user-role block is a tool result.
		return isApprovalTurn(call) || (call.Session() == session && strings.Contains(string(call.Body), callID))
	})
	if card["status"] != "pending" || card["callId"] != callID || card["sessionId"] != session ||
		card["to"] != recipient || card["body"] != args["body"] || card["deliveryMessageId"] != nil || len(turnCalls) != 1 {
		t.Fatalf("the Bot did not issue one pending card and finish its turn: %#v; tool-bearing model calls: %d", card, len(turnCalls))
	}
	if imap.accepted.Load() != imapBefore || smtp.accepted.Load() != smtpBefore {
		t.Fatal("issuing the approval contacted a mailbox")
	}
	tools, err := r.set.Tools(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(tools, func(tool agent.Tool) bool { return tool.Definition().Name == mailSendName })
	if index < 0 {
		t.Fatal("mail_send is absent from the Bot's actual tool set")
	}
	invoke := func(id string, body object) agent.ToolResult {
		t.Helper()
		result, err := tools[index].Execute(ctx, agent.ToolCall{
			SessionID: session, CallID: id, Name: mailSendName, Arguments: mustJSON(body),
		})
		if err != nil || strings.Contains(string(mustJSON(result)), testMailPassword) {
			t.Fatal("the mail tool failed or exposed a mailbox credential")
		}
		return result
	}
	if result := invoke(callID, args); !result.ConcludesTurn || len(requests()) != 1 {
		t.Fatal("replaying the model call issued another approval")
	}
	private := object{"to": recipient, "subject": "credential fixture", "body": testMailPassword}
	if result := invoke("toolu_credentials", private); result.ConcludesTurn || len(requests()) != 1 {
		t.Fatal("a credential-containing draft entered the approval store")
	}
	if result := invoke("toolu_attachment", object{"to": recipient, "subject": "attachment fixture", "body": "visible",
		"attachments": []any{"fixture.txt"}}); result.ConcludesTurn || len(requests()) != 1 {
		t.Fatal("the tool silently accepted an unsupported attachment")
	}
	id := str(card["id"])
	for _, caller := range []team.Caller{team.PhoneOwner, team.RemotePeer} {
		if reply, handled := r.Write(ctx, caller, "mail-send-answer", object{"requestId": id, "choice": "send"}); !handled || reply.OK {
			t.Fatal("an unauthorized caller could send a pending mail")
		}
	}
	if browserOK(post("mail-send-answer", object{"requestId": id, "choice": "send", "fields": object{"body": testMailPassword}})) ||
		requests()[0]["status"] != "pending" || smtp.accepted.Load() != smtpBefore {
		t.Fatal("an edited draft exposed the mailbox credential")
	}
	answer := make(chan bool, 1)
	go func() { answer <- browserOK(post("mail-send-answer", object{"requestId": id, "choice": "send"})) }()
	select {
	case message := <-smtp.messages:
		claimed := requests()[0]
		if claimed["status"] != "delivery-unknown" || str(claimed["deliveryMessageId"]) == "" ||
			!strings.Contains(message.data, "Message-ID: <"+str(claimed["deliveryMessageId"])+">") ||
			!strings.Contains(message.data, str(args["body"])) || strings.Contains(message.data, testMailPassword) ||
			len(message.envelopes) != 1 || message.envelopes[0] != "RCPT TO:<"+recipient+">" {
			t.Fatal("SMTP payload or its durable approval claim is incorrect")
		}
		smtp.acknowledgements <- "250 fixture inbox accepted"
	case <-time.After(3 * time.Second):
		t.Fatal("owner approval never reached the loopback SMTP fixture")
	}
	select {
	case ok := <-answer:
		if !ok || requests()[0]["status"] != "sent" {
			t.Fatal("the host did not persist the SMTP acknowledgement")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the mail answer could not settle")
	}
	if browserOK(post("mail-send-answer", object{"requestId": id, "choice": "send"})) ||
		!invoke(callID, args).ConcludesTurn || len(requests()) != 1 || smtp.accepted.Load() != smtpBefore+1 {
		t.Fatal("an approval or tool replay issued another card or SMTP attempt")
	}
	for attempt := range maxMailRequests {
		if result := invoke("toolu_retention_"+strconv.Itoa(attempt), args); !result.ConcludesTurn {
			t.Fatal("could not fill the fixture's approval history")
		}
	}
	retained := requests()
	if len(retained) != maxMailRequests || slices.ContainsFunc(retained, func(row object) bool { return str(row["id"]) == id }) {
		t.Fatal("the settled card did not age out of the bounded view")
	}
	invoke(callID, args)
	if string(mustJSON(retained)) != string(mustJSON(requests())) || smtp.accepted.Load() != smtpBefore+1 {
		t.Fatal("a pruned invocation could issue another approval")
	}
	if !browserOK(post("mail-send-answer", object{"requestId": retained[len(retained)-1]["id"], "choice": "cancel"})) ||
		requests()[len(retained)-1]["status"] != "canceled" || smtp.accepted.Load() != smtpBefore+1 {
		t.Fatal("canceling a new approval contacted SMTP or did not settle it")
	}
	if keyed {
		if err := home.Read(ctx, func(tx *store.ReadTx) error {
			rows, err := tx.Entities(mailRequestsField)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(rows, func(row store.Entity) bool {
				return row.ID == "prior-fixture-bot" && string(row.Data) == string(migratedCard)
			}) {
				t.Fatal("issuing an approval changed another Bot's migrated unconfirmed card")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
