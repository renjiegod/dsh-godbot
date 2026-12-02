package host

import (
	"testing"
	"time"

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
