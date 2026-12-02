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
func (r *Runtime) UpdateGate(delay time.Duration, action func() error) (waiting []update.Waiting, ran bool, err error) {
	r.engine.WithUpdateActivity(func(activity turns.UpdateActivity) {
		terminals := r.terminals
		terminals.mu.Lock()
		defer terminals.mu.Unlock()
		for _, reason := range []update.Waiting{
			{Kind: "turns", Count: activity.Turns},
			{Kind: "background", Count: activity.Background},
			{Kind: "terminals", Count: max(len(terminals.opening), len(terminals.claims))},
		} {
			if reason.Count != 0 {
				waiting = append(waiting, reason)
			}
		}
		if len(waiting) != 0 {
			return
		}
		last := activity.LastActivity
		if terminals.updateActivityAt.After(last) {
			last = terminals.updateActivityAt
		}
		if r.cfg.Now().Sub(last) < delay {
			waiting = append(waiting, update.Waiting{Kind: "idle"})
			return
		}
		if action != nil {
			ran, err = true, action()
		}
	})
	return waiting, ran, err
}

func (r *Runtime) update(ctx context.Context, caller team.Caller, endpoint string, body object) (team.Reply, bool) {
	if r.updater == nil {
		return team.Reply{}, false
	}
	if !caller.IsOwner() {
		return team.Failure("bot/refused", "Only the profile owner can update the host."), true
	}
	switch endpoint {
	case "update-check":
		return team.Success(r.updater.Check(body["fresh"] == true)), true
	case "update-settings":
		mode := str(body["mode"])
		if !update.ValidMode(mode) {
			return team.Failure("bot/invalid", "Choose an update mode"), true
		}
		value, err := r.updater.SetMode(ctx, mode)
		return reply(value, err), true
	case "update-install":
		value, ok := r.updater.Install()
		if !ok {
			return team.Failure("bot/refused", "No compatible update is available."), true
		}
		return team.Success(value), true
	}
	return team.Reply{}, false
}
