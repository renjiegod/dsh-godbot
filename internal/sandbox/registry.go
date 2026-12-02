// Package sandbox reads owner-controlled account manifests and pins the guest
// identity and workspace a local Agent is allowed to use.
package sandbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const registryEnv = "GODBOT_SANDBOX_ACCOUNTS_DIR"

var idPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var machinePattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
var sourcePattern = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)
var routePattern = regexp.MustCompile(`^local-sandbox-(antigravity|claude|codex)-([a-z][a-z0-9-]{0,62})(?:_w_([a-f0-9]{16}))?$`)

var routes = map[string]string{"antigravity": "local-antigravity", "claude": "local-claude-code", "codex": "local-codex-cli"}

var managedID = regexp.MustCompile(`^gb-[a-f0-9]{12}$`)

// Reserved identifies instance IDs that require the managed VM lifecycle lease.
func Reserved(id string) bool { return managedID.MatchString(id) }

func BaseRoute(kind string) string { return routes[kind] }
func Route(kind, id string) string { return "local-sandbox-" + kind + "-" + id }

func RouteInfo(route string) (kind, id, workspaceTag string) {
	parts := routePattern.FindStringSubmatch(route)
	if parts == nil {
		return "", "", ""
	}
	return parts[1], parts[2], parts[3]
}

type Workspace struct {
	HostPath   string `json:"hostPath"`
	GuestPath  string `json:"guestPath"`
	ReadOnly   *bool  `json:"readOnly"`
	Filesystem string `json:"filesystem"`
	Source     string `json:"source"`
}

type Account struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	MachineID  string            `json:"machineId"`
	UID        int               `json:"uid"`
	Programs   map[string]string `json:"programs"`
	SSH        []string          `json:"ssh"`
	Start      []string          `json:"start"`
	Workspaces []Workspace       `json:"workspaces"`
}

type Binding struct {
	ID       string `json:"bindingId"`
	HostCwd  string `json:"hostCwd"`
	GuestCwd string `json:"guestCwd"`
}

func (b Binding) Tag() string { return digest(b.ID, b.HostCwd, b.GuestCwd)[:16] }

type Selection struct {
	Binding
	Workspace Workspace
}

func Registry() (string, error) {
	if dir := os.Getenv(registryEnv); dir != "" {
		if !canonicalPath(dir) {
			return "", errors.New("sandbox registry must be an absolute path")
		}
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local/share/dsh-godbot/sandbox-accounts"), nil
}

func canonicalPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsAny(path, "\x00\r\n")
}

func ownerControlled(info os.FileInfo, rootOK bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == uint32(os.Getuid()) || rootOK && stat.Uid == 0) && info.Mode().Perm()&0o022 == 0
}

