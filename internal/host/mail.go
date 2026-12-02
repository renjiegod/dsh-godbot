package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/mailbox"
	"github.com/renjiegod/godbot/internal/tools"
)

type mailAccount struct {
	ID               string         `json:"id"`
	Address          string         `json:"address"`
	Provider         string         `json:"provider"`
	Auth             string         `json:"auth"`
	IMAP             mailbox.Server `json:"imap"`
	SMTP             mailbox.Server `json:"smtp"`
	CreatedAt        int64          `json:"createdAt"`
	PasswordRevision string         `json:"passwordRevision,omitempty"`
	GoogleRevision   string         `json:"googleRevision,omitempty"`
	Error            string         `json:"error,omitempty"`
}

type mailPreset struct {
	name       string
	domains    []string
	imap, smtp mailbox.Server
}

var mailPresets = []mailPreset{
	{"qq", []string{"qq.com", "foxmail.com"}, implicitMail("imap.qq.com", 993), implicitMail("smtp.qq.com", 465)},
	{"163", []string{"163.com"}, implicitMail("imap.163.com", 993), implicitMail("smtp.163.com", 465)},
	{"126", []string{"126.com"}, implicitMail("imap.126.com", 993), implicitMail("smtp.126.com", 465)},
	{"gmail", []string{"gmail.com", "googlemail.com"}, implicitMail("imap.gmail.com", 993), implicitMail("smtp.gmail.com", 465)},
	{"icloud", []string{"icloud.com", "me.com", "mac.com"}, implicitMail("imap.mail.me.com", 993), mailbox.Server{Host: "smtp.mail.me.com", Port: 587, StartTLS: true}},
}

func implicitMail(host string, port int) mailbox.Server {
	return mailbox.Server{Host: host, Port: port, Secure: true}
}

func configuredMail(saved object) []mailAccount {
	accounts := obj(obj(saved["mail"])["accounts"])
	out := make([]mailAccount, 0, len(accounts))
	for id, row := range accounts {
		var account mailAccount
		if json.Unmarshal(mustJSON(row), &account) == nil && account.ID == id && account.Address != "" {
			out = append(out, account)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt < out[j].CreatedAt
	})
	return out
}

func selectMail(accounts []mailAccount, ref string) (mailAccount, bool) {
	if ref == "" && len(accounts) == 1 {
		return accounts[0], true
	}
	for _, account := range accounts {
		if account.ID == ref || strings.EqualFold(account.Address, ref) {
			return account, true
		}
	}
	return mailAccount{}, false
}

var (
	mailRevision         = regexp.MustCompile(`^[A-F0-9]{16}$`)
	legacyMailCharacters = regexp.MustCompile(`[^A-Z0-9]`)
)

func legacyMailSecret(address, kind string) string {
	safe := legacyMailCharacters.ReplaceAllString(strings.ToUpper(address), "_")
	if len("MAIL_"+safe+"_"+kind) > 64 {
		safe = safe[:40]
	}
	return "MAIL_" + safe + "_" + kind
}

func mailSecret(account mailAccount) string {
	if account.PasswordRevision == "" {
		return legacyMailSecret(account.Address, "PASSWORD")
	}
	if !mailRevision.MatchString(account.PasswordRevision) {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.ToLower(account.Address)))
	return "MAIL_" + strings.ToUpper(hex.EncodeToString(sum[:12])) + "_" + account.PasswordRevision + "_PASSWORD"
}

func shareMailSecret(accounts []mailAccount, ignored string, secret func(mailAccount) string) bool {
	account, ok := selectMail(accounts, ignored)
	if !ok {
		return false
	}
	name := secret(account)
	for _, other := range accounts {
		if other.ID != ignored && name == secret(other) {
			return true
		}
	}
	return false
}

func (h *connectorHub) mailPassword(account mailAccount, accounts []mailAccount) (string, bool) {
	if account.Auth != "password" || !account.IMAP.Valid() || !account.SMTP.Valid() {
		return "", false
	}
	name := mailSecret(account)
	if name == "" {
		return "", false
	}
	for _, other := range accounts {
		if !strings.EqualFold(account.Address, other.Address) && mailSecret(other) == name {
			return "", false
		}
	}
	return h.r.secretValue(name)
}

