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
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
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
		cmd := client.Append("INBOX", int64(message.Len()), options)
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
	if err := client.Logout().Wait(); err != nil {
		t.Fatal(err)
	}
	return listening, 2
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
		for _, endpoint := range []string{"mail-account-add", "mail-account-remove", "connector-set"} {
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
	lookup := func(session string) agent.Tool {
		t.Helper()
		tools, err := r.tools.Tools(ctx, session)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range tools {
			if tool.Definition().Name == mailSearchName {
				return tool
			}
		}
		return nil
	}
	if lookup(allowedSession) == nil || lookup(otherSession) == nil {
		t.Fatal("configured mail absent from a Bot's tools")
	}
	rawConnector, err := r.connectors.Connector(ctx, otherSession)
	if err != nil {
		t.Fatal(err)
	}
	var stale agent.Tool
	for _, tool := range rawConnector.Tools {
		if tool.Definition().Name == mailSearchName {
			stale = tool
		}
	}
	if stale == nil {
		t.Fatal("could not capture the offered mail search tool")
	}
	change := post(owner, "connector-set", object{"id": "mail", "offFor": []string{otherID}})
	if !strings.Contains(change.Body.String(), otherID) || lookup(otherSession) != nil {
		t.Fatal("mail grant was not removed from the other Bot")
	}
	before = imapListener.accepted.Load()
	searchText := json.RawMessage(`{"unread":true,"subject":"Fixture","limit":1}`)
	deniedTool := agent.ToolCall{SessionID: otherSession, Name: mailSearchName,
		Arguments: json.RawMessage(`{"account":"` + accounts[0].ID + `","botId":"` + allowedID + `"}`)}
	_, err = stale.Execute(ctx, deniedTool)
	var policy *agent.ToolError
	if !errors.As(err, &policy) || imapListener.accepted.Load() != before {
		t.Fatal("previously offered search ignored the later Bot permission")
	}
	allowedTool := agent.ToolCall{SessionID: allowedSession, Name: mailSearchName, Arguments: searchText}
	result, err := stale.Execute(ctx, allowedTool)
	content := string(mustJSON(result.Content))
	if err != nil || imapListener.accepted.Load() != before+1 ||
		!strings.Contains(content, fmt.Sprintf("[%d]", lastUID)) || !strings.Contains(content, "Fixture second unread") ||
		strings.Contains(content, "Fixture first seen") || strings.Contains(content, testMailPassword) {
		t.Fatalf("authorized search did not read the fixture envelope: %s %v", content, err)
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
	if !strings.Contains(drop.Body.String(), `"accounts":[]`) || password != "" || stillStored || lookup(allowedSession) != nil {
		t.Fatal("removing the mailbox did not retire its credential and Bot search")
	}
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
