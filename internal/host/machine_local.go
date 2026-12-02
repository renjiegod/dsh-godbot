package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/renjiegod/godbot/internal/computer"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

func (r *Runtime) localMachineHost(ctx context.Context, action, relay string) team.Reply {
	dir, service := r.cfg.ComputerHostHome, r.cfg.ComputerService
	const unavailable = "This Godbot installation does not manage a local Computer Host service."
	if dir == "" {
		if action == "status" {
			return team.Success(object{"supported": false, "enabled": false, "managed": false, "running": false})
		}
		return team.Failure("bot/unavailable", unavailable)
	}

	switch action {
	case "status", "pair":
	case "enable", "disable", "cancel-disable":
		if service == nil {
			return team.Failure("bot/unavailable", unavailable)
		}
		var err error
		switch action {
		case "enable":
			err = service.Enable(ctx, relay)
		case "disable":
			err = service.Disable(ctx)
		case "cancel-disable":
			err = service.CancelDisable()
		}
		if err != nil {
			return team.Failure("bot/refused", err.Error())
		}
	default:
		return team.Failure("bot/unavailable", unavailable)
	}

	var config computer.ServiceStatus
	if service != nil {
		var err error
		config, err = service.Status()
		if err != nil {
			return team.Failure("bot/unavailable", "Could not verify the local Computer Host service.")
		}
	}
	status := object{
		"supported": true, "headless": true, "terminal": true, "running": false, "online": false,
		"enabled": config.Installed && !config.PendingDisable, "managed": config.Installed,
		"installed": config.Installed, "headlessManage": service != nil, "relay": config.Relay,
	}
	if config.BundledVersion != "" {
		status["bundledVersion"] = config.BundledVersion
	}
	if config.InstalledVersion != "" {
		status["installedVersion"] = config.InstalledVersion
	}
	if config.BundleError != "" {
		status["error"] = config.BundleError
	}
	if config.Installed {
		// The service definition runs with the canonical directory spelling.
		if canonical, err := filepath.EvalSymlinks(dir); err == nil {
			dir = canonical
		}
	}
	if config.PendingDisable {
		status["pendingAction"], status["updatePending"] = "disable", true
		if action == "pair" {
			return team.Failure("bot/refused", "Cancel the pending stop before pairing a device.")
		}
	}

	var target struct {
		Kind        string `json:"kind"`
		Status      string `json:"status"`
		Relay       string `json:"relay"`
		Fingerprint string `json:"fingerprint"`
		DeviceID    string `json:"deviceId"`
		Terminal    bool   `json:"terminal"`
		Desktop     bool   `json:"desktop"`
		Busy        bool   `json:"busy"`
	}
	var raw json.RawMessage
	_, err := os.Lstat(dir)
	if err == nil {
		raw, err = computer.Local(dir, "status", nil)
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		if action == "pair" {
			return team.Failure("bot/unavailable", "Start the local Computer Host before creating an offer.")
		}
		return team.Success(status)
	}
	if err != nil || json.Unmarshal(raw, &target) != nil || target.Kind != "computer" || target.Desktop || !target.Terminal {
		return team.Failure("bot/unavailable", "Could not read the configured headless Computer Host.")
	}
	online := target.Status == "online"
	status["running"], status["online"], status["busy"] = true, online, target.Busy
	status["headlessManage"] = service != nil && config.Installed
	status["relay"], status["fingerprint"] = target.Relay, target.Fingerprint
	if action == "pair" {
		if !online {
			return team.Failure("bot/unavailable", "The Computer Host is not connected to its relay.")
		}
		var offer struct {
			URI       string `json:"uri"`
			ExpiresAt int64  `json:"expiresAt"`
		}
		raw, err := computer.Local(dir, "pair", nil)
		if err != nil || json.Unmarshal(raw, &offer) != nil || offer.ExpiresAt <= time.Now().UnixMilli() {
			return team.Failure("bot/unavailable", "Could not create a pairing offer.")
		}
		decoded, err := linkproto.ParseMachinePairingURI(offer.URI)
		if err != nil || decoded.HostDeviceID != target.DeviceID || decoded.Server != target.Relay {
			return team.Failure("bot/unavailable", "The active Computer Host changed. Check again before pairing.")
		}
		status["offer"] = offer
	}
	return team.Success(status)
}
