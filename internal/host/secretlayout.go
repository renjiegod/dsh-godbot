package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/team"
)

const secretLayoutSetting = "secret-layout-recovery"

// The settings document is the only authority on the team's storage mode. A
// recovery record names disposable v3 items only while that authority is v2.
// Its checksum is the exact encrypted document that owns those items' cleanup.
type secretLayoutRecovery struct {
	Envelope string   `json:"envelope"`
	Discard  []string `json:"discard"`
}

func layoutSetting(reader settingsReader, name string) ([]byte, error) {
	raw, err := reader.Settings(name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return raw, err
}

func layoutDigest(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func teamVaultRef(name, ref string) bool {
	if !secrets.NamePattern.MatchString(name) {
		return false
	}
	base := secretVaultItem(name)
	if ref == base {
		return true
	}
	suffix, found := strings.CutPrefix(ref, base+":")
	id, err := uuid.Parse(suffix)
	return found && err == nil && id.String() == suffix
}

func validCleanupRefs(refs []string) bool {
	for _, ref := range refs {
		value, ok := strings.CutPrefix(ref, secretVaultItem(""))
		name, _, _ := strings.Cut(value, ":")
		if !ok || !teamVaultRef(name, ref) {
			return false
		}
	}
	return true
}

// Team v3 references are local names, and the profile lock protects only the
// managed vault in this home. An override can name another profile's vault.
func (r *Runtime) managedSecretVault() bool {
	vault := r.cfg.Vault
	if vault == nil || filepath.Base(vault.Path) != "vault.json" {
		return false
	}
	home, err := filepath.EvalSymlinks(r.home.Dir)
	if err != nil {
		return false
	}
	directory, err := filepath.EvalSymlinks(filepath.Dir(vault.Path))
	if err != nil {
		return false
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return false
	}
	directory, err = filepath.Abs(directory)
	if err != nil || home != directory {
		return false
	}
	entry, err := os.Lstat(vault.Path)
	return errors.Is(err, os.ErrNotExist) || err == nil && entry.Mode().IsRegular()
}

// recoverSecretLayout is serialized with other team secret writes. On restart,
// v2 can be left locked while its abandoned v3 copy is safely removed. The
// profile's process lock excludes another writable host and the migrator.
func (r *Runtime) recoverSecretLayout(ctx context.Context) error {
	var current, pending []byte
	if err := r.home.Read(ctx, func(tx *store.ReadTx) error {
		var err error
		pending, err = layoutSetting(tx, secretLayoutSetting)
		if err != nil || len(pending) == 0 || bytes.Equal(pending, []byte("null")) {
			return err
		}
		current, err = layoutSetting(tx, "secrets")
		return err
	}); err != nil {
		return err
	}
	if len(pending) == 0 || bytes.Equal(pending, []byte("null")) {
		return nil
	}
	var recovery secretLayoutRecovery
	if json.Unmarshal(pending, &recovery) != nil || recovery.Envelope != layoutDigest(current) ||
		!secrets.IsEncryptedTeamFile(current) || !validCleanupRefs(recovery.Discard) {
		return errors.New("could not verify the team secret storage recovery record")
	}
	if len(recovery.Discard) > 0 {
		if !r.managedSecretVault() {
			return errors.New("recovery requires the runtime vault owned by this profile")
		}
		if err := r.cfg.Vault.DeleteMany(recovery.Discard); err != nil {
			return err
		}
	}
	return r.changeSecretLayout(ctx, current, pending, nil, []byte("null"))
}

// The authority and recovery marker change in one SQLite commit. When next is
// nil, only the marker changes. No transition stores unencrypted values here.
func (r *Runtime) changeSecretLayout(ctx context.Context, current, pending, next, nextPending []byte) error {
	return r.home.WriteDurable(ctx, func(tx *store.WriteTx) error {
		actual, err := layoutSetting(tx, "secrets")
		if err != nil {
			return err
		}
		marker, err := layoutSetting(tx, secretLayoutSetting)
		if err != nil {
			return err
		}
		if pending == nil && bytes.Equal(marker, []byte("null")) {
			marker = nil
		}
		if !bytes.Equal(actual, current) || !bytes.Equal(marker, pending) {
			return errors.New("the team secret storage changed during the transition")
		}
		if next != nil {
			if err := tx.PutSettings("secrets", next); err != nil {
				return err
			}
		}
		return tx.PutSettings(secretLayoutSetting, nextPending)
	})
}

func layoutMarker(envelope []byte, refs []string) ([]byte, error) {
	return json.Marshal(secretLayoutRecovery{Envelope: layoutDigest(envelope), Discard: refs})
}

func layoutDocument(raw []byte) (object, []object, error) {
	if len(raw) == 0 {
		return object{"version": 1, "secrets": []any{}}, nil, nil
	}
	var doc object
	if decode(raw, &doc) != nil || doc == nil {
		return nil, nil, secrets.ErrFormat
	}
	if version, ok := integer(doc["version"]); !ok || version != 1 {
		return nil, nil, secrets.ErrFormat
	}
	list, ok := doc["secrets"].([]any)
	if !ok {
		return nil, nil, secrets.ErrFormat
	}
	rows := make([]object, 0, len(list))
	seen := make(map[string]bool, len(list))
	for _, raw := range list {
		row := obj(raw)
		name := str(row["name"])
		if !secrets.NamePattern.MatchString(name) || seen[name] {
			return nil, nil, secrets.ErrFormat
		}
		seen[name] = true
		rows = append(rows, row)
	}
	return doc, rows, nil
}

func (r *Runtime) prepareTeamEncryption(current []byte, passphrase string) ([]byte, []byte, secrets.TeamPayload, error) {
	doc, rows, err := layoutDocument(current)
	if err != nil {
		return nil, nil, secrets.TeamPayload{}, err
	}
	var refs []string
	for _, row := range rows {
		ref := str(row["vaultItem"])
		if ref == "" && str(row["value"]) != "" && row["vaultItem"] == nil {
			continue // A legacy plaintext entry predates native vault references.
		}
		if row["value"] != nil || !teamVaultRef(str(row["name"]), ref) {
			return nil, nil, secrets.TeamPayload{}, secrets.ErrFormat
		}
		refs = append(refs, ref)
	}
	if len(refs) > 0 {
		if !r.managedSecretVault() {
			return nil, nil, secrets.TeamPayload{}, errSecretVaultOwnership
		}
		values, err := r.cfg.Vault.GetMany(refs)
		if err != nil || len(values) != len(refs) {
			return nil, nil, secrets.TeamPayload{}, secrets.ErrLocked
		}
		for _, row := range rows {
			if ref := str(row["vaultItem"]); ref != "" {
				if values[ref] == "" {
					return nil, nil, secrets.TeamPayload{}, secrets.ErrLocked
				}
				row["value"] = values[ref]
				delete(row, "vaultItem")
			}
		}
	}
	plain, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, secrets.TeamPayload{}, err
	}
	defer clear(plain)
	var payload secrets.TeamPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, nil, secrets.TeamPayload{}, err
	}
	envelope, err := secrets.EncryptTeamDocument(plain, passphrase)
	if err != nil {
		return nil, nil, secrets.TeamPayload{}, err
	}
	marker, err := layoutMarker(envelope, refs)
	return envelope, marker, payload, err
}

