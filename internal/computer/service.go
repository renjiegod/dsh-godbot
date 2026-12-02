package computer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/service"
	"github.com/renjiegod/godbot/pkg/linkproto"
	"golang.org/x/sys/unix"
)

var errServiceNotLoaded = errors.New("the computer service is not loaded")

type launchComputerManager struct {
	agents  string
	uid     int
	bundled bool
	run     func(context.Context, ...string) error
	local   func(string, string, []string) (json.RawMessage, error)
}

type computerServicePlan struct {
	Version int                     `json:"version"`
	Binary  string                  `json:"binary"`
	Relay   string                  `json:"relay"`
	Name    string                  `json:"name"`
	SHA256  string                  `json:"sha256"`
	Bundle  *BundledTerminalInstall `json:"bundle,omitempty"`
}

func defaultComputerManager() (launchComputerManager, error) {
	if runtime.GOOS != "darwin" || os.Getuid() == 0 {
		return launchComputerManager{}, errors.New("installing a managed terminal host requires a macOS user login")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return launchComputerManager{}, err
	}
	return launchComputerManager{agents: filepath.Join(home, "Library", "LaunchAgents"), uid: os.Getuid(), run: launchctl, local: Local}, nil
}

func launchctl(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/launchctl", args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C"}
	if out, err := cmd.CombinedOutput(); err != nil {
		if args[0] == "print" && strings.Contains(string(out), "Could not find service \"") {
			return errServiceNotLoaded
		}
		return fmt.Errorf("could not %s the managed Computer Host: %w", args[0], err)
	}
	return nil
}

// InstallService explicitly registers the standalone terminal host as a user agent.
func InstallService(ctx context.Context, opts Options, binary string, environment []string) error {
	manager, err := defaultComputerManager()
	if err != nil {
		return err
	}
	return manager.install(ctx, opts, binary, environment)
}

// UninstallService stops an idle terminal host and removes its login agent.
// Identity, audit and the controller grants remain in the computer home.
func UninstallService(ctx context.Context, home string) error {
	manager, err := defaultComputerManager()
	if err != nil {
		return err
	}
	return manager.uninstall(ctx, home)
}

type serviceLocation struct {
	home, label, planPath, plistPath string
	otherPlistPath                   string
	bundled                          bool
}

func (m launchComputerManager) locate(home string, create bool) (serviceLocation, error) {
	if home == "" {
		var err error
		if home, err = DefaultHome(); err != nil {
			return serviceLocation{}, err
		}
	}
	abs, err := filepath.Abs(home)
	if err != nil {
		return serviceLocation{}, err
	}
	if create {
		err = privateDir(abs)
	} else {
		err = validatePrivateDir(abs)
	}
	if err != nil {
		return serviceLocation{}, err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return serviceLocation{}, err
	}
	if err := validatePrivateDir(abs); err != nil {
		return serviceLocation{}, err
	}
	sum := sha256.Sum256([]byte(abs))
	label := "io.github.renjiegod.godbot.computer." + hex.EncodeToString(sum[:8])
	legacy := "io.github.godbot.computer." + hex.EncodeToString(sum[:6])
	planPath := filepath.Join(abs, "launch-agent.json")
	bundled := m.bundled
	if raw, err := readPrivateFile(planPath); err == nil {
		var plan computerServicePlan
		if json.Unmarshal(raw, &plan) == nil && plan.Version == 1 {
			bundled = plan.Bundle != nil
		}
	}
	if bundled {
		label, legacy = legacy, label
	}
	return serviceLocation{home: abs, label: label, planPath: planPath, plistPath: filepath.Join(m.agents, label+".plist"),
		otherPlistPath: filepath.Join(m.agents, legacy+".plist"), bundled: bundled}, nil
}

func (m launchComputerManager) lock(home string, create bool) (serviceLocation, *os.File, error) {
	loc, err := m.locate(home, create)
	if err != nil {
		return serviceLocation{}, nil, err
	}
	fd, err := unix.Open(filepath.Join(loc.home, ".launch-agent.lock"), unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return serviceLocation{}, nil, err
	}
	lock := os.NewFile(uintptr(fd), "computer launch agent lock")
	info, err := lock.Stat()
	if err == nil {
		stat, _ := info.Sys().(*syscall.Stat_t)
		if stat == nil || !info.Mode().IsRegular() || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0077 != 0 {
			err = errors.New("unsafe computer launch agent lock file")
		}
	}
	if err == nil {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	}
	if err != nil {
		lock.Close()
		return serviceLocation{}, nil, err
	}
	return loc, lock, nil
}

