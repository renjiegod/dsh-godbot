// Package mailbox verifies configured mail accounts and reads IMAP messages.
package mailbox

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"net/smtp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"
)

const timeout = 15 * time.Second
const searchWireLimit = 4 << 20

type Server struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Secure   bool   `json:"secure"`
	StartTLS bool   `json:"starttls,omitempty"`
}

func (s Server) Valid() bool {
	if s.Host == "" || len(s.Host) > 253 || s.Port <= 0 || s.Port > 65535 {
		return false
	}
	if addr, err := netip.ParseAddr(s.Host); err == nil {
		return addr.Zone() == ""
	}
	return !strings.ContainsFunc(s.Host, func(ch rune) bool {
		return !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '.')
	})
}

// Verify opens and authenticates both mail protocols before the caller saves
// credentials. SMTP authentication does not issue any envelope or DATA command.
func Verify(ctx context.Context, address, password string, imapServer, smtpServer Server) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	results := make(chan error, 2)
	go func() {
		client, closeMail, err := loginIMAP(ctx, imapServer, address, password, 0)
		if err == nil {
			defer closeMail()
			defer client.Close()
			err = client.Logout().Wait()
		}
		if err != nil {
			err = errors.New("could not sign in to the IMAP server (check the server and app password)")
		}
		results <- err
	}()
	go func() {
		err := verifySMTP(ctx, smtpServer, address, password)
		if err != nil {
			err = errors.New("could not sign in to the SMTP server (check the server and app password)")
		}
		results <- err
	}()
	var failure error
	for range 2 {
		if err := <-results; err != nil && failure == nil {
			failure = err
			cancel()
		}
	}
	return failure
}

func dial(ctx context.Context, server Server) (net.Conn, func(), error) {
	if !server.Valid() {
		return nil, nil, errors.New("invalid mail server")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(server.Host, strconv.Itoa(server.Port)))
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	return conn, func() { stop(); _ = conn.Close() }, nil
}

func tlsSettings(server Server) *tls.Config {
	return &tls.Config{ServerName: server.Host, MinVersion: tls.VersionTLS12}
}

// Plaintext authentication is only permitted for a confirmed loopback socket.
// Custom remote servers that do not use implicit TLS must offer STARTTLS.
func needsStartTLS(conn net.Conn, server Server) bool {
	return server.StartTLS || !conn.RemoteAddr().(*net.TCPAddr).IP.IsLoopback()
}

func loginIMAP(ctx context.Context, server Server, username, password string, readBudget int64) (*imapclient.Client, func(), error) {
	conn, stop, err := dial(ctx, server)
	if err != nil {
		return nil, nil, err
	}
	if readBudget > 0 {
		conn = &boundedReadConn{Conn: conn, remaining: readBudget}
	}
	var client *imapclient.Client
	switch {
	case server.Secure:
		tlsConn := tls.Client(conn, tlsSettings(server))
		if err = tlsConn.HandshakeContext(ctx); err == nil {
			client = imapclient.New(tlsConn, nil)
		}
	case needsStartTLS(conn, server):
		client, err = imapclient.NewStartTLS(conn, &imapclient.Options{TLSConfig: tlsSettings(server)})
	default:
		client = imapclient.New(conn, nil)
	}
	if err == nil {
		err = client.WaitGreeting()
	}
	if err == nil && client.Caps().Has(imap.CapID) {
		_, err = client.ID(&imap.IDData{Name: "godbot", Version: "0.1", Vendor: "Godbot"}).Wait()
	}
	if err == nil {
		err = client.Login(username, password).Wait()
	}
	if err != nil {
		stop()
		if client != nil {
			_ = client.Close()
		}
		return nil, nil, err
	}
	return client, stop, nil
}

func verifySMTP(ctx context.Context, server Server, username, password string) error {
	return withSMTPLogin(ctx, server, username, password, (*smtp.Client).Quit)
}

