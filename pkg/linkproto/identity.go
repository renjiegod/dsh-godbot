package linkproto

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"

	"golang.org/x/crypto/curve25519"
)

// ErrInvalidKey reports an identity key that is not 32 bytes.
var ErrInvalidKey = errors.New("linkproto: X25519 keys must be 32 bytes")

// KeyPair is an X25519 key pair, both halves as unpadded base64url.
type KeyPair struct {
	PublicKey  string `json:"publicKey"`
	PrivateKey string `json:"privateKey"`
}

// DeviceIdentity is a device's id with its key pair.
type DeviceIdentity struct {
	DeviceID   string `json:"deviceId"`
	PublicKey  string `json:"publicKey"`
	PrivateKey string `json:"privateKey"`
}

// GenerateKeyPair makes a fresh X25519 key pair.
func GenerateKeyPair() (KeyPair, error) {
	private := make([]byte, 32)
	if _, err := rand.Read(private); err != nil {
		return KeyPair{}, err
	}
	return KeyPairFrom(private)
}

// KeyPairFrom derives the key pair of a 32-byte X25519 private key.
func KeyPairFrom(private []byte) (KeyPair, error) {
	if len(private) != 32 {
		return KeyPair{}, errors.New("linkproto: X25519 private keys must be 32 bytes")
	}
	public, err := curve25519.X25519(private, curve25519.Basepoint)
	if err != nil {
		return KeyPair{}, err
	}
	return KeyPair{PublicKey: ToBase64URL(public), PrivateKey: ToBase64URL(private)}, nil
}

// DeviceIDFor returns "d-" + base64url(SHA-256(key)[0:16]): the id a device with this
// identity key must use, so the relay can check one against the other.
func DeviceIDFor(publicKey string) (string, error) {
	key, err := FromBase64URL(publicKey)
	if err != nil {
		return "", ErrInvalidKey
	}
	if len(key) != 32 {
		return "", ErrInvalidKey
	}
	sum := sha256.Sum256(key)
	return "d-" + ToBase64URL(sum[:16]), nil
}

// IdentityFingerprint is the short code both screens show at pairing: the first six
// bytes of SHA-256(key), as upper-case hex.
func IdentityFingerprint(publicKey string) (string, error) {
	key, err := FromBase64URL(publicKey)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(key)
	return strings.ToUpper(hex.EncodeToString(sum[:6])), nil
}

// TokenHash is what the relay stores for an access token: base64url(SHA-256(UTF-8)).
func TokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return ToBase64URL(sum[:])
}

// RandomToken is n random bytes as unpadded base64url.
func RandomToken(n int) (string, error) {
	data := make([]byte, n)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return ToBase64URL(data), nil
}

// IsDeviceID reports whether s has the shape of a device id: "d-" and 22 base64url
// characters.
func IsDeviceID(s string) bool {
	if len(s) != 24 || !strings.HasPrefix(s, "d-") {
		return false
	}
	for i := 2; i < len(s); i++ {
		if alphabetIndex(rune(s[i]), true) < 0 {
			return false
		}
	}
	return true
}

// ToBase64URL encodes bytes as unpadded base64url.
func ToBase64URL(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

var urlReplacer = strings.NewReplacer("-", "+", "_", "/")

// FromBase64URL decodes the way the link code's fromBase64Url does: "-" and "_" become
// "+" and "/", "=" pads to a multiple of four UTF-16 units, and the result goes through
// the WHATWG forgiving-base64 decoder (atob).
func FromBase64URL(value string) ([]byte, error) {
	normalized := urlReplacer.Replace(value)
	length := utf16Len(normalized)
	padded := normalized + strings.Repeat("=", (length+3)/4*4-length)
	return forgivingBase64(padded)
}

func sameBytes(a, b []byte) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare(a, b) == 1
}

// utf16Len is the length of s in UTF-16 code units (JavaScript's String length).
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

var errBadBase64 = errors.New("linkproto: invalid base64")

// forgivingBase64 implements https://infra.spec.whatwg.org/#forgiving-base64-decode.
func forgivingBase64(data string) ([]byte, error) {
	runes := make([]rune, 0, len(data))
	for _, r := range data {
		switch r {
		case '\t', '\n', '\f', '\r', ' ':
			continue
		}
		runes = append(runes, r)
	}
	if len(runes)%4 == 0 && len(runes) > 0 && runes[len(runes)-1] == '=' {
		runes = runes[:len(runes)-1]
		if len(runes) > 0 && runes[len(runes)-1] == '=' {
			runes = runes[:len(runes)-1]
		}
	}
	if len(runes)%4 == 1 {
		return nil, errBadBase64
	}
	out := make([]byte, 0, len(runes)*3/4)
	var buffer uint32
	bits := 0
	for _, r := range runes {
		v := alphabetIndex(r, false)
		if v < 0 {
			return nil, errBadBase64
		}
		buffer = buffer<<6 | uint32(v)
		bits += 6
		if bits == 24 {
			out = append(out, byte(buffer>>16), byte(buffer>>8), byte(buffer))
			buffer, bits = 0, 0
		}
	}
	switch bits {
	case 12:
		out = append(out, byte(buffer>>4))
	case 18:
		out = append(out, byte(buffer>>10), byte(buffer>>2))
	}
	return out, nil
}

func alphabetIndex(r rune, url bool) int {
	switch {
	case r >= 'A' && r <= 'Z':
		return int(r - 'A')
	case r >= 'a' && r <= 'z':
		return int(r-'a') + 26
	case r >= '0' && r <= '9':
		return int(r-'0') + 52
	case url && r == '-', !url && r == '+':
		return 62
	case url && r == '_', !url && r == '/':
		return 63
	}
	return -1
}
