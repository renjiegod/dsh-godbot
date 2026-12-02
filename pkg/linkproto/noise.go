package linkproto

import (
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/flynn/noise"
)

// NoiseError carries the codes of the TypeScript NoiseSessionError.
type NoiseError struct {
	Code    string
	Message string
}

func (e *NoiseError) Error() string { return e.Message }

var cipherSuite = noise.NewCipherSuite(noise.DH25519, noise.CipherChaChaPoly, noise.HashSHA256)

// Prologue binds a handshake to one connection between two known devices:
// "DS-BOT-LINK\0v=1\0connection=<id>\0host=<h>\0client=<c>". The label stays the
// upstream one (protocol.md §8).
func Prologue(connectionID, hostDeviceID, clientDeviceID string) ([]byte, error) {
	for _, field := range []struct{ name, value string }{
		{"connectionId", connectionID}, {"hostDeviceId", hostDeviceID}, {"clientDeviceId", clientDeviceID},
	} {
		if field.value == "" || strings.ContainsRune(field.value, 0) {
			return nil, errors.New(field.name + " is not safe for a Noise prologue")
		}
	}
	return []byte("DS-BOT-LINK\x00v=1\x00connection=" + connectionID + "\x00host=" + hostDeviceID + "\x00client=" + clientDeviceID), nil
}

// NoiseOptions configure one side of a Noise IK session.
type NoiseOptions struct {
	Initiator bool
	Local     KeyPair
	RemoteKey string // the paired key the peer must hold
	Prologue  []byte
	Random    io.Reader // nil: crypto/rand
}

// NoiseSession is Noise IK with one fixed suite. The remote static key must match the
// paired key before any transport message can be read or written. Its methods are safe
// to call from several goroutines; Encrypt and Decrypt keep separate nonces.
type NoiseSession struct {
	mu        sync.Mutex
	hs        *noise.HandshakeState
	initiator bool
	expected  []byte
	send      *noise.CipherState
	recv      *noise.CipherState
	destroyed bool
}

// NewNoiseSession starts a handshake.
func NewNoiseSession(options NoiseOptions) (*NoiseSession, error) {
	private, err := requireKey(options.Local.PrivateKey, "local private key")
	if err != nil {
		return nil, err
	}
	public, err := requireKey(options.Local.PublicKey, "local public key")
	if err != nil {
		return nil, err
	}
	expected, err := requireKey(options.RemoteKey, "remote public key")
	if err != nil {
		return nil, err
	}
	random := options.Random
	if random == nil {
		random = rand.Reader
	}
	config := noise.Config{
		CipherSuite:   cipherSuite,
		Random:        random,
		Pattern:       noise.HandshakeIK,
		Initiator:     options.Initiator,
		Prologue:      append([]byte(nil), options.Prologue...),
		StaticKeypair: noise.DHKey{Private: private, Public: public},
	}
	if options.Initiator {
		config.PeerStatic = append([]byte(nil), expected...)
	}
	if "Noise_"+config.Pattern.Name+"_"+string(cipherSuite.Name()) != NoiseProtocol {
		return nil, &NoiseError{"NOISE_SUITE_MISMATCH", "The Noise provider selected an unexpected cipher suite."}
	}
	hs, err := noise.NewHandshakeState(config)
	if err != nil {
		return nil, err
	}
	return &NoiseSession{hs: hs, initiator: options.Initiator, expected: expected}, nil
}

// Complete reports whether the handshake is done.
func (s *NoiseSession) Complete() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.send != nil
}

// WriteHandshake writes the next handshake message with payload.
func (s *NoiseSession) WriteHandshake(payload []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.assertHandshake(false); err != nil {
		return nil, err
	}
	message, c1, c2, err := s.hs.WriteMessage(nil, payload)
	if err != nil {
		return nil, err
	}
	if err := s.finish(c1, c2); err != nil {
		return nil, err
	}
	return message, nil
}

// ReadHandshake reads the peer's handshake message and returns its payload.
func (s *NoiseSession) ReadHandshake(message []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.assertHandshake(true); err != nil {
		return nil, err
	}
	payload, c1, c2, err := s.hs.ReadMessage(nil, message)
	if err != nil {
		return nil, err
	}
	if err := s.verifyRemoteStatic(); err != nil {
		return nil, err
	}
	if err := s.finish(c1, c2); err != nil {
		return nil, err
	}
	return payload, nil
}

// Encrypt seals one transport message.
func (s *NoiseSession) Encrypt(plaintext []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return nil, err
	}
	return s.send.Encrypt(nil, nil, plaintext)
}

// Decrypt opens one transport message.
func (s *NoiseSession) Decrypt(ciphertext []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ready(); err != nil {
		return nil, err
	}
	return s.recv.Decrypt(nil, nil, ciphertext)
}

// Destroy ends the session; later calls fail.
func (s *NoiseSession) Destroy() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.destroyed = true
	for i := range s.expected {
		s.expected[i] = 0
	}
	s.send, s.recv, s.hs = nil, nil, nil
}

func (s *NoiseSession) finish(c1, c2 *noise.CipherState) error {
	if c1 == nil || c2 == nil {
		return nil
	}
	if err := s.verifyRemoteStatic(); err != nil {
		return err
	}
	// c1 carries initiator-to-responder messages, c2 the replies.
	if s.initiator {
		s.send, s.recv = c1, c2
	} else {
		s.send, s.recv = c2, c1
	}
	return nil
}

func (s *NoiseSession) verifyRemoteStatic() error {
	if !sameBytes(s.hs.PeerStatic(), s.expected) {
		s.destroyLocked()
		return &NoiseError{"PEER_IDENTITY_MISMATCH", "The peer key does not match the paired key."}
	}
	return nil
}

func (s *NoiseSession) destroyLocked() {
	s.destroyed = true
	s.send, s.recv = nil, nil
}

func (s *NoiseSession) assertHandshake(reading bool) error {
	if s.destroyed || s.hs == nil {
		return &NoiseError{"NOISE_DESTROYED", "The Noise session is closed."}
	}
	if s.send != nil {
		return &NoiseError{"NOISE_ALREADY_READY", "The Noise handshake is already complete."}
	}
	// IK: the initiator writes message 0 and reads message 1.
	writeTurn := (s.hs.MessageIndex()%2 == 0) == s.initiator
	if writeTurn == reading {
		return &NoiseError{"NOISE_HANDSHAKE_ORDER", "The Noise handshake message arrived out of order."}
	}
	return nil
}

func (s *NoiseSession) ready() error {
	if s.destroyed {
		return &NoiseError{"NOISE_DESTROYED", "The Noise session is closed."}
	}
	if s.send == nil {
		return &NoiseError{"NOISE_NOT_READY", "The Noise handshake is not complete."}
	}
	return nil
}

func requireKey(value, label string) ([]byte, error) {
	key, err := FromBase64URL(value)
	if err != nil || len(key) != 32 {
		return nil, &NoiseError{"INVALID_KEY", label + " must be a 32-byte X25519 key."}
	}
	return key, nil
}
