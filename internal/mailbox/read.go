package mailbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime/quotedprintable"
	"net"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

const (
	readWireLimit  = 256 << 10
	bodyWireLimit  = 64 << 10
	bodyTextLimit  = 16 << 10
	headerLimit    = 512
	filenameLimit  = 256
	maxAttachments = 20
	maxMIMEDepth   = 32
)

var ErrMessageNotFound = errors.New("no mail with this UID")

type ReadMessage struct {
	From, To, Cc, Subject, Date string
	Text                        string
	TextAvailable, Truncated    bool
	Attachments                 []Attachment
	MoreAttachments             bool
}

type Attachment struct {
	Filename string
	WireSize uint32
}

// Read examines a folder and fetches the specified UID without changing flags.
// Only the first plain-text body part is fetched. Other parts contribute only
// their names and sizes from the IMAP body structure.
func Read(ctx context.Context, address, password string, server Server, folder string, uid imap.UID) (ReadMessage, error) {
	var result ReadMessage
	if uid == 0 {
		return result, ErrMessageNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, stop, err := loginIMAP(ctx, server, address, password, readWireLimit)
	if err != nil {
		return result, err
	}
	defer stop()
	defer client.Close()
	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return result, err
	}

	var envelope *imap.Envelope
	var structure imap.BodyStructure
	err = readUID(client, uid, &imap.FetchOptions{
		Envelope: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
	}, func(item imapclient.FetchItemData) error {
		switch item := item.(type) {
		case imapclient.FetchItemDataEnvelope:
			envelope = item.Envelope
		case imapclient.FetchItemDataBodyStructure:
			structure = item.BodyStructure
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	if envelope == nil || structure == nil {
		return result, errors.New("message metadata is missing")
	}
	result.From = mailLabel(addresses(envelope.From), headerLimit)
	result.To = mailLabel(addresses(envelope.To), headerLimit)
	result.Cc = mailLabel(addresses(envelope.Cc), headerLimit)
	result.Subject = mailLabel(envelope.Subject, headerLimit)
	if !envelope.Date.IsZero() {
		result.Date = envelope.Date.UTC().Format(time.RFC3339)
	}
	path, textPart := result.inspectBody(structure)
	if textPart == nil {
		return result, nil
	}

	section := &imap.FetchItemBodySection{Part: path, Peek: true, Partial: &imap.SectionPartial{Size: bodyWireLimit}}
	var wire []byte
	err = readUID(client, uid, &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}, func(item imapclient.FetchItemData) error {
		data, ok := item.(imapclient.FetchItemDataBodySection)
		if !ok || !data.MatchCommand(section) || data.Literal == nil {
			return nil
		}
		if wire != nil || data.Literal.Size() > bodyWireLimit {
			return errors.New("invalid partial body returned by mail server")
		}
		var err error
		wire, err = io.ReadAll(io.LimitReader(data.Literal, bodyWireLimit+1))
		return err
	})
	if err != nil {
		return result, err
	}
	if wire == nil || len(wire) > bodyWireLimit {
		return result, errors.New("bounded message body is missing")
	}
	result.Text, result.TextAvailable, result.Truncated = decodeMailText(wire, textPart)
	return result, nil
}

func readUID(client *imapclient.Client, uid imap.UID, options *imap.FetchOptions, read func(imapclient.FetchItemData) error) error {
	options.UID = true
	cmd := client.Fetch(imap.UIDSetNum(uid), options)
	var gotUID imap.UID
	var readErr error
	if message := cmd.Next(); message != nil {
		for item := message.Next(); item != nil; item = message.Next() {
			if data, ok := item.(imapclient.FetchItemDataUID); ok {
				gotUID = data.UID
			} else if readErr == nil {
				readErr = read(item)
			}
		}
	}
	if err := cmd.Close(); err != nil {
		return err
	}
	if gotUID != uid {
		return ErrMessageNotFound
	}
	return readErr
}

func (result *ReadMessage) inspectBody(structure imap.BodyStructure) ([]int, *imap.BodyStructureSinglePart) {
	var path []int
	var textPart *imap.BodyStructureSinglePart
	structure.Walk(func(partPath []int, part imap.BodyStructure) bool {
		if len(partPath) > maxMIMEDepth {
			result.MoreAttachments = true
			return false
		}
		disposition := part.Disposition()
		attached := disposition != nil && strings.EqualFold(disposition.Value, "attachment")
		single, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			// A multipart attachment is listed as one item. Its parts
			// cannot supply a candidate for the message's visible body.
			if attached {
				result.addAttachment(disposition.Params["filename"], 0)
			}
			return !attached
		}
		if filename := single.Filename(); attached || filename != "" {
			result.addAttachment(filename, single.Size)
		} else if textPart == nil && single.MediaType() == "text/plain" && supportedTextPart(single) {
			path, textPart = slices.Clone(partPath), single
		}
		return true
	})
	return path, textPart
}

func (result *ReadMessage) addAttachment(filename string, size uint32) {
	if len(result.Attachments) == maxAttachments {
		result.MoreAttachments = true
		return
	}
	result.Attachments = append(result.Attachments, Attachment{mailLabel(filename, filenameLimit), size})
}

func supportedTextPart(part *imap.BodyStructureSinglePart) bool {
	switch strings.ToLower(part.Encoding) {
	case "", "7bit", "8bit", "binary", "base64", "quoted-printable":
	default:
		return false
	}
	switch strings.ToLower(part.Params["charset"]) {
	case "", "ascii", "us-ascii", "utf8", "utf-8", "iso-8859-1", "latin1":
		return true
	}
	return false
}

func decodeMailText(wire []byte, part *imap.BodyStructureSinglePart) (string, bool, bool) {
	var input io.Reader = bytes.NewReader(wire)
	switch strings.ToLower(part.Encoding) {
	case "base64":
		input = base64.NewDecoder(base64.StdEncoding, input)
	case "quoted-printable":
		input = quotedprintable.NewReader(input)
	}
	decoded, err := io.ReadAll(input)
	truncated := part.Size > uint32(len(wire))
	// Truncating the wire prefix can cut a transfer-encoded character.
	if err != nil && !(truncated && len(decoded) > 0) {
		return "", false, false
	}
	body := string(decoded)
	if charset := strings.ToLower(part.Params["charset"]); charset == "iso-8859-1" || charset == "latin1" {
		var latin1 strings.Builder
		for _, b := range decoded {
			latin1.WriteRune(rune(b))
		}
		body = latin1.String()
	}
	body, capped := limitText(body, bodyTextLimit)
	return body, true, truncated || capped
}

func limitText(value string, limit int) (string, bool) {
	value = strings.ToValidUTF8(value, "\uFFFD")
	if len(value) <= limit {
		return value, false
	}
	end := limit
	for !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end], true
}

func mailLabel(value string, limit int) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	capped, _ := limitText(strings.TrimSpace(value), limit)
	return capped
}

// Bound all incoming bytes including unexpected literals and metadata, before
// TLS or the IMAP decoder can buffer them.
type boundedReadConn struct {
	net.Conn
	remaining int64
}

func (conn *boundedReadConn) Read(p []byte) (int, error) {
	if conn.remaining == 0 {
		return 0, errors.New("IMAP read response exceeds byte limit")
	}
	n, err := conn.Conn.Read(p[:min(int64(len(p)), conn.remaining)])
	conn.remaining -= int64(n)
	return n, err
}
