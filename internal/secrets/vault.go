package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"golang.org/x/crypto/scrypt"
)

// DefaultService is the keychain service holding vault master keys.
const DefaultService = "godbot-secrets"

// VaultFileEnv overrides the encrypted vault path used by the runtime and migration.
const VaultFileEnv = "GODBOT_VAULT_FILE"

// RuntimeVault uses the same encrypted vault for migration and the running host.
func RuntimeVault(home string) *Vault {
	path := os.Getenv(VaultFileEnv)
	if path == "" {
		path = filepath.Join(home, "vault.json")
	}
	keyring := System()
	if os.Getenv("GODBOT_TEST") == "1" {
		// A fixture host restarts with its own encrypted files and never opens
		// the interactive user's keychain.
		keyring = unavailable{}
	}
	return &Vault{Path: path, Keyring: keyring, Passphrase: func() (string, bool) {
		passphrase, ok, err := PassphraseFromEnv(os.Getenv)
		return passphrase, ok && err == nil
	}}
}

// VaultVersion is the vault file's format version.
const VaultVersion = 3

// vaultAAD authenticates every vault ciphertext.
var vaultAAD = []byte("godbot vault v3")

// Key sources a vault file can name.
const (
	KeySourceKeyring    = "keyring"
	KeySourcePassphrase = "passphrase"
)

var (
	// ErrLocked means the vault's key is not available: the keychain item is
	// missing or no passphrase was given for a passphrase vault.
	ErrLocked = errors.New("the secret vault is locked")
	// ErrDamaged means the vault file is not readable as a vault.
	ErrDamaged = errors.New("the secret vault file is damaged or not a vault")
)

// Vault keeps named secret values in one owner-only file, encrypted with
// AES-256-GCM. The 32-byte master key lives in the keyring (one item per key id),
// so a copied data folder or backup holds only ciphertext. Where no keyring
// exists, a passphrase (Passphrase) derives the key with scrypt instead.
//
// Vault satisfies the migrate import's Put/Has vault interface.
type Vault struct {
	Path    string
	Keyring Keyring
	// Service is the keyring service of the master keys (DefaultService).
	Service string
	// Passphrase supplies the passphrase of a passphrase vault, or of a new vault
	// when the keyring is unavailable (GODBOT_SECRETS_PASSPHRASE[_FILE]).
	Passphrase func() (string, bool)

	mu sync.Mutex
}

type vaultFile struct {
	Version    int        `json:"version"`
	Encrypted  bool       `json:"encrypted"`
	Cipher     string     `json:"cipher"`
	Key        string     `json:"key"`
	KeyID      string     `json:"keyId,omitempty"`
	KDF        *kdfParams `json:"kdf,omitempty"`
	Salt       string     `json:"salt,omitempty"`
	IV         string     `json:"iv"`
	Tag        string     `json:"tag"`
	Ciphertext string     `json:"ciphertext"`
}

type kdfParams struct {
	Name string `json:"name"`
	N    int    `json:"N"`
	R    int    `json:"r"`
	P    int    `json:"p"`
}

type vaultPayload struct {
	Version int               `json:"version"`
	Items   map[string]string `json:"items"`
}

func (v *Vault) service() string {
	if v.Service != "" {
		return v.Service
	}
	return DefaultService
}

func keyAccount(id string) string { return "master-key:" + id }

// state is a decrypted vault and how to write it back.
type state struct {
	items map[string]string
	file  vaultFile // key source and id (no ciphertext)
	key   []byte
}

func (v *Vault) load() (*state, error) {
	data, err := os.ReadFile(v.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file vaultFile
	if json.Unmarshal(data, &file) != nil || file.Version != VaultVersion || !file.Encrypted || file.Cipher != "aes-256-gcm" {
		return nil, ErrDamaged
	}
	var key []byte
	switch file.Key {
	case KeySourceKeyring:
		encoded, err := v.Keyring.Get(v.service(), keyAccount(file.KeyID))
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnavailable) {
			return nil, ErrLocked
		}
		if err != nil {
			return nil, err
		}
		key, err = base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(key) != 32 {
			return nil, ErrDamaged
		}
	case KeySourcePassphrase:
		passphrase, ok := v.passphrase()
		if !ok {
			return nil, ErrLocked
		}
		salt, err := base64.StdEncoding.DecodeString(file.Salt)
		if err != nil || len(salt) != saltBytes || file.KDF == nil {
			return nil, ErrDamaged
		}
		if key, err = deriveKey(passphrase, salt, *file.KDF); err != nil {
			return nil, err
		}
	default:
		return nil, ErrDamaged
	}
	plaintext, err := openGCM(key, file.IV, file.Tag, file.Ciphertext, vaultAAD)
	if err != nil {
		clear(key)
		if file.Key == KeySourcePassphrase {
			return nil, ErrLocked
		}
		return nil, ErrDamaged
	}
	defer clear(plaintext)
	var payload vaultPayload
	if json.Unmarshal(plaintext, &payload) != nil || payload.Items == nil {
		clear(key)
		return nil, ErrDamaged
	}
	file.IV, file.Tag, file.Ciphertext = "", "", ""
	return &state{items: payload.Items, file: file, key: key}, nil
}

