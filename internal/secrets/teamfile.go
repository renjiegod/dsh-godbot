// The JS host's secrets.json format, ported from src/host/team-runtime/core/
// secrets.js and secrets-crypto.js (Godbot 0.2.71).

package secrets

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"unicode/utf8"
)

// TeamSecretsEncryptedVersion is the JS envelope's version.
const TeamSecretsEncryptedVersion = 2

// teamAAD is the byte string version 2 vaults authenticate.
var teamAAD = []byte("ds-bot secrets v2")

// Passphrase limits (secrets-crypto.js), counted in UTF-16 units as JS does.
const (
	MinPassphrase = 8
	MaxPassphrase = 1024
)

var (
	// ErrPassphrase means the passphrase did not unlock the file (or the file is
	// damaged; GCM cannot tell the two apart).
	ErrPassphrase = errors.New("the passphrase did not unlock the secrets file, or the file is damaged")
	// ErrFormat means the file is not in a form this Godbot reads.
	ErrFormat = errors.New("the secrets file is not in a form this Godbot can read")
)

// Scope says which Bots may use a secret: every Bot ("all") or listed Bot ids.
type Scope struct {
	All  bool
	Bots []string
}

// MarshalJSON writes "all" or the id list.
func (s Scope) MarshalJSON() ([]byte, error) {
	if s.All {
		return []byte(`"all"`), nil
	}
	if s.Bots == nil {
		return []byte(`[]`), nil
	}
	return json.Marshal(s.Bots)
}

// UnmarshalJSON reads "all", an id list, or anything else as "all" (as the JS
// loader does).
func (s *Scope) UnmarshalJSON(raw []byte) error {
	var list []any
	if json.Unmarshal(raw, &list) == nil && list != nil {
		*s = Scope{Bots: []string{}}
		for _, item := range list {
			if id, ok := item.(string); ok {
				s.Bots = append(s.Bots, id)
			}
		}
		return nil
	}
	*s = Scope{All: true}
	return nil
}

// Entry is one team secret as secrets.json (and the imported settings document)
// stores it. An imported entry has VaultItem instead of Value.
type Entry struct {
	Name        string  `json:"name"`
	Value       string  `json:"value,omitempty"`
	VaultItem   string  `json:"vaultItem,omitempty"`
	Purpose     string  `json:"purpose"`
	Scope       Scope   `json:"scope"`
	RequestedBy *string `json:"requestedBy"`
	CreatedAt   int64   `json:"createdAt"`
	UpdatedAt   int64   `json:"updatedAt"`
	LastUsedAt  *int64  `json:"lastUsedAt,omitempty"`
}

// CanUse reports whether a Bot may use the secret (secrets.js canUse).
func (e Entry) CanUse(botID string) bool {
	if botID == "" {
		return false
	}
	if e.Scope.All {
		return true
	}
	for _, id := range e.Scope.Bots {
		if id == botID {
			return true
		}
	}
	return false
}

// Metadata is the public secret row and omits both values and vault item IDs.
func (e Entry) Metadata() map[string]any {
	view := map[string]any{"name": e.Name, "purpose": e.Purpose, "scope": e.Scope, "requestedBy": e.RequestedBy,
		"createdAt": e.CreatedAt, "updatedAt": e.UpdatedAt}
	if e.LastUsedAt != nil {
		view["lastUsedAt"] = *e.LastUsedAt
	}
	return view
}

// TeamPayload is the plain secrets.json body: {version: 1, secrets: [...]}.
type TeamPayload struct {
	Version int     `json:"version"`
	Secrets []Entry `json:"secrets"`
}

type teamEnvelope struct {
	Version    int       `json:"version"`
	Encrypted  bool      `json:"encrypted"`
	KDF        kdfParams `json:"kdf"`
	Salt       string    `json:"salt"`
	IV         string    `json:"iv"`
	Tag        string    `json:"tag"`
	Ciphertext string    `json:"ciphertext"`
}

// IsEncryptedTeamFile reports whether raw is a version 2 envelope.
func IsEncryptedTeamFile(raw []byte) bool {
	var head struct {
		Version   int  `json:"version"`
		Encrypted bool `json:"encrypted"`
	}
	return json.Unmarshal(raw, &head) == nil && head.Version == TeamSecretsEncryptedVersion && head.Encrypted
}

// ReadTeamFile reads a secrets.json body: plain version 1, or a version 2 envelope
// with its passphrase.
func ReadTeamFile(raw []byte, passphrase string) (TeamPayload, error) {
	if IsEncryptedTeamFile(raw) {
		return DecryptTeamFile(raw, passphrase)
	}
	var payload TeamPayload
	if json.Unmarshal(raw, &payload) != nil || payload.Secrets == nil {
		return TeamPayload{}, ErrFormat
	}
	return payload, nil
}