func (h *connectorHub) mailAvailable(saved object) bool {
	read, _ := h.mailCapabilities(saved)
	return read
}

func (h *connectorHub) mailCapabilities(saved object) (read, write bool) {
	accounts := configuredMail(saved)
	for _, account := range accounts {
		if account.Auth == "google" {
			read = read || h.mailAccountReady(account, accounts)
		} else if _, ok := h.mailPassword(account, accounts); ok {
			return true, true
		}
	}
	return read, false
}

func (h *connectorHub) mailAccountReady(account mailAccount, accounts []mailAccount) bool {
	if account.Auth == "google" {
		if account.GoogleRevision == "" {
			_, _, ok := h.legacyMailGoogleCredentials(account, accounts)
			return ok
		}
		_, _, ok := h.mailGoogleCredentials(account)
		return ok
	}
	_, ok := h.mailPassword(account, accounts)
	return ok
}

func (h *connectorHub) mailView(saved object) object {
	mail := obj(saved["mail"])
	accounts := configuredMail(saved)
	rows := make([]any, 0, len(accounts))
	for _, account := range accounts {
		row := object{"id": account.ID, "address": account.Address, "provider": account.Provider, "auth": account.Auth, "state": "off"}
		if account.Error != "" {
			row["state"], row["error"] = "error", account.Error
		} else if h.mailAccountReady(account, accounts) {
			row["state"] = "ready"
		}
		rows = append(rows, row)
	}
	return object{"accounts": rows, "google": h.googleMailEnabled(), "offFor": anyList(strs(mail["offFor"])),
		"rulesAvailable": false, "allowedRecipients": anyList(strs(mail["allowedRecipients"])), "noDraftFor": anyList(strs(mail["noDraftFor"]))}
}

func validMailAddress(address string) bool {
	if len(address) > 254 {
		return false
	}
	parsed, err := mail.ParseAddress(address)
	_, domain, _ := strings.Cut(address, "@")
	return err == nil && parsed.Name == "" && parsed.Address == address && strings.Contains(domain, ".")
}

func parseMailSetup(body object) (mailAccount, string, error) {
	address := strings.ToLower(strings.TrimSpace(str(body["address"])))
	if !validMailAddress(address) {
		return mailAccount{}, "", invalid("Enter an email address.")
	}
	_, domain, _ := strings.Cut(address, "@")
	password := strings.TrimSpace(str(body["password"]))
	if password == "" || len(password) > 2048 || strings.ContainsAny(password, "\r\n\x00") {
		return mailAccount{}, "", invalid("Enter the authorization code or app password.")
	}
	account := mailAccount{Address: address, Provider: "other", Auth: "password"}
	provider := str(body["provider"])
	for _, preset := range mailPresets {
		if provider == preset.name || provider == "" && slices.Contains(preset.domains, domain) {
			account.Provider, account.IMAP, account.SMTP = preset.name, preset.imap, preset.smtp
			return account, password, nil
		}
	}
	var ok bool
	for _, server := range []struct {
		key   string
		value *mailbox.Server
		port  int
	}{{"imap", &account.IMAP, 993}, {"smtp", &account.SMTP, 465}} {
		server.value.Host = strings.TrimSpace(str(body[server.key+"Host"]))
		server.value.Port, ok = mailPort(body[server.key+"Port"], server.port)
		server.value.Secure = body[server.key+"Tls"] != false
		if !ok || !server.value.Valid() {
			return mailAccount{}, "", invalid("Enter valid IMAP and SMTP hosts and ports.")
		}
	}
	return account, password, nil
}

func mailPort(input any, defaultPort int) (int, bool) {
	if input == nil || input == "" {
		return defaultPort, true
	}
	if text, ok := input.(string); ok {
		port, err := strconv.Atoi(text)
		return port, err == nil
	}
	port, ok := integer(input)
	return int(port), ok && port >= 1 && port <= 65535
}