func (v *Vault) passphrase() (string, bool) {
	if v.Passphrase == nil {
		return "", false
	}
	passphrase, ok := v.Passphrase()
	return passphrase, ok && passphrase != ""
}

// create makes a new key: a keyring item, or a passphrase-derived key when the
// keyring is unavailable and a passphrase is configured.
func (v *Vault) create() (*state, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	keyID := hex.EncodeToString(id)
	err := v.Keyring.Set(v.service(), keyAccount(keyID), base64.StdEncoding.EncodeToString(key))
	if err == nil {
		return &state{items: map[string]string{}, file: vaultFile{Key: KeySourceKeyring, KeyID: keyID}, key: key}, nil
	}
	passphrase, ok := v.passphrase()
	if !errors.Is(err, ErrUnavailable) || !ok {
		if errors.Is(err, ErrUnavailable) {
			return nil, fmt.Errorf("%w; set GODBOT_SECRETS_PASSPHRASE_FILE to keep secrets without a keychain", err)
		}
		return nil, err
	}
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	params := defaultKDF
	if key, err = deriveKey(passphrase, salt, params); err != nil {
		return nil, err
	}
	return &state{items: map[string]string{}, file: vaultFile{Key: KeySourcePassphrase, KDF: &params, Salt: base64.StdEncoding.EncodeToString(salt)}, key: key}, nil
}