func (loc serviceLocation) installed() (computerServicePlan, error) {
	var plan computerServicePlan
	record, recordErr := readPrivateFile(loc.planPath)
	config, configErr := readPrivateFile(loc.plistPath)
	if errors.Is(recordErr, os.ErrNotExist) && errors.Is(configErr, os.ErrNotExist) {
		return plan, nil
	}
	if recordErr != nil || json.Unmarshal(record, &plan) != nil || plan.Version != 1 || (plan.Bundle != nil) != loc.bundled {
		return plan, errors.New("could not verify ownership of the computer launch agent")
	}
	// A plan is persisted before its definition. This state also follows an
	// interrupted uninstall, since the definition is removed first.
	if errors.Is(configErr, os.ErrNotExist) {
		return computerServicePlan{}, nil
	}
	sum := sha256.Sum256(config)
	if configErr != nil || plan.SHA256 != hex.EncodeToString(sum[:]) {
		return plan, errors.New("the computer launch agent has changed outside Godbot")
	}
	return plan, nil
}

func (m launchComputerManager) install(ctx context.Context, opts Options, binary string, env []string) error {
	return m.installWithBundle(ctx, opts, binary, env, nil)
}

type prepareBundledService func(context.Context, Options, companionPublication) (BundledTerminalInstall, error)

