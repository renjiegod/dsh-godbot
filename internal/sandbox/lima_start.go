package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

const limaStartDiskBytes = 12 << 30
const limaUbuntuTemplate = "template:_images/ubuntu-24.04"
const limaUbuntuTemplateSHA = "a28e4971c1de9bfa8d266fadf4959ceee5c3207c7014d1d3b61516ec7682ce4e"
const limaUbuntuArm64SHA = "sha256:50e24e1fb79e89116e939d90aa7738f7af48c442fa1bc2510131e0b39c50348e"

var ubuntuCloudImage = regexp.MustCompile(`^https://cloud-images\.ubuntu\.com/(minimal/)?releases/noble/release(-[0-9]{8})?/ubuntu-24\.04-(server|minimal)-cloudimg-[a-z0-9]+\.img$`)
var imageDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// Only the frozen Godbot macOS recipe is admitted. KnownFields also excludes
// knobs that could attach disks, add networks, copy files or run guest hooks.
type limaStartConfig struct {
	Base   []string `yaml:"base"`
	Images []struct {
		Location, Arch, Digest, Variant string
	}
	VMType    string `yaml:"vmType"`
	MountType string `yaml:"mountType"`
	CPUs      int
	Memory    string
	Disk      string
	Mounts    []struct {
		Location   string
		MountPoint string `yaml:"mountPoint"`
		Writable   *bool
	}
	Containerd struct{ System, User *bool }
	SSH        struct {
		LoadDotSSHPubKeys *bool `yaml:"loadDotSSHPubKeys"`
		ForwardAgent      *bool `yaml:"forwardAgent"`
		ForwardX11        *bool `yaml:"forwardX11"`
	}
	NetworkOpts struct {
		HostLoopback *bool `yaml:"hostLoopback"`
	} `yaml:"networkOpts"`
	PropagateProxyEnv *bool `yaml:"propagateProxyEnv"`
	PortForwards      []struct {
		GuestIP           string `yaml:"guestIP"`
		GuestIPMustBeZero *bool  `yaml:"guestIPMustBeZero"`
		Proto             string
		Ignore            bool
	} `yaml:"portForwards"`
	Provision []struct{ Mode, Script string }
}

type limaStartFiles struct {
	disk       os.FileInfo
	workspace  os.FileInfo
	config     [32]byte
	identifier [32]byte
}

func (files limaStartFiles) same(other limaStartFiles) bool {
	return os.SameFile(files.disk, other.disk) && os.SameFile(files.workspace, other.workspace) &&
		files.config == other.config && files.identifier == other.identifier
}

func ownedLimaFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !ownerControlled(info, false) || info.Size() < 1 || info.Size() > limit {
		return nil, errors.New("an owner-controlled Lima file could not be verified")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) || !ownerControlled(current, false) {
		return nil, errors.New("a Lima file changed while it was opened")
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > limit {
		return nil, errors.New("a Lima file could not be read")
	}
	return raw, nil
}

