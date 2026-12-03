package computer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// DesktopPermission names the only privacy panes the managed application opens.
type DesktopPermission string

const (
	DesktopAccessibility   DesktopPermission = "accessibility"
	DesktopScreenRecording DesktopPermission = "screenRecording"
)

func (p DesktopPermission) valid() bool {
	return p == DesktopAccessibility || p == DesktopScreenRecording
}

//lint:ignore ST1005 displayed directly in the desktop permissions UI
var errDesktopPermissionsUnavailable = errors.New("System permissions are not available here")

type desktopPermissionAccess struct {
	application func() (string, error)
	installed   func() (desktopApplicationSnapshot, error)
	acquire     func() (func(), error)
	verify      func(context.Context, string) error
	run         func(context.Context, string, ...string) ([]byte, error)
	prompt      sync.Mutex
}

func (a *desktopPermissionAccess) holdCompanion() (func(), error) {
	if a.acquire == nil {
		return func() {}, nil
	}
	return a.acquire()
}

func (s *WebService) verifyPermissionApplication(cfg WebBundleConfig) (string, error) {
	snapshot, err := s.readPermissionApplication(cfg)
	return snapshot.path, err
}

type desktopApplicationSnapshot struct {
	path  string
	files map[string][]byte
}

func (s *WebService) readPermissionApplication(cfg WebBundleConfig) (desktopApplicationSnapshot, error) {
	loc, err := s.manager.locate(s.home, false)
	if err != nil {
		return desktopApplicationSnapshot{}, errDesktopPermissionsUnavailable
	}
	plan, err := loc.installed()
	bundle := plan.Bundle
	if err != nil || bundle == nil || bundle.Version != cfg.Version || bundle.BuildID != cfg.BuildID {
		return desktopApplicationSnapshot{}, errDesktopPermissionsUnavailable
	}
	pending, err := loc.pendingDisable(plan)
	if err != nil || pending {
		return desktopApplicationSnapshot{}, errDesktopPermissionsUnavailable
	}
	account, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(s.manager.agents)))
	if err != nil {
		return desktopApplicationSnapshot{}, errDesktopPermissionsUnavailable
	}
	local := filepath.Join(account, ".local")
	root := filepath.Join(local, "share", "godbot-computer")
	desktop := filepath.Join(root, "desktop-current")
	native := filepath.Join(desktop, "native")
	application := filepath.Join(native, desktopAppName)
	if bundle.Launcher != filepath.Join(local, "bin", "godbot-computer") || bundle.Application != application {
		return desktopApplicationSnapshot{}, errDesktopPermissionsUnavailable
	}
	for _, path := range []string{account, local, filepath.Dir(root), root, desktop, native, application,
		filepath.Join(application, "Contents"), filepath.Join(application, "Contents", "MacOS")} {
		if err := checkCompanionDirectory(path); err != nil {
			return desktopApplicationSnapshot{}, errDesktopPermissionsUnavailable
		}
	}
	if version, _ := bundle.installedVersion(); version != cfg.Version {
		return desktopApplicationSnapshot{}, errDesktopPermissionsUnavailable
	}
	var inventory struct {
		Files map[string]string `json:"files"`
	}
	manifest, err := readPrivateFile(filepath.Join(desktop, "manifest.json"))
	if err != nil || desktopSHA(manifest) != bundle.DesktopManifestSHA || json.Unmarshal(manifest, &inventory) != nil {
		return desktopApplicationSnapshot{}, errDesktopPermissionsUnavailable
	}
	files, err := readPreparedDesktopFiles(application, inventory.Files)
	if err != nil {
		return desktopApplicationSnapshot{}, errDesktopPermissionsUnavailable
	}
	return desktopApplicationSnapshot{path: application, files: files}, nil
}

func verifyPermissionSignature(ctx context.Context, application string) error {
	scratch, err := os.MkdirTemp("", "godbot-computer-permission-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	return verifyDesktopInstallSignature(ctx, application, desktopBundleIdentity, desktopBundleSigner, scratch)
}

// DesktopPermissionStatus preflights the signed companion's own TCC state.
func (s *WebService) DesktopPermissionStatus(ctx context.Context) (NativeDesktopPermissions, error) {
	var response struct {
		Console         string `json:"console"`
		ScreenRecording *bool  `json:"screenRecordingAvailable"`
		Accessibility   *bool  `json:"accessibilityAvailable"`
		Reason          string `json:"reason"`
	}
	out, err := s.permissions.execute(ctx, 10*time.Second, "status", "")
	if err != nil {
		return NativeDesktopPermissions{}, err
	}
	if err := json.Unmarshal(out, &response); err != nil || response.ScreenRecording == nil || response.Accessibility == nil {
		return NativeDesktopPermissions{}, errDesktopPermissionsUnavailable
	}
	switch response.Console {
	case "unlocked", "locked", "unavailable":
		return NativeDesktopPermissions{Console: response.Console, Reason: response.Reason,
			ScreenRecording: *response.ScreenRecording, Accessibility: *response.Accessibility}, nil
	default:
		return NativeDesktopPermissions{}, errDesktopPermissionsUnavailable
	}
}

// DesktopRequestPermission presents the signed companion's local consent UI.
func (s *WebService) DesktopRequestPermission(ctx context.Context, permission DesktopPermission) (bool, error) {
	return s.permissions.change(ctx, "request", permission)
}

// DesktopOpenPermissionSettings opens the chosen privacy pane after local consent.
func (s *WebService) DesktopOpenPermissionSettings(ctx context.Context, permission DesktopPermission) (bool, error) {
	return s.permissions.change(ctx, "open-settings", permission)
}

func (a *desktopPermissionAccess) change(ctx context.Context, action string, permission DesktopPermission) (bool, error) {
	if a == nil || !permission.valid() {
		return false, errDesktopPermissionsUnavailable
	}
	if !a.prompt.TryLock() {
		//lint:ignore ST1005 displayed directly in the desktop permissions UI
		return false, errors.New("Confirm or close the pending permission request on the Mac first.")
	}
	defer a.prompt.Unlock()
	out, err := a.execute(ctx, 35*time.Second, action, permission)
	if err != nil {
		return false, err
	}
	var result *bool
	if err := json.Unmarshal(out, &result); err != nil || result == nil {
		return false, errDesktopPermissionsUnavailable
	}
	return *result, nil
}

func (a *desktopPermissionAccess) execute(ctx context.Context, wait time.Duration, action string, permission DesktopPermission) ([]byte, error) {
	if a == nil {
		return nil, errDesktopPermissionsUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, err := a.holdCompanion()
	if err != nil {
		return nil, errDesktopPermissionsUnavailable
	}
	defer release()
	application, err := a.application()
	if err != nil {
		return nil, err
	}
	if err := a.verify(ctx, application); err != nil {
		return nil, errDesktopPermissionsUnavailable
	}
	args := []string{"computer", "graphical-permissions", action}
	if permission != "" {
		args = append(args, string(permission))
	}
	output, err := a.run(ctx, filepath.Join(application, filepath.FromSlash(preparedDesktopBinary)), args...)
	if err != nil {
		return nil, errDesktopPermissionsUnavailable
	}
	return output, nil
}
