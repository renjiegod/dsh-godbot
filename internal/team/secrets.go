package team

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"sort"
	"sync"
	"unicode/utf16"

	"golang.org/x/crypto/scrypt"
)

type secretMemory struct {
	mu    sync.Mutex
	names []object
}

func (v *readView) secretsDocument() object {
	stored := v.setting("secrets")
	if stored != nil {
		return stored
	}
	data, err := v.file("secrets.json", 4<<20)
	if err == nil {
		_ = decodeStored(string(data), &stored)
	}
	return stored
}

func isEncrypted(doc object) bool { return number(doc["version"]) == 2 && yes(doc["encrypted"]) }

func (s *Service) secretStatus(v *readView) object {
	doc := v.secretsDocument()
	if !isEncrypted(doc) {
		return object{"mode": "plaintext", "locked": false, "source": nil}
	}
	if s.opened.Load() {
		return object{"mode": "encrypted", "locked": false, "source": "user"}
	}
	return object{"mode": "encrypted", "locked": true, "reason": "missing-passphrase", "source": nil}
}

func (s *Service) secretMetadata(v *readView) []object {
	doc := v.secretsDocument()
	if !isEncrypted(doc) {
		return publicSecrets(doc)
	}
	s.secrets.mu.Lock()
	defer s.secrets.mu.Unlock()
	if s.secrets.names == nil {
		return []object{}
	}
	return s.secrets.names
}

func publicSecrets(doc object) []object {
	out := []object{}
	for _, entry := range objects(doc["secrets"]) {
		if str(entry["name"]) != "" {
			out = append(out, selectKeys(entry, "name", "purpose", "scope", "use", "createdAt", "updatedAt"))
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
	doc := v.secretsDocument()
	if !isEncrypted(doc) {
		return Success(s.secretStatus(v))
	}
	// Serialize expensive derivations and discard decrypted secrets after deriving
	// the read-only metadata. The process doesn't need to retain credential values.
	s.secrets.mu.Lock()
	defer s.secrets.mu.Unlock()
	names, ok := decryptSecretNames(doc, passphrase)
	if !ok {
		return Failure("bot/refused", "The passphrase did not unlock the secrets file, or the file is damaged.")
	}
	s.secrets.names = names
	if !s.opened.Swap(true) {
		s.liveSeq.Add(1)
	}
	return Success(object{"mode": "encrypted", "locked": false, "source": "user"})
}

func decryptSecretNames(doc object, passphrase string) ([]object, bool) {
	kdf := obj(doc["kdf"])
	n := number(kdf["N"])
	if str(kdf["name"]) != "scrypt" || number(kdf["r"]) != 8 || number(kdf["p"]) != 1 ||
		n < 1<<14 || n > 1<<17 || n&(n-1) != 0 {
		return nil, false
	}
	salt, sErr := base64.StdEncoding.DecodeString(str(doc["salt"]))
	iv, iErr := base64.StdEncoding.DecodeString(str(doc["iv"]))
	tag, tErr := base64.StdEncoding.DecodeString(str(doc["tag"]))
	ciphertext, cErr := base64.StdEncoding.DecodeString(str(doc["ciphertext"]))
	if sErr != nil || iErr != nil || tErr != nil || cErr != nil || len(salt) != 16 || len(iv) != 12 || len(tag) != 16 {
		return nil, false
	}
	key, err := scrypt.Key([]byte(passphrase), salt, int(n), 8, 1, 32)
	if err != nil {
		return nil, false
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, false
	}
	plain, err := gcm.Open(nil, iv, append(ciphertext, tag...), []byte("ds-bot secrets v2"))
	if err != nil {
		return nil, false
	}
	defer clear(plain)
	var data object
	if err := decodeStored(string(plain), &data); err != nil || array(data["secrets"]) == nil {
		return nil, false
	}
	return publicSecrets(data), true
}
