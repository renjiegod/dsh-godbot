package weixin

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
)

type SendOutcome string

const (
	SendConfirmed SendOutcome = "sent"
	SendRefused   SendOutcome = "failed"
	SendUnknown   SendOutcome = "unknown"
)

var sendID = regexp.MustCompile(`^godbot-[a-f0-9]{16}$`)

const textLimit = 1800

// SendText submits one segment. Only an explicit iLink result proves whether
// the effect happened. HTTP errors, lost reads and ambiguous bodies do not.
func (c *Client) SendText(ctx context.Context, recipient, token, clientID, text string) SendOutcome {
	if !ValidID(recipient) || !validToken(token) || !sendID.MatchString(clientID) ||
		text == "" || len(utf16.Encode([]rune(text))) > textLimit {
		return SendRefused
	}
	var reply struct {
		Return *int `json:"ret"`
		Error  *int `json:"errcode"`
	}
	err := c.call(ctx, 8*time.Second, "sendmessage", map[string]any{
		"msg": map[string]any{"from_user_id": "", "to_user_id": recipient, "client_id": clientID,
			"message_type": 2, "message_state": 2, "context_token": token,
			"item_list": []any{map[string]any{"type": 1, "text_item": map[string]string{"text": text}}},
		},
	}, true, &reply)
	if err != nil || reply.Return == nil && reply.Error == nil {
		return SendUnknown
	}
	if reply.Return != nil && reply.Error != nil && (*reply.Return == 0) != (*reply.Error == 0) {
		return SendUnknown
	}
	if reply.Return != nil && *reply.Return != 0 || reply.Error != nil && *reply.Error != 0 {
		return SendRefused
	}
	return SendConfirmed
}

// TextParts matches the frozen iLink text limit and prefers closing a line
// or space. A hard cut is always at a rune boundary.
func TextParts(text string) []string {
	var parts []string
	for text != "" {
		var units, at, newline, space int
		for i, r := range text {
			width := 1
			if r >= 0x10000 {
				width = 2
			}
			if units+width > textLimit {
				at = i
				break
			}
			if units > textLimit/2 {
				if r == '\n' {
					newline = i
				} else if r == ' ' {
					space = i
				}
			}
			units += width
		}
		if at == 0 {
			parts = append(parts, text)
			break
		}
		switch {
		case newline > 0:
			at = newline
		case space > 0:
			at = space
		}
		parts = append(parts, text[:at])
		text = strings.TrimLeftFunc(text[at:], unicode.IsSpace)
	}
	return parts
}
