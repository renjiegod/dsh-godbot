package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

type State string

const (
	Uninstalled State = "uninstalled"
	Stopped     State = "stopped"
	Running     State = "running"
	Failed      State = "failed"
)

func (m Manager) installed() (bool, error) {
	_, err := os.Stat(m.File())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (m Manager) launchAgent() (loaded, running bool, err error) {
	out, err := m.Output("launchctl", "print", domain()+"/"+Label)
	if err != nil {
		var exit interface{ ExitCode() int }
		if errors.As(err, &exit) && exit.ExitCode() == 113 { // unknown service
			return false, false, nil
		}
		return false, false, fmt.Errorf("read Godbot LaunchAgent: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "state = running" {
			return true, true, nil
		}
	}
	return true, false, nil
}

// State reports the installed service's current state.
func (m Manager) State() (State, error) {
	installed, err := m.installed()
	if err != nil {
		return Uninstalled, err
	}
	if !installed {
		if m.background != nil {
			return m.background.state()
		}
		return Uninstalled, nil
	}
	if m.GOOS == "darwin" {
		_, running, err := m.launchAgent()
		if running {
			return Running, nil
		}
		return Stopped, err
	}
	out, err := m.Output("systemctl", "--user", "show", "--property=ActiveState", "--value", Label+".service")
	if err != nil {
		return Stopped, fmt.Errorf("read Godbot systemd unit: %w", err)
	}
	switch strings.TrimSpace(string(out)) {
	case "active", "reloading", "refreshing":
		return Running, nil
	case "failed":
		return Failed, nil
	default:
		return Stopped, nil
	}
}

// Start installs a first service or starts the existing service definition.
func (m Manager) Start(s Spec) error {
	return m.start(s, false)
}

func (m Manager) start(s Spec, requireBackground bool) error {
	if m.background != nil {
		lock, err := m.background.lock()
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	installed, err := m.installed()
	if err != nil {
		return err
	}
	if requireBackground && installed {
		return errors.New("a Godbot systemd unit is already configured")
	}
	if !installed {
		if m.background != nil {
			return m.background.start(s)
		}
		return m.installNative(s)
	}
	if m.GOOS == "darwin" {
		loaded, running, err := m.launchAgent()
		if err != nil || running {
			return err
		}
		if !loaded {
			return m.Run("launchctl", "bootstrap", domain(), m.File())
		}
		return m.Run("launchctl", "kickstart", domain()+"/"+Label)
	}
	return m.Run("systemctl", "--user", "start", Label+".service")
}

// Stop stops the service and keeps its service definition for the next start.
func (m Manager) Stop() error {
	if m.background != nil {
		lock, err := m.background.lock()
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	installed, err := m.installed()
	if err != nil {
		return err
	}
	if !installed {
		if m.background != nil {
			return m.background.stop()
		}
		return nil
	}
	if m.GOOS == "darwin" {
		loaded, _, err := m.launchAgent()
		if err != nil || !loaded {
			return err
		}
		return m.Run("launchctl", "bootout", domain()+"/"+Label)
	}
	return m.Run("systemctl", "--user", "stop", Label+".service")
}

// Control handles the top-level service commands.
func Control(args []string, stdout, stderr io.Writer) int {
	command := args[0]
	usage := "Usage: godbot " + command
	background := command == "start" && runtime.GOOS == "linux" && len(args) > 1 && args[1] == "--background"
	if command == "start" && runtime.GOOS == "linux" {
		usage += " [--background]"
	}
	if background {
		args = args[1:]
	}
	jsonStatus := command == "status" && len(args) == 2 && args[1] == "--json"
	if command == "status" {
		usage += " [--json]"
	}
	if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	if len(args) != 1 && !jsonStatus {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	m, err := Default()
	var message string
	if err == nil {
		switch command {
		case "start":
			message = "Godbot service started."
			var spec Spec
			spec, err = defaultSpec("", DefaultListen, true)
			if err == nil {
				err = m.start(spec, background)
			}
		case "stop":
			message = "Godbot service stopped."
			err = m.Stop()
		case "restart":
			message = "Godbot service restarted."
			err = m.Restart()
		case "status":
			var state State
			state, err = m.State()
			if err == nil {
				if jsonStatus {
					if err := json.NewEncoder(stdout).Encode(struct {
						State State `json:"state"`
					}{State: state}); err != nil {
						fmt.Fprintf(stderr, "godbot status: %v\n", err)
						return 1
					}
					return 0
				}
				fmt.Fprintf(stdout, "Godbot service state is %s.\n", state)
				return 0
			}
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "godbot %s: %v\n", command, err)
		return 1
	}
	fmt.Fprintln(stdout, message)
	return 0
}
