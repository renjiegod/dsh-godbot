package mailbox

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSearchFetchesOnlyNewestCompactUIDs(t *testing.T) {
	for _, test := range []struct {
		name, all, want string
		limit           int
	}{
		{"full 32-bit range", "1:4294967295", "4294967196:4294967295", 500},
		{"reversed repeated and separated ranges", "4294967294:4294967293,4294967100:1,4294967295,4294967295:4294967294,4294967290:4294967289,4294967290", "4294967289:4294967290,4294967293:4294967295", 5},
		{"all matches fit", "21,8:6,8", "6:8,21", 20},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := startUIDSearchFixture(t, test.all, "")
			_, err := Search(t.Context(), "owner@example.test", "fixture-password", server.mail(), Query{Folder: "INBOX", Limit: test.limit})
			if err != nil {
				t.Fatal(err)
			}
			fetch := <-server.fetch
			if fetch != test.want {
				t.Fatalf("UID FETCH requested %q, want %q", fetch, test.want)
			}
		})
	}
}

func TestSearchLimitsIMAPResponseAndResultHeaders(t *testing.T) {
	// The fixture returns a valid FETCH row whose subject exceeds the tool's
	// output limit and whose UID and flags match the requested message.
	subject := strings.Repeat("收", headerLimit)
	row := fmt.Sprintf("* 1 FETCH (UID 1 FLAGS () ENVELOPE (NIL {%d}\r\n%s NIL NIL NIL NIL NIL NIL NIL NIL))\r\n", len(subject), subject)
	server := startUIDSearchFixture(t, "1", row)
	got, err := Search(t.Context(), "owner@example.test", "fixture-password", server.mail(), Query{Folder: "INBOX", Limit: 1})
	if err != nil || len(got) != 1 || got[0].UID != 1 || got[0].Seen ||
		len(got[0].Subject) > headerLimit || !utf8.ValidString(got[0].Subject) || !strings.HasPrefix(subject, got[0].Subject) {
		t.Fatalf("bounded matching envelope = %v, %v", got, err)
	}
	if got[0].Subject == "" {
		t.Fatal("search did not return the valid prefix of the subject")
	}

	oversized := strings.Repeat("a", searchWireLimit+1)
	row = fmt.Sprintf("* 1 FETCH (UID 1 FLAGS () ENVELOPE (NIL {%d}\r\n%s NIL NIL NIL NIL NIL NIL NIL NIL))\r\n", len(oversized), oversized)
	server = startUIDSearchFixture(t, "1", row)
	if _, err := Search(t.Context(), "owner@example.test", "fixture-password", server.mail(), Query{Folder: "INBOX", Limit: 1}); err == nil {
		t.Fatal("server returned mail metadata above the search byte budget")
	}
}

type uidSearchFixture struct {
	listener net.Listener
	fetch    chan string
}

func (s uidSearchFixture) mail() Server {
	return Server{Host: "127.0.0.1", Port: s.listener.Addr().(*net.TCPAddr).Port}
}

func startUIDSearchFixture(t *testing.T, matches, rows string) uidSearchFixture {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := uidSearchFixture{listener: listener, fetch: make(chan string, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(s.fetch)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		out := bufio.NewWriter(conn)
		send := func(format string, args ...any) {
			_, _ = fmt.Fprintf(out, format, args...)
			_ = out.Flush()
		}
		send("* OK [CAPABILITY IMAP4rev2] fixture ready\r\n")
		in := bufio.NewScanner(conn)
		for in.Scan() {
			line := strings.Fields(in.Text())
			if len(line) < 2 {
				return
			}
			tag, command := line[0], strings.ToUpper(line[1])
			switch command {
			case "CAPABILITY":
				send("* CAPABILITY IMAP4rev2\r\n%s OK ready\r\n", tag)
			case "LOGIN":
				send("%s OK logged in\r\n", tag)
			case "EXAMINE":
				send("* 1 EXISTS\r\n* OK [UIDVALIDITY 1] valid\r\n%s OK [READ-ONLY] ready\r\n", tag)
			case "UID":
				if len(line) >= 4 && line[2] == "SEARCH" {
					send("* ESEARCH (TAG %q) UID ALL %s\r\n%s OK matched\r\n", tag, matches, tag)
				} else if len(line) >= 4 && line[2] == "FETCH" {
					s.fetch <- line[3]
					send("%s%s OK fetched\r\n", rows, tag)
					return
				} else {
					send("%s BAD unexpected UID command\r\n", tag)
				}
			default:
				send("%s BAD unexpected command\r\n", tag)
			}
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); <-done })
	return s
}
