package computer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/renjiegod/godbot/internal/update"
	"golang.org/x/sys/unix"
)

const companionReleasePrefix = ".godbot-computer-release-"
const companionOwnerFile = "managed-owner.json"

// BundledTerminalInstall names the verified artifacts a terminal service can
// use. Publishing these files does not register or start a LaunchAgent.
type BundledTerminalInstall struct {
	Version, BuildID                    string
	Launcher, Application               string
	Encoder                             string
	CoreManifestSHA, DesktopManifestSHA string
}

// InstallPreparedDesktop publishes the Apple-verified, same-build companion
// and CLI. version and buildID identify the running Go host.
func InstallPreparedDesktop(ctx context.Context, opts Options, binary, prepared, account, version, buildID string) (BundledTerminalInstall, error) {
	return installPreparedDesktop(ctx, opts, binary, prepared, account, version, buildID, companionPublication{})
}

func installPreparedDesktop(ctx context.Context, opts Options, binary, prepared, account, version, buildID string,
	publication companionPublication) (BundledTerminalInstall, error) {
	var payload verifiedDesktopPayload
	if _, err := verifyPreparedDesktop(ctx, opts, binary, prepared, &payload); err != nil {
		return BundledTerminalInstall{}, err
	}
	publication.verifyPrevious = verifyPreviousCompanionSignatures
	return publishBundledTerminalManaged(ctx, account, version, buildID, payload, publication)
}

type companionPublication struct {
	home string
	// Only the service manager can permit replacing an installation. It has
	// already established that the owner has disabled the old service.
	stopped        bool
	lockIdle       func(context.Context) (*os.File, error)
	verifyPrevious func(context.Context, string, BundledTerminalInstall) error
	// rollback is false if activation has an uncertain or running service.
	activate func(bundle BundledTerminalInstall, upgrade bool) (rollback bool, err error)
}

type companionOwner struct {
	Home   string
	Bundle BundledTerminalInstall
}

type companionFile struct {
	data []byte
	mode os.FileMode
}

func bundledTerminalFiles(payload verifiedDesktopPayload) (map[string]companionFile, string, error) {
	proof := payload.manifest.Proof
	encoderDigest := proof.Encoder.Files["ffmpeg"].SHA256
	if !isDesktopSHA(encoderDigest) || !isDesktopSHA(proof.CLIHash) ||
		len(payload.app[preparedDesktopBinary]) == 0 || len(payload.encoder["ffmpeg"]) == 0 ||
		desktopSHA(payload.cli) != proof.CLIHash || desktopSHA(payload.encoder["ffmpeg"]) != encoderDigest {
		return nil, "", errors.New("invalid verified Computer Host artifacts")
	}
	encoderDir := filepath.Join("bundled-encoder", encoderDigest)
	core, err := json.Marshal(map[string]string{"version": proof.Version, "buildId": proof.BuildID, "sha256": proof.CLIHash})
	if err != nil {
		return nil, "", err
	}
	desktop, err := json.Marshal(map[string]any{
		"version": proof.Version, "buildId": proof.BuildID, "files": proof.Bundle,
		"encoder": proof.Encoder, "hostSha256": proof.CLIHash,
	})
	if err != nil {
		return nil, "", err
	}
	files := map[string]companionFile{
		"current/godbot":                {data: payload.cli, mode: 0700},
		"current/manifest.json":         {data: core, mode: 0600},
		"desktop-current/manifest.json": {data: desktop, mode: 0600},
	}
	for name, data := range payload.app {
		if !filepath.IsLocal(name) || filepath.Clean(name) != name || desktopSHA(data) != proof.Bundle[name] {
			return nil, "", errors.New("invalid verified Computer Host application file")
		}
		mode := os.FileMode(0600)
		if name == preparedDesktopBinary {
			mode = 0700
		}
		files[filepath.Join("desktop-current", "native", desktopAppName, name)] = companionFile{data, mode}
	}
	for name, data := range payload.encoder {
		pin := proof.Encoder.Files[name]
		if name == "." || name == ".." || filepath.Base(name) != name || int64(len(data)) != pin.Bytes || desktopSHA(data) != pin.SHA256 {
			return nil, "", errors.New("invalid verified Computer Host encoder file")
		}
		mode := os.FileMode(0600)
		if name == "ffmpeg" {
			mode = 0700
		}
		files[filepath.Join(encoderDir, name)] = companionFile{data, mode}
	}
	return files, filepath.Join(encoderDir, "ffmpeg"), nil
}

func publishBundledTerminal(ctx context.Context, account, version, buildID string, payload verifiedDesktopPayload) (BundledTerminalInstall, error) {
	return publishBundledTerminalManaged(ctx, account, version, buildID, payload, companionPublication{})
}

