package tools

// Secrets in and out (core/secrets.js). A Bot's shell gets each secret it may
// use as DSH_SECRET_<NAME>, so "$DSH_SECRET_<NAME>" in a command expands to the
// value; web_fetch expands the placeholder in its URL. Every stored value leaves
// a tool result before it is recorded, and RedactModels takes it out of every
// model request before the request leaves the host.

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/turns"
)

// StaticSecrets is a fixed set of secrets, each usable by the Bots it names
// (none: every Bot).
type StaticSecrets struct {
	Values []secrets.Named
	// Bots maps a secret name to the Bots that may use it.
	Bots map[string][]string
	// BotOf names a session's Bot.
	BotOf func(sessionID string) string
}

func (s StaticSecrets) Usable(_ context.Context, sessionID string) ([]secrets.Named, error) {
	bot := ""
	if s.BotOf != nil {
		bot = s.BotOf(sessionID)
	}
	var out []secrets.Named
	for _, value := range s.Values {
		allowed, scoped := s.Bots[value.Name]
		if !scoped || containsString(allowed, bot) {
			out = append(out, value)
		}
	}
	return out, nil
}

func (s StaticSecrets) Stored(context.Context) ([]secrets.Named, error) { return s.Values, nil }

// EntrySecrets are the team's secrets file entries, imported values read from
// the vault.
type EntrySecrets struct {
	Entries func() []secrets.Entry
	Vault   *secrets.Vault
	// BotOf names a session's Bot; a session without one uses none.
	BotOf func(sessionID string) string
}

func (s EntrySecrets) value(entry secrets.Entry) (string, bool) {
	if entry.Value != "" || entry.VaultItem == "" || s.Vault == nil {
		return entry.Value, entry.Value != ""
	}
	value, ok, err := s.Vault.Get(entry.VaultItem)
	return value, ok && err == nil
}

func (s EntrySecrets) Usable(_ context.Context, sessionID string) ([]secrets.Named, error) {
	bot := ""
	if s.BotOf != nil {
		bot = s.BotOf(sessionID)
	}
	var out []secrets.Named
	for _, entry := range s.Entries() {
		if !entry.CanUse(bot) {
			continue
		}
		if value, ok := s.value(entry); ok {
			out = append(out, secrets.Named{Name: entry.Name, Value: value})
		}
	}
	return out, nil
}

func (s EntrySecrets) Stored(context.Context) ([]secrets.Named, error) {
	var out []secrets.Named
	for _, entry := range s.Entries() {
		if value, ok := s.value(entry); ok {
			out = append(out, secrets.Named{Name: entry.Name, Value: value})
		}
	}
	return out, nil
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func identity(text string) string { return text }

// redactor replaces every stored value.
func (s *Set) redactor(ctx context.Context) func(string) string {
	return redactorOf(ctx, s.cfg.Secrets)
}

func redactorOf(ctx context.Context, store Secrets) func(string) string {
	if store == nil {
		return identity
	}
	values, err := store.Stored(ctx)
	if err != nil || len(values) == 0 {
		return identity
	}
	return secrets.Redactor(values)
}

// secretEnv is the DSH_SECRET_<NAME> environment of a session's shell.
func (s *Set) secretEnv(ctx context.Context, sessionID string) []string {
	if s.cfg.Secrets == nil {
		return nil
	}
	values, err := s.cfg.Secrets.Usable(ctx, sessionID)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, secrets.EnvName(value.Name)+"="+value.Value)
	}
	return out
}

// lookup resolves placeholders for a session.
func (s *Set) lookup(ctx context.Context, sessionID string) secrets.Lookup {
	var values []secrets.Named
	if s.cfg.Secrets != nil {
		values, _ = s.cfg.Secrets.Usable(ctx, sessionID)
	}
	return func(name string) (string, bool) {
		for _, value := range values {
			if value.Name == name {
				return value.Value, true
			}
		}
		return "", false
	}
}

func redactJSON(raw json.RawMessage, redact func(string) string) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return json.RawMessage(redact(string(raw)))
	}
	out, err := json.Marshal(secrets.RedactDeep(value, redact))
	if err != nil {
		return raw
	}
	return out
}

func redactBlocks(blocks []llm.Block, redact func(string) string) []llm.Block {
	if blocks == nil {
		return nil
	}
	out := make([]llm.Block, len(blocks))
	for i, block := range blocks {
		block.Text = redact(block.Text)
		if block.Arguments != "" {
			block.Arguments = string(redactJSON(json.RawMessage(block.Arguments), redact))
		}
		out[i] = block
	}
	return out
}

// redactResult takes stored values out of every field of a result.
func redactResult(result agent.ToolResult, redact func(string) string) agent.ToolResult {
	result.Content = redactBlocks(result.Content, redact)
	result.Meta = redactJSON(result.Meta, redact)
	if result.Error != nil {
		copied := *result.Error
		copied.Message = redact(copied.Message)
		result.Error = &copied
	}
	for i, m := range result.AdditionalContexts {
		m.Content = redactBlocks(m.Content, redact)
		result.AdditionalContexts[i] = m
	}
	return result
}

// RedactModels takes stored secret values out of every model request before it
// leaves (the llm/stream listener of secrets.js). It wraps the gateway the turn
// engine and the agent loop call.
type RedactModels struct {
	Models  turns.Models
	Secrets Secrets
}

var _ turns.Models = RedactModels{}

func (r RedactModels) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	redact := redactorOf(ctx, r.Secrets)
	messages := make([]llm.Message, len(req.Messages))
	for i, m := range req.Messages {
		m.Content = redactBlocks(m.Content, redact)
		messages[i] = m
	}
	req.Messages = messages
	req.System = redact(req.System)
	return r.Models.Stream(ctx, req)
}

// expandURL replaces $DSH_SECRET_<NAME> in a URL with the URL-encoded value.
func (s *Set) expandURL(ctx context.Context, sessionID, raw string) string {
	if !strings.Contains(raw, "$"+secrets.EnvPrefix) {
		return raw
	}
	return secrets.ExpandURL(raw, s.lookup(ctx, sessionID))
}
