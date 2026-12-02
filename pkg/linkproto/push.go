package linkproto

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"regexp"
	"unicode/utf8"

	"golang.org/x/crypto/chacha20poly1305"
)

// The push extension's end-to-end encrypted notification: a computer seals it for a
// phone that is not connected. The phone gives each computer its own key through the
// encrypted link (RPC push.key); the relay and FCM only carry the ciphertext.
// See godbot-server docs/protocol.md §9.
const (
	PushKeyMethod = "push.key"
	PushKeyBytes  = 32
	// MaxPushBody is the longest notification body; the whole message has to fit
	// FCM's 4 KB data payload.
	MaxPushBody    = 1000
	pushNonceBytes = 12
	pushTagBytes   = 16
	ellipsis       = "…"
)

var pushKeyShape = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// PushNotification is what a computer seals for a phone. Field order follows the
// computer's notice (core/phone.js); the phone reads it by name.
type PushNotification struct {
	V          int    `json:"v"`
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	Time       int64  `json:"time"`
	Seq        *int64 `json:"seq,omitempty"`
	BotID      string `json:"botId,omitempty"`
	SessionID  string `json:"sessionId,omitempty"`
	RoomID     string `json:"roomId,omitempty"`
	WorkItemID string `json:"workItemId,omitempty"`
	CommentID  string `json:"commentId,omitempty"`
}

// GeneratePushKey is a fresh push key, base64url.
func GeneratePushKey() (string, error) { return RandomToken(PushKeyBytes) }

// IsPushKey reports whether value is 32 bytes as unpadded base64url.
func IsPushKey(value string) bool {
	if !pushKeyShape.MatchString(value) {
		return false
	}
	key, err := FromBase64URL(value)
	return err == nil && len(key) == PushKeyBytes
}

// EncryptPush seals one notification for the phone that owns key: base64url(nonce ‖
// ChaCha20-Poly1305(key, nonce, aad = host device id)(JSON)).
func EncryptPush(key, hostDeviceID string, notification PushNotification) (string, error) {
	if !IsPushKey(key) {
		return "", errors.New("linkproto: invalid push key")
	}
	raw, _ := FromBase64URL(key)
	if utf16Len(notification.Body) > MaxPushBody {
		notification.Body = truncateUTF16(notification.Body, MaxPushBody-1) + ellipsis
	}
	plain, err := MarshalJS(notification)
	if err != nil {
		return "", err
	}
	aead, err := chacha20poly1305.New(raw)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, pushNonceBytes, pushNonceBytes+len(plain)+pushTagBytes)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := aead.Seal(nonce, nonce, plain, []byte(hostDeviceID))
	ciphertext := ToBase64URL(out)
	if len(ciphertext) > MaxPushCiphertext {
		return "", errors.New("linkproto: the notification is too long to push")
	}
	return ciphertext, nil
}

// DecryptPush opens a notification; it fails when the notification was not sealed with
// key for this computer.
func DecryptPush(key, hostDeviceID, ciphertext string) (map[string]any, error) {
	if !IsPushKey(key) {
		return nil, errors.New("linkproto: invalid push key")
	}
	raw, _ := FromBase64URL(key)
	data, err := FromBase64URL(ciphertext)
	if err != nil {
		return nil, err
	}
	if len(data) <= pushNonceBytes+pushTagBytes {
		return nil, errors.New("linkproto: the notification is too short")
	}
	aead, err := chacha20poly1305.New(raw)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, data[:pushNonceBytes], data[pushNonceBytes:], []byte(hostDeviceID))
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(plain) {
		return nil, errors.New("linkproto: invalid notification")
	}
	var value map[string]any
	if err := json.Unmarshal(plain, &value); err != nil {
		return nil, err
	}
	_, kind := value["kind"].(string)
	_, title := value["title"].(string)
	_, body := value["body"].(string)
	_, at := value["time"].(float64)
	if value["v"] != float64(1) || !kind || !title || !body || !at {
		return nil, errors.New("linkproto: invalid notification")
	}
	return value, nil
}

// truncateUTF16 keeps at most n UTF-16 code units of s (String.prototype.slice), never
// splitting a surrogate pair.
func truncateUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		width := 1
		if r >= 0x10000 {
			width = 2
		}
		if units+width > n {
			return s[:i]
		}
		units += width
	}
	return s
}
