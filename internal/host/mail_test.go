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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/httpapi"
	"github.com/renjiegod/godbot/internal/mailbox"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

const (
	testMailAddress  = "owner@example.test"
	testMailPassword = "fixture-only-mail-app-password-2d3a"
)

type mailListener struct {
	net.Listener
	accepted atomic.Int64
}

func (l *mailListener) Accept() (net.Conn, error) {
	connection, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return connection, err
}

func loopbackMailListener(t *testing.T) *mailListener {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return &mailListener{Listener: l}
}

func beginFixtureIMAP(t *testing.T) (*mailListener, imap.UID) {
	t.Helper()
	listening := loopbackMailListener(t)
	memory := imapmemserver.New()
	user := imapmemserver.NewUser(testMailAddress, testMailPassword)
	for _, folder := range []string{"INBOX", "Receipts", "Drafts"} {
		if err := user.Create(folder, nil); err != nil {
			t.Fatal(err)
		}
	}
	memory.AddUser(user)
	s := imapserver.New(&imapserver.Options{InsecureAuth: true, NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
		return memory.NewSession(), nil, nil
	}})
	go func() { _ = s.Serve(listening) }()
	t.Cleanup(func() { _ = s.Close() })
	client, err := imapclient.DialInsecure(listening.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Login(testMailAddress, testMailPassword).Wait(); err != nil {
		t.Fatal(err)
	}
	for i, subject := range []string{"Fixture first seen", "Fixture second unread"} {
		message := strings.NewReader("From: colleague@example.test\r\nTo: " + testMailAddress +
			"\r\nSubject: " + subject + "\r\nDate: Tue, 01 Dec 2026 01:02:03 +0000\r\n\r\nsynthetic body\r\n")
		options := &imap.AppendOptions{}
		if i == 0 {
			options.Flags = []imap.Flag{imap.FlagSeen}
		}
		appendFixtureMail(t, client, "INBOX", message, options)
	}
	receipt := strings.Join([]string{
		"From: colleague@example.test", "To: " + testMailAddress, "Cc: witness@example.test",
		"Subject: Fixture receipt", "Date: Tue, 01 Dec 2026 01:02:03 +0000",
		"MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="fixture"`, "",
		"--fixture", `Content-Type: text/plain; charset="UTF-8"`, "Content-Transfer-Encoding: base64", "",
		base64.StdEncoding.EncodeToString([]byte("Synthetic café receipt.")),
		"--fixture", "Content-Type: application/octet-stream", "Content-Transfer-Encoding: base64",
		`Content-Disposition: attachment; filename="receipt.txt"`, "",
		base64.StdEncoding.EncodeToString([]byte("SYNTHETIC-ATTACHMENT-CONTENT")), "--fixture--", "",
	}, "\r\n")
	appendFixtureMail(t, client, "Receipts", strings.NewReader(receipt), nil)
	if err := client.Logout().Wait(); err != nil {
		t.Fatal(err)
	}
	return listening, 2
}