func publishBundledTerminalManaged(ctx context.Context, account, version, buildID string, payload verifiedDesktopPayload,
	publication companionPublication) (BundledTerminalInstall, error) {
	if err := ctx.Err(); err != nil {
		return BundledTerminalInstall{}, err
	}
	proof := payload.manifest.Proof
	if version == "" || update.CleanVersion(version) != version || proof.Version != version ||
		buildID == "" || proof.BuildID != buildID {
		return BundledTerminalInstall{}, errors.New("the Computer Host companion is for a different Godbot build")
	}
	files, encoder, err := bundledTerminalFiles(payload)
	if err != nil {
		return BundledTerminalInstall{}, err
	}
	if !filepath.IsAbs(account) || strings.ContainsAny(account, "\x00\r\n") {
		return BundledTerminalInstall{}, errors.New("invalid Computer Host installation account")
	}
	account, err = filepath.EvalSymlinks(account)
	if err != nil {
		return BundledTerminalInstall{}, err
	}
	local := filepath.Join(account, ".local")
	share, bin := filepath.Join(local, "share"), filepath.Join(local, "bin")
	if err := checkCompanionDirectory(account); err != nil {
		return BundledTerminalInstall{}, err
	}
	for _, dir := range []string{local, share, bin} {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return BundledTerminalInstall{}, err
		}
		if err := checkCompanionDirectory(dir); err != nil {
			return BundledTerminalInstall{}, err
		}
	}
	lock, err := lockCompanionPublication(share)
	if err != nil {
		return BundledTerminalInstall{}, err
	}
	defer lock.Close()
	if err := ctx.Err(); err != nil {
		return BundledTerminalInstall{}, err
	}

	root := filepath.Join(share, "godbot-computer")
	published := BundledTerminalInstall{Version: version, BuildID: proof.BuildID,
		Launcher:           filepath.Join(bin, "godbot-computer"),
		Application:        filepath.Join(root, "desktop-current", "native", desktopAppName),
		Encoder:            filepath.Join(root, encoder),
		CoreManifestSHA:    desktopSHA(files["current/manifest.json"].data),
		DesktopManifestSHA: desktopSHA(files["desktop-current/manifest.json"].data)}
	terminal := filepath.Join(root, "current", "godbot")
	upgrading := false
	if _, err := os.Lstat(root); err == nil {
		if err := validatePrivateDir(root); err != nil {
			return BundledTerminalInstall{}, err
		}
		owner, raw, err := readCompanionOwner(root)
		if err != nil {
			return BundledTerminalInstall{}, err
		}
		if raw != nil && publication.home != "" && owner.Home != publication.home {
			return BundledTerminalInstall{}, errors.New("another Computer Host home owns this companion installation")
		}
		if raw != nil {
			files[companionOwnerFile] = companionFile{data: raw, mode: 0600}
		}
		if err := verifyPublishedCompanion(root, files); err == nil && (raw == nil || owner.Bundle == published) {
			if _, err := prepareCompanionLauncher(published.Launcher, terminal); err != nil {
				return BundledTerminalInstall{}, err
			}
			if publication.activate != nil {
				_, err := publication.activate(published, false)
				return published, err
			}
			return published, nil
		}
		if !publication.stopped || publication.lockIdle == nil || raw == nil || !update.Newer(published.Version, owner.Bundle.Version) {
			return BundledTerminalInstall{}, errors.New("the installed Computer Host differs from this bundle; disable its managed service before upgrading")
		}
		link, err := os.Readlink(published.Launcher)
		if err != nil || link != terminal {
			return BundledTerminalInstall{}, errors.New("the existing Computer Host launcher is not managed by this installer")
		}
		if err := verifyPreviousCompanion(root, published, owner.Bundle, raw); err != nil {
			return BundledTerminalInstall{}, err
		}
		if publication.verifyPrevious != nil {
			if err := publication.verifyPrevious(ctx, terminal, owner.Bundle); err != nil {
				return BundledTerminalInstall{}, err
			}
		}
		upgrading = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return BundledTerminalInstall{}, errors.New("the existing Computer Host installation is not managed by this installer")
	}
	if publication.home != "" {
		owner, err := json.Marshal(companionOwner{Home: publication.home, Bundle: published})
		if err != nil {
			return BundledTerminalInstall{}, err
		}
		files[companionOwnerFile] = companionFile{data: owner, mode: 0600}
	}

	stage, err := os.MkdirTemp(share, companionReleasePrefix)
	if err != nil {
		return BundledTerminalInstall{}, err
	}
	active := false
	defer func() {
		if !active {
			_ = os.RemoveAll(stage)
		}
	}()
	for name, file := range files {
		target := filepath.Join(stage, name)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return BundledTerminalInstall{}, err
		}
		if err := os.WriteFile(target, file.data, file.mode); err != nil {
			return BundledTerminalInstall{}, err
		}
	}
	if err := verifyPublishedCompanion(stage, files); err != nil {
		return BundledTerminalInstall{}, err
	}
	if err := ctx.Err(); err != nil {
		return BundledTerminalInstall{}, err
	}
	var idle *os.File
	if upgrading {
		idle, err = publication.lockIdle(ctx)
		if err != nil {
			return BundledTerminalInstall{}, err
		}
		defer func() {
			if idle != nil {
				_ = idle.Close()
			}
		}()
	}
	created, err := prepareCompanionLauncher(published.Launcher, terminal)
	if err != nil {
		return BundledTerminalInstall{}, err
	}
	// An exchange leaves the previous complete tree at stage while the new
	// definition is activated. An exclusive rename handles the first install.
	publish := publishCompanionDirectory
	if upgrading {
		publish = exchangeCompanionDirectories
	}
	if err := publish(stage, root); err != nil {
		if created {
			_ = os.Remove(published.Launcher)
		}
		return BundledTerminalInstall{}, err
	}
	active = !upgrading
	if idle != nil {
		// Launchd starts the replacement by acquiring this same host lock.
		_ = idle.Close()
		idle = nil
	}
	if publication.activate != nil {
		rollback, err := publication.activate(published, upgrading)
		if err != nil {
			if upgrading && rollback {
				var restore error
				recovery, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				idle, restore = publication.lockIdle(recovery)
				stop()
				if restore == nil {
					restore = exchangeCompanionDirectories(stage, root)
				}
				if restore != nil {
					active = true // retain the previous tree for recovery
					return BundledTerminalInstall{}, errors.Join(err, restore)
				}
			} else if upgrading {
				active = true // state uncertain; keep the previous tree
			}
			return BundledTerminalInstall{}, err
		}
	}
	return published, nil
}

