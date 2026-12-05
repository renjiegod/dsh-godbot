// Package computercontrol serves an authenticated workspace owner's remote
// computer panel. It connects only to a computer paired with this profile.
package computercontrol

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/renjiegod/godbot/internal/relayaccount"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

type identity struct {
	linkproto.DeviceIdentity
	AccessToken string `json:"accessToken"`
}

type machine struct {
	DeviceID        string `json:"hostDeviceId"`
	Key             string `json:"hostKey"`
	Server          string `json:"server"`
	Name            string `json:"name"`
	OS              string `json:"os,omitempty"`
	Account         string `json:"account,omitempty"`
	Desktop         *bool  `json:"desktop,omitempty"`
	Terminal        *bool  `json:"terminal,omitempty"`
	LastSeen        int64  `json:"lastSeen,omitempty"`
	accountToken    string
	accountIdentity relayaccount.Credentials
	online          bool
}

func fromOffer(offer linkproto.PairingOffer) machine {
	return machine{DeviceID: offer.HostDeviceID, Key: offer.HostKey, Server: offer.Server, Name: offer.Name}
}

func fromAccount(session relayaccount.Session, target relayaccount.Target) machine {
	return machine{DeviceID: target.DeviceID, Key: target.IdentityKey, Server: session.Server, Name: target.Name,
		accountToken: session.Token, accountIdentity: session.Links[relayaccount.ComputerClient], online: target.Online}
}

func (m machine) public() map[string]any {
	fingerprint, _ := linkproto.IdentityFingerprint(m.Key)
	out := map[string]any{"id": m.DeviceID, "name": m.Name, "fingerprint": fingerprint, "server": m.Server}
	if m.accountToken != "" {
		out["account"], out["online"] = true, m.online
	}
	if m.LastSeen != 0 {
		out["lastSeen"], out["os"], out["account"] = m.LastSeen, m.OS, m.Account
	}
	if m.Desktop != nil {
		out["desktop"] = *m.Desktop
	}
	if m.Terminal != nil {
		out["terminal"] = *m.Terminal
	}
	return out
}

type saved struct {
	Version  int       `json:"version"`
	Identity identity  `json:"identity"`
	Machines []machine `json:"machines"`
}

func (c *Controller) load() error {
	if c.data != nil {
		return nil
	}
	raw, err := os.ReadFile(c.path)
	var data saved
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, &data); err != nil {
			return errors.New("invalid saved remote computer identity")
		}
		if err := data.valid(); err != nil {
			return err
		}
	case errors.Is(err, os.ErrNotExist):
		keys, err := linkproto.GenerateKeyPair()
		if err != nil {
			return err
		}
		id, err := linkproto.DeviceIDFor(keys.PublicKey)
		if err != nil {
			return err
		}
		token, err := linkproto.RandomToken(32)
		if err != nil {
			return err
		}
		data = saved{Version: 1, Identity: identity{
			DeviceIdentity: linkproto.DeviceIdentity{DeviceID: id, PublicKey: keys.PublicKey, PrivateKey: keys.PrivateKey},
			AccessToken:    token,
		}, Machines: []machine{}}
		if err := c.write(data); err != nil {
			return err
		}
	default:
		return err
	}
	c.data = &data
	return nil
}

func (d saved) valid() error {
	private, err := linkproto.FromBase64URL(d.Identity.PrivateKey)
	if err != nil || d.Version != 1 || d.Machines == nil {
		return errors.New("invalid saved remote computer identity")
	}
	keys, err := linkproto.KeyPairFrom(private)
	id, idErr := linkproto.DeviceIDFor(d.Identity.PublicKey)
	if err != nil || keys.PublicKey != d.Identity.PublicKey || idErr != nil || id != d.Identity.DeviceID || d.Identity.AccessToken == "" {
		return errors.New("invalid saved remote computer identity")
	}
	for _, machine := range d.Machines {
		id, err := linkproto.DeviceIDFor(machine.Key)
		if err != nil || id != machine.DeviceID {
			return errors.New("invalid saved computer identity")
		}
		if _, err := linkproto.ParseMachinePairingURI(linkproto.MachinePairingURI(linkproto.PairingOffer{
			Server: machine.Server, HostDeviceID: machine.DeviceID, HostKey: machine.Key, Code: "validate",
		})); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) write(data saved) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(c.path), ".computer-controller-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(raw)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), c.path)
}
