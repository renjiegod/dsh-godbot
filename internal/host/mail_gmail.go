package host

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/mailbox"
)

var gmailMessageID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type gmailMessage struct {
	ID      string    `json:"id"`
	Labels  []string  `json:"labelIds"`
	Payload gmailPart `json:"payload"`
}

type gmailPart struct {
	MIME     string `json:"mimeType"`
	Filename string `json:"filename"`
	Headers  []struct {
		Name, Value string
	} `json:"headers"`
	Body struct {
		Data string `json:"data"`
		Size uint32 `json:"size"`
	} `json:"body"`
	Parts []gmailPart `json:"parts"`
}

func (m gmailMessage) header(name string) string {
	for _, header := range m.Payload.Headers {
		if strings.EqualFold(header.Name, name) {
			return clip(strings.NewReplacer("\r", " ", "\n", " ", "\x00", "").Replace(header.Value), 512)
		}
	}
	return ""
}

func (h *connectorHub) mailGmailGetter(ctx context.Context, account mailAccount) (func(string, any) error, error) {
	var access string
	if account.GoogleRevision == "" {
		promoted, token, err := h.promoteLegacyMailGoogle(ctx, account)
		if err != nil {
			return nil, err
		}
		account, access = promoted, token
	} else {
		token, _, ok := h.mailGoogleCredentials(account)
		if !ok {
			return nil, errors.New("the Google mailbox credentials are unavailable")
		}
		access = token
	}
	refreshed := false
	g := h.mailGoogle
	return func(path string, into any) error {
		err := g.get(ctx, g.gmail+path, access, into)
		if err != googleMailHTTPError(401) || refreshed {
			return err
		}
		refreshed = true
		access, err = h.refreshMailGoogle(ctx, account, access)
		if err != nil {
			return err
		}
		return g.get(ctx, g.gmail+path, access, into)
	}, nil
}

func (h *connectorHub) searchGmail(ctx context.Context, account mailAccount, query mailbox.Query) (agent.ToolResult, error) {
	if query.Limit < 1 || query.Limit > 100 || strings.ContainsAny(query.Folder, "\x00\r\n") {
		return agent.TextResult("Invalid mailbox search arguments."), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	get, err := h.mailGmailGetter(ctx, account)
	if err != nil {
		return agent.TextResult("Reconnect this mailbox in Settings before searching."), nil
	}
	var filters []string
	if query.Folder == "INBOX" {
		filters = append(filters, "in:inbox")
	} else if query.Folder != "gmail" {
		filters = append(filters, "in:"+strconv.Quote(query.Folder))
	}
	for _, field := range []struct{ name, value string }{
		{"from", query.From}, {"to", query.To}, {"subject", query.Subject},
	} {
		if field.value != "" {
			filters = append(filters, field.name+":"+strconv.Quote(field.value))
		}
	}
	if query.Text != "" {
		filters = append(filters, strconv.Quote(query.Text))
	}
	if !query.Since.IsZero() {
		filters = append(filters, "after:"+strconv.FormatInt(query.Since.Unix(), 10))
	}
	if !query.Before.IsZero() {
		filters = append(filters, "before:"+strconv.FormatInt(query.Before.Unix(), 10))
	}
	if query.Unread {
		filters = append(filters, "is:unread")
	}
	search := url.Values{"q": {strings.Join(filters, " ")}, "maxResults": {strconv.Itoa(query.Limit)}}
	var answer struct {
		Messages []struct{ ID string } `json:"messages"`
	}
	const failure = "Could not search the mailbox. Check the account settings and folder."
	if err := get("/messages?"+search.Encode(), &answer); err != nil {
		return agent.TextResult(failure), nil
	}
	metadata := url.Values{"format": {"metadata"}, "metadataHeaders": {"Subject", "From", "To", "Date"}}
	lines := make([]string, 0, min(query.Limit, len(answer.Messages)))
	for _, message := range answer.Messages[:min(query.Limit, len(answer.Messages))] {
		if !gmailMessageID.MatchString(message.ID) {
			return agent.TextResult(failure), nil
		}
		var details gmailMessage
		if err := get("/messages/"+message.ID+"?"+metadata.Encode(), &details); err != nil || details.ID != message.ID {
			return agent.TextResult(failure), nil
		}
		label := fmt.Sprintf("- [%s] %s %s → %s — %s", message.ID, details.header("Date"), details.header("From"), details.header("To"), details.header("Subject"))
		if slices.Contains(details.Labels, "UNREAD") {
			label += " (unread)"
		}
		if slices.Contains(details.Labels, "STARRED") {
			label += " ★"
		}
		lines = append(lines, label)
	}
	if len(lines) == 0 {
		return agent.TextResult("No matching mail."), nil
	}
	return agent.TextResult(strings.Join(lines, "\n")), nil
}

func (h *connectorHub) readGmail(ctx context.Context, account mailAccount, uid, folder string) (agent.ToolResult, error) {
	if !gmailMessageID.MatchString(uid) || (folder != "INBOX" && folder != "gmail" && folder != "") {
		return agent.TextResult("Provide a valid Gmail message ID and mailbox folder."), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	get, err := h.mailGmailGetter(ctx, account)
	if err != nil {
		return agent.TextResult("Reconnect this mailbox in Settings before reading."), nil
	}
	var full gmailMessage
	err = get("/messages/"+uid+"?format=full", &full)
	if err == googleMailHTTPError(404) {
		return agent.TextResult("No mail with this UID in the selected folder."), nil
	}
	if err != nil || full.ID != uid {
		return agent.TextResult("Could not read the message. Check the account settings and folder."), nil
	}
	if folder == "INBOX" && !slices.Contains(full.Labels, "INBOX") {
		return agent.TextResult("No mail with this UID in the selected folder."), nil
	}
	message := mailbox.ReadMessage{
		From: full.header("From"), To: full.header("To"), Cc: full.header("Cc"),
		Subject: full.header("Subject"), Date: full.header("Date"),
	}
	full.Payload.readContent(&message, 0)
	return agent.TextResult(formatReadMail(message)), nil
}

func (p gmailPart) readContent(m *mailbox.ReadMessage, depth int) {
	if depth > 32 {
		m.MoreAttachments = true
		return
	}
	if p.Filename != "" {
		if len(m.Attachments) == 20 {
			m.MoreAttachments = true
		} else {
			name := clip(strings.NewReplacer("\r", " ", "\n", " ", "\x00", "").Replace(p.Filename), 256)
			m.Attachments = append(m.Attachments, mailbox.Attachment{Filename: name, WireSize: p.Body.Size})
		}
	} else if !m.TextAvailable && p.MIME == "text/plain" && p.Body.Data != "" {
		encoded := strings.TrimRight(p.Body.Data, "=")
		const maxText = 16 << 10
		// Read only complete base64 quanta for a partial body.
		const maxEncoded = (maxText / 3) * 4
		raw, err := base64.RawURLEncoding.DecodeString(encoded[:min(len(encoded), maxEncoded)])
		if err == nil {
			m.TextAvailable = true
			m.Text = strings.ToValidUTF8(string(raw), "�")
			m.Truncated = len(encoded) > maxEncoded || len(m.Text) > maxText
			if len(m.Text) > maxText {
				end := maxText
				for !utf8.RuneStart(m.Text[end]) {
					end--
				}
				m.Text = m.Text[:end]
			}
		}
	}
	if p.Filename == "" {
		for _, child := range p.Parts {
			child.readContent(m, depth+1)
		}
	}
}
