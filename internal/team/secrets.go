package team

import (
	"crypto/sha256"
	"errors"
	"sort"
	"sync"
	"unicode/utf16"

	"github.com/renjiegod/godbot/internal/secrets"
	"github.com/renjiegod/godbot/internal/store"
)

type secretMemory struct {
	mu       sync.Mutex
	names    []object
	envelope [32]byte
}

// UnlockedSecretStore provides public metadata for an exact envelope after the
// writable runtime has unlocked it. It must not read the database or expose values.
type UnlockedSecretStore interface {
	UnlockedSecrets(envelope [32]byte) ([]map[string]any, bool)
}

func (v *readView) secretsBytes() []byte {
	if v.tx != nil && v.err == nil {
		data, err := v.tx.Settings("secrets")
		if !errors.Is(err, store.ErrNotFound) {
			v.err = err
			return data
		}
	}
	data, _ := v.file("secrets.json", 4<<20)
	return data
}

func (v *readView) secretsDocument() object {
	var stored object
	_ = decodeStored(string(v.secretsBytes()), &stored)
	return stored
}

func isEncrypted(doc object) bool {
	return number(doc["version"]) == secrets.TeamSecretsEncryptedVersion && yes(doc["encrypted"])
}

func (s *Service) secretStatus(v *readView) object {
	status, _ := s.secretViews(v)
	return status
}

func (s *Service) secretViews(v *readView) (object, []object) {
	raw := v.secretsBytes()
	if !secrets.IsEncryptedTeamFile(raw) {
		var doc object
		_ = decodeStored(string(raw), &doc)
		return object{"mode": "plaintext", "locked": false, "source": nil}, publicSecrets(doc)
	}
	id := sha256.Sum256(raw)
	if provider, ok := s.config.Writer.(UnlockedSecretStore); ok {
		if rows, unlocked := provider.UnlockedSecrets(id); unlocked {
			names := make([]object, len(rows))
			for i, row := range rows {
				names[i] = object(row)
			}
			return object{"mode": "encrypted", "locked": false, "source": "user"}, names
		}
	}
	s.secrets.mu.Lock()
	defer s.secrets.mu.Unlock()
	if s.secrets.names != nil && s.secrets.envelope == id {
		return object{"mode": "encrypted", "locked": false, "source": "user"}, s.secrets.names
	}
	return object{"mode": "encrypted", "locked": true, "reason": "missing-passphrase", "source": nil}, []object{}
}

func publicSecrets(doc object) []object {
	out := []object{}
	for _, entry := range objects(doc["secrets"]) {
		if str(entry["name"]) != "" {
			out = append(out, selectKeys(entry, "name", "purpose", "scope", "use", "requestedBy", "createdAt", "updatedAt", "lastUsedAt"))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return str(out[i]["name"]) < str(out[j]["name"]) })
	return out
}

func (s *Service) unlock(v *readView, passphrase string) Reply {
	length := len(utf16.Encode([]rune(passphrase)))
	if length < 8 || length > 1024 {
		return Failure("bot/refused", "A passphrase must have 8 to 1024 characters.")
	}
	raw := v.secretsBytes()
	if !secrets.IsEncryptedTeamFile(raw) {
		return Success(s.secretStatus(v))
	}
	// Serialize expensive derivations and discard decrypted secrets after deriving
	// the read-only metadata. The process doesn't need to retain credential values.
	s.secrets.mu.Lock()
	payload, err := secrets.DecryptTeamFile(raw, passphrase)
	if err == nil {
		names := []object{}
		for _, entry := range payload.Secrets {
			if entry.Name != "" {
				names = append(names, object(entry.Metadata()))
			}
		}
		sort.SliceStable(names, func(i, j int) bool { return str(names[i]["name"]) < str(names[j]["name"]) })
		s.secrets.names, s.secrets.envelope = names, sha256.Sum256(raw)
	}
	s.secrets.mu.Unlock()
	if err != nil {
		return Failure("bot/refused", "The passphrase did not unlock the secrets file, or the file is damaged.")
	}
	s.publishLive()
	return Success(object{"mode": "encrypted", "locked": false, "source": "user"})
}