func (m launchComputerManager) installWithBundle(ctx context.Context, opts Options, binary string, env []string,
	prepare prepareBundledService) error {
	relay, err := linkproto.MachineRelayURL(opts.Relay)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(binary) || strings.ContainsAny(binary+opts.Home+opts.Name, "\x00\r\n") {
		return errors.New("invalid computer service executable or settings")
	}
	loc, lock, err := m.lock(opts.Home, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	plan, err := loc.installed()
	if err != nil {
		return err
	}
	pending, err := loc.pendingDisable(plan)
	if err != nil {
		return err
	}
	if pending {
		return errors.New("cancel the pending stop before enabling remote access")
	}
	if loc.bundled != (prepare != nil) {
		return errors.New("uninstall the current computer service before changing its installation mode")
	}
	if _, err := os.Lstat(loc.otherPlistPath); err == nil {
		return errors.New("the original computer service still manages this home")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	target := m.target(loc)
	status := m.run(ctx, "print", target)
	loaded := status == nil
	if !loaded && !errors.Is(status, errServiceNotLoaded) {
		return status
	}
	if (loaded && plan.Version != 1) || (plan.Version == 1 && (plan.Relay != relay || plan.Name != opts.Name)) {
		return errors.New("uninstall the current computer service before changing its settings")
	}
	if !loaded {
		if _, err := m.local(loc.home, "status", nil); !socketAbsent(err) {
			return errors.New("stop the standalone foreground Computer Host before installing its service")
		}
		if err := checkComputerAvailable(loc.home); err != nil {
			return err
		}
		if err := verifyComputerServiceRelay(loc.home, relay); err != nil {
			return err
		}
	}
	if prepare != nil {
		opts.Home, opts.Relay = loc.home, relay
		_, err := prepare(ctx, opts, companionPublication{
			home: loc.home, stopped: !loaded && plan.Version == 0,
			lockIdle: func(ctx context.Context) (*os.File, error) {
				if status := m.run(ctx, "print", target); !errors.Is(status, errServiceNotLoaded) {
					if status == nil {
						return nil, errors.New("the Computer Host must remain disabled while upgrading")
					}
					return nil, status
				}
				if _, err := m.local(loc.home, "status", nil); !socketAbsent(err) {
					return nil, errors.New("stop the standalone foreground Computer Host before upgrading its service")
				}
				return lockIdleComputerHome(loc.home, unix.O_CREAT)
			},
			activate: func(bundle BundledTerminalInstall, upgrade bool) (bool, error) {
				if plan.Version == 1 && (plan.Bundle == nil || bundle != *plan.Bundle || bundle.Launcher != plan.Binary) {
					return false, errors.New("disable the current Computer Host before changing its settings")
				}
				if upgrade {
					return m.activateBundleUpgrade(ctx, loc, bundle, relay, opts.Name, env)
				}
				if plan.Version == 0 {
					if err := m.writeBundleDefinition(loc, bundle.Launcher, relay, opts.Name, env, &bundle); err != nil {
						return false, err
					}
				}
				if loaded {
					return false, nil
				}
				return false, m.run(ctx, "bootstrap", m.domain(), loc.plistPath)
			},
		})
		return err
	}
	if plan.Version == 1 {
		if plan.Binary != binary {
			return errors.New("uninstall the current computer service before changing its settings")
		}
	} else {
		if err := m.writeDefinition(loc, binary, relay, opts.Name, env); err != nil {
			return err
		}
	}
	if loaded {
		return nil
	}
	return m.run(ctx, "bootstrap", m.domain(), loc.plistPath)
}

func (m launchComputerManager) activateBundleUpgrade(ctx context.Context, loc serviceLocation,
	bundle BundledTerminalInstall, relay, name string, env []string) (bool, error) {
	if err := m.writeBundleDefinition(loc, bundle.Launcher, relay, name, env, &bundle); err != nil {
		cleanup := removeServiceFile(loc.planPath)
		return cleanup == nil, errors.Join(err, cleanup)
	}
	err := m.run(ctx, "bootstrap", m.domain(), loc.plistPath)
	if err == nil {
		wait, cancel := context.WithTimeout(ctx, 8*time.Second)
		err = m.waitForBundleStart(wait, loc.home, relay)
		cancel()
	}
	if err == nil {
		return false, nil
	}
	// A canceled or timed-out bootstrap can still have registered a service.
	// Remove its definition and confirm it is stopped before restoring bytes.
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
	defer cancel()
	plan, cleanup := loc.installed()
	if cleanup == nil {
		cleanup = m.removeFailedBundle(recovery, loc, plan)
	}
	if cleanup != nil {
		cleanup = errors.Join(errors.New("the replacement Computer Host could not be safely stopped for rollback"), cleanup)
	}
	return cleanup == nil, errors.Join(err, cleanup)
}

func (m launchComputerManager) removeFailedBundle(ctx context.Context, loc serviceLocation, plan computerServicePlan) error {
	if _, err := m.local(loc.home, "status", nil); !socketAbsent(err) {
		return m.uninstallLocked(ctx, loc, plan)
	}
	// A registered launch job can have failed before opening a control socket.
	// Holding its host lock proves it cannot admit a session during bootout.
	lock, err := lockIdleComputerHome(loc.home, unix.O_CREAT)
	if err != nil {
		return err
	}
	defer lock.Close()
	target := m.target(loc)
	switch status := m.run(ctx, "print", target); {
	case status == nil:
		if err := m.run(ctx, "bootout", target); err != nil {
			return err
		}
	case !errors.Is(status, errServiceNotLoaded):
		return status
	}
	return loc.removeDefinition()
}

func (m launchComputerManager) waitForBundleStart(ctx context.Context, home, relay string) error {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if data, err := m.local(home, "status", nil); err == nil {
			var status struct{ Relay string }
			if json.Unmarshal(data, &status) == nil && status.Relay == relay {
				return nil
			}
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return errors.New("could not verify that the replacement Computer Host started with its saved relay")
		}
	}
}

func verifyComputerServiceRelay(home, requested string) error {
	doc, err := readIdentity(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var saved string
	if json.Unmarshal(doc["relay"], &saved) != nil {
		return errors.New("the computer's saved relay is invalid")
	}
	normalized, err := linkproto.MachineRelayURL(saved)
	if err != nil {
		return err
	}
	if normalized != requested {
		return errors.New("use the saved Computer Host relay to preserve its paired controllers")
	}
	return nil
}

func (m launchComputerManager) writeDefinition(loc serviceLocation, binary, relay, name string, env []string) error {
	return m.writeBundleDefinition(loc, binary, relay, name, env, nil)
}

func (m launchComputerManager) writeBundleDefinition(loc serviceLocation, binary, relay, name string, env []string, bundle *BundledTerminalInstall) error {
	if err := os.MkdirAll(m.agents, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(m.agents)
	if err != nil {
		return err
	}
	stat, _ := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || stat == nil || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0022 != 0 {
		return errors.New("unsafe LaunchAgents directory")
	}
	if err := privateDir(filepath.Join(loc.home, "logs")); err != nil {
		return err
	}
	plist := service.ComputerLaunchdPlist(loc.label, binary, loc.home, relay, name, env)
	if bundle != nil {
		plist = service.BundledComputerLaunchdPlist(loc.label, binary, loc.home, relay, name, bundle.Encoder, env)
	}
	sum := sha256.Sum256(plist)
	plan := computerServicePlan{Version: 1, Binary: binary, Relay: relay, Name: name, SHA256: hex.EncodeToString(sum[:]), Bundle: bundle}
	data, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	// The old plan can remain after an interrupted install. Its format was
	// validated before this method and the definition is absent.
	if err := removeServiceFile(loc.planPath); err != nil {
		return err
	}
	if err := removeServiceFile(loc.pendingDisablePath()); err != nil {
		return err
	}
	if err := createServiceFile(loc.planPath, data); err != nil {
		return err
	}
	return createServiceFile(loc.plistPath, plist)
}

func (m launchComputerManager) uninstall(ctx context.Context, home string) error {
	loc, lock, err := m.lock(home, false)
	if err != nil {
		return err
	}
	defer lock.Close()
	plan, err := loc.installed()
	if err != nil {
		return err
	}
	return m.uninstallLocked(ctx, loc, plan)
}

func (m launchComputerManager) uninstallLocked(ctx context.Context, loc serviceLocation, plan computerServicePlan) error {
	if plan.Version == 0 {
		return removeServiceFile(loc.planPath)
	}
	target := m.target(loc)
	status := m.run(ctx, "print", target)
	if status == nil {
		token := uuid.NewString()
		if _, err := m.local(loc.home, "prepare-stop", []string{token}); err != nil {
			return fmt.Errorf("could not safely disable the managed Computer Host: %w", err)
		}
		defer m.local(loc.home, "cancel-stop", []string{token})
		if err := m.run(ctx, "bootout", target); err != nil {
			return err
		}
		wait, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if err := m.waitForStop(wait, loc.home); err != nil {
			return err
		}
	} else if !errors.Is(status, errServiceNotLoaded) {
		return status
	}
	return loc.removeDefinition()
}

func (loc serviceLocation) removeDefinition() error {
	if err := removeServiceFile(loc.plistPath); err != nil {
		return err
	}
	if err := removeServiceFile(loc.planPath); err != nil {
		return err
	}
	return removeServiceFile(loc.pendingDisablePath())
}

// The existing host lock also catches an active target whose local socket hash
// was built with another spelling of the same directory.
func checkComputerAvailable(home string) error {
	lock, err := lockIdleComputerHome(home, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return lock.Close()
}

func lockIdleComputerHome(home string, flags int) (*os.File, error) {
	path := filepath.Join(home, ".godbot-host.lock")
	fd, err := unix.Open(path, flags|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	lock := os.NewFile(uintptr(fd), path)
	info, err := lock.Stat()
	if err != nil {
		lock.Close()
		return nil, err
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || !info.Mode().IsRegular() || int(stat.Uid) != os.Getuid() || info.Mode().Perm()&0077 != 0 {
		lock.Close()
		return nil, errors.New("unsafe computer host lock file")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, errors.New("another Computer Host is using this directory")
	}
	return lock, nil
}

func socketAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

func (m launchComputerManager) waitForStop(ctx context.Context, home string) error {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := m.local(home, "status", nil); socketAbsent(err) {
			return nil
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return errors.New("could not verify that the managed Computer Host stopped")
		}
	}
}

func (m launchComputerManager) domain() string { return "gui/" + strconv.Itoa(m.uid) }
func (m launchComputerManager) target(loc serviceLocation) string {
	return m.domain() + "/" + loc.label
}

func createServiceFile(path string, data []byte) error {
	// Link installs the complete bytes and refuses to overwrite any file.
	file, err := os.CreateTemp(filepath.Dir(path), ".godbot-computer-agent-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Link(file.Name(), path)
}

func removeServiceFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
