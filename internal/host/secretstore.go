package host

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/connectors"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
)

// The connectors keep their credentials as team secrets, as core/connectors did
// through core/secrets.js secret-set: an entry in the secrets document
// (settings.secrets, the import's form of secrets.json) whose value is in the
// home's vault under godbot-secret:<NAME>, never in the database. A new entry no
// Bot may use (scope []); the secrets panel lists it with its purpose.
//
// The values are read once and kept in memory, as the JS host kept its loaded
// secrets: a vault read derives its key (a keyring call or scrypt), and every
// model request and tool result is redacted against every stored value.

// errSecretsLocked is core/secrets.js LOCKED: an encrypted secrets file this
// host has not unlocked cannot take a new value.
var errSecretsLocked = connectors.Message("The secrets store is locked. Unlock it in Settings → Secrets, or start Godbot with GODBOT_SECRETS_PASSPHRASE_FILE set to a file that holds the passphrase.")

func secretVaultItem(name string) string { return "godbot-secret:" + name }

// secretCache is the secrets document and its values, loaded on first use.
type secretCache struct {
	mu      sync.Mutex // guards the fields; writes also hold it
	loaded  bool
	locked  bool
	raw     object
	entries []secrets.Entry
	values  map[string]string
}

// load reads the document and every value (under c.mu).
func (c *secretCache) load(ctx context.Context, r *Runtime) error {
	if c.loaded {
		return nil
	}
	var raw []byte
	err := r.home.Read(ctx, func(tx *store.ReadTx) error {
		data, err := tx.Settings("secrets")
		raw = data
		return err
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	c.raw, c.entries, c.values, c.locked = object{"version": json.Number("1"), "secrets": []any{}}, nil, map[string]string{}, false
	if len(raw) > 0 {
		if err := decode(raw, &c.raw); err != nil {
			return err
		}
		if yes(c.raw["encrypted"]) {
			c.locked, c.loaded = true, true
			return nil
		}
		var typed struct {
			Secrets []secrets.Entry `json:"secrets"`
		}
		if err := json.Unmarshal(raw, &typed); err != nil {
			return err
		}
		c.entries = typed.Secrets
	}
	var items []string
	for _, entry := range c.entries {
		if entry.Value != "" {
			c.values[entry.Name] = entry.Value
		} else if entry.VaultItem != "" {
			items = append(items, entry.VaultItem)
		}
	}
	if len(items) > 0 && r.cfg.Vault != nil {
		stored, err := r.cfg.Vault.GetMany(items)
		if err != nil {
			r.warn("godbot: the secret vault could not be read: %s", errorKind(err))
		}
		for _, entry := range c.entries {
			if value := stored[entry.VaultItem]; entry.Value == "" && value != "" {
				c.values[entry.Name] = value
			}
		}
	}
	c.loaded = true
	return nil
}

// errorKind names a vault failure without its details.
func errorKind(err error) string {
	switch {
	case errors.Is(err, secrets.ErrLocked):
		return "locked"
	case errors.Is(err, secrets.ErrDamaged):
		return "damaged"
	}
	return "unreadable"
}

// storedSecrets lists every stored secret with its value and entry.
func (r *Runtime) storedSecrets() ([]secrets.Entry, map[string]string) {
	c := &r.secretStore
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.load(r.ctx, r); err != nil || c.locked {
		return nil, nil
	}
	values := make(map[string]string, len(c.values))
	for name, value := range c.values {
		values[name] = value
	}
	return append([]secrets.Entry(nil), c.entries...), values
}

// secretValue is a stored secret's value, whichever Bots may use it (the host
// resolving a connector's credential).
func (r *Runtime) secretValue(name string) (string, bool) {
	_, values := r.storedSecrets()
	value, ok := values[name]
	return value, ok && value != ""
}

// redactStored removes every stored secret value from text.
func (r *Runtime) redactStored(text string) string {
	_, values := r.storedSecrets()
	if len(values) == 0 {
		return text
	}
	named := make([]secrets.Named, 0, len(values))
	for name, value := range values {
		named = append(named, secrets.Named{Name: name, Value: value})
	}
	return secrets.Redactor(named)(text)
}

// setSecret stores a value under name: a new entry no Bot may use, an existing
// one keeps its scope and gets the value.
func (r *Runtime) setSecret(ctx context.Context, name, value, purpose string) error {
	if r.cfg.Vault == nil {
		return errors.New("this Godbot home has no secret vault")
	}
	c := &r.secretStore
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loaded = false
	if err := c.load(ctx, r); err != nil {
		return err
	}
	if c.locked {
		return errSecretsLocked
	}
	item := secretVaultItem(name)
	if err := r.cfg.Vault.Put(item, value); err != nil {
		return err
	}
	now := r.now()
	found := false
	for i := range c.entries {
		if c.entries[i].Name != name {
			continue
		}
		found = true
		c.entries[i].Value, c.entries[i].VaultItem, c.entries[i].UpdatedAt = "", item, now
		if purpose = strings.TrimSpace(purpose); purpose != "" {
			c.entries[i].Purpose = clip(purpose, 300)
		}
	}
	if !found {
		c.entries = append(c.entries, secrets.Entry{Name: name, VaultItem: item, Purpose: clip(strings.TrimSpace(purpose), 300),
			Scope: secrets.Scope{Bots: []string{}}, CreatedAt: now, UpdatedAt: now})
	}
	c.values[name] = value
	return r.saveSecretsLocked(ctx)
}

// deleteSecret removes a stored secret and its vault value.
func (r *Runtime) deleteSecret(ctx context.Context, name string) error {
	c := &r.secretStore
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loaded = false
	if err := c.load(ctx, r); err != nil {
		return err
	}
	if c.locked {
		return errSecretsLocked
	}
	at := slices.IndexFunc(c.entries, func(entry secrets.Entry) bool { return entry.Name == name })
	if at < 0 {
		return nil
	}
	item := c.entries[at].VaultItem
	c.entries = slices.Delete(c.entries, at, at+1)
	delete(c.values, name)
	if err := r.saveSecretsLocked(ctx); err != nil {
		return err
	}
	if item != "" && r.cfg.Vault != nil {
		_ = r.cfg.Vault.Delete(item)
	}
	return nil
}

// saveSecretsLocked writes the document (under r.secretStore.mu).
func (r *Runtime) saveSecretsLocked(ctx context.Context) error {
	c := &r.secretStore
	entries := c.entries
	if entries == nil {
		entries = []secrets.Entry{}
	}
	c.raw["secrets"] = entries
	if c.raw["version"] == nil {
		c.raw["version"] = 1
	}
	raw, err := json.Marshal(c.raw)
	if err != nil {
		c.loaded = false
		return err
	}
	if err := r.home.Write(ctx, func(tx *store.WriteTx) error { return tx.PutSettings("secrets", raw) }); err != nil {
		c.loaded = false
		return err
	}
	r.liveChanged()
	return nil
}

// hostSecrets are the stored secrets as the tools see them (tools.Secrets): the
// ones a session's Bot may use, and every one for redaction.
type hostSecrets struct{ r *Runtime }

func (s hostSecrets) Usable(_ context.Context, sessionID string) ([]secrets.Named, error) {
	bot := s.r.botOfSession(sessionID)
	entries, values := s.r.storedSecrets()
	var out []secrets.Named
	for _, entry := range entries {
		if value := values[entry.Name]; value != "" && entry.CanUse(bot) {
			out = append(out, secrets.Named{Name: entry.Name, Value: value})
		}
	}
	return out, nil
}

func (s hostSecrets) Stored(context.Context) ([]secrets.Named, error) {
	entries, values := s.r.storedSecrets()
	var out []secrets.Named
	for _, entry := range entries {
		if value := values[entry.Name]; value != "" {
			out = append(out, secrets.Named{Name: entry.Name, Value: value})
		}
	}
	return out, nil
}