func readCompanionOwner(root string) (companionOwner, []byte, error) {
	var owner companionOwner
	raw, err := readPrivateFile(filepath.Join(root, companionOwnerFile))
	if errors.Is(err, os.ErrNotExist) {
		return owner, nil, nil
	}
	if err != nil || json.Unmarshal(raw, &owner) != nil || !filepath.IsAbs(owner.Home) ||
		update.CleanVersion(owner.Bundle.Version) != owner.Bundle.Version || owner.Bundle.Version == "" || owner.Bundle.BuildID == "" {
		return owner, nil, errors.New("could not verify the owner of the Computer Host installation")
	}
	return owner, raw, nil
}

// previousDesktopCLISigner is only valid for the installed tree whose owner,
// launcher and manifests have already been verified by the upgrade path.
const previousDesktopCLISigner = "fe81dec71a948462dfc7576753a15d886646ed6ca331d9d429f1b2c3a7f06836"

func verifyPreviousCompanionSignatures(ctx context.Context, cli string, previous BundledTerminalInstall) error {
	scratch, err := os.MkdirTemp("", "godbot-computer-previous-signatures-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	if err := verifyDesktopInstallSigners(ctx, cli, desktopCLIIdentity, scratch, desktopProbeCommand,
		desktopCLISigner, previousDesktopCLISigner); err != nil {
		return err
	}
	return verifyDesktopInstallSignature(ctx, previous.Application, desktopBundleIdentity, desktopBundleSigner, scratch)
}

