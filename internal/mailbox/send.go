package mailbox

import (
	"context"
	"errors"
	"net/smtp"
	"net/textproto"
	"strings"

	"github.com/google/uuid"
)

type Delivery string

const (
	DeliverySent    Delivery = "sent"
	DeliveryFailed  Delivery = "failed"
	DeliveryUnknown Delivery = "delivery-unknown"
)

// ApprovedMessage is an immutable wire message prepared before claiming a
// user's approval. Submission must follow a durable, non-retriable claim.
type ApprovedMessage struct {
	from       string
	recipients []string
	raw        []byte
}

func PrepareApprovedMessage(from string, draft Draft, attempt uuid.UUID) (ApprovedMessage, error) {
	if attempt == uuid.Nil || !smtpAddress(from) {
		return ApprovedMessage{}, ErrInvalidDraft
	}
	raw, recipients, err := textMessage(from, draft, DeliveryMessageID(attempt))
	if err != nil {
		return ApprovedMessage{}, err
	}
	return ApprovedMessage{from: from, recipients: recipients, raw: raw}, nil
}

func DeliveryMessageID(attempt uuid.UUID) string { return attempt.String() + "@godbot.invalid" }

// Submit makes one SMTP attempt without retry. A lost reply after closing DATA
// leaves the result unknown. A final 250 confirms acceptance by this server.
func (message ApprovedMessage) Submit(ctx context.Context, server Server, password string) (Delivery, error) {
	if message.from == "" || len(message.recipients) == 0 || len(message.raw) == 0 {
		return DeliveryFailed, ErrInvalidDraft
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result := DeliveryFailed
	err := withSMTPLogin(ctx, server, message.from, password, func(client *smtp.Client) error {
		if err := client.Mail(message.from); err != nil {
			return err
		}
		for _, recipient := range message.recipients {
			if err := client.Rcpt(recipient); err != nil {
				return err
			}
		}
		body, err := client.Data()
		if err != nil {
			return err
		}
		if _, err := body.Write(message.raw); err != nil {
			// Closing the socket without the DATA terminator abandons the message.
			return err
		}
		if err := body.Close(); err != nil {
			var rejected *textproto.Error
			if !errors.As(err, &rejected) || rejected.Code < 400 || rejected.Code > 599 {
				result = DeliveryUnknown
			}
			return err
		}
		result = DeliverySent
		return nil
	})
	return result, err
}

func smtpAddress(address string) bool {
	local, domain, ok := strings.Cut(address, "@")
	return ok && local != "" && len(address) <= 254 && strings.Contains(domain, ".") &&
		!strings.ContainsFunc(domain, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.')
		}) && !strings.ContainsFunc(local, func(r rune) bool {
		return r <= ' ' || r >= 127 || strings.ContainsRune("\"<>(),:;[]\\", r)
	})
}
