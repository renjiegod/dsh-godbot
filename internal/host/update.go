package host

import (
	"context"
	"time"

	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
	"github.com/renjiegod/godbot/internal/update"
)

// SetUpdater attaches the standalone updater before serving requests.
func (r *Runtime) SetUpdater(controller *update.Controller) { r.updater = controller }

// UpdateGate serializes activation with turn admission and native terminal
// acquisition. The executable is staged and verified before acquiring the gate.
func (r *Runtime) UpdateGate(delay time.Duration, action func() error) ([]update.Waiting, bool, error) {
	return r.updateGate(delay, action, false, false)
}

// ManagedUpdateGate also drains scheduler and external admissions after a
// successful activation, leaving the old process ready to exit gracefully.
func (r *Runtime) ManagedUpdateGate(delay time.Duration, interrupt bool, action func() error) (waiting []update.Waiting, ran bool, err error) {
	if !r.updateDrain.TryLock() {
		return []update.Waiting{{Kind: "requests", Count: 1}}, false, nil
	}
	defer r.updateDrain.Unlock()
	acquired, automation := r.sched.WithUpdateDrain(interrupt, func() bool {
		waiting, ran, err = r.updateGate(delay, action, true, interrupt)
		r.updateDraining = ran && err == nil
		return r.updateDraining
	})
	if automation > 0 {
		return []update.Waiting{{Kind: "automation", Count: automation}}, false, nil
	}
	if !acquired {
		return []update.Waiting{{Kind: "requests", Count: 1}}, false, nil
	}
	return waiting, ran, err
}

func (r *Runtime) updateGate(delay time.Duration, action func() error, managed, interrupt bool) (waiting []update.Waiting, ran bool, err error) {
	r.engine.WithUpdateActivity(func(activity turns.UpdateActivity) bool {
		terminals := r.terminals
		terminals.mu.Lock()
		defer terminals.mu.Unlock()
		r.sides.mu.Lock()
		defer r.sides.mu.Unlock()
		activity.Background += len(r.sides.flights)
		last := activity.LastActivity
		if r.sides.lastActivity.After(last) {
			last = r.sides.lastActivity
		}
		if r.set != nil {
			background, at := r.set.Jobs().UpdateActivity()
			activity.Background += background
			if at.After(last) {
				last = at
			}
		}
		for _, reason := range []update.Waiting{
			{Kind: "turns", Count: activity.Turns},
			{Kind: "background", Count: activity.Background},
			{Kind: "terminals", Count: max(len(terminals.opening), len(terminals.claims))},
		} {
			if reason.Count != 0 {
				waiting = append(waiting, reason)
			}
		}
		if !interrupt && len(waiting) != 0 {
			return false
		}
		if terminals.updateActivityAt.After(last) {
			last = terminals.updateActivityAt
		}
		if delay > 0 && r.cfg.Now().Sub(last) < delay {
			waiting = append(waiting, update.Waiting{Kind: "idle"})
			return false
		}
		if action != nil {
			ran, err = true, action()
		}
		if managed && ran && err == nil {
			terminals.stopping = true
			return true
		}
		return false
	})
	return waiting, ran, err
}

func (r *Runtime) update(ctx context.Context, caller team.Caller, endpoint string, body object) (team.Reply, bool) {
	restart := endpoint == "update-restart" || endpoint == "update-restart-cancel"
	if restart && caller != team.BrowserOwner {
		return team.Failure("bot/forbidden", "Restarting requires the profile browser."), true
	}
	if r.updater == nil {
		return team.Reply{}, false
	}
	if !caller.IsOwner() {
		return team.Failure("bot/refused", "Only the profile owner can update the host."), true
	}
	switch endpoint {
	case "update-check":
		value := r.updater.Check(body["fresh"] == true)
		if caller == team.BrowserOwner {
			canRestart, restart := r.updater.RestartStatus()
			value["canRestartDsh"], value["restart"] = canRestart, r.browserRestartView(restart, canRestart)
			value["canInterruptRestart"] = canRestart
		}
		return team.Success(value), true
	case "update-settings":
		mode := str(body["mode"])
		if !update.ValidMode(mode) {
			return team.Failure("bot/invalid", "Choose an update mode"), true
		}
		value, err := r.updater.SetMode(ctx, mode)
		return reply(value, err), true
	case "update-restart", "update-restart-cancel":
		var restart update.RestartStatus
		var err error
		if endpoint == "update-restart" {
			mode, present := body["mode"]
			switch {
			case !present || mode == "when-idle":
				restart, err = r.updater.RequestRestart(false, false)
			case mode == "now":
				restart, err = r.updater.RequestRestart(true, body["interrupt"] == true)
			default:
				return team.Failure("bot/invalid", "Choose when Godbot should restart."), true
			}
		} else {
			restart, err = r.updater.CancelRestart()
		}
		if err != nil {
			return team.Failure("bot/refused", err.Error()), true
		}
		return team.Success(r.browserRestartView(restart, true)), true
	case "update-install":
		value, ok := r.updater.Install()
		if !ok {
			return team.Failure("bot/refused", "No compatible update is available."), true
		}
		return team.Success(value), true
	}
	return team.Reply{}, false
}

// A restart uses the same boot identifier the browser's feed uses.
func (r *Runtime) browserRestartView(view update.RestartStatus, includeWork bool) update.RestartStatus {
	if r.teamService != nil {
		view.Boot = r.teamService.BootID()
	}
	if includeWork && len(view.Work) == 0 {
		work, _, _ := r.UpdateGate(0, nil)
		if len(work) != 0 {
			view.Work = work
		}
	}
	return view
}