func (h *connectorHub) mailEndpoint(ctx context.Context, endpoint string, body object) (object, error) {
	switch endpoint {
	case "mail-account-add":
		if yes(body["google"]) {
			return h.beginMailGoogle(body)
		}
		return h.addMailAccount(ctx, body)
	case "mail-sign-in-code":
		return h.mailGoogleCode(body)
	case "mail-account-remove":
		return h.removeMailAccount(ctx, body)
	case "mail-rule-set":
		return h.setMailRules(ctx, body)
	default:
		return nil, refused("This Godbot host does not support that mailbox operation.")
	}
}

var (
	mailRuleAddress = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
	mailRuleNamed   = regexp.MustCompile(`<([^<>\s@]+@[^<>\s@]+)>`)
)

func mailRuleRecipients(raw any) []string {
	text := str(raw)
	if list := strs(raw); list != nil {
		text = strings.Join(list, ", ")
	}
	recipients := []string{}
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ';' }) {
		address := strings.ToLower(strings.TrimSpace(part))
		if named := mailRuleNamed.FindStringSubmatch(address); named != nil {
			address = named[1]
		}
		if mailRuleAddress.MatchString(address) && !slices.Contains(recipients, address) {
			recipients = append(recipients, address)
		}
	}
	return recipients
}

// setMailRules updates the recipient and Bot rules in one team transaction.
func (h *connectorHub) setMailRules(ctx context.Context, body object) (object, error) {
	recipients := body["recipients"]
	if recipients == nil {
		recipients = body["address"]
	}
	botID := str(body["botId"])
	mode := str(body["mode"])
	err := h.r.change(ctx, func(st *teamState) error {
		connectors := st.objectField("connectors")
		mail := obj(connectors["mail"])
		if mail == nil {
			mail = object{}
		}
		allowed := strs(mail["allowedRecipients"])
		noDraft := strs(mail["noDraftFor"])
		setNoDraft := func(block bool) {
			if !block {
				noDraft = slices.DeleteFunc(noDraft, func(id string) bool { return id == botID })
			} else if st.bot(botID) != nil && !slices.Contains(noDraft, botID) {
				noDraft = append(noDraft, botID)
			}
		}
		add := func(raw any) {
			for _, address := range mailRuleRecipients(raw) {
				if !slices.Contains(allowed, address) {
					allowed = append(allowed, address)
				}
			}
		}
		remove := func(raw any) {
			addresses := mailRuleRecipients(raw)
			allowed = slices.DeleteFunc(allowed, func(address string) bool { return slices.Contains(addresses, address) })
		}
		switch mode {
		case "allow-recipient":
			add(recipients)
			setNoDraft(false)
		case "no-draft":
			setNoDraft(true)
		case "require-approval":
			setNoDraft(false)
			remove(recipients)
		}
		add(body["addRecipient"])
		remove(body["removeRecipient"])
		if block, ok := body["noDraft"].(bool); ok {
			setNoDraft(block)
		}
		mail["allowedRecipients"], mail["noDraftFor"] = anyList(allowed), anyList(noDraft)
		connectors["mail"] = mail
		st.touch("connectors")
		return nil
	})
	if err != nil {
		return nil, err
	}
	h.r.liveChanged()
	return h.mailView(h.saved()), nil
}

