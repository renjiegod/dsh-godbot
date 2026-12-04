package computer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"debug/macho"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/renjiegod/godbot/pkg/linkproto"
	"golang.org/x/sys/unix"
)

const (
	preparedDesktopSchema = "godbot.macos-computer-install.v1"
	desktopBundleSchema   = "godbot.macos-computer-bundle.v1"
	desktopBundleIdentity = "io.github.renjiegod.godbot.computerhost"
	desktopCLIIdentity    = "io.github.renjiegod.godbot"
	desktopBundleSigner   = "61fd8daa05b0d145167c413e5d73201ebb94ae5cf073fcf1da909c62cbd8edbe"
	desktopCLISigner      = "2c0146d76f9859b293ca67d8901ed475a887d9b77a1189358269e4749a24fe04"
	preparedDesktopBinary = "Contents/MacOS/godbot"
)

//go:embed desktop-encoder-pins.json
var desktopEncoderPinData []byte

type desktopPinnedFile struct {
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type desktopEncoderPin struct {
	Platform string                       `json:"platform"`
	Build    string                       `json:"build"`
	Files    map[string]desktopPinnedFile `json:"files"`
}

type desktopLaunchFields struct {
	Arguments []string          `json:"ProgramArguments"`
	Env       map[string]string `json:"EnvironmentVariables"`
}

type preparedDesktopManifest struct {
	Schema      string              `json:"schema"`
	Application string              `json:"application"`
	Executable  string              `json:"executable"`
	Encoder     string              `json:"encoder"`
	Launchd     desktopLaunchFields `json:"launchd"`
	Proof       struct {
		Schema         string            `json:"schema"`
		Platform       string            `json:"platform"`
		Version        string            `json:"version"`
		BuildID        string            `json:"buildId"`
		BundleIdentity string            `json:"bundleIdentifier"`
		BundleSigner   string            `json:"graphicalLeafSha256"`
		CLIHash        string            `json:"hostExecutableSha256"`
		UnsignedHash   string            `json:"normalizedBinarySha256"`
		Bundle         map[string]string `json:"bundle"`
		Encoder        desktopEncoderPin
	} `json:"proof"`
}

type verifiedDesktopPayload struct {
	manifest preparedDesktopManifest
	cli      []byte
	app      map[string][]byte
	encoder  map[string][]byte
}

// PreparedDesktopPlan is a preflight report, independent of the installed
// headless service. A successful check never registers or loads an agent.
type PreparedDesktopPlan struct {
	Activation  string              `json:"activation"`
	Home        string              `json:"home"`
	Relay       string              `json:"relay"`
	Name        string              `json:"name,omitempty"`
	Application string              `json:"application"`
	Executable  string              `json:"executable"`
	Encoder     string              `json:"encoder"`
	Launchd     desktopLaunchFields `json:"launchd"`
}

// CheckPreparedDesktop verifies the approved Apple identities and the app's
// exact build against the current CLI. Nothing from the offline receipt, the
// environment or an arbitrary absolute path serves as signing authority here.
func CheckPreparedDesktop(ctx context.Context, opts Options, binary, prepared string) (PreparedDesktopPlan, error) {
	return verifyPreparedDesktop(ctx, opts, binary, prepared, nil)
}

func verifyPreparedDesktop(ctx context.Context, opts Options, binary, prepared string, payload *verifiedDesktopPayload) (PreparedDesktopPlan, error) {
	if runtime.GOOS != "darwin" || os.Getuid() == 0 {
		return PreparedDesktopPlan{}, errors.New("checking a managed desktop host requires a macOS user login")
	}
	var pin desktopEncoderPin
	if err := json.Unmarshal(desktopEncoderPinData, &pin); err != nil {
		return PreparedDesktopPlan{}, err
	}
	target := runtime.GOOS + "-" + runtime.GOARCH
	if pin.Platform != target {
		return PreparedDesktopPlan{}, errors.New("this Mac has no audited managed desktop encoder")
	}
	home := opts.Home
	if home == "" {
		var err error
		home, err = DefaultHome()
		if err != nil {
			return PreparedDesktopPlan{}, err
		}
	}
	home, err := filepath.Abs(home)
	if err != nil {
		return PreparedDesktopPlan{}, err
	}
	relay, err := linkproto.MachineRelayURL(opts.Relay)
	if err != nil {
		return PreparedDesktopPlan{}, err
	}
	if strings.ContainsAny(home+opts.Name, "\x00\r\n") {
		return PreparedDesktopPlan{}, errors.New("invalid Computer Host directory or name")
	}
	root, err := canonicalDesktopDir(prepared)
	if err != nil {
		return PreparedDesktopPlan{}, err
	}
	manifest, plan, err := readPreparedDesktop(root, pin)
	if err != nil {
		return PreparedDesktopPlan{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := validatePreparedDesktop(ctx, manifest, pin, plan, binary, payload); err != nil {
		return PreparedDesktopPlan{}, err
	}
	plan.Home, plan.Relay, plan.Name = home, relay, opts.Name
	return plan, nil
}

func canonicalDesktopDir(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if err := validatePrivateDir(abs); err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(root, "\x00\r\n") {
		return "", errors.New("invalid prepared desktop installation path")
	}
	return root, validatePrivateDir(root)
}

func readPreparedDesktop(root string, pin desktopEncoderPin) (preparedDesktopManifest, PreparedDesktopPlan, error) {
	var manifest preparedDesktopManifest
	invalid := errors.New("invalid prepared Computer Host manifest")
	if err := desktopOnlyEntries(root, "computer-install.json", desktopAppName, "bundled-encoder"); err != nil {
		return manifest, PreparedDesktopPlan{}, err
	}
	raw, err := readPrivateFile(filepath.Join(root, "computer-install.json"))
	if err != nil || json.Unmarshal(raw, &manifest) != nil {
		return manifest, PreparedDesktopPlan{}, invalid
	}
	digest := pin.Files["ffmpeg"].SHA256
	application := filepath.Join(root, desktopAppName)
	encoder := filepath.Join(root, "bundled-encoder", digest, "ffmpeg")
	executable := filepath.Join(application, filepath.FromSlash(preparedDesktopBinary))
	fields := desktopLaunchFields{Arguments: []string{executable, "computer", "graphical"},
		Env: map[string]string{"GODBOT_DESKTOP_FFMPEG": encoder}}
	proof := manifest.Proof
	if manifest.Schema != preparedDesktopSchema || manifest.Application != application ||
		manifest.Executable != executable || manifest.Encoder != encoder || !reflect.DeepEqual(manifest.Launchd, fields) ||
		proof.Schema != desktopBundleSchema || proof.Platform != pin.Platform || proof.BundleIdentity != desktopBundleIdentity ||
		proof.BundleSigner != desktopBundleSigner || !reflect.DeepEqual(proof.Encoder, pin) ||
		!isDesktopSHA(proof.CLIHash) || !isDesktopSHA(proof.UnsignedHash) {
		return manifest, PreparedDesktopPlan{}, invalid
	}
	return manifest, PreparedDesktopPlan{Activation: "unavailable", Application: application,
		Executable: executable, Encoder: encoder, Launchd: fields}, nil
}

func validatePreparedDesktop(ctx context.Context, manifest preparedDesktopManifest, pin desktopEncoderPin, plan PreparedDesktopPlan, binary string, payload *verifiedDesktopPayload) error {
	app, err := readPreparedDesktopFiles(plan.Application, manifest.Proof.Bundle)
	if err != nil {
		return err
	}
	encoderParent := filepath.Dir(plan.Encoder)
	if err := desktopOnlyEntries(filepath.Dir(encoderParent), pin.Files["ffmpeg"].SHA256); err != nil {
		return err
	}
	files := make([]string, 0, len(pin.Files))
	for name := range pin.Files {
		files = append(files, name)
	}
	if err := desktopOnlyEntries(encoderParent, files...); err != nil {
		return err
	}
	encoder := make(map[string][]byte, len(pin.Files))
	for name, policy := range pin.Files {
		data, err := readDesktopInstallFile(filepath.Join(encoderParent, name), policy.Bytes, true, name == "ffmpeg")
		if err != nil || int64(len(data)) != policy.Bytes || desktopSHA(data) != policy.SHA256 {
			return errors.New("the prepared desktop encoder does not match its trusted package")
		}
		encoder[name] = data
	}

	current, err := filepath.EvalSymlinks(binary)
	if err != nil {
		return err
	}
	cli, err := readDesktopInstallFile(current, 128<<20, false, true)
	if err != nil || desktopSHA(cli) != manifest.Proof.CLIHash {
		return errors.New("the prepared desktop app does not belong to the current Godbot CLI")
	}
	scratch, err := os.MkdirTemp("", "godbot-check-desktop-install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	stagedApp := filepath.Join(scratch, desktopAppName)
	stagedCLI := filepath.Join(scratch, "godbot")
	if err := os.WriteFile(stagedCLI, cli, 0700); err != nil {
		return err
	}
	for path, data := range app {
		target := filepath.Join(stagedApp, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		mode := os.FileMode(0600)
		if path == preparedDesktopBinary {
			mode = 0700
		}
		if err := os.WriteFile(target, data, mode); err != nil {
			return err
		}
	}
	if err := verifyDesktopInstallSignature(ctx, stagedCLI, desktopCLIIdentity, desktopCLISigner, scratch); err != nil {
		return err
	}
	if err := verifyDesktopInstallSignature(ctx, stagedApp, desktopBundleIdentity, desktopBundleSigner, scratch); err != nil {
		return err
	}
	spec, err := buildinfo.ReadFile(stagedCLI)
	if err != nil || spec.Path != "github.com/renjiegod/godbot/cmd/godbot" {
		return errors.New("the current signed CLI is not a native Godbot desktop build")
	}
	settings := make(map[string]string, len(spec.Settings))
	for _, s := range spec.Settings {
		settings[s.Key] = s.Value
	}
	tags := strings.FieldsFunc(settings["-tags"], func(r rune) bool { return r == ' ' || r == ',' })
	if settings["GOOS"] != "darwin" || "darwin-"+settings["GOARCH"] != pin.Platform || settings["CGO_ENABLED"] != "1" ||
		!slices.Contains(tags, "godbot_mac_capture_native") || slices.Contains(tags, "godbot_mac_frame_fixture") {
		return errors.New("the current signed CLI is not a native Godbot desktop build")
	}
	stagedBinary := filepath.Join(stagedApp, filepath.FromSlash(preparedDesktopBinary))
	for _, path := range []string{stagedCLI, stagedBinary} {
		if _, err := desktopProbeCommand(ctx, "/usr/bin/codesign", "--remove-signature", "--", path); err != nil {
			return errors.New("could not normalize the verified desktop and CLI executables")
		}
	}
	release, err := readDesktopInstallFile(stagedCLI, 128<<20, true, true)
	if err != nil {
		return err
	}
	graphical, err := readDesktopInstallFile(stagedBinary, 128<<20, true, true)
	if err != nil || !matchesUnsignedDesktopBuild(release, graphical, len(cli), len(app[preparedDesktopBinary]), manifest.Proof.UnsignedHash) {
		return errors.New("the prepared graphical application and CLI are different builds")
	}
	if payload != nil {
		*payload = verifiedDesktopPayload{manifest: manifest, cli: cli, app: app, encoder: encoder}
	}
	return nil
}

func matchesUnsignedDesktopBuild(release, graphical []byte, releaseSigned, graphicalSigned int, digest string) bool {
	if !bytes.Equal(release, graphical) &&
		(!normalizeDesktopLinkeditPadding(release, releaseSigned) ||
			!normalizeDesktopLinkeditPadding(graphical, graphicalSigned) || !bytes.Equal(release, graphical)) {
		return false
	}
	return desktopSHA(release) == digest
}

// codesign can leave the signed __LINKEDIT virtual size after removing the
// signature. Apply the same page normalization as the companion packager.
func normalizeDesktopLinkeditPadding(data []byte, signedLength int) bool {
	const headerSize = 32
	order := binary.LittleEndian
	if len(data) < headerSize || order.Uint32(data) != macho.Magic64 || signedLength <= len(data) {
		return false
	}
	var pageSize uint64
	switch macho.Cpu(order.Uint32(data[4:])) {
	case macho.CpuArm64:
		pageSize = 16 << 10
	case macho.CpuAmd64:
		pageSize = 4 << 10
	default:
		return false
	}
	commandsEnd := headerSize + int(order.Uint32(data[20:]))
	if commandsEnd > len(data) {
		return false
	}
	for offset := headerSize; offset+8 <= commandsEnd; {
		command := macho.LoadCmd(order.Uint32(data[offset:]))
		size := int(order.Uint32(data[offset+4:]))
		if size < 8 || size > commandsEnd-offset {
			return false
		}
		if command == macho.LoadCmdSegment64 && size == 72 && string(data[offset+8:offset+24]) == "__LINKEDIT\x00\x00\x00\x00\x00\x00" {
			fileOffset := order.Uint64(data[offset+40:])
			fileSize := order.Uint64(data[offset+48:])
			if fileOffset < uint64(commandsEnd) || fileOffset > uint64(len(data)) || fileSize != uint64(len(data))-fileOffset {
				return false
			}
			roundToPage := func(size uint64) uint64 { return ((size + pageSize - 1) / pageSize) * pageSize }
			unsignedSize := roundToPage(fileSize)
			signedSize := roundToPage(uint64(signedLength) - fileOffset)
			vmSize := order.Uint64(data[offset+32:])
			if vmSize != unsignedSize && vmSize != signedSize {
				return false
			}
			order.PutUint64(data[offset+32:], unsignedSize)
			return true
		}
		offset += size
	}
	return false
}

func readPreparedDesktopFiles(root string, digests map[string]string) (map[string][]byte, error) {
	const info, resources = "Contents/Info.plist", "Contents/_CodeSignature/CodeResources"
	for _, entry := range []struct {
		dir   string
		names []string
	}{
		{root, []string{"Contents"}},
		{filepath.Join(root, "Contents"), []string{"Info.plist", "MacOS", "_CodeSignature"}},
		{filepath.Join(root, "Contents", "MacOS"), []string{"godbot"}},
		{filepath.Join(root, "Contents", "_CodeSignature"), []string{"CodeResources"}},
	} {
		if err := desktopOnlyEntries(entry.dir, entry.names...); err != nil {
			return nil, err
		}
	}
	if len(digests) != 3 {
		return nil, errors.New("the prepared application manifest does not cover its signed files")
	}
	files := make(map[string][]byte, len(digests))
	for name, limit := range map[string]int64{info: 64 << 10, resources: 1 << 20, preparedDesktopBinary: 128 << 20} {
		data, err := readDesktopInstallFile(filepath.Join(root, filepath.FromSlash(name)), limit, true, name == preparedDesktopBinary)
		if err != nil || desktopSHA(data) != digests[name] {
			return nil, errors.New("the prepared application does not match its manifest")
		}
		files[name] = data
	}
	return files, nil
}

func verifyDesktopInstallSignature(ctx context.Context, path, identity, expected, scratch string) error {
	return verifyDesktopInstallSigners(ctx, path, identity, scratch, desktopProbeCommand, expected)
}

func verifyDesktopInstallSigners(ctx context.Context, path, identity, scratch string,
	run func(context.Context, string, ...string) ([]byte, error), expected string, previous ...string) error {
	prefix := filepath.Join(scratch, identity+".")
	if _, err := run(ctx, "/usr/bin/codesign", "--verify", "--strict", "--all-architectures",
		`-R=identifier "`+identity+`"`, "--", path); err != nil {
		return errors.New("could not verify the approved Apple signature for " + identity)
	}
	if _, err := run(ctx, "/usr/bin/codesign", "--display", "--extract-certificates="+prefix, "--", path); err != nil {
		return errors.New("could not read the signing certificate for " + identity)
	}
	leaf, err := readDesktopInstallFile(prefix+"0", 128<<10, false, false)
	digest := desktopSHA(leaf)
	if err != nil || (digest != expected && !slices.Contains(previous, digest)) {
		return errors.New("the approved Apple signing certificate does not match " + identity)
	}
	return nil
}

func desktopOnlyEntries(path string, names ...string) error {
	if err := validatePrivateDir(path); err != nil {
		return err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	sorted := slices.Clone(names)
	slices.Sort(sorted)
	actual := make([]string, 0, len(entries))
	for _, entry := range entries {
		actual = append(actual, entry.Name())
	}
	if !slices.Equal(actual, sorted) {
		return errors.New("unexpected entries in the prepared desktop installation")
	}
	return nil
}

func readDesktopInstallFile(path string, limit int64, private, executable bool) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	stat, _ := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > limit ||
		info.Mode().Perm()&0022 != 0 || executable && info.Mode().Perm()&0100 == 0 ||
		private && (stat == nil || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("unsafe prepared desktop file")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errors.New("prepared desktop file changed while it was read")
	}
	return data, nil
}

func desktopSHA(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func isDesktopSHA(value string) bool {
	data, err := hex.DecodeString(value)
	return err == nil && len(data) == sha256.Size && value == strings.ToLower(value)
}
