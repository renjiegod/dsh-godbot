package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/mailbox"
)

const mailReadName = "mail_read"

func (h *connectorHub) mailReadTool() agent.Tool {
	return agent.ToolFunc{Schema: llm.ToolSchema{
		Name: mailReadName, Description: "Read one message by folder and UID. Returns headers, plain-text body, and attachment names without marking the message read.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"account":{"type":"string","description":"Address or ID of the connected mailbox"},"uid":{"type":"string","description":"UID reported by mail_search"},"folder":{"type":"string","description":"Mailbox folder, defaults to INBOX"}},"required":["uid"]}`),
	}, Run: h.mailRead, Safe: true}
}

func (h *connectorHub) mailRead(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	saved, err := h.mailForSession(call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	var args struct {
		Account, UID, Folder string
		Thread               bool
		SaveAttachments      bool `json:"save_attachments"`
	}
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return agent.TextResult("Invalid mailbox read arguments."), nil
	}
	if args.UID == "" || len(args.Folder) > 512 || strings.ContainsAny(args.Folder, "\x00\r\n") {
		return agent.TextResult("Provide a valid UID and mailbox folder."), nil
	}
	if args.Thread || args.SaveAttachments {
		return agent.TextResult("This host reads one message at a time and only returns attachment names and sizes."), nil
	}
	accounts := configuredMail(saved)
	account, ok := selectMail(accounts, args.Account)
	if !ok {
		return agent.TextResult("Name a connected mailbox account."), nil
	}
	if account.Auth == "google" {
		return h.readGmail(ctx, account, args.UID, args.Folder)
	}
	if args.Folder == "" {
		args.Folder = "INBOX"
	}
	uid, err := strconv.ParseUint(args.UID, 10, 32)
	if err != nil || uid == 0 {
		return agent.TextResult("Provide a valid UID and mailbox folder."), nil
	}
	password, ok := h.mailPassword(account, accounts)
	if !ok {
		return agent.TextResult("Reconnect this mailbox in Settings before reading."), nil
	}
	message, err := mailbox.Read(ctx, account.Address, password, account.IMAP, args.Folder, imap.UID(uid))
	if errors.Is(err, mailbox.ErrMessageNotFound) {
		return agent.TextResult("No mail with this UID in the selected folder."), nil
	}
	if err != nil {
		return agent.TextResult("Could not read the message. Check the account settings and folder."), nil
	}
	return agent.TextResult(formatReadMail(message)), nil
}

func formatReadMail(message mailbox.ReadMessage) string {
	var out strings.Builder
	fmt.Fprintf(&out, "From: %s\nTo: %s\n", message.From, message.To)
	if message.Cc != "" {
		fmt.Fprintf(&out, "Cc: %s\n", message.Cc)
	}
	fmt.Fprintf(&out, "Date: %s\nSubject: %s\n", message.Date, message.Subject)
	if len(message.Attachments) > 0 {
		out.WriteString("Attachments:\n")
		for _, attachment := range message.Attachments {
			name := attachment.Filename
			if name == "" {
				name = "(unnamed)"
			}
			fmt.Fprintf(&out, "- %s", name)
			if attachment.WireSize > 0 {
				fmt.Fprintf(&out, " (%d MIME bytes)", attachment.WireSize)
			}
			out.WriteByte('\n')
		}
	}
	if message.MoreAttachments {
		out.WriteString("[Additional attachment metadata omitted]\n")
	}
	if !message.TextAvailable {
		out.WriteString("\n[No supported plain-text body]")
	} else {
		out.WriteByte('\n')
		out.WriteString(message.Text)
		if message.Truncated {
			out.WriteString("\n[Message body truncated]")
		}
	}
	return out.String()
}