func (config limaStartConfig) matches(workspace Workspace, archiveDir, kind string) bool {
	explicitlyOff := func(flags ...*bool) bool {
		for _, flag := range flags {
			if flag == nil || *flag {
				return false
			}
		}
		return true
	}
	if config.VMType != "vz" || config.MountType != "virtiofs" || config.CPUs != 2 ||
		config.Memory != "2GiB" || config.Disk != "12GiB" || len(config.Mounts) != 1 ||
		len(config.PortForwards) != 1 || !explicitlyOff(config.Containerd.System, config.Containerd.User, config.SSH.LoadDotSSHPubKeys,
		config.SSH.ForwardAgent, config.SSH.ForwardX11, config.NetworkOpts.HostLoopback, config.PropagateProxyEnv) {
		return false
	}
	mount := config.Mounts[0]
	forward := config.PortForwards[0]
	if mount.Location != workspace.HostPath || mount.MountPoint != workspace.GuestPath ||
		mount.Writable == nil || workspace.ReadOnly == nil || *mount.Writable == *workspace.ReadOnly ||
		forward.GuestIP != "0.0.0.0" || forward.Proto != "any" || !forward.Ignore || !explicitlyOff(forward.GuestIPMustBeZero) {
		return false
	}
	if len(config.Base) == 0 && len(config.Images) == 0 {
		return false
	}
	if len(config.Base) > 0 {
		if len(config.Base) != 1 || config.Base[0] != limaUbuntuTemplate {
			return false
		}
		template, err := ownedLimaFile(filepath.Join(archiveDir, "share", "lima", "templates", "_images", "ubuntu-24.04.yaml"), 64<<10)
		if err != nil {
			return false
		}
		hash := sha256.Sum256(template)
		if hex.EncodeToString(hash[:]) != limaUbuntuTemplateSHA {
			return false
		}
	}
	for _, image := range config.Images {
		if ubuntuCloudImage.MatchString(image.Location) && (image.Digest == "" || imageDigest.MatchString(image.Digest)) {
			continue
		}
		if !canonicalPath(image.Location) || image.Arch != "aarch64" || image.Digest != limaUbuntuArm64SHA {
			return false
		}
	}
	if len(config.Provision) == 0 {
		return true
	}
	if len(config.Provision) != 1 || config.Provision[0].Mode != "system" {
		return false
	}
	// The provider-specific dependency bootstrap in the frozen macOS template.
	script := "#!/bin/bash\nset -euo pipefail\nexport DEBIAN_FRONTEND=noninteractive\n" +
		"apt-get -o Acquire::Languages=none -o Acquire::Retries=2 update -qq\n" +
		"apt-get -o Acquire::Retries=2 install -qy --no-install-recommends curl dbus-user-session bubblewrap"
	if kind == "antigravity" {
		script += " gnome-keyring libsecret-tools"
	}
	return config.Provision[0].Script == script+"\n"
}

func checkLimaStartFiles(home, binary string, account Account) (limaStartFiles, error) {
	var files limaStartFiles
	global := filepath.Join(home, "_config")
	if !ownedLimaPath(global, true) {
		return files, errors.New("the Lima runtime configuration directory could not be verified")
	}
	for _, name := range []string{"default.yaml", "override.yaml"} {
		if _, err := os.Lstat(filepath.Join(global, name)); !errors.Is(err, os.ErrNotExist) {
			return files, errors.New("global Lima overrides are outside the managed start scope")
		}
	}
	instance := filepath.Join(home, account.ID)
	if !ownedLimaPath(instance, true) {
		return files, errors.New("the Lima instance directory could not be verified")
	}
	disk, err := os.Lstat(filepath.Join(instance, "disk"))
	if err != nil || !disk.Mode().IsRegular() || !ownerControlled(disk, false) || disk.Size() != limaStartDiskBytes {
		return files, errors.New("the existing Lima disk could not be verified")
	}
	if stat, ok := disk.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
		return files, errors.New("the existing Lima disk must not be shared through a host link")
	}
	version, err := ownedLimaFile(filepath.Join(instance, "lima-version"), 30)
	if err != nil || strings.TrimSpace(string(version)) != "v"+limaVersion {
		return files, errors.New("the existing Lima disk was provisioned by another runtime version")
	}
	identifier, err := ownedLimaFile(filepath.Join(instance, "vz-identifier"), 4096)
	if err != nil {
		return files, errors.New("the existing virtual machine identifier could not be verified")
	}
	raw, err := ownedLimaFile(filepath.Join(instance, "lima.yaml"), 256<<10)
	if err != nil {
		return files, errors.New("the effective Lima instance configuration could not be verified")
	}
	var kind string
	for provider := range account.Programs {
		kind = provider
	}
	var config limaStartConfig
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	var extra any
	if decoder.Decode(&config) != nil || !errors.Is(decoder.Decode(&extra), io.EOF) ||
		!config.matches(account.Workspaces[0], filepath.Dir(filepath.Dir(binary)), kind) {
		return files, errors.New("the Lima instance configuration differs from the registered workspace or approved host settings")
	}
	workspace, err := os.Lstat(account.Workspaces[0].HostPath)
	if err != nil || !workspace.IsDir() {
		return files, errors.New("the registered project directory could not be verified")
	}
	return limaStartFiles{disk, workspace, sha256.Sum256(raw), sha256.Sum256(identifier)}, nil
}

