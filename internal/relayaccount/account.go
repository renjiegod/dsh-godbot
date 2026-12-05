// Package relayaccount implements the relay's opt-in device directory. Account
// signatures authenticate the Noise identities independently of the directory.
package relayaccount

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/pkg/linkproto"
	"golang.org/x/crypto/scrypt"
)

const (
	TeamHost        = "team-host"
	TeamClient      = "team-client"
	WorkbenchClient = "workbench-client"
	ComputerHost    = "computer-host"
	ComputerClient  = "computer-client"

	fileName          = "relay-account.json"
	companionFileName = "computer-relay-account.json"
)

var (
	usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,63}$`)
	wireEncoding    = base64.RawURLEncoding.Strict()
	client          = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
)

type Link struct {
	DeviceID    string `json:"deviceId"`
	IdentityKey string `json:"identityKey"`
	Role        string `json:"role"`
	Kind        string `json:"kind"`
	Signature   string `json:"signature,omitempty"`
	Online      bool   `json:"online,omitempty"`
}

type Device struct {
	ID       string `json:"deviceId"`
	Name     string `json:"name"`
	Links    []Link `json:"links"`
	LastSeen int64  `json:"lastSeen"`
}

type Credentials struct {
	linkproto.DeviceIdentity
	AccessToken string `json:"accessToken"`
}

type Session struct {
	AccountID  string                 `json:"accountId"`
	Username   string                 `json:"username"`
	DeviceID   string                 `json:"deviceId"`
	Token      string                 `json:"token"`
	AccountKey string                 `json:"accountKey"`
	Provider   string                 `json:"provider,omitempty"`
	Server     string                 `json:"server"`
	Links      map[string]Credentials `json:"links,omitempty"`
}

type Manager struct {
	mu      sync.Mutex
	dir     string
	session Session
	github  *gitHubFlow
}

func New(dir string) (*Manager, error) {
	m := &Manager{dir: dir}
	session, err := load(dir, fileName)
	if err == nil {
		m.session = session
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return m, nil
}

// LoadCompanion reads the private configuration for the local Computer Host.
func LoadCompanion(dir string) (Session, error) {
	return load(dir, companionFileName)
}

func load(dir, name string) (Session, error) {
	var session Session
	root, err := os.OpenRoot(dir)
	if err != nil {
		return session, err
	}
	defer root.Close()
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return session, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return Session{}, err
	}
	stat, owner := info.Sys().(*syscall.Stat_t)
	if !owner || int(stat.Uid) != os.Getuid() || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 64<<10 {
		return Session{}, errors.New("the relay account file must be private")
	}
	err = json.NewDecoder(io.LimitReader(file, 64<<10)).Decode(&session)
	if err != nil || !session.valid() {
		return Session{}, errors.New("the saved relay account is invalid")
	}
	return session, nil
}

// SaveCompanion shares only the credentials needed by the inbound Computer Host.
func SaveCompanion(dir string, session Session) error {
	session.Links = map[string]Credentials{ComputerHost: session.Links[ComputerHost]}
	return save(dir, companionFileName, session)
}

func save(dir, name string, session Session) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if session.Token == "" {
		err := root.Remove(name)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	data, err := json.Marshal(session)
	if err != nil {
		return err
	}
	return store.ReplaceRootFile(root, name, data)
}

func validID(id string) bool {
	value, err := uuid.Parse(id)
	return err == nil && value.String() == id
}

func (s Session) validUsername() bool {
	switch s.Provider {
	case "":
		return usernamePattern.MatchString(s.Username)
	case "github":
		return githubLoginPattern.MatchString(s.Username)
	default:
		return false
	}
}

func (s Session) valid() bool {
	server, err := linkproto.MachineRelayURL(s.Server)
	key, keyErr := wireEncoding.DecodeString(s.AccountKey)
	return err == nil && server == s.Server && keyErr == nil && len(key) == ed25519.PublicKeySize &&
		validID(s.AccountID) && validID(s.DeviceID) && s.validUsername() && len(s.Token) >= 32 && len(s.Token) <= 256
}

// ServerURL matches URL serialization in the Android client for secure
// DNS names and IP addresses. The credential proof is scoped to this relay.
func ServerURL(server string) (string, error) {
	valid, err := linkproto.MachineRelayURL(strings.TrimSpace(server))
	if err != nil {
		return "", err
	}
	u, err := url.Parse(valid)
	if err != nil {
		return "", err
	}
	host := strings.ToLower(u.Hostname())
	ip, err := netip.ParseAddr(host)
	if err == nil {
		host = ip.String()
	} else {
		for _, ch := range host {
			if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '.') {
				return "", errors.New("the relay host must be an ASCII DNS name or IP address")
			}
		}
	}
	port := u.Port()
	switch {
	case port != "" && !(u.Scheme == "wss" && port == "443" || u.Scheme == "ws" && port == "80"):
		u.Host = net.JoinHostPort(host, port)
	case ip.Is6():
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}
	return u.String(), nil
}

func derive(server, username, password string) (string, ed25519.PrivateKey, error) {
	if !usernamePattern.MatchString(username) {
		return "", nil, errors.New("use a username of 3–64 letters, numbers, dots, underscores or hyphens")
	}
	if len(password) < 12 || len(password) > 1024 {
		return "", nil, errors.New("use a password of 12–1024 bytes")
	}
	material, err := scrypt.Key([]byte(password), []byte("godbot-relay-account-v1\x00"+server+"\x00"+username), 32768, 8, 1, 64)
	if err != nil {
		return "", nil, err
	}
	defer clear(material)
	return wireEncoding.EncodeToString(material[:32]), ed25519.NewKeyFromSeed(material[32:]), nil
}

func linkMessage(account, device string, link Link) []byte {
	return []byte(strings.Join([]string{"godbot-account-link-v1", account, device, link.DeviceID, link.IdentityKey, link.Kind, link.Role}, "\x00"))
}

// VerifyLink authenticates a directory record or an incoming connection's account proof.
func (s Session) VerifyLink(device string, link Link) bool {
	if !validID(device) || !validID(s.AccountID) {
		return false
	}
	id, err := linkproto.DeviceIDFor(link.IdentityKey)
	if err != nil || id != link.DeviceID {
		return false
	}
	pub, err := wireEncoding.DecodeString(s.AccountKey)
	sig, sigErr := wireEncoding.DecodeString(link.Signature)
	return err == nil && sigErr == nil && len(pub) == ed25519.PublicKeySize &&
		ed25519.Verify(ed25519.PublicKey(pub), linkMessage(s.AccountID, device, link), sig)
}

func newCredentials() (Credentials, error) {
	keys, err := linkproto.GenerateKeyPair()
	if err != nil {
		return Credentials{}, err
	}
	id, err := linkproto.DeviceIDFor(keys.PublicKey)
	if err != nil {
		return Credentials{}, err
	}
	token, err := linkproto.RandomToken(32)
	return Credentials{DeviceIdentity: linkproto.DeviceIdentity{DeviceID: id, PublicKey: keys.PublicKey, PrivateKey: keys.PrivateKey}, AccessToken: token}, err
}

type httpError int

func (e httpError) Error() string {
	switch e {
	case http.StatusUnauthorized:
		return "the username or password is wrong, or the device has been signed out"
	case http.StatusForbidden:
		return "the relay denied account access"
	case http.StatusNotFound:
		return "this relay does not support accounts or the device was removed"
	case http.StatusConflict:
		return "this username or device is already in use"
	case http.StatusTooManyRequests:
		return "too many account requests, try again shortly"
	default:
		return "the relay could not complete the account request"
	}
}

func request(ctx context.Context, server, token, method, path string, body, result any) error {
	u, err := url.Parse(server)
	if err != nil {
		return errors.New("invalid account relay")
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	default:
		return errors.New("invalid account relay")
	}
	u.Path, u.RawPath = "/v1/account/"+path, ""
	var data []byte
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return errors.New("could not encode the account request")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(data))
	if err != nil {
		return errors.New("invalid account request")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("could not reach the account relay")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return httpError(resp.StatusCode)
	}
	if result == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512<<10)).Decode(result); err != nil {
		return errors.New("the relay returned an invalid account response")
	}
	return nil
}

func (m *Manager) Session() Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.session
}

// Login signs and enrolls all local link roles before publishing the session.
func (m *Manager) Login(ctx context.Context, action, server, username, password, name string) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session.Token != "" {
		return Session{}, errors.New("sign out this device before changing accounts")
	}
	if action != "register" && action != "login" {
		return Session{}, errors.New("invalid account action")
	}
	server, err := ServerURL(server)
	if err != nil {
		return Session{}, errors.New("enter a secure wss:// Godbot relay address")
	}
	username = strings.ToLower(strings.TrimSpace(username))
	proof, key, err := derive(server, username, password)
	if err != nil {
		return Session{}, err
	}
	defer clear(key)
	publicKey := wireEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
	credentials := map[string]string{"username": username, "loginProof": proof, "name": name}
	if action == "register" {
		credentials["accountKey"] = publicKey
	}
	var session Session
	if err := request(ctx, server, "", http.MethodPost, action, credentials, &session); err != nil {
		return Session{}, err
	}
	session.Server = server
	if !session.valid() || session.Provider != "" || session.Username != username || session.AccountKey != publicKey {
		return Session{}, errors.New("the relay account key did not match the password")
	}
	session.Links = map[string]Credentials{}
	if err := enroll(ctx, &session, key); err != nil {
		retire(session)
		return Session{}, err
	}
	if err := save(m.dir, fileName, session); err != nil {
		retire(session)
		return Session{}, errors.New("could not save the relay account on this device")
	}
	m.session = session
	return session, nil
}

type binding struct {
	Link
	AccessToken string `json:"accessToken"`
}

func prepareLinks() ([]binding, map[string]Credentials, error) {
	links := make([]binding, 0, 4)
	identities := make(map[string]Credentials, 4)
	for _, kind := range []string{TeamHost, WorkbenchClient, ComputerHost, ComputerClient} {
		credentials, err := newCredentials()
		if err != nil {
			return nil, nil, err
		}
		role := "client"
		if kind == TeamHost || kind == ComputerHost {
			role = "host"
		}
		link := Link{DeviceID: credentials.DeviceID, IdentityKey: credentials.PublicKey, Role: role, Kind: kind}
		identities[kind] = credentials
		links = append(links, binding{Link: link, AccessToken: credentials.AccessToken})
	}
	return links, identities, nil
}

func enroll(ctx context.Context, session *Session, key ed25519.PrivateKey) error {
	links, identities, err := prepareLinks()
	if err != nil {
		return err
	}
	for i, link := range links {
		links[i].Signature = wireEncoding.EncodeToString(ed25519.Sign(key, linkMessage(session.AccountID, session.DeviceID, link.Link)))
	}
	session.Links = identities
	return request(ctx, session.Server, session.Token, http.MethodPost, "devices/links", map[string]any{"links": links}, nil)
}

func retire(session Session) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = session.revoke(ctx, session.DeviceID)
}

// Devices returns only records whose endpoint keys match the local account key.
func (s Session) Devices(ctx context.Context) ([]Device, error) {
	if s.Token == "" {
		return []Device{}, nil
	}
	var response struct {
		Devices []Device `json:"devices"`
	}
	if err := request(ctx, s.Server, s.Token, http.MethodGet, "devices", nil, &response); err != nil {
		return nil, err
	}
	out := make([]Device, 0, len(response.Devices))
	for _, device := range response.Devices {
		if !validID(device.ID) {
			continue
		}
		verified := make([]Link, 0, len(device.Links))
		for _, link := range device.Links {
			if s.VerifyLink(device.ID, link) {
				verified = append(verified, link)
			}
		}
		device.Links = verified
		out = append(out, device)
	}
	return out, nil
}

func (s Session) revoke(ctx context.Context, device string) error {
	if !validID(device) || s.Token == "" {
		return errors.New("choose a device on this account")
	}
	return request(ctx, s.Server, s.Token, http.MethodDelete, "devices/"+device, nil, nil)
}

func (m *Manager) Revoke(ctx context.Context, device string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.session.revoke(ctx, device)
}

func (m *Manager) Rename(ctx context.Context, device, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 128 || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return errors.New("use a device name of 1 to 128 UTF-8 bytes without control characters")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	session := m.session
	if parsed, err := uuid.Parse(device); err != nil || parsed.Version() != 4 || parsed.String() != device || session.Token == "" {
		return errors.New("choose a device on this account")
	}
	err := request(ctx, session.Server, session.Token, http.MethodPatch, "devices/"+device, map[string]string{"name": name}, nil)
	if err == httpError(http.StatusNotFound) || err == httpError(http.StatusMethodNotAllowed) {
		return errors.New("this relay does not support renaming devices or the device was removed")
	}
	return err
}

func (m *Manager) Logout(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	session := m.session
	if session.Token == "" {
		return nil
	}
	err := session.revoke(ctx, session.DeviceID)
	if err != nil && err != httpError(http.StatusUnauthorized) && err != httpError(http.StatusNotFound) {
		return fmt.Errorf("could not sign out this device: %w", err)
	}
	if err := save(m.dir, fileName, Session{}); err != nil {
		return errors.New("could not clear the local relay account")
	}
	m.session = Session{}
	return nil
}

type Target struct {
	Link
	Name string
}

func (s Session) Targets(ctx context.Context, kind string) ([]Target, error) {
	devices, err := s.Devices(ctx)
	if err != nil {
		return nil, err
	}
	targets := []Target{}
	for _, device := range devices {
		if device.ID == s.DeviceID {
			continue
		}
		for _, link := range device.Links {
			if link.Kind == kind && link.Role == "host" {
				targets = append(targets, Target{Link: link, Name: device.Name})
			}
		}
	}
	return targets, nil
}
