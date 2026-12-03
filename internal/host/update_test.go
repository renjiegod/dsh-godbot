package host

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/schedule"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
)

func TestUpdateGateWaitsAfterNativeTerminalHandsBack(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	r := &Runtime{cfg: Config{Now: clock}, engine: turns.New(turns.Config{Now: clock})}
	r.terminals = newBotTerminals(r)
	delay := 2 * time.Minute
	called := 0
	action := func() error { called++; return nil }
	now = now.Add(delay)
	claim, err := r.terminals.reserve("part")
	if err != nil {
		t.Fatal(err)
	}
	waiting, ran, err := r.UpdateGate(delay, action)
	if err != nil || ran || len(waiting) != 1 || waiting[0].Kind != "terminals" {
		t.Fatalf("live terminal gate: %v %t %v", waiting, ran, err)
	}
	r.terminals.releaseClaim("part", claim)
	now = now.Add(delay - time.Millisecond)
	waiting, ran, err = r.UpdateGate(delay, action)
	if err != nil || ran || len(waiting) != 1 || waiting[0].Kind != "idle" {
		t.Fatalf("post-handback gate: %v %t %v", waiting, ran, err)
	}
	now = now.Add(time.Millisecond)
	waiting, ran, err = r.UpdateGate(delay, action)
	if err != nil || !ran || len(waiting) != 0 || called != 1 {
		t.Fatalf("quiescent gate: %v %t %v", waiting, ran, err)
	}
}

func TestManagedUpdateStopsAdmissionAfterCurrentRequests(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	r := &Runtime{cfg: Config{Now: clock}, engine: turns.New(turns.Config{Now: clock}), sched: schedule.New(schedule.Config{Now: clock})}
	t.Cleanup(r.sched.Close)
	r.terminals = newBotTerminals(r)
	delay := 2 * time.Minute
	now = now.Add(delay)
	called := 0
	action := func() error { called++; return nil }
	r.updateDrain.RLock()
	waiting, ran, err := r.ManagedUpdateGate(delay, false, action)
	r.updateDrain.RUnlock()
	if err != nil || ran || len(waiting) != 1 || waiting[0].Kind != "requests" || called != 0 {
		t.Fatalf("request in progress: %v %t %v", waiting, ran, err)
	}
	waiting, ran, err = r.ManagedUpdateGate(delay, false, action)
	if err != nil || !ran || len(waiting) != 0 || called != 1 {
		t.Fatalf("managed activation: %v %t %v", waiting, ran, err)
	}
	reply, handled := r.Write(context.Background(), team.BrowserOwner, "send", nil)
	if !handled || reply.OK || reply.Error == nil || reply.Error.Code != "bot/refused" {
		t.Fatal("the draining host admitted a team write")
	}
	if _, err := r.terminals.reserve("new"); err == nil {
		t.Fatal("the draining host admitted a terminal")
	}
}

func TestScheduledUpdateRestartRequiresBrowser(t *testing.T) {
	r := &Runtime{}
	for _, caller := range []team.Caller{0, team.PhoneOwner, team.RemotePeer} {
		for _, endpoint := range []string{"update-restart", "update-restart-cancel"} {
			value, handled := r.Write(t.Context(), caller, endpoint, object{"mode": "now", "interrupt": true})
			if !handled || value.Error == nil || value.Error.Code != "bot/forbidden" {
				t.Fatalf("caller %d could use %s: %+v", caller, endpoint, value)
			}
		}
	}
}

func TestImmediateUpdateRequiresConfirmationToCloseNativeTerminal(t *testing.T) {
	r := &Runtime{cfg: Config{Now: time.Now}, engine: turns.New(turns.Config{}), sched: schedule.New(schedule.Config{})}
	t.Cleanup(r.sched.Close)
	r.terminals = newBotTerminals(r)
	claim, err := r.terminals.reserve("open")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.terminals.releaseClaim("open", claim) })

	failed := errors.New("test activation failure")
	activate := func() error { return failed }
	waiting, ran, err := r.ManagedUpdateGate(0, false, activate)
	if ran || err != nil || len(waiting) != 1 || waiting[0].Kind != "terminals" {
		t.Fatalf("unconfirmed interruption: %v %t %v", waiting, ran, err)
	}
	if _, ran, err := r.ManagedUpdateGate(0, true, activate); !ran || !errors.Is(err, failed) || r.updateDraining {
		t.Fatalf("failed activation started draining: %t %v", ran, err)
	}
	if _, ran, err := r.ManagedUpdateGate(0, true, func() error { return nil }); !ran || err != nil || !r.updateDraining {
		t.Fatalf("confirmed interruption: %t %v", ran, err)
	}
	if _, err := r.terminals.reserve("new"); err == nil {
		t.Fatal("the draining host admitted a terminal")
	}
}
