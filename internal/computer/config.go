package computer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/renjiegod/godbot/internal/link"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

// Host files share the legacy host's format so the relay, keys and grants survive.
type config struct {
	doc      map[string]json.RawMessage
	identity linkproto.DeviceIdentity
	devices  []link.PairedDevice
	grants   map[string][]string
	history  []audit
	name     string
	relay    string
	token    string
}

type audit struct {
	Time     int64  `json:"time"`
	DeviceID string `json:"deviceId"`
	Mode     string `json:"mode"`
	Event    string `json:"event"`
}

func privateDir(name string) error {
	if err := os.MkdirAll(name, 0700); err != nil {
		return err
	}
	return validatePrivateDir(name)
}

func validatePrivateDir(name string) error {
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || !info.IsDir() || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0077 != 0 {
		return errors.New("the computer host needs a private directory owned by this user")
	}
	return nil
}

func socketPath(directory string) (string, error) {
	socket := filepath.Join(directory, "control.sock")
	if len(socket) < 96 {
		return socket, nil
	}
	parent := "/tmp/godbot-machine-" + strconv.Itoa(os.Getuid())
	if err := privateDir(parent); err != nil {
		return "", err
	}
	id := sha256.Sum256([]byte(directory))
	return filepath.Join(parent, hex.EncodeToString(id[:12])+".sock"), nil
}

func readPrivateFile(path string) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0077 != 0 || info.Size() > 1<<20 {
		return nil, errors.New("unsafe computer host file")
	}
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return nil, errors.New("could not read computer host file")
	}
	return data, nil
}

func readIdentity(directory string) (map[string]json.RawMessage, error) {
	data, err := readPrivateFile(filepath.Join(directory, "identity.json"))
	if err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil || doc == nil {
		return nil, errors.New("invalid computer host identity")
	}
	return doc, nil
}

func load(directory, relay, name string) (config, error) {
	doc, err := readIdentity(directory)
	c := config{doc: doc, devices: []link.PairedDevice{}, grants: map[string][]string{}, history: []audit{}}
	if errors.Is(err, os.ErrNotExist) {
		c.doc = map[string]json.RawMessage{}
		pair, err := linkproto.GenerateKeyPair()
		if err != nil {
			return config{}, err
		}
		id, _ := linkproto.DeviceIDFor(pair.PublicKey)
		c.identity = linkproto.DeviceIdentity{DeviceID: id, PublicKey: pair.PublicKey, PrivateKey: pair.PrivateKey}
		c.token, err = linkproto.RandomToken(32)
		if err != nil {
			return config{}, err
		}
		c.name, _ = os.Hostname()
	} else {
		if err != nil {
			return config{}, err
		}
		var version int
		for field, value := range map[string]any{
			"version": &version, "identity": &c.identity, "token": &c.token, "devices": &c.devices,
			"grants": &c.grants, "audit": &c.history, "name": &c.name, "relay": &c.relay,
		} {
			if json.Unmarshal(doc[field], value) != nil {
				return config{}, errors.New("invalid computer host identity")
			}
		}
		private, _ := linkproto.FromBase64URL(c.identity.PrivateKey)
		key, keyErr := linkproto.KeyPairFrom(private)
		id, idErr := linkproto.DeviceIDFor(c.identity.PublicKey)
		if version != 1 || idErr != nil || keyErr != nil || key.PublicKey != c.identity.PublicKey ||
			id != c.identity.DeviceID || c.token == "" || c.grants == nil {
			return config{}, errors.New("invalid computer host identity")
		}
		for _, peer := range c.devices {
			id, err := linkproto.DeviceIDFor(peer.IdentityKey)
			if err != nil || peer.DeviceID != id {
				return config{}, errors.New("invalid computer controller identity")
			}
		}
	}
	if relay != "" {
		c.relay = relay
	}
	if c.relay == "" {
		return config{}, errors.New("specify --relay for the first start")
	}
	c.relay, err = linkproto.MachineRelayURL(c.relay)
	if err != nil {
		return config{}, err
	}
	if name != "" {
		c.name = name
	}
	if c.name == "" {
		c.name = "Godbot"
	}
	units := 0
	for i, r := range c.name {
		units++
		if r > 0xffff {
			units++
		}
		if units > 64 {
			c.name = c.name[:i]
			break
		}
	}
	return c, nil
}

func (c *config) save(directory string) error {
	for field, value := range map[string]any{
		"version": 1, "identity": c.identity, "token": c.token, "devices": c.devices,
		"grants": c.grants, "audit": c.history, "name": c.name, "relay": c.relay,
	} {
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		c.doc[field] = data
	}
	bytes, err := json.Marshal(c.doc)
	if err != nil {
		return err
	}
	dst, err := os.CreateTemp(directory, ".identity-*")
	if err != nil {
		return err
	}
	defer os.Remove(dst.Name())
	if _, err = dst.Write(append(bytes, '\n')); err == nil {
		err = dst.Sync()
	}
	if err = errors.Join(err, dst.Close()); err != nil {
		return err
	}
	return os.Rename(dst.Name(), filepath.Join(directory, "identity.json"))
}
