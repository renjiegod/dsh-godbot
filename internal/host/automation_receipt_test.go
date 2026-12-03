package host

import (
	"testing"

	"github.com/renjiegod/godbot/internal/team"
)

func TestRoutineCreateRetriesAcrossReceiptFailuresAndRestart(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	bot, err := r.createBot(ctx, botOptions{name: "Worker"})
	if err != nil {
		t.Fatal(err)
	}
	request := object{"requestId": "build-check", "title": "Build status", "instructions": "Check the build",
		"target":  object{"id": bot["id"], "kind": "task"},
		"trigger": object{"kind": "schedule", "when": object{"kind": "interval", "minutes": 60}}}
	exec := func(sql string) {
		t.Helper()
		if _, err := r.home.Main.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	count := func(want int) {
		t.Helper()
		rows, err := r.home.ReadRecords(ctx, "nativeRoutines")
		if err != nil || len(rows) != want {
			t.Fatalf("stored routines = %d, want %d: %v", len(rows), want, err)
		}
	}
	create := func() team.Reply {
		reply, _ := r.Write(ctx, team.BrowserOwner, "automation-create", request)
		return reply
	}
	// Losing the scheduler's receipt must roll back the runnable task too.
	exec(`CREATE TRIGGER reject_receipt BEFORE INSERT ON records WHEN NEW.collection='receipts'
		BEGIN SELECT RAISE(FAIL,'receipt write failed'); END`)
	if got := create(); got.OK {
		t.Fatal("create succeeded despite failed receipt")
	}
	count(0)
	exec("DROP TRIGGER reject_receipt")

	// The outer response can still be lost after the scheduler commits both
	// the routine and its receipt. A new process must return the original ID.
	exec(`CREATE TRIGGER reject_setup_result BEFORE INSERT ON records
		WHEN NEW.collection='automationSetupRequests' AND json_type(NEW.data,'$.result')='object'
		BEGIN SELECT RAISE(FAIL,'setup result unavailable'); END`)
	first := create()
	if !first.OK {
		t.Fatal(first.Error)
	}
	want := str(obj(*first.Value)["id"])
	count(1)
	exec("DROP TRIGGER reject_setup_result")
	r.Close()
	r, err = Open(ctx, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	for range 2 {
		got := create()
		if !got.OK || want == "" || str(obj(*got.Value)["id"]) != want {
			t.Fatalf("expected the original routine %s, got %+v", want, got)
		}
		count(1)
	}
	// Older releases could leave an outer reservation after a crash. A
	// matching inner receipt identifies its task. Without it, the original
	// task may already exist, so creating another one would be ambiguous.
	const legacyPending = `UPDATE records SET data=json_remove(data,'$.result','$.atomicRoutine')
		WHERE collection='automationSetupRequests' AND id='godbot-workspace/build-check'`
	exec(legacyPending)
	if got := create(); !got.OK || str(obj(*got.Value)["id"]) != want {
		t.Fatalf("older receipt did not replay the original task: %+v", got)
	}
	count(1)
	exec(legacyPending)
	exec("DELETE FROM records WHERE collection='receipts' AND id='bot-tasks/build-check'")
	if got := create(); got.OK {
		t.Fatal("an older reservation without a receipt created another task")
	}
	count(1)
	request["instructions"] = "A different task"
	if got := create(); got.OK {
		t.Fatal("a different routine reused the same request ID")
	}
	count(1)
}