func (v *Vault) save(s *state) error {
	plaintext, err := json.Marshal(vaultPayload{Version: 1, Items: s.items})
	if err != nil {
		return err
	}
	defer clear(plaintext)
	iv, tag, ciphertext, err := sealGCM(s.key, plaintext, vaultAAD)
	if err != nil {
		return err
	}
	file := s.file
	file.Version, file.Encrypted, file.Cipher = VaultVersion, true, "aes-256-gcm"
	file.IV, file.Tag, file.Ciphertext = iv, tag, ciphertext
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	directory := filepath.Dir(v.Path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	output, err := os.CreateTemp(directory, ".vault-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(output.Name())
	_, err = output.Write(data)
	if err == nil {
		err = output.Sync()
	}
	if err = errors.Join(err, output.Close()); err != nil {
		return err
	}
	if err := os.Rename(output.Name(), v.Path); err != nil {
		return err
	}
	return syncVaultDirectory(directory)
}

func syncVaultDirectory(directory string) error {
	parent, err := os.Open(directory)
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}

func (v *Vault) update(change func(items map[string]string) bool) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	s, err := v.load()
	if err != nil {
		return err
	}
	if s == nil {
		if s, err = v.create(); err != nil {
			return err
		}
	}
	defer clear(s.key)
	if !change(s.items) {
		return nil
	}
	return v.save(s)
}

// Put stores (or replaces) a value under item.
func (v *Vault) Put(item, value string) error {
	if item == "" {
		return errors.New("a vault item needs a name")
	}
	return v.update(func(items map[string]string) bool {
		items[item] = value
		return true
	})
}

// PutMany stores a complete set of values in one atomic encrypted vault update.
// The caller must choose item names that cannot overlap existing credentials.
func (v *Vault) PutMany(values map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	for item := range values {
		if item == "" {
			return errors.New("a vault item needs a name")
		}
	}
	return v.update(func(items map[string]string) bool {
		for item, value := range values {
			items[item] = value
		}
		return true
	})
}

// DeleteMany removes the named values in one update, preserving all other keys.
// Recovery may repeat it even when there was never a vault file to begin with.
func (v *Vault) DeleteMany(names []string) error {
	if len(names) == 0 {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	s, err := v.load()
	if err != nil {
		return err
	}
	if s == nil {
		return syncVaultDirectory(filepath.Dir(v.Path))
	}
	defer clear(s.key)
	changed := false
	for _, item := range names {
		if _, exists := s.items[item]; exists {
			delete(s.items, item)
			changed = true
		}
	}
	if !changed {
		// A prior cleanup may have renamed the vault and stopped before
		// syncing the directory. Finish that sync before clearing its journal.
		return syncVaultDirectory(filepath.Dir(v.Path))
	}
	return v.save(s)
}

// Delete removes an item; a missing item is not an error.
func (v *Vault) Delete(item string) error {
	return v.update(func(items map[string]string) bool {
		if _, ok := items[item]; !ok {
			return false
		}
		delete(items, item)
		return true
	})
}

// Get returns an item's value.
func (v *Vault) Get(item string) (string, bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	s, err := v.load()
	if err != nil || s == nil {
		return "", false, err
	}
	defer clear(s.key)
	value, ok := s.items[item]
	return value, ok, nil
}

// GetMany returns the values of the items that are stored, with one read and
// one key derivation for all of them.
func (v *Vault) GetMany(items []string) (map[string]string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	s, err := v.load()
	if err != nil || s == nil {
		return map[string]string{}, err
	}
	defer clear(s.key)
	out := make(map[string]string, len(items))
	for _, item := range items {
		if value, ok := s.items[item]; ok {
			out[item] = value
		}
	}
	return out, nil
}

// Has reports whether item is stored.
func (v *Vault) Has(item string) (bool, error) {
	_, ok, err := v.Get(item)
	return ok, err
}

// Items lists the stored item names (never their values).
func (v *Vault) Items() ([]string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	s, err := v.load()
	if err != nil || s == nil {
		return nil, err
	}
	names := make([]string, 0, len(s.items))
	for name := range s.items {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// Rotate re-encrypts the vault under a new master key. The new key is stored
// before the file is rewritten and the old key is deleted after, so a crash at
// any point leaves a readable vault.
func (v *Vault) Rotate() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	s, err := v.load()
	if err != nil || s == nil {
		return err
	}
	old := s.file
	fresh, err := v.create()
	if err != nil {
		return err
	}
	fresh.items = s.items
	if err := v.save(fresh); err != nil {
		if fresh.file.Key == KeySourceKeyring {
			_ = v.Keyring.Delete(v.service(), keyAccount(fresh.file.KeyID))
		}
		return err
	}
	if old.Key == KeySourceKeyring && old.KeyID != fresh.file.KeyID {
		if err := v.Keyring.Delete(v.service(), keyAccount(old.KeyID)); err != nil && !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("the vault was re-encrypted but the old key could not be removed: %w", err)
		}
	}
	return nil
}

// Adopt moves values the P1 import stored as separate keychain items (one item
// per vault name under service) into the vault, then deletes those items.
// Missing items are skipped; the names adopted are returned.
func (v *Vault) Adopt(keyring Keyring, service string, items []string) ([]string, error) {
	var adopted []string
	for _, item := range items {
		value, err := keyring.Get(service, item)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return adopted, err
		}
		if err := v.Put(item, value); err != nil {
			return adopted, err
		}
		if err := keyring.Delete(service, item); err != nil && !errors.Is(err, ErrNotFound) {
			return adopted, err
		}
		adopted = append(adopted, item)
	}
	return adopted, nil
}

// --- AES-256-GCM with the tag stored apart, as Node's createCipheriv writes it ---

const (
	saltBytes = 16
	ivBytes   = 12
	tagBytes  = 16
)

var defaultKDF = kdfParams{Name: "scrypt", N: 1 << 15, R: 8, P: 1}

func deriveKey(passphrase string, salt []byte, params kdfParams) ([]byte, error) {
	if params.Name != "scrypt" || params.R != 8 || params.P != 1 || params.N < 1<<14 || params.N > 1<<17 || params.N&(params.N-1) != 0 {
		return nil, ErrDamaged
	}
	return scrypt.Key([]byte(passphrase), salt, params.N, params.R, params.P, 32)
}

func sealGCM(key, plaintext, aad []byte) (iv, tag, ciphertext string, err error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", "", "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", "", "", err
	}
	nonce := make([]byte, ivBytes)
	if _, err := rand.Read(nonce); err != nil {
		return "", "", "", err
	}
	sealed := aead.Seal(nil, nonce, plaintext, aad)
	body, mac := sealed[:len(sealed)-tagBytes], sealed[len(sealed)-tagBytes:]
	enc := base64.StdEncoding.EncodeToString
	return enc(nonce), enc(mac), enc(body), nil
}

func openGCM(key []byte, iv, tag, ciphertext string, aad []byte) ([]byte, error) {
	nonce, err1 := base64.StdEncoding.DecodeString(iv)
	mac, err2 := base64.StdEncoding.DecodeString(tag)
	body, err3 := base64.StdEncoding.DecodeString(ciphertext)
	if err1 != nil || err2 != nil || err3 != nil || len(nonce) != ivBytes || len(mac) < tagBytes || len(body) == 0 {
		return nil, ErrDamaged
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithTagSize(block, len(mac))
	if err != nil {
		return nil, ErrDamaged
	}
	return aead.Open(nil, nonce, append(body, mac...), aad)
}
