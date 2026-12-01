package team

import (
	"runtime"
	"slices"
	"time"
)

var updateModes = []string{"off", "notify", "auto"}

func (s *Service) auxiliary(v *readView, caller Caller, endpoint string, body object) Reply {
	switch endpoint {
	case "providers":
		return Success(providersView(v))
	case "provider-models":
		return s.discoverModels(v, body)
	case "local-agents":
		return Success(localAgents(v))
	case "local-agent-models":
		return Success(localAgentModels(v, str(body["route"])))
	case "repo-stars":
		return s.repoStars(v)
	case "secret-store":
		return Success(s.secretStatus(v))
	case "secret-unlock":
		return s.unlock(v, str(body["passphrase"]))
	case "update-check", "update-settings", "update-install", "dsh-update-install":
		return s.update(v, caller, endpoint, body)
	case "diagnostics":
		ws := v.workspace()
		facts := object{"version": s.config.Version, "buildId": s.config.BuildID, "platform": runtime.GOOS,
			"arch": runtime.GOARCH, "readOnly": true, "bots": len(ws.all("bots")), "rooms": len(ws.all("rooms"))}
		return Success(object{"entries": []any{}, "facts": facts, "issuesUrl": "https://github.com/renjiegod/godbot/issues",
			"markdown": "# Godbot diagnostics\n\nRead-only workspace\n", "total": 0})
	case "diagnostics-log":
		return Success("")
	case "diagnostics-clear":
		return Success(true)
	case "approval-answer":
		return Failure("bot/stale", "This approval is no longer open")
	case "computer-system-status":
		return Success(nil)
	case "computer-shot":
		return Success(nil)
	case "browser-frame", "browser-wait", "browser-result":
		return s.browser(v, endpoint, body)
	default:
		panic("unregistered auxiliary endpoint")
	}
}

func (s *Service) browser(v *readView, endpoint string, body object) Reply {
	if !s.config.BrowserViews {
		return Failure("bot/browser-off", "Bot browsers are off on this host")
	}
	switch endpoint {
	case "browser-frame":
		return Failure("bot/not-found", "This Bot has no open browser")
	case "browser-result":
		return Success(false)
	case "browser-wait":
		if str(body["clientId"]) == "" {
			return Failure("bot/invalid", "A browser poll needs a clientId")
		}
		timer := time.NewTimer(20 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
			return Success(object{"requests": []any{}, "holds": object{}})
		case <-v.ctx.Done():
			return Failure("bot/unavailable", "Browser poll cancelled")
		}
	default:
		panic("unregistered browser endpoint")
	}
}

func (s *Service) update(v *readView, caller Caller, endpoint string, body object) Reply {
	mode := str(body["mode"])
	if endpoint == "update-settings" && !slices.Contains(updateModes, mode) {
		return Failure("bot/invalid", "Choose an update mode")
	}
	disabled := s.config.DisableUpdateCheck || v.setting("host-features")["updateCheck"] == false
	if fn := s.config.External.Update; fn != nil && !disabled {
		return fn(v.ctx, endpoint, mode)
	}
	if endpoint == "dsh-update-install" || endpoint == "update-install" {
		return Failure("bot/refused", "No compatible update is available.")
	}
	saved := v.setting("update-settings")
	effective := firstString(saved["mode"], "notify")
	if endpoint == "update-settings" && mode != effective {
		return Failure("bot/read-only", readOnlyReason)
	}
	result := object{
		"name": "dsh-godbot", "current": s.config.Version, "enabled": false, "mode": effective,
		"repoUrl": "https://github.com/renjiegod/godbot", "source": "unknown", "phase": "idle", "available": false,
		"checkedAt": 0, "checking": false, "checkFailed": false, "error": nil, "installed": nil,
		"latest": nil, "notes": "", "notesUrl": "https://github.com/renjiegod/godbot/releases",
	}
	if endpoint == "update-check" {
		result["dsh"] = object{"current": nil, "verified": nil, "kind": "npm", "blockedBy": nil,
			"checkedAt": 0, "checking": false, "phase": "idle", "installed": nil, "error": nil, "available": false}
		if caller == BrowserOwner {
			result["canRestartDsh"] = false
			result["restart"] = object{"boot": s.boot, "work": []any{}}
		}
	}
	return Success(result)
}

func computerView(ws *workspace) object {
	bots := object{}
	for _, bot := range ws.all("bots") {
		settings := obj(bot["computer"])
		bots[str(bot["id"])] = object{
			"level": firstString(settings["level"], "background"), "apps": nonNull(settings["apps"], object{}),
		}
	}
	return object{"enabled": yes(obj(ws.fields["computer"])["enabled"]), "macos": runtime.GOOS == "darwin",
		"provider": object{"state": "off"}, "bots": bots}
}
