package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
)

// Vault keeps secret values the import finds (credential refs, plaintext team
// secrets). The database stores only the item name. Implementations must never
// log or return a value in an error.
type Vault interface {
	Put(item, value string) error
	Has(item string) (bool, error)
}

// FileVault is an isolated vault for tests and dry runs: one owner-only JSON file.
type FileVault struct {
	Path string
	mu   sync.Mutex
}

func (v *FileVault) load() (map[string]string, error) {
	items := map[string]string{}
	data, err := os.ReadFile(v.Path)
	if errors.Is(err, os.ErrNotExist) {
		return items, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, errors.New("vault file is not a JSON object")
	}
	return items, nil
}

// Put stores value under item.
func (v *FileVault) Put(item, value string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	items, err := v.load()
	if err != nil {
		return err
	}
	items[item] = value
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(v.Path), 0o700); err != nil {
		return err
	}
	tmp := v.Path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, v.Path)
}

// Has reports whether item is stored.
func (v *FileVault) Has(item string) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	items, err := v.load()
	if err != nil {
		return false, err
	}
	_, ok := items[item]
	return ok, nil
}

// Items lists the stored item names (never their values).
func (v *FileVault) Items() ([]string, error) {
	items, err := v.load()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(items))
	for name := range items {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// KeychainVault stores items in the macOS login keychain as generic passwords of
// one service. The value goes to `security` on its standard input, not argv, so it
// never shows in a process listing.
type KeychainVault struct {
	Service string // e.g. "godbot-credentials"
}

// Put stores (or replaces) value under item.
func (v KeychainVault) Put(item, value string) error {
	// -U updates an existing item; `-w` last with no value reads the password from stdin.
	cmd := exec.Command("security", "add-generic-password", "-U", "-s", v.Service, "-a", item, "-w")
	cmd.Stdin = newSecretReader(value)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("keychain item %s: %v (%d bytes of output withheld)", item, err, len(out))
	}
	return nil
}

// Has reports whether item exists, without reading its value.
func (v KeychainVault) Has(item string) (bool, error) {
	err := exec.Command("security", "find-generic-password", "-s", v.Service, "-a", item).Run()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 44 {
		return false, nil
	}
	return false, fmt.Errorf("keychain lookup %s: %v", item, err)
}

type secretReader struct{ data []byte }

func newSecretReader(value string) *secretReader {
	// security reads the password twice when it asks interactively; one line is enough with -w.
	return &secretReader{data: []byte(value + "\n")}
}

func (r *secretReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}
