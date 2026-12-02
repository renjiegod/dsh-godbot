package mailbox

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
)

func TestReadMailRequestsOnlyBoundedPlainText(t *testing.T) {
	for _, test := range []struct {
		name, subtype string
		wire          string
		reported      int
		missing       bool
		readError     string
	}{
		{name: "UTF-8 plain text within limit", subtype: "PLAIN", wire: strings.Repeat("信", bodyWireLimit/3), reported: bodyWireLimit + 51},
		{name: "HTML only returns metadata", subtype: "HTML", reported: 100},
		{name: "oversized literal refused", subtype: "PLAIN", wire: strings.Repeat("a", bodyWireLimit+1), reported: bodyWireLimit + 1, readError: "invalid partial body"},
		{name: "wire budget terminates excessive response", subtype: "PLAIN", wire: strings.Repeat("a", readWireLimit+1), reported: readWireLimit + 1, readError: "literal is open"},
		{name: "another UID refused", subtype: "PLAIN", missing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, seen := startReadMailFixture(t, test.subtype, test.wire, test.reported, test.missing)
			message, err := Read(t.Context(), "owner@example.test", "fixture-password", s, "Receipts", 42)
			if test.missing {
				if !errors.Is(err, ErrMessageNotFound) {
					t.Fatalf("wrong UID was treated as the requested message: %v", err)
				}
			} else if test.readError != "" {
				if err == nil || !strings.Contains(err.Error(), test.readError) {
					t.Fatalf("unexpected result for oversized partial body: %v", err)
				}
			} else {
				if err != nil || message.Subject != "Fixture" {
					t.Fatalf("message metadata unavailable: %v", err)
				}
				if test.subtype == "PLAIN" {
					if !message.TextAvailable || !message.Truncated || len(message.Text) != bodyTextLimit/3*3 || !utf8.ValidString(message.Text) {
						t.Fatal("the body was not truncated at a valid UTF-8 character boundary")
					}
				} else if message.TextAvailable || message.Text != "" {
					t.Fatal("HTML-only mail returned unsupported body content")
				}
			}
			var commands []string
			for command := range seen {
				commands = append(commands, command)
			}
			wireCommands := strings.Join(commands, "\n")
			if !strings.Contains(wireCommands, `EXAMINE "Receipts"`) || !strings.Contains(wireCommands, "UID FETCH 42 ") ||
				strings.Contains(wireCommands, "SELECT") || strings.Contains(wireCommands, "STORE") {
				t.Fatalf("unexpected IMAP conversation:\n%s", wireCommands)
			}
			peek := fmt.Sprintf("BODY.PEEK[1]<0.%d>", bodyWireLimit)
			if got := strings.Count(wireCommands, peek); (test.subtype == "PLAIN" && !test.missing && got != 1) ||
				((test.subtype != "PLAIN" || test.missing) && got != 0) {
				t.Fatalf("unexpected body requests:\n%s", wireCommands)
			}
		})
	}
}

func TestReadMailBoundsAttachmentMetadata(t *testing.T) {
	attachedText := &imap.BodyStructureMultiPart{
		Extended: &imap.BodyStructureMultiPartExt{Disposition: &imap.BodyStructureDisposition{
			Value: "ATTACHMENT", Params: map[string]string{"filename": "archive.eml"},
		}},
		Children: []imap.BodyStructure{&imap.BodyStructureSinglePart{Type: "text", Subtype: "plain"}},
	}
	named := &imap.BodyStructureSinglePart{
		Type: "application", Subtype: "octet-stream", Size: 9001,
		Params: map[string]string{"name": "file\r\n" + strings.Repeat("据", filenameLimit)},
	}
	children := []imap.BodyStructure{attachedText, &imap.BodyStructureSinglePart{Type: "text", Subtype: "plain"}}
	for range maxAttachments + 1 {
		children = append(children, named)
	}
	var message ReadMessage
	path, part := message.inspectBody(&imap.BodyStructureMultiPart{Children: children})
	if len(path) != 1 || path[0] != 2 || part != children[1] {
		t.Fatal("the text inside an attachment was selected as the message body")
	}
	if !message.MoreAttachments || len(message.Attachments) != maxAttachments || message.Attachments[0].Filename != "archive.eml" {
		t.Fatal("attachment metadata was not limited to the first entries")
	}
	filename := message.Attachments[1].Filename
	if message.Attachments[1].WireSize != 9001 || len(filename) > filenameLimit || !utf8.ValidString(filename) || strings.ContainsAny(filename, "\r\n") {
		t.Fatal("attachment name or size did not match the bounded metadata")
	}
}

func startReadMailFixture(t *testing.T, subtype, body string, reportedSize int, missing bool) (Server, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	observed := make(chan string, 16)
	go func() {
		defer close(observed)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		send := func(format string, args ...any) { _, _ = fmt.Fprintf(conn, format, args...) }
		send("* OK [CAPABILITY IMAP4rev2] fixture ready\r\n")
		in := bufio.NewScanner(conn)
		for in.Scan() {
			tag, command, ok := strings.Cut(in.Text(), " ")
			if !ok {
				return
			}
			if !strings.HasPrefix(command, "LOGIN ") {
				observed <- command
			}
			switch {
			case command == "CAPABILITY":
				send("* CAPABILITY IMAP4rev2\r\n%s OK ready\r\n", tag)
			case strings.HasPrefix(command, "LOGIN "):
				send("%s OK logged in\r\n", tag)
			case command == `EXAMINE "Receipts"`:
				send("* 1 EXISTS\r\n* OK [UIDVALIDITY 1] valid\r\n%s OK [READ-ONLY] ready\r\n", tag)
			case strings.HasPrefix(command, "UID FETCH 42 ") && strings.Contains(command, "BODYSTRUCTURE"):
				uid := 42
				if missing {
					uid = 41
				}
				send("* 1 FETCH (UID %d ENVELOPE (NIL \"Fixture\" NIL NIL NIL NIL NIL NIL NIL NIL) BODYSTRUCTURE (\"TEXT\" %q (\"CHARSET\" \"UTF-8\") NIL NIL \"8BIT\" %d 1 NIL NIL NIL NIL))\r\n%s OK fetched\r\n", uid, subtype, reportedSize, tag)
			case strings.HasPrefix(command, "UID FETCH 42 ") && strings.Contains(command, "BODY.PEEK[1]"):
				send("* 1 FETCH (UID 42 BODY[1]<0> {%d}\r\n%s)\r\n%s OK fetched\r\n", len(body), body, tag)
			default:
				send("%s BAD unexpected command\r\n", tag)
			}
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return Server{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port}, observed
}