func (h *connectorHub) addMailAccount(ctx context.Context, body object) (object, error) {
	account, password, err := parseMailSetup(body)
	if err != nil {
		return nil, err
	}
	if h.r.cfg.Vault == nil {
		return nil, refused("This Godbot home has no secret vault.")
	}
	if err := mailbox.Verify(ctx, account.Address, password, account.IMAP, account.SMTP); err != nil {
		return nil, refused(err.Error())
	}
	h.mailMu.Lock()
	defer h.mailMu.Unlock()
	saved := h.saved()
	accounts := configuredMail(saved)
	at := slices.IndexFunc(accounts, func(candidate mailAccount) bool {
		return strings.EqualFold(candidate.Address, account.Address)
	})
	if at >= 0 {
		account.ID, account.CreatedAt = accounts[at].ID, accounts[at].CreatedAt
	} else {
		account.ID = "m" + uuid.NewString()
		account.CreatedAt = h.r.now()
	}
	account.PasswordRevision = newMailRevision()
	name := mailSecret(account)
	if err := h.r.setSecret(ctx, name, password, "Mailbox "+account.Address); err != nil {
		return nil, err
	}
	rows := mailAccountRows(saved)
	rows[account.ID] = account
	if err := h.saveConnector(ctx, "mail", object{"accounts": rows}); err != nil {
		h.discardMailSecret(name)
		return nil, err
	}
	if at >= 0 {
		h.discardMailAccountSecrets(accounts[at], accounts)
	}
	h.r.liveChanged()
	return h.mailView(h.saved()), nil
}

func (h *connectorHub) removeMailAccount(ctx context.Context, body object) (object, error) {
	h.mailMu.Lock()
	defer h.mailMu.Unlock()
	saved := h.saved()
	accounts := configuredMail(saved)
	account, ok := selectMail(accounts, firstString(body["id"], body["address"]))
	if !ok {
		return nil, refused("No such account.")
	}
	rows := mailAccountRows(saved)
	delete(rows, account.ID)
	if err := h.saveConnector(ctx, "mail", object{"accounts": rows}); err != nil {
		return nil, err
	}
	h.discardMailAccountSecrets(account, accounts)
	h.r.liveChanged()
	return h.mailView(h.saved()), nil
}

func newMailRevision() string {
	return strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", "")[:16])
}

func mailAccountRows(saved object) object {
	if rows := obj(obj(saved["mail"])["accounts"]); rows != nil {
		return rows
	}
	return object{}
}

func (h *connectorHub) discardMailAccountSecrets(account mailAccount, accounts []mailAccount) {
	h.removeMailGoogleSecrets(account)
	if !shareMailSecret(accounts, account.ID, mailSecret) {
		h.discardMailSecret(mailSecret(account))
	}
	// The standalone host doesn't use these OAuth tokens. Removing a migrated
	// account should release unshared legacy credentials as before.
	for _, kind := range []string{"TOKEN", "REFRESH"} {
		secret := func(a mailAccount) string { return legacyMailSecret(a.Address, kind) }
		if !shareMailSecret(accounts, account.ID, secret) {
			h.discardMailSecret(secret(account))
		}
	}
}

func (h *connectorHub) discardMailSecret(name string) {
	if name != "" {
		if err := h.r.deleteSecret(h.r.ctx, name); err != nil {
			h.r.warn("godbot: could not remove an unused mailbox credential")
		}
	}
}

const mailSearchName = "mail_search"

