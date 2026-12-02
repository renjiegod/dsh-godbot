package host

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/renjiegod/godbot/internal/connectors"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

// The connectors keep their credentials as team secrets, as core/connectors did
// through core/secrets.js secret-set: an entry in the secrets document
// (settings.secrets, the import's form of secrets.json). Values go in the
// home's v3 vault, or stay inside an imported v2 envelope after unlock.
// The secrets panel lists entries and their purpose without their values.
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

	legacyPassphrase string
	unlocked         atomic.Pointer[unlockedSecrets]
}

type unlockedSecrets struct {
	envelope [32]byte
	rows     []object
}

// clearLayout invalidates projections before changing the storage authority.
// It runs under mu, so a failed commit is re-read before secrets are reused.
func (c *secretCache) clearLayout() {
	c.loaded, c.legacyPassphrase = false, ""
	c.raw, c.entries, c.values = nil, nil, nil
	c.unlocked.Store(nil)
}

func (r *Runtime) secretSettings(ctx context.Context) ([]byte, error) {
	var raw []byte
	err := r.home.Read(ctx, func(tx *store.ReadTx) error {
		data, err := tx.Settings("secrets")
		raw = data
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return raw, err
}

// load reads the document and every value (under c.mu).
func (c *secretCache) load(ctx context.Context, r *Runtime) error {
	if c.loaded {
		return nil
	}
	if err := r.recoverSecretLayout(ctx); err != nil {
		return errSecretsLocked
	}
	raw, err := r.secretSettings(ctx)
	if err != nil {
		return err
	}
	c.raw, c.entries, c.values, c.locked = object{"version": json.Number("1"), "secrets": []any{}}, nil, map[string]string{}, false
	if len(raw) > 0 {
		if err := decode(raw, &c.raw); err != nil {
			return err
		}
		if yes(c.raw["encrypted"]) {
			payload, err := secrets.DecryptTeamFile(raw, c.legacyPassphrase)
			if err != nil {
				c.legacyPassphrase = ""
				c.unlocked.Store(nil)
				c.locked, c.loaded = true, true
				return nil
			}
			c.loadLegacy(raw, payload)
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
	c.legacyPassphrase = ""
	c.unlocked.Store(nil)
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

func (c *secretCache) loadLegacy(raw []byte, payload secrets.TeamPayload) {
	c.entries, c.values = nil, make(map[string]string, len(payload.Secrets))
	positions := make(map[string]int, len(payload.Secrets))
	for _, entry := range payload.Secrets {
		if !secrets.NamePattern.MatchString(entry.Name) || entry.Value == "" {
			continue
		}
		entry.VaultItem = ""
		if i, exists := positions[entry.Name]; exists {
			c.entries[i] = entry
		} else {
			positions[entry.Name] = len(c.entries)
			c.entries = append(c.entries, entry)
		}
		c.values[entry.Name] = entry.Value
	}
	c.locked, c.loaded = false, true
	c.publishLegacy(raw)
}

func (c *secretCache) publishLegacy(raw []byte) {
	if c.legacyPassphrase == "" {
		return
	}
	rows := make([]object, 0, len(c.entries))
	for _, entry := range c.entries {
		if entry.Name != "" {
			rows = append(rows, entry.Metadata())
		}
	}
	slices.SortStableFunc(rows, func(a, b object) int { return cmp.Compare(str(a["name"]), str(b["name"])) })
	c.unlocked.Store(&unlockedSecrets{envelope: sha256.Sum256(raw), rows: rows})
}

// UnlockedSecrets returns an immutable projection for this exact encrypted document.
func (r *Runtime) UnlockedSecrets(envelope [32]byte) ([]map[string]any, bool) {
	if view := r.secretStore.unlocked.Load(); view != nil && view.envelope == envelope {
		return view.rows, true
	}
	return nil, false
}

func (r *Runtime) unlockSecrets(ctx context.Context, caller team.Caller, passphrase string) (team.Reply, bool) {
	if !secretLayoutOwner(ctx, caller) {
		return team.Failure("bot/refused", "Secret settings require the profile owner."), true
	}
	if err := secrets.CheckPassphrase(passphrase); err != nil {
		return team.Failure("bot/refused", "A passphrase must have 8 to 1024 characters."), true
	}
	c := &r.secretStore
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, err := r.secretSettings(ctx)
	if err != nil {
		return reply(nil, err), true
	}
	if !secrets.IsEncryptedTeamFile(raw) {
		// The team adapter may still open a legacy file for a read-only view.
		return team.Reply{}, false
	}
	payload, err := secrets.DecryptTeamFile(raw, passphrase)
	if err != nil {
		return team.Failure("bot/refused", "The passphrase did not unlock the secrets file, or the file is damaged."), true
	}
	c.legacyPassphrase = passphrase
	c.loadLegacy(raw, payload)
	r.liveChanged()
	return team.Success(object{"mode": "encrypted", "locked": false, "source": "user"}), true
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
	return r.storedSecretRedactor()(text)
}

func (r *Runtime) storedSecretRedactor() func(string) string {
	_, values := r.storedSecrets()
	named := make([]secrets.Named, 0, len(values))
	for name, value := range values {
		named = append(named, secrets.Named{Name: name, Value: value})
	}
	return secrets.Redactor(named)
}

// setSecret stores a value under name: a new entry no Bot may use, an existing
// one keeps its scope and gets the value.
func (r *Runtime) setSecret(ctx context.Context, name, value, purpose string) error {
	_, err := r.storeSecret(ctx, name, value, &purpose, nil, false, false)
	return err
}

func (r *Runtime) storeSecret(ctx context.Context, name, value string, purpose *string, scope *secrets.Scope, edit, defaultAll bool) (object, error) {
	c := &r.secretStore
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loaded = false
	if err := c.load(ctx, r); err != nil {
		return nil, err
	}
	if c.locked {
		return nil, errSecretsLocked
	}
	at := slices.IndexFunc(c.entries, func(entry secrets.Entry) bool { return entry.Name == name })
	if at < 0 && edit {
		return nil, refused("No such key")
	}
	now := r.now()
	entry := secrets.Entry{Name: name, Scope: secrets.Scope{All: defaultAll}, CreatedAt: now}
	if at >= 0 {
		entry = c.entries[at]
	}
	if !edit {
		if c.legacyPassphrase != "" {
			entry.Value, entry.VaultItem = value, ""
		} else {
			if r.cfg.Vault == nil {
				return nil, errors.New("this Godbot home has no secret vault")
			}
			item := firstString(entry.VaultItem, secretVaultItem(name))
			if err := r.cfg.Vault.Put(item, value); err != nil {
				return nil, err
			}
			entry.Value, entry.VaultItem = "", item
		}
		c.values[name] = value
	}
	if scope != nil {
		entry.Scope = *scope
	}
	if purpose != nil {
		if description := strings.TrimSpace(*purpose); edit || description != "" {
			entry.Purpose = clip(description, 300)
		}
	}
	entry.UpdatedAt = now
	if at >= 0 {
		c.entries[at] = entry
	} else {
		c.entries = append(c.entries, entry)
	}
	if err := r.saveSecretsLocked(ctx); err != nil {
		return nil, err
	}
	return entry.Metadata(), nil
}

func (r *Runtime) secretEndpoint(ctx context.Context, caller team.Caller, endpoint string, body object) team.Reply {
	if !caller.IsOwner() {
		return team.Failure("bot/refused", "Secret settings require the profile owner.")
	}
	if body["requestId"] != nil {
		return team.Failure("bot/refused", "This secret request is unavailable.")
	}
	name := secrets.NormalizeName(str(body["name"]))
	if !secrets.NamePattern.MatchString(name) {
		return team.Failure("bot/refused", "A name uses capitals, digits, and underscores, and starts with a letter.")
	}
	if endpoint == "secret-delete" {
		return reply(true, r.deleteSecret(ctx, name))
	}
	var scope *secrets.Scope
	if raw, ok := body["scope"]; ok {
		scope = &secrets.Scope{All: raw == "all"}
		if !scope.All {
			ids, ok := raw.([]any)
			if !ok {
				return team.Failure("bot/refused", "Choose every Bot or a list of Bots.")
			}
			r.read(func(st *teamState) {
				for _, value := range ids {
					id := str(value)
					if st.bot(id) != nil && !slices.Contains(scope.Bots, id) {
						scope.Bots = append(scope.Bots, id)
					}
				}
			})
		}
	}
	value := strings.TrimSpace(str(body["value"]))
	if endpoint == "secret-set" {
		if n := utf16Length(value); n < secrets.MinValue || n > secrets.MaxValue {
			return team.Failure("bot/refused", "A key must have 4 to 16384 characters.")
		}
	}
	var purpose *string
	if description, ok := body["purpose"].(string); ok {
		purpose = &description
	}
	view, err := r.storeSecret(ctx, name, value, purpose, scope, endpoint == "secret-update", true)
	if errors.Is(err, errSecretsLocked) {
		return team.Failure("bot/refused", errSecretsLocked.Error())
	}
	return reply(view, err)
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
	if c.legacyPassphrase == "" && item != "" && r.cfg.Vault != nil {
		_ = r.cfg.Vault.Delete(item)
	}
	return nil
}

// saveSecretsLocked writes the document (under r.secretStore.mu).
func (r *Runtime) saveSecretsLocked(ctx context.Context) error {
	c := &r.secretStore
	raw, err := c.encode(c.entries)
	if err != nil {
		c.loaded = false
		return err
	}
	if err := r.home.Write(ctx, func(tx *store.WriteTx) error { return tx.PutSettings("secrets", raw) }); err != nil {
		c.loaded = false
		return err
	}
	c.publishLegacy(raw)
	r.liveChanged()
	return nil
}

func (c *secretCache) encode(entries []secrets.Entry) ([]byte, error) {
	if entries == nil {
		entries = []secrets.Entry{}
	}
	if c.legacyPassphrase != "" {
		return secrets.EncryptTeamFile(secrets.TeamPayload{Version: 1, Secrets: entries}, c.legacyPassphrase)
	}
	doc := cloneObject(c.raw)
	doc["secrets"] = entries
	if doc["version"] == nil {
		doc["version"] = 1
	}
	return json.Marshal(doc)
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