func prepareTeamDecryption(current []byte, passphrase string) ([]byte, []byte, map[string]string, error) {
	plain, err := secrets.DecryptTeamDocument(current, passphrase)
	if err != nil {
		return nil, nil, nil, err
	}
	defer clear(plain)
	if len(plain) == 0 {
		return nil, nil, nil, secrets.ErrFormat
	}
	doc, rows, err := layoutDocument(plain)
	if err != nil {
		return nil, nil, nil, err
	}
	values := make(map[string]string, len(rows))
	refs := make([]string, 0, len(rows))
	for _, row := range rows {
		value := str(row["value"])
		if value == "" || row["vaultItem"] != nil {
			return nil, nil, nil, secrets.ErrFormat
		}
		name := str(row["name"])
		item := secretVaultItem(name) + ":" + uuid.NewString()
		values[item], row["vaultItem"] = value, item
		delete(row, "value")
		refs = append(refs, item)
	}
	converted, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, nil, err
	}
	marker, err := layoutMarker(current, refs)
	return converted, marker, values, err
}

func secretLayoutOwner(ctx context.Context, caller team.Caller) bool {
	return caller == team.BrowserOwner || caller == team.PhoneOwner && team.PhoneDevice(ctx) != ""
}

var errSecretVaultOwnership = errors.New("changing secret storage requires the runtime vault owned by this profile")