func openRegistry() (*os.Root, error) {
	dir, err := Registry()
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !ownerControlled(info, false) {
		return nil, errors.New("sandbox registry must be an owner-controlled directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		root.Close()
		return nil, errors.New("sandbox registry changed while opening")
	}
	return root, nil
}

func Read(id string) (Account, error) {
	root, err := openRegistry()
	if err != nil {
		return Account{}, err
	}
	defer root.Close()
	return read(root, id)
}

func List() ([]Account, error) {
	root, err := openRegistry()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	rows := make([]Account, 0, len(entries))
	for _, entry := range entries {
		if id, ok := strings.CutSuffix(entry.Name(), ".json"); ok {
			account, err := read(root, id)
			if err != nil {
				return nil, err
			}
			rows = append(rows, account)
		}
	}
	return rows, nil
}

func read(root *os.Root, id string) (Account, error) {
	if !idPattern.MatchString(id) {
		return Account{}, errors.New("invalid sandbox account identifier")
	}
	name := id + ".json"
	info, err := root.Lstat(name)
	if err != nil {
		return Account{}, err
	}
	if !info.Mode().IsRegular() || !ownerControlled(info, false) || info.Size() > 128<<10 {
		return Account{}, errors.New("sandbox manifest must be an owner-controlled regular file")
	}
	f, err := root.Open(name)
	if err != nil {
		return Account{}, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) || !ownerControlled(actual, false) {
		return Account{}, errors.New("sandbox manifest changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 128<<10+1))
	if err != nil || len(raw) > 128<<10 {
		return Account{}, errors.New("could not read sandbox manifest")
	}
	var account Account
	if json.Unmarshal(raw, &account) != nil || account.ID != id || strings.TrimSpace(account.Name) == "" ||
		!machinePattern.MatchString(account.MachineID) || account.UID < 1 ||
		len(account.Workspaces) == 0 || len(account.Programs) == 0 {
		return Account{}, errors.New("invalid sandbox account manifest")
	}
	for kind, path := range account.Programs {
		if BaseRoute(kind) == "" || !canonicalPath(path) {
			return Account{}, errors.New("invalid sandbox provider executable")
		}
	}
	hosts, guests := map[string]bool{}, map[string]bool{}
	for _, workspace := range account.Workspaces {
		if !canonicalPath(workspace.HostPath) || !canonicalPath(workspace.GuestPath) || workspace.HostPath == "/" ||
			workspace.GuestPath == "/" || workspace.ReadOnly == nil || !sourcePattern.MatchString(workspace.Source) ||
			(workspace.Filesystem != "virtiofs" && workspace.Filesystem != "9p") ||
			hosts[workspace.HostPath] || guests[workspace.GuestPath] {
			return Account{}, errors.New("invalid or ambiguous sandbox workspace")
		}
		hosts[workspace.HostPath], guests[workspace.GuestPath] = true, true
	}
	if !trustedCommand(account.SSH) || !trustedCommand(account.Start) {
		return Account{}, errors.New("sandbox launcher must be an owner-controlled executable")
	}
	return account, nil
}

func trustedCommand(args []string) bool {
	if len(args) == 0 || !canonicalPath(args[0]) {
		return false
	}
	for _, arg := range args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return false
		}
	}
	info, err := os.Stat(args[0])
	return err == nil && info.Mode().IsRegular() && ownerControlled(info, true) && info.Mode().Perm()&0o111 != 0
}

func (a Account) ProviderBinding(kind string) string {
	if a.Programs[kind] == "" {
		return ""
	}
	return digest(kind, a.ID, a.MachineID, a.UID, a.SSH, a.Programs[kind])
}

func (a Account) Select(kind, path string) (Selection, error) {
	if a.Programs[kind] == "" || !canonicalPath(path) {
		return Selection{}, errors.New("invalid sandbox provider or workspace")
	}
	cwd, err := filepath.EvalSymlinks(path)
	if err != nil {
		return Selection{}, errors.New("sandbox workspace directory is unavailable")
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return Selection{}, errors.New("sandbox workspace directory is unavailable")
	}
	var best Workspace
	for _, ws := range a.Workspaces {
		if cwd != ws.HostPath && !strings.HasPrefix(cwd, ws.HostPath+string(filepath.Separator)) {
			continue
		}
		if path, err := filepath.EvalSymlinks(ws.HostPath); err == nil && path == ws.HostPath && len(path) > len(best.HostPath) {
			best = ws
		}
	}
	if best.HostPath == "" {
		return Selection{}, errors.New("workspace is outside the registered sandbox mounts")
	}
	rel, _ := filepath.Rel(best.HostPath, cwd)
	return Selection{
		Binding: Binding{
			ID: digest(a.ID, kind, a.SSH, a.MachineID, a.UID, a.Programs[kind],
				best.HostPath, best.GuestPath, best.Filesystem, best.Source, best.ReadOnly),
			HostCwd: cwd, GuestCwd: filepath.Join(best.GuestPath, rel),
		},
		Workspace: best,
	}, nil
}

func digest(parts ...any) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(parts)
	hash := sha256.Sum256(bytes.TrimSuffix(buffer.Bytes(), []byte("\n")))
	return hex.EncodeToString(hash[:])
}