const limaStartGuestProbe = `import json, os, pathlib, subprocess, sys
uid, machine, path, source, program, read_only = sys.argv[1:]
root = pathlib.Path(path)
if str(os.getuid()) != uid or pathlib.Path('/etc/machine-id').read_text().strip() != machine:
    sys.exit(1)
if root.resolve() != root or not root.is_dir() or not pathlib.Path('/run/user/' + uid + '/bus').is_socket():
    sys.exit(1)
if not pathlib.Path(program).is_file() or not os.access(program, os.X_OK):
    sys.exit(1)
mounts = json.loads(subprocess.check_output(['/usr/bin/findmnt', '-J', '--list', '-t', 'virtiofs,9p',
                         '-o', 'TARGET,SOURCE,FSTYPE,OPTIONS'], timeout=10))['filesystems']
if len(mounts) != 1:
    sys.exit(1)
mount = mounts[0]
if (mount['target'], mount['source'], mount['fstype']) != (path, source, 'virtiofs'):
    sys.exit(1)
if ('ro' in mount['options'].split(',')) != (read_only == 'true'):
    sys.exit(1)
print('ready')
`

func (p limaProbe) performStart(ctx context.Context, op *limaLifecycle, binary string, environment []string) error {
	before, err := checkLimaStartFiles(op.home, binary, op.account)
	if err != nil {
		return err
	}
	id := op.account.ID
	state := p.status(ctx, binary, id, "vz", environment)
	if state != "Stopped" && (state != "Running" || !op.startRetry) {
		return errors.New("only a stopped, registered Lima instance can be started")
	}
	if err := op.update(ctx, "intent"); err != nil {
		return err
	}
	if state == "Stopped" {
		start, cancel := context.WithTimeout(ctx, 120*time.Second)
		_, err = p.run(start, binary, []string{"--tty=false", "start", "--timeout=100s", id}, environment)
		cancel()
		if err != nil || p.status(ctx, binary, id, "vz", environment) != "Running" {
			return errors.New("could not verify the Lima instance started")
		}
	}
	after, err := checkLimaStartFiles(op.home, binary, op.account)
	if err != nil || !before.same(after) {
		return errors.New("the Lima disk, configuration, virtual machine or project changed during startup")
	}
	if err := p.verifyStartGuest(ctx, op.home, binary, op.account, environment); err != nil {
		return err
	}
	if p.status(ctx, binary, id, "vz", environment) != "Running" {
		return errors.New("the verified Lima instance is no longer running")
	}
	return nil
}

func (p limaProbe) verifyStartGuest(ctx context.Context, home, binary string, account Account, environment []string) error {
	var program string
	for _, path := range account.Programs {
		program = path
	}
	workspace := account.Workspaces[0]
	if !ownedLimaPath(filepath.Join(home, account.ID, "ssh.config"), false) {
		return errors.New("the registered Lima guest connection is unavailable")
	}
	verify, cancel := context.WithTimeout(ctx, 20*time.Second)
	raw, err := p.run(verify, binary, []string{"--tty=false", "shell", "--start=false", "--preserve-env=false", "--workdir=/",
		"--", account.ID, "/usr/bin/python3", "-I", "-c", limaStartGuestProbe, strconv.Itoa(account.UID), account.MachineID,
		workspace.GuestPath, workspace.Source, program, strconv.FormatBool(*workspace.ReadOnly)}, environment)
	cancel()
	if err != nil || !bytes.Equal(bytes.TrimSpace(raw), []byte("ready")) {
		return errors.New("could not verify the registered guest identity, program and exclusive project mount")
	}
	return nil
}