func verifyPreviousCompanion(root string, current, previous BundledTerminalInstall, owner []byte) error {
	const cliPath, corePath, desktopPath = "current/godbot", "current/manifest.json", "desktop-current/manifest.json"
	invalid := errors.New("could not verify the previous managed Computer Host")
	if previous.Launcher != current.Launcher || previous.Application != current.Application {
		return invalid
	}
	for _, dir := range []string{"current", "desktop-current", "desktop-current/native", "bundled-encoder"} {
		if err := validatePrivateDir(filepath.Join(root, dir)); err != nil {
			return invalid
		}
	}
	if version, _ := previous.installedVersion(); version != previous.Version {
		return invalid
	}
	core, err := readPrivateFile(filepath.Join(root, corePath))
	var terminal struct{ SHA256 string }
	if err != nil || desktopSHA(core) != previous.CoreManifestSHA ||
		json.Unmarshal(core, &terminal) != nil || !isDesktopSHA(terminal.SHA256) {
		return invalid
	}
	desktop, err := readPrivateFile(filepath.Join(root, desktopPath))
	var graphical struct {
		Files      map[string]string
		Encoder    desktopEncoderPin
		HostSHA256 string
	}
	if err != nil || desktopSHA(desktop) != previous.DesktopManifestSHA ||
		json.Unmarshal(desktop, &graphical) != nil || graphical.HostSHA256 != terminal.SHA256 {
		return invalid
	}
	files := map[string]companionFile{
		corePath:           {data: core, mode: 0600},
		desktopPath:        {data: desktop, mode: 0600},
		companionOwnerFile: {data: owner, mode: 0600},
	}
	executable, err := readDesktopInstallFile(filepath.Join(root, cliPath), 128<<20, true, true)
	if err != nil || desktopSHA(executable) != terminal.SHA256 {
		return invalid
	}
	files[cliPath] = companionFile{data: executable, mode: 0700}
	app, err := readPreparedDesktopFiles(previous.Application, graphical.Files)
	if err != nil {
		return invalid
	}
	for name, data := range app {
		path := filepath.Join("desktop-current", "native", desktopAppName, name)
		mode := os.FileMode(0600)
		if name == preparedDesktopBinary {
			mode = 0700
		}
		files[path] = companionFile{data: data, mode: mode}
	}
	digest := graphical.Encoder.Files["ffmpeg"].SHA256
	encoderDir := filepath.Join("bundled-encoder", digest)
	if !isDesktopSHA(digest) || previous.Encoder != filepath.Join(root, encoderDir, "ffmpeg") ||
		validatePrivateDir(filepath.Join(root, encoderDir)) != nil {
		return invalid
	}
	for name, pin := range graphical.Encoder.Files {
		if name == "." || name == ".." || filepath.Base(name) != name || !isDesktopSHA(pin.SHA256) ||
			pin.Bytes < 1 || pin.Bytes > 128<<20 {
			return invalid
		}
		path := filepath.Join(encoderDir, name)
		data, err := readDesktopInstallFile(filepath.Join(root, path), pin.Bytes, true, name == "ffmpeg")
		if err != nil || int64(len(data)) != pin.Bytes || desktopSHA(data) != pin.SHA256 {
			return invalid
		}
		mode := os.FileMode(0600)
		if name == "ffmpeg" {
			mode = 0700
		}
		files[path] = companionFile{data: data, mode: mode}
	}
	return verifyPublishedCompanion(root, files)
}

func (bundle BundledTerminalInstall) installedVersion() (version, warning string) {
	local := filepath.Dir(filepath.Dir(bundle.Launcher))
	root := filepath.Join(local, "share", "godbot-computer")
	const invalid = "The installed Computer Host manifests could not be verified."
	for name, want := range map[string]string{"current": bundle.CoreManifestSHA, "desktop-current": bundle.DesktopManifestSHA} {
		raw, err := readPrivateFile(filepath.Join(root, name, "manifest.json"))
		var actual struct{ Version, BuildID string }
		if err != nil || desktopSHA(raw) != want || json.Unmarshal(raw, &actual) != nil ||
			actual.Version != bundle.Version || actual.BuildID != bundle.BuildID {
			return "", invalid
		}
	}
	return bundle.Version, ""
}

func checkCompanionDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, _ := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || stat == nil || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0022 != 0 {
		return errors.New("unsafe Computer Host installation directory")
	}
	return nil
}

func lockCompanionPublication(share string) (*os.File, error) {
	return lockCompanion(share, unix.O_CREAT|unix.O_RDWR, unix.LOCK_EX)
}

func lockCompanion(share string, flags, mode int) (*os.File, error) {
	path := filepath.Join(share, ".godbot-computer-install.lock")
	fd, err := unix.Open(path, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil {
		stat, _ := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || stat == nil || int(stat.Uid) != os.Getuid() || info.Mode().Perm() != 0600 {
			err = errors.New("unsafe Computer Host installation lock")
		} else {
			err = unix.Flock(fd, mode|unix.LOCK_NB)
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func verifyPublishedCompanion(root string, files map[string]companionFile) error {
	directories := map[string]bool{".": true}
	for name := range files {
		for dir := filepath.Dir(name); dir != "."; dir = filepath.Dir(dir) {
			directories[dir] = true
		}
	}
	mismatch := errors.New("installed Computer Host files differ from the verified companion")
	seen := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if entry.IsDir() && directories[name] {
			return validatePrivateDir(path)
		}
		file, ok := files[name]
		if !ok {
			return mismatch
		}
		data, err := readDesktopInstallFile(path, int64(len(file.data)), true, file.mode == 0700)
		if err != nil || !bytes.Equal(data, file.data) {
			return mismatch
		}
		seen++
		return nil
	})
	if err != nil {
		return err
	}
	if seen != len(files) {
		return mismatch
	}
	return nil
}

func prepareCompanionLauncher(launcher, terminal string) (bool, error) {
	if err := os.Symlink(terminal, launcher); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrExist) {
		return false, err
	}
	saved, err := os.Readlink(launcher)
	if err != nil || saved != terminal {
		return false, errors.New("the existing Computer Host launcher is not managed by this installer")
	}
	return false, nil
}
