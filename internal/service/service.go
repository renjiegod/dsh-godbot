// Package service runs Godbot in the background for the current user.
//
// The service gets only a fixed set of variables (GODBOT_HOME, HOME, PATH, locale,
// TMPDIR, SHELL, USER/LOGNAME, TERM), never the installer's whole shell environment:
// a Bot's tools inherit what the host has, and a shell can hold cloud credentials.
package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// Label is the launchd label and, with .service, the systemd unit name.
const Label = "io.github.renjiegod.godbot"

// DefaultListen is the standalone host's port, apart from dsh web's 3080.
const DefaultListen = "127.0.0.1:3090"

var passed = []string{"HOME", "PATH", "LANG", "LC_ALL", "LC_CTYPE", "LC_MESSAGES", "TMPDIR", "SHELL", "USER", "LOGNAME", "TERM"}

// Spec is one service definition.
type Spec struct {
	Bin     string
	Home    string // GODBOT_HOME
	Listen  string
	Env     map[string]string
	Managed bool // supervise a writable worker and its updates
}

// FromEnvironment keeps the allowed variables of env and adds GODBOT_HOME.
func FromEnvironment(bin, home, listen string, env []string) Spec {
	keep := serviceEnvironment(env)
	for _, value := range env {
		key, setting, ok := strings.Cut(value, "=")
		if ok && (key == "GODBOT_COMPUTER_HOME" || key == "GODBOT_COMPUTER_PREPARED_DESKTOP") {
			keep[key] = setting
		}
	}
	keep["GODBOT_HOME"] = home
	if listen == "" {
		listen = DefaultListen
	}
	return Spec{Bin: bin, Home: home, Listen: listen, Env: keep}
}

func serviceEnvironment(env []string) map[string]string {
	keep := map[string]string{}
	for _, kv := range env {
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		for _, allowed := range passed {
			if name == allowed {
				keep[name] = value
			}
		}
	}
	return keep
}

func (s Spec) args() []string {
	if s.Managed {
		return []string{s.Bin, "service", "supervise", "--listen", s.Listen}
	}
	return []string{s.Bin, "serve", "--no-open", "--listen", s.Listen}
}

func environmentNames(env map[string]string) []string {
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// LaunchdPlist renders the user agent.
func (s Spec) LaunchdPlist() []byte {
	return launchdPlist(Label, s.Home, s.args(), s.Env)
}

// ComputerLaunchdPlist renders the independent terminal-only Computer Host.
// The launcher gets only the same environment variables passed to Godbot's service.
func ComputerLaunchdPlist(label, binary, home, relay, name string, env []string) []byte {
	return computerLaunchdPlist(label, binary, home, relay, name, serviceEnvironment(env))
}

// BundledComputerLaunchdPlist binds the encoder from the verified installation.
func BundledComputerLaunchdPlist(label, binary, home, relay, name, encoder string, env []string) []byte {
	keep := serviceEnvironment(env)
	keep["GODBOT_DESKTOP_FFMPEG"] = encoder
	return computerLaunchdPlist(label, binary, home, relay, name, keep)
}

func computerLaunchdPlist(label, binary, home, relay, name string, env map[string]string) []byte {
	args := []string{binary, "computer", "serve", "--headless", "--home", home, "--relay", relay}
	if name != "" {
		args = append(args, "--name", name)
	}
	return launchdPlist(label, home, args, env)
}

func launchdPlist(label, home string, args []string, env map[string]string) []byte {
	esc := func(v string) string {
		var b bytes.Buffer
		xml.EscapeText(&b, []byte(v))
		return b.String()
	}
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\">\n<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key><string>%s</string>\n  <key>ProgramArguments</key>\n  <array>\n", esc(label))
	for _, a := range args {
		fmt.Fprintf(&b, "    <string>%s</string>\n", esc(a))
	}
	b.WriteString("  </array>\n  <key>EnvironmentVariables</key>\n  <dict>\n")
	for _, name := range environmentNames(env) {
		fmt.Fprintf(&b, "    <key>%s</key><string>%s</string>\n", esc(name), esc(env[name]))
	}
	log := filepath.Join(home, "logs", "service.log")
	fmt.Fprintf(&b, "  </dict>\n  <key>WorkingDirectory</key><string>%s</string>\n", esc(home))
	b.WriteString("  <key>RunAtLoad</key><true/>\n  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>\n")
	fmt.Fprintf(&b, "  <key>StandardOutPath</key><string>%s</string>\n  <key>StandardErrorPath</key><string>%s</string>\n", esc(log), esc(log))
	b.WriteString("  <key>ProcessType</key><string>Interactive</string>\n</dict>\n</plist>\n")
	return []byte(b.String())
}