func withSMTPLogin(ctx context.Context, server Server, username, password string, use func(*smtp.Client) error) error {
	conn, stop, err := dial(ctx, server)
	if err != nil {
		return err
	}
	defer stop()
	startTLS := !server.Secure && needsStartTLS(conn, server)
	if server.Secure {
		tlsConn := tls.Client(conn, tlsSettings(server))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return err
		}
		conn = tlsConn
	}
	client, err := smtp.NewClient(conn, server.Host)
	if err != nil {
		return err
	}
	defer client.Close()
	if startTLS {
		if err := client.StartTLS(tlsSettings(server)); err != nil {
			return err
		}
	}
	_, offered := client.Extension("AUTH")
	mechanisms := strings.Fields(strings.ToUpper(offered))
	var auth smtp.Auth
	switch {
	case slices.Contains(mechanisms, "PLAIN"):
		auth = smtp.PlainAuth("", username, password, server.Host)
	case slices.Contains(mechanisms, "LOGIN"):
		auth = smtpLogin{sasl.NewLoginClient(username, password)}
	default:
		return errors.New("the SMTP server has no supported password authentication")
	}
	if err := client.Auth(auth); err != nil {
		return err
	}
	return use(client)
}

type smtpLogin struct{ sasl.Client }

func (a smtpLogin) Start(_ *smtp.ServerInfo) (string, []byte, error) { return a.Client.Start() }
func (a smtpLogin) Next(data []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	return a.Client.Next(data)
}

type Query struct {
	Folder, From, To, Subject, Text string
	Since, Before                   time.Time
	Unread                          bool
	Limit                           int
}

type Message struct {
	UID                     imap.UID
	From, To, Subject, Date string
	Seen, Flagged           bool
}

// Search opens the mailbox read-only and fetches envelope and flags only.
func Search(ctx context.Context, address, password string, server Server, query Query) ([]Message, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, stop, err := loginIMAP(ctx, server, address, password, searchWireLimit)
	if err != nil {
		return nil, err
	}
	defer stop()
	defer client.Close()
	if _, err := client.Select(query.Folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return nil, err
	}
	criteria := imap.SearchCriteria{Since: query.Since, Before: query.Before}
	for _, field := range []imap.SearchCriteriaHeaderField{
		{Key: "From", Value: query.From}, {Key: "To", Value: query.To}, {Key: "Subject", Value: query.Subject},
	} {
		if field.Value != "" {
			criteria.Header = append(criteria.Header, field)
		}
	}
	if query.Text != "" {
		criteria.Text = []string{query.Text}
	}
	if query.Unread {
		criteria.NotFlag = []imap.Flag{imap.FlagSeen}
	}
	found, err := client.UIDSearch(&criteria, nil).Wait()
	if err != nil {
		return nil, err
	}
	matches, _ := found.All.(imap.UIDSet)
	set := recentUIDSet(matches, query.Limit)
	if len(set) == 0 {
		return nil, nil
	}
	rows, err := client.Fetch(set, &imap.FetchOptions{Envelope: true, Flags: true, UID: true}).Collect()
	if err != nil {
		return nil, err
	}
	messages := make([]Message, 0, min(len(rows), 100))
	seen := make(map[imap.UID]bool, cap(messages))
	for _, row := range rows {
		if !set.Contains(row.UID) || seen[row.UID] {
			continue
		}
		seen[row.UID] = true
		message := Message{UID: row.UID, Seen: slices.Contains(row.Flags, imap.FlagSeen), Flagged: slices.Contains(row.Flags, imap.FlagFlagged)}
		if envelope := row.Envelope; envelope != nil {
			message.From = mailLabel(addresses(envelope.From), headerLimit)
			message.To = mailLabel(addresses(envelope.To), headerLimit)
			message.Subject = mailLabel(envelope.Subject, headerLimit)
			if !envelope.Date.IsZero() {
				message.Date = envelope.Date.UTC().Format(time.RFC3339)
			}
		}
		messages = append(messages, message)
	}
	return messages, nil
}

// recentUIDSet trims a parsed IMAP UID set by message count. The IMAP client
// normalizes the received spans into ascending, disjoint ranges. Keeping the
// ranges compact also avoids wrapping a UID counter at the largest valid UID.
func recentUIDSet(matches imap.UIDSet, limit int) imap.UIDSet {
	if matches.Dynamic() {
		return nil
	}
	left := imap.UID(max(1, min(limit, 100)))
	for i := len(matches) - 1; i >= 0; i-- {
		span := matches[i]
		count := span.Stop - span.Start + 1
		if count >= left {
			set := slices.Clone(matches[i:])
			set[0].Start = span.Stop - left + 1
			return set
		}
		left -= count
	}
	return matches
}

func addresses(values []imap.Address) string {
	var out []string
	for _, value := range values {
		if address := value.Addr(); address != "" {
			out = append(out, address)
		} else if value.Name != "" {
			out = append(out, value.Name)
		}
	}
	return strings.Join(out, ", ")
}