func jsLength(text string) int {
	n := 0
	for _, r := range text {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// CheckPassphrase applies the JS length rules.
func CheckPassphrase(passphrase string) error {
	switch n := jsLength(passphrase); {
	case n < MinPassphrase:
		return fmt.Errorf("a passphrase has at least %d characters", MinPassphrase)
	case n > MaxPassphrase:
		return fmt.Errorf("a passphrase has at most %d characters", MaxPassphrase)
	}
	return nil
}

// DecryptTeamFile opens a version 2 envelope and reads its typed entries.
func DecryptTeamFile(raw []byte, passphrase string) (TeamPayload, error) {
	plaintext, err := DecryptTeamDocument(raw, passphrase)
	if err != nil {
		return TeamPayload{}, err
	}
	defer clear(plaintext)
	var payload TeamPayload
	if json.Unmarshal(plaintext, &payload) != nil || payload.Secrets == nil {
		return TeamPayload{}, ErrFormat
	}
	return payload, nil
}

// DecryptTeamDocument returns the authenticated JSON without removing metadata.
// The caller owns and must clear the plaintext buffer.
func DecryptTeamDocument(raw []byte, passphrase string) ([]byte, error) {
	var envelope teamEnvelope
	if json.Unmarshal(raw, &envelope) != nil || envelope.Version != TeamSecretsEncryptedVersion || !envelope.Encrypted {
		return nil, ErrFormat
	}
	if passphrase == "" {
		return nil, ErrPassphrase
	}
	salt, err := base64.StdEncoding.DecodeString(envelope.Salt)
	if err != nil || len(salt) != saltBytes {
		return nil, ErrFormat
	}
	key, err := deriveKey(passphrase, salt, envelope.KDF)
	if err != nil {
		return nil, ErrFormat
	}
	defer clear(key)
	plaintext, err := openGCM(key, envelope.IV, envelope.Tag, envelope.Ciphertext, teamAAD)
	if errors.Is(err, ErrDamaged) {
		return nil, ErrFormat
	}
	if err != nil {
		return nil, ErrPassphrase
	}
	return plaintext, nil
}

// EncryptTeamFile writes a version 2 envelope the JS host can open.
func EncryptTeamFile(payload TeamPayload, passphrase string) ([]byte, error) {
	plaintext, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	defer clear(plaintext)
	return EncryptTeamDocument(plaintext, passphrase)
}

// EncryptTeamDocument preserves the caller's complete legacy JSON document.
func EncryptTeamDocument(plaintext []byte, passphrase string) ([]byte, error) {
	if !json.Valid(plaintext) {
		return nil, ErrFormat
	}
	if err := CheckPassphrase(passphrase); err != nil {
		return nil, err
	}
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key, err := deriveKey(passphrase, salt, defaultKDF)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	iv, tag, ciphertext, err := sealGCM(key, plaintext, teamAAD)
	if err != nil {
		return nil, err
	}
	return json.Marshal(teamEnvelope{Version: TeamSecretsEncryptedVersion, Encrypted: true, KDF: defaultKDF,
		Salt: base64.StdEncoding.EncodeToString(salt), IV: iv, Tag: tag, Ciphertext: ciphertext})
}

// Passphrase environment (secrets-crypto.js passphraseFromEnv).
const (
	PassphraseEnv     = "GODBOT_SECRETS_PASSPHRASE"
	PassphraseFileEnv = "GODBOT_SECRETS_PASSPHRASE_FILE"
)

// PassphraseFromEnv reads the passphrase from the environment, or from the file
// it names; a trailing newline is not part of it. getenv is os.Getenv in
// production.
func PassphraseFromEnv(getenv func(string) string) (string, bool, error) {
	if value := getenv(PassphraseEnv); value != "" && len(bytes.TrimSpace([]byte(value))) > 0 {
		return value, true, nil
	}
	path := getenv(PassphraseFileEnv)
	if len(bytes.TrimSpace([]byte(path))) == 0 {
		return "", false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, fmt.Errorf("%s could not be read", PassphraseFileEnv)
	}
	if !utf8.Valid(data) {
		return "", false, fmt.Errorf("%s names a file that is not UTF-8", PassphraseFileEnv)
	}
	text := string(data)
	switch {
	case len(text) >= 2 && text[len(text)-2:] == "\r\n":
		text = text[:len(text)-2]
	case len(text) >= 1 && text[len(text)-1] == '\n':
		text = text[:len(text)-1]
	}
	if text == "" {
		return "", false, fmt.Errorf("%s names a file with no passphrase", PassphraseFileEnv)
	}
	return text, true, nil
}
