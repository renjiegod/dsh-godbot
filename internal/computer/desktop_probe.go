package computer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// The desktop archive and its publisher signature were fixed in
// computer-host/bundled-artifacts.js. The hash covers the signed app and all
// resources. A local archive is accepted only when its bytes match that pin.
const (
	desktopProbeVersion = "0.1.2"
	desktopArchiveBytes = 3526592
	desktopArchiveSHA   = "6cdd993cd4302963476780fd4b6e430b72ddef03f95a2470cff34b336c53adc0"
	desktopArchiveRoot  = "godbot-computer-desktop-" + desktopProbeVersion + "-darwin-arm64/native/"
	desktopAppName      = "Godbot Computer Host.app"
)

// DesktopPermissions describes the native helper in the current session.
type DesktopPermissions struct {
	HelperVersion   string `json:"helperVersion"`
	ScreenRecording bool   `json:"screenRecordingAvailable"`
	Accessibility   bool   `json:"accessibilityAvailable"`
	Reason          string `json:"reason"`
}

// ProbeDesktopPermissions runs the published helper's local permission check.
// It starts no capture, encoder, relay, or login service.
func ProbeDesktopPermissions(ctx context.Context, archive string) (DesktopPermissions, error) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return DesktopPermissions{}, errors.New("the pinned desktop helper requires an Apple silicon Mac")
	}
	data, err := readDesktopArchive(archive)
	if err != nil {
		return DesktopPermissions{}, err
	}
	stage, err := os.MkdirTemp("", "godbot-desktop-probe-")
	if err != nil {
		return DesktopPermissions{}, err
	}
	defer os.RemoveAll(stage)
	app, err := stageDesktopApp(data, stage)
	if err != nil {
		return DesktopPermissions{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := desktopProbeCommand(ctx, "/usr/bin/codesign", "--verify", "--strict",
		"--all-architectures", `-R=identifier "io.github.renjiegod.godbot.computerhost"`, "--", app); err != nil {
		return DesktopPermissions{}, fmt.Errorf("could not verify the signed desktop helper: %w", err)
	}
	raw, err := desktopProbeCommand(ctx, filepath.Join(app, "Contents", "MacOS", "godbot-screen"), "permission-probe")
	if err != nil {
		return DesktopPermissions{}, fmt.Errorf("desktop permission probe failed: %w", err)
	}
	return decodeDesktopPermissions(raw)
}

func desktopProbeCommand(ctx context.Context, binary string, args ...string) ([]byte, error) {
	// The helper receives no Godbot keys, session settings or dynamic-library overrides.
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL=C"}
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return data, err
}

func readDesktopArchive(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != desktopArchiveBytes {
		return nil, errors.New("expected the pinned Godbot desktop archive")
	}
	data, err := io.ReadAll(io.LimitReader(f, desktopArchiveBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) != desktopArchiveBytes || fmt.Sprintf("%x", sha256.Sum256(data)) != desktopArchiveSHA {
		return nil, errors.New("the Godbot desktop archive checksum did not match the publisher pin")
	}
	return data, nil
}

func stageDesktopApp(data []byte, stage string) (string, error) {
	zip, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	defer zip.Close()
	archive := tar.NewReader(zip)
	const prefix = desktopArchiveRoot + desktopAppName + "/"
	for {
		entry, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if !strings.HasPrefix(entry.Name, prefix) || entry.Typeflag == tar.TypeDir {
			continue
		}
		name := filepath.FromSlash(strings.TrimPrefix(entry.Name, desktopArchiveRoot))
		if entry.Typeflag != tar.TypeReg || !filepath.IsLocal(name) || filepath.Clean(name) != name {
			return "", errors.New("unexpected entry in the native desktop app")
		}
		path := filepath.Join(stage, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return "", err
		}
		mode := os.FileMode(0600)
		if entry.Mode&0111 != 0 {
			mode = 0700
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return "", err
		}
		_, err = io.Copy(file, archive)
		if err := errors.Join(err, file.Close()); err != nil {
			return "", err
		}
	}
	return filepath.Join(stage, desktopAppName), nil
}

func decodeDesktopPermissions(raw []byte) (DesktopPermissions, error) {
	var result struct {
		Available, Control *bool
		Reason             *string
	}
	if len(raw) > 64<<10 || json.Unmarshal(raw, &result) != nil || result.Available == nil ||
		result.Control == nil || result.Reason == nil {
		return DesktopPermissions{}, errors.New("invalid desktop permission probe response")
	}
	// The helper also returns display metadata. Keep that local to the helper.
	return DesktopPermissions{desktopProbeVersion, *result.Available, *result.Control, *result.Reason}, nil
}