func (h *connectorHub) mailSearchTool() agent.Tool {
	return agent.ToolFunc{Schema: llm.ToolSchema{
		Name: mailSearchName, Description: "Search mail in a connected mailbox. Returns matching messages with uid, from, to, subject, and date.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"account":{"type":"string","description":"Address or ID of the connected mailbox"},"from":{"type":"string"},"to":{"type":"string"},"subject":{"type":"string"},"text":{"type":"string"},"since":{"type":"string","description":"ISO date"},"before":{"type":"string","description":"ISO date"},"unread":{"type":"boolean"},"folder":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":100}}}`),
	}, Run: h.mailSearch, Safe: true}
}

func (h *connectorHub) mailSearch(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	saved, err := h.mailForSession(call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	var args struct {
		Account, Folder, From, To, Subject, Text, Since, Before string
		Unread                                                  bool
		Limit                                                   int
	}
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return agent.TextResult("Invalid mailbox search arguments."), nil
	}
	accounts := configuredMail(saved)
	account, ok := selectMail(accounts, args.Account)
	if !ok {
		return agent.TextResult("Name a connected mailbox account."), nil
	}
	since, sinceOK := mailSearchDate(args.Since)
	before, beforeOK := mailSearchDate(args.Before)
	if !sinceOK || !beforeOK || len(args.Folder) > 512 || len(args.From)+len(args.To)+len(args.Subject)+len(args.Text) > 4096 {
		return agent.TextResult("Invalid mailbox search arguments."), nil
	}
	if args.Folder == "" {
		args.Folder = "INBOX"
	}
	if args.Limit == 0 {
		args.Limit = 20
	}
	query := mailbox.Query{Folder: args.Folder, From: args.From, To: args.To, Subject: args.Subject, Text: args.Text,
		Since: since, Before: before, Unread: args.Unread, Limit: args.Limit}
	if account.Auth == "google" {
		return h.searchGmail(ctx, account, query)
	}
	password, ok := h.mailPassword(account, accounts)
	if !ok {
		return agent.TextResult("Reconnect this mailbox in Settings before searching."), nil
	}
	messages, err := mailbox.Search(ctx, account.Address, password, account.IMAP, query)
	if err != nil {
		return agent.TextResult("Could not search the mailbox. Check the account settings and folder."), nil
	}
	if len(messages) == 0 {
		return agent.TextResult("No matching mail."), nil
	}
	lines := make([]string, 0, len(messages))
	for _, message := range messages {
		label := fmt.Sprintf("- [%d] %s %s → %s — %s", message.UID, message.Date, message.From, message.To, message.Subject)
		if !message.Seen {
			label += " (unread)"
		}
		if message.Flagged {
			label += " ★"
		}
		lines = append(lines, label)
	}
	return agent.TextResult(strings.Join(lines, "\n")), nil
}

func (h *connectorHub) mailForSession(sessionID string) (object, error) {
	bot := h.r.botOfSession(sessionID)
	saved := h.saved()
	if bot == "" || slices.Contains(offFor(saved, "mail"), bot) {
		return nil, &agent.ToolError{Name: "PolicyError", Code: tools.CodePolicyDenied, Message: "The mailbox is turned off for this Bot."}
	}
	return saved, nil
}

const mailDraftName = "mail_draft"

func (h *connectorHub) mailDraftTool() agent.Tool {
	return agent.ToolFunc{Schema: llm.ToolSchema{
		Name: mailDraftName, Description: "Save a draft in the mailbox Drafts folder. It does not send email.",
		Parameters: json.RawMessage(`{"type":"object","required":["to","subject","body"],"properties":{"account":{"type":"string"},"to":{"type":"string"},"cc":{"type":"string"},"bcc":{"type":"string"},"subject":{"type":"string"},"body":{"type":"string"}}}`),
	}, Run: h.mailDraft}
}

func (h *connectorHub) mailDraft(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
	saved, err := h.mailForSession(call.SessionID)
	if err != nil {
		return agent.ToolResult{}, err
	}
	var args struct {
		Account string
		mailbox.Draft
	}
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return agent.TextResult("Invalid draft fields."), nil
	}
	accounts := configuredMail(saved)
	account, ok := selectMail(accounts, args.Account)
	if !ok {
		return agent.TextResult("Name a connected mailbox account."), nil
	}
	if account.Auth == "google" {
		return agent.TextResult("This Google mailbox supports search and read. Save drafts in Gmail."), nil
	}
	password, ok := h.mailPassword(account, accounts)
	if !ok {
		return agent.TextResult("Reconnect this mailbox in Settings before saving a draft."), nil
	}
	switch err := mailbox.SaveDraft(ctx, account.Address, password, account.IMAP, args.Draft); {
	case errors.Is(err, mailbox.ErrInvalidDraft):
		return agent.TextResult("Invalid draft fields."), nil
	case errors.Is(err, mailbox.ErrNoDrafts):
		return agent.TextResult("This account has no Drafts folder."), nil
	case err != nil:
		return agent.TextResult("Could not confirm the draft was saved. Check the Drafts folder before trying again."), nil
	default:
		return agent.TextResult("Draft saved in " + account.Address + "'s Drafts folder. It was not sent."), nil
	}
}

func mailSearchDate(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, true
	}
	if date, err := time.Parse(time.DateOnly, value); err == nil {
		return date, true
	}
	date, err := time.Parse(time.RFC3339, value)
	return date, err == nil
}
