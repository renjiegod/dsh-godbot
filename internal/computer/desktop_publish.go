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

	"github.com/renjiegod/godbot/internal/update"
	"golang.org/x/sys/unix"
)

const companionReleasePrefix = ".godbot-computer-release-"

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
	var payload verifiedDesktopPayload
	if _, err := verifyPreparedDesktop(ctx, opts, binary, prepared, &payload); err != nil {
		return BundledTerminalInstall{}, err
	}
	return publishBundledTerminal(ctx, account, version, buildID, payload)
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
	if _, err := os.Lstat(root); err == nil {
		if err := verifyPublishedCompanion(root, files); err != nil {
			return BundledTerminalInstall{}, err
		}
		_, err := prepareCompanionLauncher(published.Launcher, terminal)
		return published, err
	} else if !errors.Is(err, os.ErrNotExist) {
		return BundledTerminalInstall{}, errors.New("the existing Computer Host installation is not managed by this installer")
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
	created, err := prepareCompanionLauncher(published.Launcher, terminal)
	if err != nil {
		return BundledTerminalInstall{}, err
	}
	// The launcher remains dangling until this exclusive rename publishes both
	// manifests, the signed executables and the encoder at once.
	if err := publishCompanionDirectory(stage, root); err != nil {
		if created {
			_ = os.Remove(published.Launcher)
		}
		return BundledTerminalInstall{}, err
	}
	active = true
	return published, nil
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
	path := filepath.Join(share, ".godbot-computer-install.lock")
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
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
			err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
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
