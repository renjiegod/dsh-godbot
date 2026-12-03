// Package cluster connects explicitly enrolled workers to a team's work board.
package cluster

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/renjiegod/godbot/pkg/linkproto"
)

type identity struct {
	linkproto.DeviceIdentity
	Token string `json:"accessToken"`
}

func newIdentity() (identity, error) {
	keys, err := linkproto.GenerateKeyPair()
	if err != nil {
		return identity{}, err
	}
	id, err := linkproto.DeviceIDFor(keys.PublicKey)
	if err != nil {
		return identity{}, err
	}
	token, err := linkproto.RandomToken(32)
	return identity{linkproto.DeviceIdentity{DeviceID: id, PublicKey: keys.PublicKey, PrivateKey: keys.PrivateKey}, token}, err
}

func (id identity) validate() error {
	priv, err := linkproto.FromBase64URL(id.PrivateKey)
	if err == nil {
		keys, err := linkproto.KeyPairFrom(priv)
		actual, idErr := linkproto.DeviceIDFor(id.PublicKey)
		if err == nil && idErr == nil && actual == id.DeviceID && keys.PublicKey == id.PublicKey && id.Token != "" {
			return nil
		}
	}
	return errors.New("invalid saved cluster identity")
}

// A reported success must survive a process restart, including its directory entry.
func saveJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".cluster-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func loadJSON(path string, dest any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dest)
}
