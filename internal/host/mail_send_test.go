package host

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

func TestMailboxMigratedSendApprovalIsDurableAndSingleUse(t *testing.T) {
	t.Run("plain field", func(t *testing.T) { checkMigratedMailApproval(t, false) })
	t.Run("imported entities", func(t *testing.T) { checkMigratedMailApproval(t, true) })
}

func checkMigratedMailApproval(t *testing.T, keyed bool) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	root, err := os.OpenRoot(r.home.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	const origin = "http://127.0.0.1:34567"
	service := team.NewService(team.NewRepository(r.home, root), team.Config{Writer: r})
	browser, login, err := httpapi.New("127.0.0.1:34567", service, httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	loggedIn := httptest.NewRecorder()
	browser.ServeHTTP(loggedIn, httptest.NewRequest("GET", login, nil))
	cookies := loggedIn.Result().Cookies()
	if loggedIn.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatal("fixture owner login failed")
	}
	browserRequest := func(endpoint string, body object, cookie *http.Cookie) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", origin+"/api/godbot/team", strings.NewReader(string(mustJSON(object{"endpoint": endpoint, "payload": body}))))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		browser.ServeHTTP(w, req)
		return w
	}
	row, err := r.createBot(ctx, botOptions{name: "Migrated mail fixture"})
	if err != nil {
		t.Fatal(err)
	}
	botID := str(row["id"])
	session := (teamView{r}).ChatOf(botID)
	imap, _ := beginFixtureIMAP(t)
	smtp := startApprovedMailSMTP(t)
	if _, err := r.connectors.addMailAccount(ctx, object{
		"address": testMailAddress, "password": testMailPassword, "provider": "other",
		"imapHost": "127.0.0.1", "imapPort": imap.Addr().(*net.TCPAddr).Port, "imapTls": false,
		"smtpHost": "127.0.0.1", "smtpPort": smtp.Addr().(*net.TCPAddr).Port, "smtpTls": false,
	}); err != nil {
		t.Fatal(err)
	}
	account := configuredMail(r.connectors.saved())[0]
	card := func(id string) object {
		return object{"id": id, "sessionId": session, "account": account.ID, "status": "pending",
			"to": "original@example.test", "subject": "fixture subject", "body": "synthetic content",
			"attachments": []any{}, "attachmentDetails": []any{}}
	}
	withAttachment := card("attachment")
	withAttachment["attachments"] = []any{"unreviewed.txt"}
	rows := []any{card("accept"), card("decline"), card("unknown"), card("reject"), card("invalid"), card("interrupted"), withAttachment}
	untouched := mustJSON([]any{card("other-card")})
	if err := r.home.Write(ctx, func(tx *store.WriteTx) error {
		if !keyed {
			return tx.SetField("mailRequests", mustJSON(object{botID: rows}))
		}
		if err := tx.PutEntity("mailRequests", botID, mustJSON(rows)); err != nil {
			return err
		}
		return tx.PutEntity("mailRequests", "other-bot", untouched)
	}); err != nil {
		t.Fatal(err)
	}
	persisted := func(id string) object {
		t.Helper()
		var cards object
		err := r.home.Read(ctx, func(tx *store.ReadTx) error {
			fields, err := tx.Team()
			if err != nil {
				return err
			}
			return decode(fields["mailRequests"], &cards)
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range objects(cards[botID]) {
			if str(row["id"]) == id {
				return row
			}
		}
		t.Fatal("persisted approval card missing")
		return nil
	}
	answer := func(caller team.Caller, id, choice string, extra object) (bool, error) {
		body := object{"requestId": id, "choice": choice}
		for k, value := range extra {
			body[k] = value
		}
		var reply team.Reply
		if caller == team.BrowserOwner {
			w := browserRequest("mail-send-answer", body, cookies[0])
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				return false, err
			}
		} else {
			var handled bool
			reply, handled = r.Write(ctx, caller, "mail-send-answer", body)
			if !handled || reply.Error == nil || reply.Error.Code != "bot/forbidden" {
				return false, nil
			}
		}
		if reply.Error != nil {
			return false, errors.New(reply.Error.Message)
		}
		return reply.OK && reply.Value != nil && *reply.Value == true, nil
	}
	if _, err := r.connectors.setMailRules(ctx, object{"addRecipient": "original@example.test", "botId": botID, "noDraft": true}); err != nil {
		t.Fatal(err)
	}
	before := smtp.accepted.Load()
	if keyed {
		shadow := mustJSON(object{botID: []any{card("accept"), card("plain-only")}})
		if err := r.home.Write(ctx, func(tx *store.WriteTx) error {
			return tx.SetField("mailRequests", shadow)
		}); err != nil {
			t.Fatal(err)
		}
		for _, choice := range []string{"send", "cancel"} {
			if ok, err := answer(team.BrowserOwner, "accept", choice, nil); ok || err == nil || !strings.Contains(err.Error(), "ambiguous") {
				t.Fatalf("a duplicate card in both layouts accepted %s: %v", choice, err)
			}
			if ok, err := answer(team.BrowserOwner, "plain-only", choice, nil); ok || err == nil || !strings.Contains(err.Error(), "unavailable") {
				t.Fatalf("a card hidden from the browser accepted %s: %v", choice, err)
			}
		}
		if persisted("accept")["status"] != "pending" || smtp.accepted.Load() != before {
			t.Fatal("an ambiguous card was changed or reached the SMTP fixture")
		}
		if err := r.home.Write(ctx, func(tx *store.WriteTx) error {
			plain, err := tx.Field("mailRequests")
			if err != nil || string(plain) != string(shadow) {
				return fmt.Errorf("shadow card was changed: %v", err)
			}
			return tx.DeleteField("mailRequests")
		}); err != nil {
			t.Fatal(err)
		}
	}
	if w := browserRequest("mail-send-answer", object{"requestId": "accept", "choice": "send"}, nil); w.Code != http.StatusUnauthorized {
		t.Fatal("an anonymous HTTP request reached the mail approval")
	}
	for _, caller := range []team.Caller{0, team.PhoneOwner, team.RemotePeer} {
		if ok, err := answer(caller, "accept", "send", nil); ok || err == nil {
			t.Fatalf("caller %d approved the browser's mail card", caller)
		}
	}
	if ok, err := answer(team.BrowserOwner, "accept", "", nil); ok || err == nil {
		t.Fatal("stored rules stood in for explicit Send")
	}
	if ok, err := answer(team.BrowserOwner, "accept", "send", object{"rule": "no-draft"}); ok || err == nil {
		t.Fatal("direct sending rule was accepted as part of an approval")
	}
	if _, err := r.connectors.endpoint(ctx, "connector-set", object{"id": "mail", "offFor": []any{botID}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := answer(team.BrowserOwner, "accept", "send", nil); ok || err == nil {
		t.Fatal("an old card bypassed the Bot's current mailbox access")
	}
	if _, err := r.connectors.endpoint(ctx, "connector-set", object{"id": "mail", "offFor": []any{}}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		id    string
		extra object
	}{
		{"invalid", object{"fields": object{"to": ""}}},
		{"invalid", object{"fields": object{"to": "receiver@example.test\nBcc: second@example.test"}}},
		{"attachment", nil},
	} {
		if ok, err := answer(team.BrowserOwner, test.id, "send", test.extra); ok || err == nil || persisted(test.id)["status"] != "pending" {
			t.Fatalf("an invalid card claimed an SMTP attempt: %s %v", test.id, err)
		}
	}
	if ok, err := answer(team.BrowserOwner, "decline", "cancel", nil); !ok || err != nil || persisted("decline")["status"] != "canceled" {
		t.Fatalf("cancel did not settle the card without sending: %v", err)
	}
	if smtp.accepted.Load() != before {
		t.Fatal("a rejected or cancelled decision reached SMTP")
	}
	// Load a second host's old snapshot before the first receives approval.
	second, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	type decided struct {
		ok  bool
		err error
	}
	for _, test := range []struct{ id, acknowledgement, want string }{
		{"accept", "250 queued", "sent"},
		{"reject", "550 rejected", "failed"},
		{"unknown", "", "delivery-unknown"},
	} {
		t.Run(test.id, func(t *testing.T) {
			out := make(chan decided, 1)
			go func() {
				ok, err := answer(team.BrowserOwner, test.id, "send", object{"fields": object{
					"to": "Edited <edited@example.test>", "bcc": "blind@example.test", "body": "approved fixture content",
				}})
				out <- decided{ok, err}
			}()
			var message approvedSMTPMessage
			select {
			case message = <-smtp.messages:
			case got := <-out:
				t.Fatalf("card settled without using fixture SMTP: %+v", got)
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for fixture SMTP")
			}
			claimed := persisted(test.id)
			messageID := str(claimed["deliveryMessageId"])
			if claimed["status"] != "delivery-unknown" || messageID == "" ||
				!strings.Contains(message.data, "Message-ID: <"+messageID+">") ||
				!strings.Contains(message.data, "approved fixture content") ||
				strings.Contains(message.data, "Bcc:") || strings.Contains(message.data, testMailPassword) ||
				len(message.envelopes) != 2 || message.envelopes[0] != "RCPT TO:<edited@example.test>" ||
				message.envelopes[1] != "RCPT TO:<blind@example.test>" {
				t.Fatal("SMTP accepted a payload without the durable claim or with incorrect recipients")
			}
			for _, choice := range []string{"send", "cancel"} {
				if ok, err := second.connectors.answerMailSend(ctx, team.BrowserOwner, object{"requestId": test.id, "choice": choice}); ok || err == nil {
					t.Fatalf("a stale second host could %s a claimed card", choice)
				}
			}
			smtp.acknowledgements <- test.acknowledgement
			if got := <-out; !got.ok || got.err != nil {
				t.Fatalf("owner answer failed: %+v", got)
			}
			if card := persisted(test.id); card["status"] != test.want || card["deliveryMessageId"] != messageID {
				t.Fatalf("outcome %s was not persisted with its Message-ID", test.want)
			}
			state := browserRequest("state", object{}, cookies[0])
			var view struct {
				OK    bool
				Value struct{ MailRequests map[string][]object }
			}
			if err := json.Unmarshal(state.Body.Bytes(), &view); err != nil || !view.OK {
				t.Fatalf("browser state refresh failed: %v", err)
			}
			var refreshed bool
			for _, row := range view.Value.MailRequests[botID] {
				if row["id"] == test.id && row["status"] == test.want && row["deliveryMessageId"] == messageID {
					refreshed = true
				}
			}
			if !refreshed {
				t.Fatal("browser state refresh lost the persisted outcome or reconciliation ID")
			}
			if ok, err := answer(team.BrowserOwner, test.id, "send", nil); ok || err == nil {
				t.Fatal("a repeated browser answer was accepted")
			}
		})
	}
	// A process can stop after the claim commits but before it dials SMTP.
	if _, _, _, _, err := r.connectors.claimMailSend(ctx, "interrupted", nil); err != nil {
		t.Fatal(err)
	}
	second.Close()
	r.Close()
	restarted, err := Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	for _, id := range []string{"unknown", "interrupted"} {
		if ok, err := restarted.connectors.answerMailSend(ctx, team.BrowserOwner, object{
			"requestId": id, "choice": "send",
		}); ok || err == nil || persisted(id)["status"] != "delivery-unknown" || smtp.accepted.Load() != before+3 {
			t.Fatal("restarting the host could repeat an unconfirmed SMTP attempt")
		}
	}
	if keyed {
		if err := restarted.home.Write(ctx, func(tx *store.WriteTx) error {
			if _, err := tx.Field("mailRequests"); !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("answering an imported card must not create a plain field: %v", err)
			}
			entities, err := tx.Entities("mailRequests")
			if err != nil || len(entities) != 2 || entities[1].ID != "other-bot" || string(entities[1].Data) != string(untouched) {
				return fmt.Errorf("answering an imported card modified another Bot's cards: %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

type approvedSMTPMessage struct {
	envelopes []string
	data      string
}

type approvedSMTP struct {
	*mailListener
	messages         chan approvedSMTPMessage
	acknowledgements chan string
}

func startApprovedMailSMTP(t *testing.T) *approvedSMTP {
	t.Helper()
	server := &approvedSMTP{mailListener: loopbackMailListener(t),
		messages: make(chan approvedSMTPMessage, 4), acknowledgements: make(chan string, 4)}
	go func() {
		for {
			connection, err := server.Accept()
			if err != nil {
				return
			}
			go server.serve(connection)
		}
	}()
	return server
}

func (s *approvedSMTP) serve(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	scan := bufio.NewScanner(conn)
	write := func(text string) { _, _ = fmt.Fprint(conn, text+"\r\n") }
	write("220 synthetic approval SMTP")
	var mail approvedSMTPMessage
	authed := false
	for scan.Scan() {
		line := scan.Text()
		switch {
		case strings.HasPrefix(line, "EHLO "):
			write("250-fixture")
			write("250 AUTH PLAIN")
		case strings.HasPrefix(line, "AUTH PLAIN "):
			raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(line, "AUTH PLAIN "))
			authed = err == nil && string(raw) == "\x00"+testMailAddress+"\x00"+testMailPassword
			if authed {
				write("235 authenticated")
			} else {
				write("535 wrong fixture credential")
			}
		case line == "MAIL FROM:<"+testMailAddress+">" && authed:
			write("250 sender accepted")
		case strings.HasPrefix(line, "RCPT TO:<") && authed && strings.HasSuffix(line, "@example.test>"):
			mail.envelopes = append(mail.envelopes, line)
			write("250 fixture recipient accepted")
		case line == "DATA" && len(mail.envelopes) > 0:
			write("354 begin")
			var data strings.Builder
			for scan.Scan() {
				if scan.Text() == "." {
					mail.data = data.String()
					s.messages <- mail
					select {
					case ack := <-s.acknowledgements:
						if ack != "" {
							write(ack)
						}
					case <-time.After(5 * time.Second):
					}
					return
				}
				data.WriteString(scan.Text() + "\n")
			}
			return
		case line == "QUIT":
			write("221 closing")
			return
		default:
			write("502 only explicit fixture mail is accepted")
		}
	}
}