func (r *Runtime) changeTeamSecretMode(ctx context.Context, caller team.Caller, encrypt bool, passphrase string) team.Reply {
	if !secretLayoutOwner(ctx, caller) {
		return team.Failure("bot/refused", "Secret settings require the profile owner.")
	}
	if secrets.CheckPassphrase(passphrase) != nil {
		return team.Failure("bot/refused", "A passphrase must have 8 to 1024 characters.")
	}
	cache := &r.secretStore
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if err := r.recoverSecretLayout(ctx); err != nil {
		return team.Failure("bot/refused", "A secret storage transition is waiting for vault recovery.")
	}
	current, err := r.secretSettings(ctx)
	if err != nil {
		return team.Failure("bot/refused", "Could not read the team secret storage.")
	}
	if len(current) == 0 {
		// The compatibility reader may still see this file. Changing a mode
		// before import would shadow it with an empty settings document.
		if _, err := os.Lstat(filepath.Join(r.home.Dir, "secrets.json")); !errors.Is(err, os.ErrNotExist) {
			return team.Failure("bot/refused", "Import the existing secrets file before changing its storage mode.")
		}
	}
	if encrypt {
		return r.encryptTeamSecrets(ctx, current, passphrase)
	}
	return r.decryptTeamSecrets(ctx, current, passphrase)
}

func (r *Runtime) encryptTeamSecrets(ctx context.Context, current []byte, passphrase string) team.Reply {
	if secrets.IsEncryptedTeamFile(current) {
		return team.Failure("bot/refused", "Secrets are already encrypted.")
	}
	next, marker, payload, err := r.prepareTeamEncryption(current, passphrase)
	if errors.Is(err, errSecretVaultOwnership) {
		return team.Failure("bot/refused", "Changing secret storage requires the runtime vault owned by this profile.")
	}
	if err != nil {
		return team.Failure("bot/refused", "Could not encrypt the complete team secret storage.")
	}
	cache := &r.secretStore
	cache.clearLayout()
	if err := r.changeSecretLayout(ctx, current, nil, next, marker); err != nil {
		return team.Failure("bot/refused", "Could not encrypt the complete team secret storage.")
	}
	if err := r.recoverSecretLayout(ctx); err != nil {
		return team.Failure("bot/refused", "The team secrets are encrypted and the runtime vault is waiting for recovery.")
	}
	cache.legacyPassphrase = passphrase
	cache.loadLegacy(next, payload)
	r.liveChanged()
	return team.Success(object{"mode": "encrypted", "locked": false, "source": "user"})
}

func (r *Runtime) decryptTeamSecrets(ctx context.Context, current []byte, passphrase string) team.Reply {
	if !secrets.IsEncryptedTeamFile(current) {
		return team.Failure("bot/refused", "Secrets are not encrypted.")
	}
	next, marker, values, err := prepareTeamDecryption(current, passphrase)
	if errors.Is(err, secrets.ErrPassphrase) || errors.Is(err, secrets.ErrFormat) {
		return team.Failure("bot/refused", "The passphrase did not unlock the secrets file, or the file is damaged.")
	}
	if len(values) > 0 && !r.managedSecretVault() {
		return team.Failure("bot/refused", "Changing secret storage requires the runtime vault owned by this profile.")
	}
	if err != nil || r.changeSecretLayout(ctx, current, nil, nil, marker) != nil {
		return team.Failure("bot/refused", "Could not prepare the runtime vault for the team secrets.")
	}
	if len(values) > 0 && r.cfg.Vault.PutMany(values) != nil {
		return team.Failure("bot/refused", "The encrypted team secrets remain active while the runtime vault recovers.")
	}
	r.secretStore.clearLayout()
	if err := r.changeSecretLayout(ctx, current, marker, next, []byte("null")); err != nil {
		return team.Failure("bot/refused", "Could not commit the native team secret storage.")
	}
	r.liveChanged()
	return team.Success(object{"mode": "plaintext", "locked": false, "source": nil})
}
