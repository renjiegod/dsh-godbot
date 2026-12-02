package computer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/renjiegod/godbot/pkg/linkproto"
	"golang.org/x/sys/unix"
)

// ServiceStatus reports the installed definition and its owner-requested intent.
type ServiceStatus struct {
	Installed        bool
	PendingDisable   bool
	Relay            string
	BundledVersion   string
	InstalledVersion string
	BundleError      string
}

// WebBundleConfig is supplied by the local Godbot process at startup.
type WebBundleConfig struct {
	Prepared, Version, BuildID string
}

// WebService uses the CLI's launch manager for one configured terminal host.
type WebService struct {
	manager     launchComputerManager
	home, bin   string
	env         []string
	prepare     prepareBundledService
	permissions *desktopPermissionAccess
}

func NewWebService(home, binary string, env []string) (*WebService, error) {
	manager, err := defaultComputerManager()
	if err != nil {
		return nil, err
	}
	return &WebService{manager: manager, home: home, bin: binary, env: env}, nil
}

// NewBundledWebService adds a fixed, local prepared package to the owner flow.
func NewBundledWebService(home, binary string, env []string, cfg WebBundleConfig) (*WebService, error) {
	s, err := NewWebService(home, binary, env)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(cfg.Prepared) || strings.ContainsAny(cfg.Prepared, "\x00\r\n") {
		return nil, errors.New("the prepared Computer Host directory must be an absolute local path")
	}
	s.manager.bundled = true
	account := filepath.Dir(filepath.Dir(s.manager.agents))
	s.prepare = func(ctx context.Context, opts Options, publication companionPublication) (BundledTerminalInstall, error) {
		return installPreparedDesktop(ctx, opts, binary, cfg.Prepared, account, cfg.Version, cfg.BuildID, publication)
	}
	s.permissions = &desktopPermissionAccess{
		application: func() (string, error) { return s.verifyPermissionApplication(cfg) },
		installed:   func() (desktopApplicationSnapshot, error) { return s.readPermissionApplication(cfg) },
		acquire: func() (func(), error) {
			return holdInstalledCompanion(filepath.Join(account, ".local", "share"))
		},
		verify: verifyPermissionSignature,
		run:    desktopProbeCommand,
	}
	return s, nil
}

func holdInstalledCompanion(share string) (func(), error) {
	// A graphical operation uses the existing publication lock read-only.
	f, err := lockCompanion(share, unix.O_RDONLY, unix.LOCK_SH)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, ErrBotWindowObservationBusy
	}
	if err != nil {
		return nil, errDesktopPermissionsUnavailable
	}
	return func() { _ = f.Close() }, nil
}

func (loc serviceLocation) pendingDisablePath() string {
	return filepath.Join(loc.home, "launch-agent-disable.json")
}

func (loc serviceLocation) pendingDisable(plan computerServicePlan) (bool, error) {
	raw, err := readPrivateFile(loc.pendingDisablePath())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	var digest string
	if err != nil || json.Unmarshal(raw, &digest) != nil {
		return false, errors.New("could not verify the pending Computer Host stop")
	}
	// A stale intent can never apply to a different installed definition.
	return plan.Version == 1 && digest == plan.SHA256, nil
}

func (s *WebService) Status() (ServiceStatus, error) {
	loc, err := s.manager.locate(s.home, false)
	if errors.Is(err, os.ErrNotExist) {
		return ServiceStatus{}, nil
	}
	if err != nil {
		return ServiceStatus{}, err
	}
	plan, err := loc.installed()
	if err != nil {
		return ServiceStatus{}, err
	}
	state := ServiceStatus{Installed: plan.Version == 1, Relay: plan.Relay}
	if state.Installed {
		if plan.Bundle != nil {
			state.BundledVersion = plan.Bundle.Version
			state.InstalledVersion, state.BundleError = plan.Bundle.installedVersion()
		}
		state.PendingDisable, err = loc.pendingDisable(plan)
		return state, err
	}
	doc, err := readIdentity(loc.home)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if json.Unmarshal(doc["relay"], &state.Relay) != nil {
		return ServiceStatus{}, errors.New("the computer's saved relay is invalid")
	}
	state.Relay, err = linkproto.MachineRelayURL(state.Relay)
	return state, err
}

// Enable is invoked only by explicit owner submission. Status reads and startup
// reconciliation never install or start a service.
func (s *WebService) Enable(ctx context.Context, relay string) error {
	relay = strings.TrimSpace(relay)
	if relay == "" || len(relay) > 2048 {
		return errors.New("invalid Computer Host relay")
	}
	return s.manager.installWithBundle(ctx, Options{Home: s.home, Relay: relay}, s.bin, s.env, s.prepare)
}

// Disable requests a stop and persists the intent when sessions are active.
func (s *WebService) Disable(ctx context.Context) error {
	return s.disable(ctx, false)
}

func (s *WebService) CancelDisable() error {
	state, err := s.Status()
	if err != nil || !state.PendingDisable {
		return err
	}
	loc, lock, err := s.manager.lock(s.home, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	plan, err := loc.installed()
	if err != nil {
		return err
	}
	if pending, err := loc.pendingDisable(plan); err != nil || !pending {
		return err
	}
	return removeServiceFile(loc.pendingDisablePath())
}

// Run completes existing pending requests after Web starts or a session ends.
func (s *WebService) Run(ctx context.Context, warn func(error)) {
	timer := time.NewTicker(2 * time.Second)
	defer timer.Stop()
	lastWarning := ""
	for {
		err := s.disable(ctx, true)
		if err == nil {
			lastWarning = ""
		} else if warn != nil && ctx.Err() == nil && err.Error() != lastWarning {
			lastWarning = err.Error()
			warn(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

func (s *WebService) disable(ctx context.Context, existingOnly bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state, err := s.Status()
	if err != nil || existingOnly && !state.PendingDisable {
		return err
	}
	const unmanaged = "this Computer Host is not installed as a managed service"
	if !state.Installed {
		return errors.New(unmanaged)
	}
	loc, lock, err := s.manager.lock(s.home, false)
	if err != nil {
		return err
	}
	defer lock.Close()
	plan, err := loc.installed()
	if err != nil {
		return err
	}
	pending, err := loc.pendingDisable(plan)
	if err != nil || existingOnly && !pending {
		return err
	}
	if plan.Version != 1 {
		return errors.New(unmanaged)
	}
	err = s.manager.uninstallLocked(ctx, loc, plan)
	if !errors.Is(err, errComputerBusy) {
		return err
	}
	if pending {
		return nil
	}
	data, err := json.Marshal(plan.SHA256)
	if err != nil {
		return err
	}
	if err := removeServiceFile(loc.pendingDisablePath()); err != nil {
		return err
	}
	return createServiceFile(loc.pendingDisablePath(), data)
}
