package host

import (
	"context"

	"github.com/renjiegod/godbot/internal/computer"
	"github.com/renjiegod/godbot/internal/team"
)

type desktopPermissions interface {
	DesktopPermissionStatus(context.Context) (computer.NativeDesktopPermissions, error)
	DesktopRequestPermission(context.Context, computer.DesktopPermission) (bool, error)
	DesktopOpenPermissionSettings(context.Context, computer.DesktopPermission) (bool, error)
}

func (r *Runtime) desktopPermissionEndpoint(ctx context.Context, caller team.Caller, endpoint string, body object) team.Reply {
	provider, available := r.cfg.ComputerService.(desktopPermissions)
	if endpoint == "computer-system-status" {
		if caller != team.BrowserOwner || !available {
			return team.Success(nil)
		}
		status, err := provider.DesktopPermissionStatus(ctx)
		if err != nil {
			return team.Success(nil)
		}
		return team.Success(object{"accessibility": status.Accessibility, "screenRecording": status.ScreenRecording,
			"console": status.Console, "managedComputerHost": true})
	}
	if caller != team.BrowserOwner {
		return team.Failure("bot/refused", "Computer permissions require the profile browser.")
	}
	if !available {
		return team.Failure("bot/refused", "System permissions are not available here")
	}
	permission := computer.DesktopAccessibility
	if str(body["permission"]) == string(computer.DesktopScreenRecording) {
		permission = computer.DesktopScreenRecording
	}
	action := provider.DesktopRequestPermission
	if endpoint == "computer-open-settings" {
		action = provider.DesktopOpenPermissionSettings
	}
	ok, err := action(ctx, permission)
	if err != nil {
		return team.Failure("bot/refused", err.Error())
	}
	return team.Success(ok)
}