// SystemdUnit renders the user unit.
func (s Spec) SystemdUnit() []byte {
	quote := func(v string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "\n", " ").Replace(v) + `"`
	}
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=Godbot standalone host\nAfter=network-online.target\n\n[Service]\nType=simple\n")
	args := make([]string, len(s.args()))
	for i, a := range s.args() {
		args[i] = quote(a)
	}
	// WorkingDirectory takes the path as written: systemd reads quotes there as part of it.
	fmt.Fprintf(&b, "ExecStart=%s\nWorkingDirectory=%s\n", strings.Join(args, " "), strings.ReplaceAll(s.Home, "%", "%%"))
	for _, name := range environmentNames(s.Env) {
		fmt.Fprintf(&b, "Environment=%s\n", quote(name+"="+s.Env[name]))
	}
	b.WriteString("Restart=on-failure\nRestartSec=3\nKillSignal=SIGTERM\nTimeoutStopSec=10\n\n[Install]\nWantedBy=default.target\n")
	return []byte(b.String())
}

// Manager is the platform's service manager.
type Manager struct {
	GOOS       string
	Dir        string // where the plist or unit goes
	Run        func(name string, args ...string) error
	Output     func(name string, args ...string) ([]byte, error)
	background *backgroundService
}

// Default answers the manager for this user and platform.
func Default() (Manager, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Manager{}, err
	}
	m := Manager{
		GOOS: runtime.GOOS,
		Run: func(name string, args ...string) error {
			cmd := exec.Command(name, args...)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			return cmd.Run()
		},
		Output: func(name string, args ...string) ([]byte, error) {
			return exec.Command(name, args...).Output()
		},
	}
	switch runtime.GOOS {
	case "darwin":
		m.Dir = filepath.Join(home, "Library", "LaunchAgents")
	case "linux":
		m.Dir = filepath.Join(home, ".config", "systemd", "user")
		workspace, err := serviceHome()
		if err != nil {
			return m, err
		}
		m.background = &backgroundService{home: workspace}
	default:
		return m, fmt.Errorf("services are not supported on %s", runtime.GOOS)
	}
	return m, nil
}

// File is where the service definition lives.
func (m Manager) File() string {
	if m.GOOS == "darwin" {
		return filepath.Join(m.Dir, Label+".plist")
	}
	return filepath.Join(m.Dir, Label+".service")
}

func domain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

