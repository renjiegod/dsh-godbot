package host

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/renjiegod/godbot/internal/computer"
	"github.com/renjiegod/godbot/internal/relayaccount"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/pkg/linkproto"
)

const defaultAccountRelay = "wss://123.57.160.164/v1/link"

type relayAccountRequest struct {
	Action    string `json:"action"`
	Server    string `json:"server"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	Name      string `json:"name"`
	DeviceID  string `json:"deviceId"`
	FlowToken string `json:"flowToken"`
}

func (r *Runtime) accountRPC(ctx context.Context, args json.RawMessage) team.Reply {
	if team.RPCCaller(ctx) != team.BrowserOwner {
		return team.Failure("bot/forbidden", "Only the signed-in workbench owner can manage the relay account.")
	}
	if r.relayAccount == nil {
		return team.Failure("bot/unavailable", "The relay account is unavailable in this workbench.")
	}
	var req relayAccountRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return team.Failure("bot/invalid", "Choose a relay account action.")
	}
	if req.Action == "providers" {
		server := req.Server
		if server == "" {
			server = r.accountRelay()
		}
		return team.Success(map[string]bool{"github": relayaccount.GitHubAvailable(ctx, server)})
	}
	r.relayAccountMu.Lock()
	defer r.relayAccountMu.Unlock()
	current := r.relayAccount.Session()
	var warning string
	switch req.Action {
	case "status":
	case "register", "login":
		if req.Server == "" {
			req.Server = r.accountRelay()
		}
		session, err := r.relayAccount.Login(ctx, req.Action, req.Server, req.Username, req.Password, accountDeviceName(req.Name))
		if err != nil {
			return team.Failure("bot/refused", err.Error())
		}
		current, warning = session, r.applyRelayAccount(session)
	case "github-start":
		if req.Server == "" {
			req.Server = r.accountRelay()
		}
		start, err := r.relayAccount.BeginGitHub(ctx, req.Server, accountDeviceName(req.Name))
		if err != nil {
			return team.Failure("bot/refused", err.Error())
		}
		return team.Success(start)
	case "github-complete":
		session, err := r.relayAccount.CompleteGitHub(ctx, req.FlowToken)
		if err != nil {
			return team.Failure("bot/refused", err.Error())
		}
		if session.Token == "" {
			return team.Success(map[string]bool{"pending": true})
		}
		current, warning = session, r.applyRelayAccount(session)
	case "github-cancel":
		if err := r.relayAccount.CancelGitHub(ctx, req.FlowToken); err != nil {
			return team.Failure("bot/refused", err.Error())
		}
		return team.Success(map[string]bool{"cancelled": true})
	case "rename":
		if err := r.relayAccount.Rename(ctx, req.DeviceID, req.Name); err != nil {
			return team.Failure("bot/refused", err.Error())
		}
	case "logout", "revoke":
		if req.Action == "logout" || req.DeviceID == current.DeviceID {
			if err := r.relayAccount.Logout(ctx); err != nil {
				return team.Failure("bot/refused", err.Error())
			}
			current = relayaccount.Session{}
			warning = r.applyRelayAccount(current)
		} else if err := r.relayAccount.Revoke(ctx, req.DeviceID); err != nil {
			return team.Failure("bot/refused", err.Error())
		}
	default:
		return team.Failure("bot/invalid", "Unknown relay account action.")
	}
	return team.Success(r.accountView(ctx, current, warning))
}

func accountDeviceName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name, _ = os.Hostname()
	}
	if name == "" {
		name = "Godbot Workbench"
	}
	for len(name) > 128 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return name
}

func (r *Runtime) applyRelayAccount(session relayaccount.Session) string {
	r.cfg.AccountPhone.SetAccount(session)
	r.workbenches.AccountChanged()
	r.computers.AccountChanged()
	if err := computer.PublishRelayAccount(r.cfg.ComputerHostHome, session); err != nil {
		r.warn("godbot: could not update the account connection for Computer Host")
		return "Could not update the account connection for the local Computer Host."
	}
	return ""
}

func (r *Runtime) accountRelay() string {
	if r.cfg.AccountPhone != nil {
		if server, ok := r.cfg.AccountPhone.View()["server"].(string); ok {
			if validated, err := linkproto.MachineRelayURL(server); err == nil {
				return validated
			}
		}
	}
	return defaultAccountRelay
}

func (r *Runtime) accountView(ctx context.Context, session relayaccount.Session, warning string) map[string]any {
	rows := []map[string]any{}
	view := map[string]any{"server": r.accountRelay(), "devices": rows}
	if warning != "" {
		view["error"] = warning
	}
	if session.Token == "" {
		return view
	}
	view["server"], view["username"], view["deviceId"] = session.Server, session.Username, session.DeviceID
	if session.Provider != "" {
		view["provider"] = session.Provider
	}
	devices, err := session.Devices(ctx)
	if err != nil {
		view["error"] = err.Error()
		return view
	}
	for _, device := range devices {
		row := map[string]any{"id": device.ID, "name": device.Name}
		online := false
		for _, end := range device.Links {
			online = online || end.Online
			if end.Role != "host" {
				continue
			}
			switch end.Kind {
			case relayaccount.TeamHost:
				row["workbenchId"], row["workbenchOnline"] = end.DeviceID, end.Online
			case relayaccount.ComputerHost:
				row["machineId"], row["machineOnline"] = end.DeviceID, end.Online
			}
		}
		row["online"] = online
		rows = append(rows, row)
	}
	view["devices"] = rows
	return view
}
