package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const limaVersion = "2.3.0"

var legacyLimaTool = regexp.MustCompile(`^lima-[0-9.]+/bin/limactl$`)
var limaPath = []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin", "/opt/homebrew/bin", "/usr/local/bin", "/usr/local/sbin"}

type LimaReadiness struct {
	Issue string
	VMs   map[string]LimaVM
}

type LimaVM struct {
	State          string
	RuntimeState   string
	Issue          string
	ControlKnown   bool
	StoppedByUser  bool
	Active         int
	UpdatedAt      int64
	StopAvailable  bool
	StartAvailable bool
	startRecovery  bool
}

type limaProbe struct {
	platform, arch string
	uid            int
	find           func(string) string
	kvm            func() bool
	run            func(context.Context, string, []string, []string) ([]byte, error)
}

// InspectLima reads the host prerequisites and existing Godbot-managed instances.
// It uses a fixed read-only command. A manifest's launchers are never invoked.
func InspectLima(ctx context.Context, userHome string, accounts []Account) LimaReadiness {
	registry, _ := Registry()
	return hostLimaProbe().inspect(ctx, userHome, registry, accounts)
}

func hostLimaProbe() limaProbe {
	return limaProbe{runtime.GOOS, runtime.GOARCH, os.Getuid(), findLimaTool, canUseKVM, runLimaProbe}
}

func limaHomeEnvironment(userHome string) (string, []string, error) {
	canonical, err := filepath.EvalSymlinks(userHome)
	if err != nil || !canonicalPath(canonical) {
		return "", nil, errors.New("the Lima home is unavailable")
	}
	home := filepath.Join(canonical, ".godbot-lima")
	return home, []string{"HOME=" + canonical, "LIMA_HOME=" + home, "PATH=" + strings.Join(limaPath, ":"), "LANG=C.UTF-8"}, nil
}

func bundledLima(home string) string {
	tools := filepath.Join(home, "_tools")
	version := filepath.Join(tools, "lima-"+limaVersion)
	bundled := filepath.Join(version, "bin", "limactl")
	if ownedLimaPath(home, true) && ownedLimaPath(tools, true) && ownedLimaPath(version, true) &&
		ownedLimaPath(filepath.Dir(bundled), true) && ownedLimaPath(bundled, false) && trustedCommand([]string{bundled}) {
		return bundled
	}
	return ""
}

func findLimaTool(name string) string {
	for _, directory := range limaPath {
		binary := filepath.Join(directory, name)
		if trustedCommand([]string{binary}) {
			return binary
		}
	}
	return ""
}

func canUseKVM() bool {
	_, err := os.Stat("/dev/kvm")
	return errors.Is(err, os.ErrNotExist) || err == nil && unix.Access("/dev/kvm", unix.R_OK|unix.W_OK) == nil
}

