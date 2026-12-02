package host

import (
	"encoding/json"
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/renjiegod/godbot/internal/computer"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

func (r *Runtime) localMachineHost(action string) team.Reply {
	dir := r.cfg.ComputerHostHome
	supported := dir != ""
	status := object{"supported": supported, "enabled": false, "managed": false, "running": false}
	if !supported && action == "status" {
		return team.Success(status)
	}
	if !supported || action != "status" && action != "pair" {
		return team.Failure("bot/unavailable", "This Godbot installation does not manage a local Computer Host service.")
	}

	status["headless"] = true
	var target struct {
		Kind        string `json:"kind"`
		Status      string `json:"status"`
		Relay       string `json:"relay"`
		Fingerprint string `json:"fingerprint"`
		DeviceID    string `json:"deviceId"`
		Terminal    bool   `json:"terminal"`
		Desktop     bool   `json:"desktop"`
	}
	raw, err := computer.Local(dir, "status", nil)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		if action == "status" {
			return team.Success(status)
		}
		return team.Failure("bot/unavailable", "Start the local Computer Host before creating an offer.")
	}
	if err != nil || json.Unmarshal(raw, &target) != nil || target.Kind != "computer" || target.Desktop || !target.Terminal {
		return team.Failure("bot/unavailable", "Could not read the configured headless Computer Host.")
	}
	online := target.Status == "online"
	status["running"], status["online"], status["terminal"] = true, online, true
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
