// Package secrets is Godbot's secret store: a vault file encrypted with a master
// key the system keychain holds, compatibility with the JS host's secrets.json
// (plain version 1 and the scrypt + AES-256-GCM version 2 envelope), and the
// $DSH_SECRET_<NAME> placeholders Bots write instead of values.
//
// Values never appear in errors, logs or command lines: keychain tools receive
// them on standard input.
package secrets

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// Keyring stores small string items by service and account.
type Keyring interface {
	Get(service, account string) (string, error)
	Set(service, account, value string) error
	Delete(service, account string) error
}

var (
	// ErrNotFound is returned by Get and Delete for a missing item.
	ErrNotFound = errors.New("keyring item not found")
	// ErrUnavailable means the platform has no usable system keyring.
	ErrUnavailable = errors.New("no system keyring is available")
)

// System returns the platform keyring: the macOS login keychain through
// /usr/bin/security, or the Secret Service through secret-tool on Linux. Where
// neither exists every call fails with ErrUnavailable.
func System() Keyring {
	switch runtime.GOOS {
	case "darwin":
		return MacKeychain{}
	case "linux":
		if _, err := exec.LookPath("secret-tool"); err == nil {
			return SecretService{}
		}
	}
	return unavailable{}
}

type unavailable struct{}

func (unavailable) Get(string, string) (string, error) { return "", ErrUnavailable }
func (unavailable) Set(string, string, string) error   { return ErrUnavailable }
func (unavailable) Delete(string, string) error        { return ErrUnavailable }

// MacKeychain stores generic passwords in the login keychain.
type MacKeychain struct {
	// Command is the security binary (default "security").
	Command string
}

func (k MacKeychain) command() string {
	if k.Command != "" {
		return k.Command
	}
	return "security"
}

// keychainNotFound is security's exit status for a missing item.
const keychainNotFound = 44

func exitCode(err error) int {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return -1
}

// Get reads an item's value from security's standard output.
func (k MacKeychain) Get(service, account string) (string, error) {
	var out bytes.Buffer
	cmd := exec.Command(k.command(), "find-generic-password", "-s", service, "-a", account, "-w")
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if exitCode(err) == keychainNotFound {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("keychain item %s/%s: %v", service, account, err)
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// Set adds or replaces an item. The value goes to security on its standard
// input (-w last, without a value), never on the command line.
func (k MacKeychain) Set(service, account, value string) error {
	cmd := exec.Command(k.command(), "add-generic-password", "-U", "-s", service, "-a", account, "-w")
	cmd.Stdin = strings.NewReader(value + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("keychain item %s/%s: %v (%d bytes of output withheld)", service, account, err, len(out))
	}
	return nil
}

// Delete removes an item.
func (k MacKeychain) Delete(service, account string) error {
	err := exec.Command(k.command(), "delete-generic-password", "-s", service, "-a", account).Run()
	if err != nil && exitCode(err) == keychainNotFound {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("keychain item %s/%s: %v", service, account, err)
	}
	return nil
}

// SecretService stores items through libsecret's secret-tool.
type SecretService struct {
	// Command is the secret-tool binary (default "secret-tool").
	Command string
}

func (s SecretService) command() string {
	if s.Command != "" {
		return s.Command
	}
	return "secret-tool"
}

// Get looks an item up; secret-tool exits 1 with no output for a missing item.
func (s SecretService) Get(service, account string) (string, error) {
	var out bytes.Buffer
	cmd := exec.Command(s.command(), "lookup", "service", service, "account", account)
	cmd.Stdout = &out
	err := cmd.Run()
	if err != nil && out.Len() == 0 && exitCode(err) == 1 {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("secret service item %s/%s: %v", service, account, err)
	}
	return out.String(), nil
}

// Set stores an item with the value on standard input.
func (s SecretService) Set(service, account, value string) error {
	cmd := exec.Command(s.command(), "store", "--label", "Godbot "+service, "service", service, "account", account)
	cmd.Stdin = strings.NewReader(value)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("secret service item %s/%s: %v (%d bytes of output withheld)", service, account, err, len(out))
	}
	return nil
}

// Delete removes an item.
func (s SecretService) Delete(service, account string) error {
	if err := exec.Command(s.command(), "clear", "service", service, "account", account).Run(); err != nil {
		return fmt.Errorf("secret service item %s/%s: %v", service, account, err)
	}
	return nil
}

// MemoryKeyring is an in-process keyring for tests.
type MemoryKeyring struct {
	mu    sync.Mutex
	items map[string]string
}

func memoryKey(service, account string) string { return service + "\x00" + account }

// Get returns an item.
func (m *MemoryKeyring) Get(service, account string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.items[memoryKey(service, account)]
	if !ok {
		return "", ErrNotFound
	}
	return value, nil
}

// Set stores an item.
func (m *MemoryKeyring) Set(service, account, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.items == nil {
		m.items = map[string]string{}
	}
	m.items[memoryKey(service, account)] = value
	return nil
}

// Delete removes an item.
func (m *MemoryKeyring) Delete(service, account string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := memoryKey(service, account)
	if _, ok := m.items[key]; !ok {
		return ErrNotFound
	}
	delete(m.items, key)
	return nil
}

// Len reports how many items are stored.
func (m *MemoryKeyring) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.items)
}