func runLimaProbe(ctx context.Context, binary string, args, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = "/", env, time.Second
	out := &limitedOutput{max: 256 << 10}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (p limaProbe) prerequisites(ctx context.Context, env []string) string {
	if p.arch != "amd64" && p.arch != "arm64" {
		return "unsupported"
	}
	switch p.platform {
	case "darwin":
		version, err := p.run(ctx, "/usr/bin/sw_vers", []string{"-productVersion"}, env)
		major, _, _ := strings.Cut(strings.TrimSpace(string(version)), ".")
		number, _ := strconv.Atoi(major)
		if err != nil || number < 14 {
			return "unsupported"
		}
		supported, err := p.run(ctx, "/usr/sbin/sysctl", []string{"-n", "kern.hv_support"}, env)
		if err != nil || strings.TrimSpace(string(supported)) != "1" {
			return "mac-vz"
		}
	case "linux":
		if p.uid == 0 {
			return "linux-root"
		}
		target := "x86_64"
		if p.arch == "arm64" {
			target = "aarch64"
		}
		for _, name := range []string{"qemu-system-" + target, "qemu-img", "ssh", "ssh-keygen", "curl", "tar"} {
			if p.find(name) == "" {
				return "linux-tools"
			}
		}
		if !p.kvm() {
			return "linux-kvm"
		}
	default:
		return "unsupported"
	}
	return ""
}

func (p limaProbe) inspect(ctx context.Context, userHome, registry string, accounts []Account) LimaReadiness {
	result := LimaReadiness{VMs: make(map[string]LimaVM)}
	home, env, err := limaHomeEnvironment(userHome)
	if err != nil {
		result.Issue = "lima-home"
		return result
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	result.Issue = p.prerequisites(ctx, env)
	if result.Issue != "" {
		return result
	}
	binary := p.find("limactl")
	bundled := bundledLima(home)
	if bundled != "" {
		binary = bundled
	}
	if binary == "" {
		result.Issue = "lima-missing"
		return result
	}
	result.Issue = "lima-lifecycle-unavailable"
	ids := []string{}
	registered := map[string]Account{}
	expectedVM, filesystem := "vz", "virtiofs"
	if p.platform == "linux" {
		expectedVM, filesystem = "qemu", "9p"
	}
	for _, account := range accounts {
		if !Reserved(account.ID) {
			continue
		}
		if !registeredLimaAccount(home, account) {
			result.VMs[account.ID] = LimaVM{State: "unknown", Issue: "lima-registration"}
			continue
		}
		registered[account.ID] = account
		if account.Workspaces[0].Filesystem != filesystem {
			result.VMs[account.ID] = LimaVM{State: "failed", Issue: "lima-backend"}
			continue
		}
		instance := filepath.Join(home, account.ID)
		if _, err := os.Lstat(instance); errors.Is(err, os.ErrNotExist) {
			result.VMs[account.ID] = LimaVM{State: "missing"}
			continue
		}
		if !ownedLimaPath(instance, true) {
			result.VMs[account.ID] = LimaVM{State: "unknown", Issue: "lima-registration"}
			continue
		}
		ids = append(ids, account.ID)
		result.VMs[account.ID] = LimaVM{State: "unknown"}
	}
	if len(ids) > 0 {
		slices.Sort(ids)
		raw, err := p.run(ctx, binary, append([]string{"--tty=false", "list", "--json"}, ids...), env)
		if err == nil {
			err = applyLimaStatus(result.VMs, ids, raw, expectedVM)
		}
		if err != nil {
			result.Issue = "lima-status"
		}
	}
	control, err := readLimaControl(ctx, home, registry, registered)
	if err != nil {
		result.Issue = "lima-control"
	}
	for id, durable := range control {
		view := result.VMs[id]
		view.ControlKnown, view.Active = durable.ControlKnown, durable.Active
		view.StoppedByUser, view.UpdatedAt = durable.StoppedByUser, durable.UpdatedAt
		if view.Issue == "" {
			if durable.State != "" {
				view.State = durable.State
			}
			view.Issue = durable.Issue
		}
		account := registered[id]
		if view.ControlKnown && view.RuntimeState == "Running" && view.Active == 0 &&
			(view.State == "running" || view.Issue == "stop") && bundled != "" && account.Start[2] == bundled {
			instance := filepath.Join(home, id)
			view.StopAvailable = ownedLimaPath(filepath.Join(instance, "lima.yaml"), false) &&
				ownedLimaPath(filepath.Join(instance, "ssh.config"), false)
		}
		stopped := view.RuntimeState == "Stopped" && (view.State == "stopped" || view.Issue == "start" || view.Issue == "stop" || durable.startRecovery)
		resumable := view.RuntimeState == "Running" && durable.startRecovery
		if view.ControlKnown && view.Active == 0 && (stopped || resumable) && p.platform == "darwin" && p.arch == "arm64" &&
			bundled != "" && account.Start[2] == bundled {
			_, err := checkLimaStartFiles(home, bundled, account)
			view.StartAvailable = err == nil
		}
		result.VMs[id] = view
	}
	return result
}

func ownedLimaPath(path string, directory bool) bool {
	info, err := os.Lstat(path)
	return err == nil && ownerControlled(info, false) && (directory && info.IsDir() || !directory && info.Mode().IsRegular())
}

// The prior controller's exact registration shape determines which VM to observe.
func registeredLimaAccount(home string, account Account) bool {
	if len(account.Start) != 7 || len(account.Workspaces) != 1 || len(account.Programs) != 1 {
		return false
	}
	id := account.ID
	dir := filepath.Join(home, "_godbot", id)
	tools := filepath.Join(home, "_tools")
	tail, err := filepath.Rel(tools, account.Start[2])
	if err != nil || !legacyLimaTool.MatchString(filepath.ToSlash(tail)) {
		return false
	}
	expected := []string{"/usr/bin/env", "LIMA_HOME=" + home, account.Start[2], "--tty=false", "start", "--timeout=100s", id}
	expectedSSH := []string{"/bin/bash", filepath.Join(dir, "ssh.sh"), filepath.Join(home, id, "ssh.config"), "lima-" + id}
	return slices.Equal(expected, account.Start) && slices.Equal(expectedSSH, account.SSH) &&
		ownedLimaPath(home, true) && ownedLimaPath(filepath.Dir(dir), true) && ownedLimaPath(dir, true) &&
		ownedLimaPath(filepath.Join(dir, "config.yaml"), false) && ownedLimaPath(filepath.Join(dir, "ssh.sh"), false)
}

func applyLimaStatus(views map[string]LimaVM, ids []string, raw []byte, expectedVM string) error {
	observed := make(map[string]LimaVM, len(ids))
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for {
		var row struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			VMType string `json:"vmType"`
		}
		if err := decoder.Decode(&row); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if _, ok := slices.BinarySearch(ids, row.Name); !ok {
			continue
		}
		if _, duplicate := observed[row.Name]; duplicate {
			return errors.New("duplicate Lima instance")
		}
		status := LimaVM{State: "unknown"}
		switch {
		case row.VMType != "" && row.VMType != expectedVM:
			status = LimaVM{State: "failed", Issue: "lima-backend"}
		case row.Status == "Broken":
			status = LimaVM{State: "failed", RuntimeState: "Broken"}
		case row.VMType == "":
			status.Issue = "lima-status"
		case row.Status == "Running":
			status = LimaVM{State: "running", RuntimeState: "Running"}
		case row.Status == "Stopped":
			status = LimaVM{State: "stopped", RuntimeState: "Stopped"}
		}
		observed[row.Name] = status
	}
	for id, state := range observed {
		views[id] = state
	}
	return nil
}