func appendFixtureMail(t *testing.T, client *imapclient.Client, folder string, message *strings.Reader, options *imap.AppendOptions) {
	t.Helper()
	cmd := client.Append(folder, int64(message.Len()), options)
	if _, err := message.WriteTo(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

type fixtureSMTP struct {
	*mailListener
	allow      atomic.Bool
	auths      atomic.Int64
	unexpected atomic.Int64
}

func beginFixtureSMTP(t *testing.T) *fixtureSMTP {
	t.Helper()
	s := &fixtureSMTP{mailListener: loopbackMailListener(t)}
	go func() {
		for {
			conn, err := s.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *fixtureSMTP) serve(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
	scan := bufio.NewScanner(conn)
	write := func(text string) { _, _ = fmt.Fprint(conn, text) }
	write("220 fixture SMTP\r\n")
	for scan.Scan() {
		line := scan.Text()
		switch {
		case strings.HasPrefix(line, "EHLO "):
			write("250-fixture\r\n250 AUTH PLAIN\r\n")
		case strings.HasPrefix(line, "AUTH PLAIN "):
			s.auths.Add(1)
			raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(line, "AUTH PLAIN "))
			if err == nil && s.allow.Load() && string(raw) == "\x00"+testMailAddress+"\x00"+testMailPassword {
				write("235 authenticated\r\n")
			} else {
				write("535 bad password\r\n")
			}
		case line == "*":
			write("501 authentication aborted\r\n")
		case line == "QUIT":
			write("221 closing\r\n")
			return
		default:
			s.unexpected.Add(1)
			write("502 unsupported in this fixture\r\n")
		}
	}
}

func TestMailboxOwnerSetupAndBotSearch(t *testing.T) {
	r, dir := openConnectorRuntime(t)
	ctx := t.Context()
	allowed, err := r.createBot(ctx, botOptions{name: "Mailbox fixture"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := r.createBot(ctx, botOptions{name: "Other fixture"})
	if err != nil {
		t.Fatal(err)
	}
	allowedID, otherID := str(allowed["id"]), str(other["id"])
	allowedSession, otherSession := (teamView{r}).ChatOf(allowedID), (teamView{r}).ChatOf(otherID)
	if allowedSession == "" || otherSession == "" || allowedSession == otherSession {
		t.Fatal("fixture did not create separate Bot conversations")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	service := team.NewService(team.NewRepository(r.home, root), team.Config{Writer: r})
	const origin = "http://127.0.0.1:34567"
	browser, login, err := httpapi.New("127.0.0.1:34567", service, httpapi.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, route string, cookie *http.Cookie, raw string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, route, strings.NewReader(raw))
		if method == "POST" {
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		browser.ServeHTTP(w, req)
		return w
	}
	post := func(cookie *http.Cookie, endpoint string, values object) *httptest.ResponseRecorder {
		return request("POST", origin+"/api/godbot/team", cookie, string(mustJSON(object{"endpoint": endpoint, "payload": values})))
	}
	imapListener, lastUID := beginFixtureIMAP(t)
	smtp := beginFixtureSMTP(t)
	body := object{"address": testMailAddress, "password": testMailPassword, "provider": "other",
		"imapHost": "127.0.0.1", "imapPort": imapListener.Addr().(*net.TCPAddr).Port, "imapTls": false,
		"smtpHost": "127.0.0.1", "smtpPort": smtp.Addr().(*net.TCPAddr).Port, "smtpTls": false}
	before := imapListener.accepted.Load()
	if w := post(nil, "mail-account-add", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous setup = %d", w.Code)
	}
	for _, caller := range []team.Caller{team.PhoneOwner, team.RemotePeer} {
		for _, endpoint := range []string{"mail-account-add", "mail-account-remove", "mail-rule-set", "connector-set"} {
			got, handled := r.Write(ctx, caller, endpoint, object{"id": "mail"})
			if !handled || got.Error == nil || got.Error.Code != "bot/forbidden" {
				t.Fatalf("caller %d could use %s", caller, endpoint)
			}
		}
	}
	if imapListener.accepted.Load() != before || smtp.accepted.Load() != 0 {
		t.Fatal("an unauthorized caller reached a fixture mail server")
	}
	authed := request("GET", login, nil, "")
	if authed.Code != http.StatusSeeOther || len(authed.Result().Cookies()) != 1 {
		t.Fatal("the Web owner could not log in")
	}
	owner := authed.Result().Cookies()[0]
	if w := post(nil, "mail-rule-set", object{"addRecipient": "unauthorized@example.test"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous rule change = %d", w.Code)
	}
	checkRules := func(patch object, recipients []string, noDraft []string) {
		t.Helper()
		w := post(owner, "mail-rule-set", patch)
		var view struct {
			OK    bool
			Value struct{ AllowedRecipients, NoDraftFor []string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || !view.OK ||
			!slices.Equal(view.Value.AllowedRecipients, recipients) || !slices.Equal(view.Value.NoDraftFor, noDraft) {
			t.Fatalf("mail rules = %s, expected recipients %v and blocked Bots %v (%v)", w.Body, recipients, noDraft, err)
		}
	}
	checkRules(object{"mode": "no-draft", "botId": allowedID}, nil, []string{allowedID})
	checkRules(object{"mode": "allow-recipient", "botId": allowedID,
		"recipients": []string{"Receiver <Receiver@example.test>", "receiver@example.test; invalid", "second@example.test"}},
		[]string{"receiver@example.test", "second@example.test"}, nil)
	checkRules(object{"mode": "require-approval", "address": "receiver@example.test", "botId": "unknown", "noDraft": true},
		[]string{"second@example.test"}, nil)
	checkRules(object{"addRecipient": "third@example.test", "removeRecipient": "second@example.test", "botId": otherID, "noDraft": true},
		[]string{"third@example.test"}, []string{otherID})
	if imapListener.accepted.Load() != before || smtp.accepted.Load() != 0 {
		t.Fatal("editing mail rules connected to a fixture server")
	}

	// SMTP must also accept authentication before a mailbox becomes visible.
	denied := post(owner, "mail-account-add", body)
	if !strings.Contains(denied.Body.String(), "SMTP") || len(configuredMail(r.connectors.saved())) != 0 ||
		strings.Contains(denied.Body.String(), testMailPassword) {
		t.Fatal("failed SMTP setup persisted a mailbox or exposed its password")
	}
	smtp.allow.Store(true)
	before = imapListener.accepted.Load()
	setup := post(owner, "mail-account-add", body)
	var view struct {
		OK    bool
		Value struct {
			Accounts []struct{ ID, State, Address string }
		}
	}
	if err := json.Unmarshal(setup.Body.Bytes(), &view); err != nil || !view.OK || len(view.Value.Accounts) != 1 ||
		view.Value.Accounts[0].State != "ready" || view.Value.Accounts[0].Address != testMailAddress ||
		strings.Contains(setup.Body.String(), testMailPassword) {
		t.Fatalf("setup failed: %d %v", setup.Code, err)
	}
	accounts := configuredMail(r.connectors.saved())
	if len(accounts) != 1 || smtp.auths.Load() != 2 || smtp.unexpected.Load() != 0 ||
		imapListener.accepted.Load() != before+1 {
		t.Fatal("both protocols did not independently verify the installation")
	}
	if err := r.home.Read(ctx, func(tx *store.ReadTx) error {
		fields, err := tx.Team()
		if strings.Contains(string(fields["connectors"]), testMailPassword) {
			t.Fatal("mail password escaped into connector state")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lookup := func(session, name string) agent.Tool {
		t.Helper()
		tools, err := r.tools.Tools(ctx, session)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range tools {
			if tool.Definition().Name == name {
				return tool
			}
		}
		return nil
	}
	for _, name := range []string{mailSearchName, mailReadName, mailDraftName} {
		if lookup(allowedSession, name) == nil || lookup(otherSession, name) == nil {
			t.Fatalf("configured mail tool %s absent from a Bot's tools", name)
		}
	}
	rawConnector, err := r.connectors.Connector(ctx, otherSession)
	if err != nil {
		t.Fatal(err)
	}
	stale := make(map[string]agent.Tool)
	for _, tool := range rawConnector.Tools {
		stale[tool.Definition().Name] = tool
	}
	if stale[mailSearchName] == nil || stale[mailReadName] == nil || stale[mailDraftName] == nil {
		t.Fatal("could not capture the offered mail tools")
	}
	change := post(owner, "connector-set", object{"id": "mail", "offFor": []string{otherID}})
	if !strings.Contains(change.Body.String(), otherID) || lookup(otherSession, mailSearchName) != nil ||
		lookup(otherSession, mailReadName) != nil {
		t.Fatal("mail grant was not removed from the other Bot")
	}
	before = imapListener.accepted.Load()
	searchText := json.RawMessage(`{"unread":true,"subject":"Fixture","limit":1}`)
	readText := json.RawMessage(`{"uid":"1","folder":"Receipts"}`)
	deniedTool := agent.ToolCall{SessionID: otherSession, Name: mailSearchName,
		Arguments: json.RawMessage(`{"account":"` + accounts[0].ID + `","botId":"` + allowedID + `"}`)}
	for _, name := range []string{mailSearchName, mailReadName} {
		deniedTool.Name = name
		if name == mailReadName {
			deniedTool.Arguments = json.RawMessage(`{"uid":"1","folder":"Receipts","account":"` + accounts[0].ID + `","botId":"` + allowedID + `"}`)
		}
		_, err = stale[name].Execute(ctx, deniedTool)
		var policy *agent.ToolError
		if !errors.As(err, &policy) || imapListener.accepted.Load() != before {
			t.Fatalf("previously offered %s ignored the later Bot permission", name)
		}
	}
	allowedTool := agent.ToolCall{SessionID: allowedSession, Name: mailSearchName, Arguments: searchText}
	result, err := stale[mailSearchName].Execute(ctx, allowedTool)
	content := string(mustJSON(result.Content))
	if err != nil || imapListener.accepted.Load() != before+1 ||
		!strings.Contains(content, fmt.Sprintf("[%d]", lastUID)) || !strings.Contains(content, "Fixture second unread") ||
		strings.Contains(content, "Fixture first seen") || strings.Contains(content, testMailPassword) {
		t.Fatalf("authorized search did not read the fixture envelope: %s %v", content, err)
	}
	result, err = stale[mailReadName].Execute(ctx, agent.ToolCall{SessionID: allowedSession, Name: mailReadName, Arguments: readText})
	content = string(mustJSON(result.Content))
	if err != nil || imapListener.accepted.Load() != before+2 || !strings.Contains(content, "Subject: Fixture receipt") ||
		!strings.Contains(content, "Synthetic café receipt.") || !strings.Contains(content, "receipt.txt") ||
		!strings.Contains(content, "Cc: witness@example.test") || strings.Contains(content, "SYNTHETIC-ATTACHMENT-CONTENT") ||
		strings.Contains(content, "Fixture first seen") || strings.Contains(content, testMailPassword) {
		t.Fatalf("mail_read did not return the requested message and bounded metadata: %s %v", content, err)
	}
	allowedTool.Arguments = json.RawMessage(`{"unread":true,"folder":"Receipts"}`)
	result, err = stale[mailSearchName].Execute(ctx, allowedTool)
	if err != nil || !strings.Contains(string(mustJSON(result.Content)), "Fixture receipt") || smtp.auths.Load() != 2 || smtp.unexpected.Load() != 0 {
		t.Fatalf("mail_read changed the unread state or contacted SMTP: %s %v", mustJSON(result.Content), err)
	}
	for _, args := range []string{
		`{"uid":"1","folder":"Receipts","thread":true}`,
		`{"uid":"1","folder":"Receipts","save_attachments":true}`,
	} {
		result, err = stale[mailReadName].Execute(ctx, agent.ToolCall{SessionID: allowedSession, Name: mailReadName, Arguments: json.RawMessage(args)})
		if err != nil || !strings.Contains(string(mustJSON(result.Content)), "one message at a time") || imapListener.accepted.Load() != before+3 {
			t.Fatal("mail_read attempted to request a thread or save attachments")
		}
	}
	draft := agent.ToolCall{SessionID: otherSession, Name: mailDraftName,
		Arguments: json.RawMessage(`{"to":"Receiver <receiver@example.test>","cc":"witness@example.test","bcc":"archive@example.test","subject":"Café draft","body":"First line\nCafé body."}`)}
	if _, err := stale[mailDraftName].Execute(ctx, draft); err == nil || imapListener.accepted.Load() != before+3 {
		t.Fatal("previously offered mail_draft ignored the later Bot permission")
	}
	draft.SessionID = allowedSession
	badDraft := draft
	badDraft.Arguments = json.RawMessage(`{"to":"receiver@example.test","subject":"Malformed\r\nBcc: other@example.test","body":"test"}`)
	result, err = stale[mailDraftName].Execute(ctx, badDraft)
	if err != nil || !strings.Contains(string(mustJSON(result.Content)), "Invalid draft fields") || imapListener.accepted.Load() != before+3 {
		t.Fatal("mail_draft did not reject malformed headers before connecting")
	}
	smtpBefore := smtp.accepted.Load()
	result, err = stale[mailDraftName].Execute(ctx, draft)
	if err != nil || !strings.Contains(string(mustJSON(result.Content)), "Draft saved") ||
		imapListener.accepted.Load() != before+4 || smtp.accepted.Load() != smtpBefore {
		t.Fatalf("mail_draft did not use IMAP alone: %s %v", mustJSON(result.Content), err)
	}
	draftResult, err := mailbox.Read(ctx, testMailAddress, testMailPassword, accounts[0].IMAP, "Drafts", 1)
	if err != nil || draftResult.Subject != "Café draft" || !strings.Contains(draftResult.Text, "Café body.") ||
		!strings.Contains(draftResult.To, "receiver@example.test") {
		t.Fatalf("draft was not readable in the IMAP Drafts folder: %+v %v", draftResult, err)
	}
	old := accounts[0]
	smtp.allow.Store(false)
	if invalid := post(owner, "mail-account-add", body); !strings.Contains(invalid.Body.String(), "SMTP") {
		t.Fatal("bad reconfiguration was accepted")
	}
	if password, ok := r.secretValue(mailSecret(old)); !ok || password != testMailPassword {
		t.Fatal("bad reconfiguration discarded the previous password")
	}
	smtp.allow.Store(true)
	replaced := post(owner, "mail-account-add", body)
	current := configuredMail(r.connectors.saved())
	if !strings.Contains(replaced.Body.String(), `"ok":true`) || len(current) != 1 ||
		current[0].ID != old.ID || current[0].PasswordRevision == old.PasswordRevision {
		t.Fatal("reconfiguring the account did not rotate credentials and retain its identity")
	}
	if _, retained := r.secretValue(mailSecret(old)); retained {
		t.Fatal("reconfiguring the account retained its earlier credential")
	}
	drop := post(owner, "mail-account-remove", object{"id": current[0].ID})
	password, stillStored := r.secretValue(mailSecret(current[0]))
	if !strings.Contains(drop.Body.String(), `"accounts":[]`) || password != "" || stillStored ||
		lookup(allowedSession, mailSearchName) != nil || lookup(allowedSession, mailReadName) != nil ||
		lookup(allowedSession, mailDraftName) != nil {
		t.Fatal("removing the mailbox did not retire its credential and Bot tools")
	}
	checkRules(nil, []string{"third@example.test"}, []string{otherID})
}

func TestMailboxKeepsLegacyPasswordReferencesIsolated(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	server := mailbox.Server{Host: "127.0.0.1", Port: 993, Secure: true}
	account := mailAccount{ID: "legacy-account", Address: "first.last@example.test", Auth: "password", IMAP: server, SMTP: server}
	if err := r.setSecret(ctx, mailSecret(account), testMailPassword, "Mail fixture"); err != nil {
		t.Fatal(err)
	}
	h := r.connectors
	if _, ok := h.mailPassword(account, []mailAccount{account}); !ok {
		t.Fatal("a supported migrated account could not read its legacy credential")
	}
	other := account
	other.ID, other.Address = "other-legacy-account", "first-last@example.test"
	if _, ok := h.mailPassword(other, []mailAccount{account, other}); ok {
		t.Fatal("an ambiguous legacy address exposed another mailbox credential")
	}
	other.PasswordRevision = "02AA991299AAEECC"
	if err := r.setSecret(ctx, mailSecret(other), "different-fixture-password", "Other mail fixture"); err != nil {
		t.Fatal(err)
	}
	if password, ok := h.mailPassword(other, []mailAccount{account, other}); !ok || password != "different-fixture-password" {
		t.Fatal("rotating the ambiguous credential did not establish a distinct reference")
	}
}
