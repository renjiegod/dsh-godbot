package mailbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
)

type Draft struct {
	To, CC, BCC, Subject, Body string
}

var ErrInvalidDraft = errors.New("invalid draft fields")
var ErrNoDrafts = errors.New("this account has no Drafts folder")

// SaveDraft appends a message only to an existing IMAP Drafts folder.
func SaveDraft(ctx context.Context, address, password string, server Server, draft Draft) error {
	raw, err := draftMessage(address, draft)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, stop, err := loginIMAP(ctx, server, address, password, searchWireLimit)
	if err != nil {
		return err
	}
	defer stop()
	defer client.Close()
	opts := &imap.ListOptions{ReturnSpecialUse: client.Caps().Has(imap.CapSpecialUse)}
	folders, err := client.List("", "*", opts).Collect()
	if err != nil {
		return err
	}
	var special, named string
	for _, box := range folders {
		if slices.Contains(box.Attrs, imap.MailboxAttrNoSelect) || box.Mailbox == "" {
			continue
		}
		if special == "" && slices.Contains(box.Attrs, imap.MailboxAttrDrafts) {
			special = box.Mailbox
		}
		if named == "" && (strings.EqualFold(box.Mailbox, "drafts") || strings.EqualFold(box.Mailbox, "draft")) {
			named = box.Mailbox
		}
	}
	if special == "" {
		special = named
	}
	if special == "" {
		return ErrNoDrafts
	}
	appendDraft := client.Append(special, int64(len(raw)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen, imap.FlagDraft}})
	_, writeErr := appendDraft.Write(raw)
	closeErr := appendDraft.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	_, err = appendDraft.Wait()
	return err
}

func draftMessage(address string, draft Draft) ([]byte, error) {
	message, _, err := textMessage(address, draft, "")
	return message, err
}

// An SMTP message keeps BCC recipients in its envelope only. An IMAP draft
// retains the BCC header for the user to see and edit.
func textMessage(address string, draft Draft, messageID string) ([]byte, []string, error) {
	if strings.TrimSpace(draft.To) == "" || strings.TrimSpace(draft.Subject) == "" || len(draft.Body) > 128<<10 {
		return nil, nil, ErrInvalidDraft
	}
	from, err := mail.ParseAddress(address)
	if err != nil || from.Address != address || strings.ContainsAny(address, "\r\n\x00") {
		return nil, nil, ErrInvalidDraft
	}
	var message bytes.Buffer
	var envelope []string
	fmt.Fprintf(&message, "From: %s\r\n", from.String())
	for _, field := range []struct{ header, value string }{{"To", draft.To}, {"Cc", draft.CC}, {"Bcc", draft.BCC}} {
		if field.value == "" {
			continue
		}
		if len(field.value) > 900 || strings.ContainsAny(field.value, "\r\n\x00") {
			return nil, nil, ErrInvalidDraft
		}
		recipients, err := mail.ParseAddressList(field.value)
		if err != nil || len(recipients) == 0 {
			return nil, nil, ErrInvalidDraft
		}
		formatted := make([]string, len(recipients))
		for i, recipient := range recipients {
			formatted[i] = recipient.String()
			if messageID != "" && !slices.Contains(envelope, recipient.Address) {
				if !smtpAddress(recipient.Address) {
					return nil, nil, ErrInvalidDraft
				}
				envelope = append(envelope, recipient.Address)
			}
		}
		line := strings.Join(formatted, ", ")
		if len(line) > 900 {
			return nil, nil, ErrInvalidDraft
		}
		if field.header != "Bcc" || messageID == "" {
			fmt.Fprintf(&message, "%s: %s\r\n", field.header, line)
		}
	}
	if len(draft.Subject) > 600 || strings.ContainsAny(draft.Subject, "\r\n\x00") {
		return nil, nil, ErrInvalidDraft
	}
	subject := mime.BEncoding.Encode("UTF-8", draft.Subject)
	if len(subject) > 900 {
		return nil, nil, ErrInvalidDraft
	}
	fmt.Fprintf(&message, "Subject: %s\r\nDate: %s\r\n", subject, time.Now().Format(time.RFC1123Z))
	if messageID != "" {
		fmt.Fprintf(&message, "Message-ID: <%s>\r\n", messageID)
	}
	message.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	text := quotedprintable.NewWriter(&message)
	_, err = text.Write([]byte(draft.Body))
	if err := errors.Join(err, text.Close()); err != nil {
		return nil, nil, err
	}
	return message.Bytes(), envelope, nil
}