// Install writes the definition and starts the service.
func (m Manager) Install(s Spec) error {
	if m.background != nil {
		lock, err := m.background.lock()
		if err != nil {
			return err
		}
		defer lock.Close()
		if _, err := m.background.read(); err == nil {
			return errors.New("uninstall the Godbot background service before installing a systemd unit")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return m.installNative(s)
}

func (m Manager) installNative(s Spec) error {
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(s.Home, "logs"), 0o700); err != nil {
		return err
	}
	content := s.SystemdUnit()
	if m.GOOS == "darwin" {
		content = s.LaunchdPlist()
		// A reinstall replaces the loaded agent; a first install has none to remove.
		if _, err := os.Stat(m.File()); err == nil {
			m.Run("launchctl", "bootout", domain()+"/"+Label)
		}
	}
	if err := os.WriteFile(m.File(), content, 0o644); err != nil {
		return err
	}
	if m.GOOS == "darwin" {
		return m.Run("launchctl", "bootstrap", domain(), m.File())
	}
	if err := m.Run("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	return m.Run("systemctl", "--user", "enable", "--now", Label+".service")
}

// Restart restarts an installed service, as after an update.
func (m Manager) Restart() error {
	if m.background != nil {
		lock, err := m.background.lock()
		if err != nil {
			return err
		}
		defer lock.Close()
		installed, err := m.installed()
		if err != nil {
			return err
		}
		if !installed {
			spec, err := m.background.read()
			if err != nil {
				return err
			}
			if err := m.background.stop(); err != nil {
				return err
			}
			return m.background.launch(spec)
		}
	}
	if _, err := os.Stat(m.File()); err != nil {
		return errors.New("the service is not installed")
	}
	if m.GOOS == "darwin" {
		if err := m.Stop(); err != nil {
			return err
		}
		return m.Run("launchctl", "bootstrap", domain(), m.File())
	}
	return m.Run("systemctl", "--user", "restart", Label+".service")
}

// Uninstall stops the service and removes its definition.
func (m Manager) Uninstall() error {
	if m.background != nil {
		lock, err := m.background.lock()
		if err != nil {
			return err
		}
		defer lock.Close()
		installed, err := m.installed()
		if err != nil {
			return err
		}
		if !installed {
			if err := m.background.stop(); err != nil {
				return err
			}
			if err := os.Remove(m.background.file()); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		}
	}
	if m.GOOS == "darwin" {
		m.Run("launchctl", "bootout", domain()+"/"+Label)
	} else {
		m.Run("systemctl", "--user", "disable", "--now", Label+".service")
	}
	if err := os.Remove(m.File()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if m.GOOS == "linux" {
		return m.Run("systemctl", "--user", "daemon-reload")
	}
	return nil
}

// Main runs `godbot service install|uninstall|restart|print`.
func Main(args []string, stdout, stderr io.Writer) int {
	usage := "Usage: godbot service install|uninstall|restart|print [--listen 127.0.0.1:3090] [--bin PATH] [--managed]"
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	flags := flag.NewFlagSet("service", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	listen := flags.String("listen", DefaultListen, "loopback address the service listens on")
	bin := flags.String("bin", "", "the godbot executable the service runs")
	managed := flags.Bool("managed", false, "supervise the writable host and its updates")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	spec, err := defaultSpec(*bin, *listen, *managed)
	if err != nil {
		fmt.Fprintln(stderr, "godbot service:", err)
		return 2
	}
	m, err := Default()
	if err != nil {
		fmt.Fprintln(stderr, "godbot service:", err)
		return 2
	}
	path := m.File()
	if m.background != nil && (args[0] == "uninstall" || args[0] == "restart") {
		installed, err := m.installed()
		if err != nil {
			fmt.Fprintln(stderr, "godbot service:", err)
			return 1
		}
		if !installed {
			path = m.background.file()
		}
	}
	switch args[0] {
	case "print":
		if m.GOOS == "darwin" {
			stdout.Write(spec.LaunchdPlist())
		} else {
			stdout.Write(spec.SystemdUnit())
		}
		return 0
	case "install":
		err = m.Install(spec)
	case "uninstall":
		err = m.Uninstall()
	case "restart":
		err = m.Restart()
	default:
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "godbot service:", err)
		return 1
	}
	fmt.Fprintln(stdout, path)
	return 0
}

func defaultSpec(bin, listen string, managed bool) (Spec, error) {
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return Spec{}, err
		}
		bin, err = filepath.EvalSymlinks(exe)
		if err != nil {
			return Spec{}, err
		}
	}
	home, err := serviceHome()
	if err != nil {
		return Spec{}, err
	}
	spec := FromEnvironment(bin, home, listen, os.Environ())
	spec.Managed = managed
	return spec, nil
}

func serviceHome() (string, error) {
	home := os.Getenv("GODBOT_HOME")
	if home == "" {
		root, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(root, ".godbot")
	}
	return filepath.Abs(home)
}
