package schedule

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/store"
)

// --- fakes ---------------------------------------------------------------------------

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type delivery struct{ session, text, id string }

// fakeTeam is the team runtime the scheduler delivers into.
type fakeTeam struct {
	mu        sync.Mutex
	sessions  map[string]bool
	archived  map[string]bool
	delivered []delivery
	notices   []delivery
	idle      map[string]chan struct{} // closed when the session's turn ends
	pending   map[string]string        // session → message still waiting in its inbox
	n         int
	fail      error
	bots      map[string]string // id → name
}

func newFakeTeam(sessions ...string) *fakeTeam {
	f := &fakeTeam{sessions: map[string]bool{}, archived: map[string]bool{}, idle: map[string]chan struct{}{},
		pending: map[string]string{}, bots: map[string]string{"bot-1": "Worker", "bot-2": "Lead"}}
	for _, s := range sessions {
		f.sessions[s] = true
	}
	return f
}

func (f *fakeTeam) Deliver(_ context.Context, session, text string) (string, <-chan struct{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return "", nil, f.fail
	}
	f.n++
	id := fmt.Sprintf("message-%d", f.n)
	f.delivered = append(f.delivered, delivery{session, text, id})
	done := make(chan struct{})
	f.idle[session] = done
	return id, done, nil
}

func (f *fakeTeam) finish(session string) {
	f.mu.Lock()
	done := f.idle[session]
	delete(f.idle, session)
	f.mu.Unlock()
	if done != nil {
		close(done)
	}
}

func (f *fakeTeam) Outstanding(_ context.Context, session, messageID string) (bool, <-chan struct{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pending[session] != messageID {
		return false, nil, nil
	}
	delete(f.pending, session)
	f.delivered = append(f.delivered, delivery{session, "(requeued)", messageID})
	done := make(chan struct{})
	f.idle[session] = done
	return true, done, nil
}

func (f *fakeTeam) Check(_ context.Context, session string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.sessions[session] || f.archived[session] {
		return &InputError{Code: CodeInvalidRule, Message: "Session " + session + " does not exist."}
	}
	return nil
}

func (f *fakeTeam) Archived(session string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.archived[session]
}

func (f *fakeTeam) Notify(_ context.Context, session, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notices = append(f.notices, delivery{session: session, text: text})
}

func (f *fakeTeam) noticed() []delivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]delivery(nil), f.notices...)
}

func (f *fakeTeam) deliveries() []delivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]delivery(nil), f.delivered...)
}

func (f *fakeTeam) Member(address string) (string, bool) {
	for id, name := range f.bots {
		if id == address || strings.EqualFold(name, address) {
			return id, true
		}
	}
	return "", false
}

func (f *fakeTeam) Lead() string { return "bot-2" }

func (f *fakeTeam) Targets() []map[string]any {
	return []map[string]any{{"id": "bot/bot-1", "name": "Worker"}}
}

// fakeRuns starts runs and records them with their receipts, in one transaction.
type fakeRuns struct {
	home *store.Home
	mu   sync.Mutex
	runs []Assignment
	n    int
}

func (r *fakeRuns) Assign(ctx context.Context, req Assignment) (RunResult, error) {
	r.mu.Lock()
	r.n++
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", r.n)
	r.runs = append(r.runs, req)
	r.mu.Unlock()
	err := r.home.Write(ctx, func(w *store.WriteTx) error {
		if err := w.PutRecord("automationRuns", id, json.RawMessage(`{"id":"`+id+`"}`)); err != nil {
			return err
		}
		if req.Receipt != nil {
			return req.Receipt(w, id)
		}
		return nil
	})
	return RunResult{RunID: id, TeamID: TeamID}, err
}

func (r *fakeRuns) StartWorkflow(context.Context, WorkflowStart) (RunResult, error) {
	return RunResult{}, ErrRunsUnavailable
}

func (r *fakeRuns) Inspect(_ context.Context, _, runID string, _ bool) (map[string]any, error) {
	return map[string]any{"runId": runID, "rootTaskId": "task-" + runID[len(runID)-4:], "state": "running", "reason": "Godbot work in progress"}, nil
}

func (r *fakeRuns) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runs)
}

type harness struct {
	t      *testing.T
	home   *store.Home
	clock  *fakeClock
	team   *fakeTeam
	runs   *fakeRuns
	s      *Scheduler
	ids    int
	github string
}

func newHarness(t *testing.T, sessions ...string) *harness {
	t.Helper()
	home, err := store.OpenHome(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	h := &harness{t: t, home: home, clock: &fakeClock{now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		team: newFakeTeam(sessions...), runs: &fakeRuns{home: home}}
	h.open()
	return h
}

func (h *harness) open() {
	h.s = New(Config{Home: h.home, Deliver: h.team, Team: h.team, Runs: h.runs, Now: h.clock.Now,
		NewID: func() string {
			h.ids++
			return fmt.Sprintf("00000000-0000-4000-9000-%012d", h.ids)
		},
		// The test drives: the timer never fires on its own.
		AfterFunc: func(time.Duration, func()) Timer { return stopped{} },
		GitHubAPI: h.github, AutomationListen: "127.0.0.1:0"})
	if err := h.s.Start(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(h.s.Close)
}

type stopped struct{}

func (stopped) Stop() bool { return false }

// drive runs one scheduler pass now and returns the next obligation.
func (h *harness) drive() (time.Time, bool) {
	h.t.Helper()
	var next int64
	var ok bool
	if err := h.s.serialize(context.Background(), func(ctx context.Context) error {
		next, ok = h.s.drive(ctx)
		return nil
	}); err != nil {
		h.t.Fatal(err)
	}
	return time.UnixMilli(next).UTC(), ok
}

func (h *harness) settle() {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		busy := false
		for _, task := range h.s.Tasks.all() {
			busy = busy || h.s.Tasks.ExecutionActive(task.Record.ID)
		}
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatal("an execution slot was never released")
}

func every(minutes int64) Timing {
	seconds := minutes * 60
	return Timing{Kind: "every", EverySeconds: &seconds}
}

// --- conversation schedules ----------------------------------------------------------

func TestADueTaskCatchesUpOnceAfterDowntime(t *testing.T) {
	h := newHarness(t, "s1")
	task, err := h.s.Tasks.Create(context.Background(), CreateRequest{Title: "Hourly", Prompt: "check the build", Timing: every(60), SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if next, ok := h.drive(); !ok || next.Format(time.RFC3339) != "2026-12-01T01:00:00Z" {
		t.Fatalf("armed for %s %v", next, ok)
	}
	if len(h.team.deliveries()) != 0 {
		t.Fatal("delivered before it was due")
	}
	// The host is down for ten hours: one delivery, for the latest missed hour.
	h.s.Close()
	h.clock.advance(10*time.Hour + 20*time.Minute)
	h.open()
	h.drive()
	got := h.team.deliveries()
	if len(got) != 1 {
		t.Fatalf("%d deliveries after downtime, want 1", len(got))
	}
	if !strings.Contains(got[0].text, "[SCHEDULE REMINDER BATCH]") || !strings.Contains(got[0].text, `"occurrence_at":"2026-12-01T10:00:00.000Z"`) ||
		!strings.Contains(got[0].text, `"reminder_prompt":"check the build"`) {
		t.Fatalf("reminder text: %s", got[0].text)
	}
	saved, _ := h.s.Tasks.Get(task.Record.ID)
	if saved.Record.ScheduledAt != "2026-12-01T11:00:00.000Z" || saved.LastDelivery == nil || saved.LastDelivery.MessageID != got[0].id {
		t.Fatalf("after catch-up: %+v", saved)
	}
	// The slot is held until the Bot is idle; a second pass sends nothing more.
	if !h.s.Tasks.ExecutionActive(task.Record.ID) {
		t.Fatal("no execution slot")
	}
	h.drive()
	if len(h.team.deliveries()) != 1 {
		t.Fatal("delivered twice")
	}
	h.team.finish("s1")
	h.settle()
	page, err := h.s.Tasks.History(task.Record.ID, 20, "")
	if err != nil || len(page.Records) != 1 || page.Records[0]["prompt"] != "check the build" {
		t.Fatalf("history %+v %v", page, err)
	}
}

func TestOneShotAndBatches(t *testing.T) {
	h := newHarness(t, "s1", "s2")
	ctx := context.Background()
	at := Timing{Kind: "at", At: "2026-12-01T00:30:00Z"}
	once, _ := h.s.Tasks.Create(ctx, CreateRequest{Title: "Once", Prompt: "remind", Timing: at, SessionID: "s1"})
	a, _ := h.s.Tasks.Create(ctx, CreateRequest{Title: "A", Prompt: "a", Timing: every(30), SessionID: "s2"})
	b, _ := h.s.Tasks.Create(ctx, CreateRequest{Title: "B", Prompt: "b", Timing: every(30), SessionID: "s2"})
	h.clock.advance(31 * time.Minute)
	h.drive()
	got := h.team.deliveries()
	if len(got) != 2 {
		t.Fatalf("%d messages, want the one-shot and one batch", len(got))
	}
	for _, d := range got {
		switch d.session {
		case "s1":
			if !strings.HasPrefix(d.text, "[SCHEDULE REMINDER]\nThis is a scheduled message from the user\nschedule_id_json: \""+once.Record.ID+"\"") {
				t.Fatalf("one-shot text %q", d.text)
			}
		case "s2":
			if !strings.Contains(d.text, a.Record.ID) || !strings.Contains(d.text, b.Record.ID) {
				t.Fatalf("batch text %q", d.text)
			}
		}
	}
	ended, _ := h.s.Tasks.Get(once.Record.ID)
	if ended.Status != StatusEnded {
		t.Fatalf("a delivered one-shot is %s", ended.Status)
	}
}

func TestEditsPauseRunAndConflicts(t *testing.T) {
	h := newHarness(t, "s1", "s2")
	ctx := context.Background()
	task, _ := h.s.Tasks.Create(ctx, CreateRequest{Title: "Daily", Prompt: "p", SessionID: "s1",
		Timing: Timing{Kind: "cron", Cron: &CronSpec{Expression: "15 9 1 6 *", TimeZone: "Asia/Taipei"}}})
	paused := false
	edited, err := h.s.Tasks.Edit(ctx, EditRequest{ID: task.Record.ID, Patch: Patch{Active: &paused}, ExpectedUpdatedAt: &task.UpdatedAt})
	if err != nil || edited.Status != StatusPaused || edited.Record.ScheduledAt != task.Record.ScheduledAt {
		t.Fatalf("pause: %+v %v", edited, err)
	}
	stale := task.UpdatedAt
	prompt := "stale"
	var miss *Miss
	if _, err := h.s.Tasks.Edit(ctx, EditRequest{ID: task.Record.ID, Patch: Patch{Prompt: &prompt}, ExpectedUpdatedAt: &stale}); !errors.As(err, &miss) || miss.Code != CodeConflict {
		t.Fatalf("stale edit: %v", err)
	}
	// Run now on a paused task: delivered, the occurrence and status stay.
	ran, err := h.s.Tasks.Run(ctx, task.Record.ID)
	if err != nil || ran.Status != StatusPaused || ran.Record.ScheduledAt != task.Record.ScheduledAt || ran.LastDelivery == nil {
		t.Fatalf("run: %+v %v", ran, err)
	}
	if _, err := h.s.Tasks.Run(ctx, task.Record.ID); !errors.As(err, &miss) || miss.Code != CodeExecutionPending {
		t.Fatalf("a second run while the first runs: %v", err)
	}
	h.team.finish("s1")
	h.settle()
	entry := h.s.Tasks.Entry(mustGet(t, h, task.Record.ID))
	if entry["deliveryFloorEndsAt"] == nil {
		t.Fatalf("no delivery floor: %v", entry)
	}
	if _, err := h.s.Tasks.Run(ctx, task.Record.ID); !errors.As(err, &miss) || miss.Code != CodeExecutionPending {
		t.Fatalf("a run inside the delivery floor: %v", err)
	}
	// A fresh part takes the task over; the archive stop leaves nothing behind.
	if err := h.s.Tasks.Retarget(ctx, "s1", "s2"); err != nil {
		t.Fatal(err)
	}
	moved := mustGet(t, h, task.Record.ID)
	if moved.SessionTarget() != "s2" || moved.Record.ScheduledAt != task.Record.ScheduledAt {
		t.Fatalf("retarget: %+v", moved)
	}
	active := true
	if _, err := h.s.Tasks.Edit(ctx, EditRequest{ID: task.Record.ID, Patch: Patch{Active: &active}}); err != nil {
		t.Fatal(err)
	}
	if err := h.s.Tasks.StopSession(ctx, "s2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.s.Tasks.Get(task.Record.ID); ok {
		t.Fatal("the archive stop kept an active task")
	}
	h.s.Close() // drains the notices
	notices := h.team.noticed()
	// The archive stop tells the other involved sessions, not the archived one.
	var changes []string
	for _, n := range notices {
		if !strings.HasPrefix(n.text, "[SCHEDULE CHANGE]\n") {
			t.Fatalf("notice %q", n.text)
		}
		changes = append(changes, n.session+" "+n.text[strings.Index(n.text, "change: ")+8:strings.Index(n.text, "\nschedule_id_json")])
	}
	if changes[0] != "s1 created" || changes[len(changes)-1] != "s1 deleted" {
		t.Fatalf("change notices: %v", changes)
	}
}

func mustGet(t *testing.T, h *harness, id string) Task {
	t.Helper()
	task, ok := h.s.Tasks.Get(id)
	if !ok {
		t.Fatalf("task %s is gone", id)
	}
	return task
}

func TestARestartRequeuesAnUnreadDelivery(t *testing.T) {
	h := newHarness(t, "s1")
	ctx := context.Background()
	task, _ := h.s.Tasks.Create(ctx, CreateRequest{Title: "Hourly", Prompt: "p", Timing: every(60), SessionID: "s1"})
	h.clock.advance(61 * time.Minute)
	h.drive()
	first := h.team.deliveries()[0]
	// The host stops before the Bot read it; the message still waits in the inbox.
	h.s.Close()
	h.team.mu.Lock()
	h.team.pending["s1"] = first.id
	h.team.mu.Unlock()
	h.clock.advance(60 * time.Minute)
	h.open()
	h.drive()
	got := h.team.deliveries()
	if len(got) != 2 || got[1].text != "(requeued)" || got[1].id != first.id {
		t.Fatalf("after restart: %+v", got)
	}
	if !h.s.Tasks.ExecutionActive(task.Record.ID) {
		t.Fatal("the recovered delivery holds no slot")
	}
}

func TestStoredUnitsKeepTheDshFormat(t *testing.T) {
	h := newHarness(t, "s1")
	legacy := `{"unit":{"name":"schedule","version":1},"global":null,"tables":{"tasks":{"schedule-old":{
		"record":{"id":"schedule-old","kind":"every","title":"Old","prompt":"p","everySeconds":120,"scheduledAt":"2026-12-01T00:02:00.000Z"},
		"sessionId":"s1","status":"inactive","lastDelivery":{"scheduledAt":"2026-11-30T00:00:00.000Z","deliveredAt":"2026-11-30T00:00:01.000Z","messageId":"m-1"}}}}}`
	if err := h.home.Write(context.Background(), func(w *store.WriteTx) error { return w.PutStorage("schedule", json.RawMessage(legacy)) }); err != nil {
		t.Fatal(err)
	}
	h.s.Close()
	h.open()
	old := mustGet(t, h, "schedule-old")
	if old.Status != StatusEnded || old.SessionTarget() != "s1" || !old.DeliveryHistory.EarlierRecordsUnavailable ||
		len(old.DeliveryHistory.Records) != 1 || old.DeliveryHistory.Records[0].TargetSessionID != "s1" {
		t.Fatalf("legacy decode: %+v", old)
	}
	if _, err := h.s.Tasks.Create(context.Background(), CreateRequest{Title: "New", Prompt: "p", Timing: every(60), SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := h.home.ReadStorage(context.Background(), "schedule")
	var unit struct {
		Unit   map[string]any            `json:"unit"`
		Tables map[string]map[string]any `json:"tables"`
	}
	if err := json.Unmarshal(raw, &unit); err != nil || unit.Unit["version"] != float64(2) || len(unit.Tables["tasks"]) != 2 {
		t.Fatalf("stored unit %s", raw)
	}
}

// --- routines --------------------------------------------------------------------------

func TestRoutinesDispatchOnceAndRecordHistory(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	created, err := h.s.Routines.Owner(ctx, map[string]any{"action": "automation.routine.create", "title": "Build check",
		"criteria": "List the build numbers", "ownerId": "worker", "target": "member",
		"schedule": map[string]any{"kind": "interval", "minutes": float64(30)}})
	if err != nil {
		t.Fatal(err)
	}
	row := created.(map[string]any)
	id := str(row["id"])
	if row["ownerId"] != "bot-1" || row["history"] != nil {
		t.Fatalf("created %v", row)
	}
	// Six hours down: one scheduled run for the first missed slot, and the plan
	// goes on from the next original slot.
	h.clock.advance(6*time.Hour + 10*time.Minute)
	h.drive()
	if h.runs.count() != 1 {
		t.Fatalf("%d runs after downtime, want 1", h.runs.count())
	}
	if origin := h.runs.runs[0].Origin; origin.Kind != "schedule" || origin.TriggerID != id || !origin.Unattended {
		t.Fatalf("origin %+v", origin)
	}
	history, _ := h.s.Routines.Owner(ctx, map[string]any{"action": "automation.routine.history", "id": id})
	items := history.(map[string]any)["items"].([]any)
	first := items[0].(map[string]any)
	if len(items) != 1 || first["trigger"] != "scheduled" || first["state"] != "running" || first["dueAt"] != float64(ms(t, "2026-12-01T00:30:00.000Z")) {
		t.Fatalf("history %v", items)
	}
	listed, _ := h.s.Routines.Owner(ctx, map[string]any{"action": "automation.routine.list"})
	plan := listed.(map[string]any)["routines"].([]map[string]any)[0]
	if plan["nextAt"] != float64(ms(t, "2026-12-01T06:30:00.000Z")) {
		t.Fatalf("next %v", plan["nextAt"])
	}
	// Manual runs are idempotent by request id.
	run := map[string]any{"action": "automation.routine.run", "id": id, "requestId": "r-1"}
	a, err := h.s.Routines.Owner(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := h.s.Routines.Owner(ctx, run)
	if h.runs.count() != 2 || fmt.Sprint(a) != fmt.Sprint(b) {
		t.Fatalf("repeated manual run: %v %v (%d runs)", a, b, h.runs.count())
	}
	paused, err := h.s.Routines.Owner(ctx, map[string]any{"action": "automation.routine.pause", "id": id, "revision": plan["revision"]})
	if err != nil || paused.(map[string]any)["status"] != "paused" {
		t.Fatalf("pause %v %v", paused, err)
	}
	if _, err := h.s.Routines.Owner(ctx, map[string]any{"action": "automation.routine.pause", "id": id, "revision": plan["revision"]}); err == nil {
		t.Fatal("a stale revision paused again")
	}
}

func TestARoutineWithoutTaskRunsRecordsTheFailure(t *testing.T) {
	h := newHarness(t)
	h.s.cfg.Runs = noRuns{}
	ctx := context.Background()
	created, err := h.s.Routines.Owner(ctx, map[string]any{"action": "automation.routine.create", "title": "Once",
		"criteria": "c", "ownerId": "bot-1", "schedule": map[string]any{"kind": "once", "at": "2026-12-01T00:05:00Z"}})
	if err != nil {
		t.Fatal(err)
	}
	h.clock.advance(time.Hour)
	h.drive()
	row, _ := h.s.Routines.get(ctx, str(created.(map[string]any)["id"]))
	entry := listOf(row["history"])[0].(map[string]any)
	if row["status"] != "finished" || entry["state"] != "failed" || row["lastError"] == nil {
		t.Fatalf("routine %v", row)
	}
}

// --- the automation API ------------------------------------------------------------------

func call(t *testing.T, method, url, token string, body []byte, headers map[string]string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	data, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

func TestGrantsAndRuns(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	issued, err := h.s.API.Owner(ctx, map[string]any{"action": "automation.grant", "label": "Build runner", "scopes": []any{"run", "inspect"}})
	if err != nil {
		t.Fatal(err)
	}
	grant := issued.(map[string]any)
	url, token := str(grant["url"]), str(grant["token"])
	if !strings.HasPrefix(url, "http://127.0.0.1:") || grant["hash"] != nil {
		t.Fatalf("grant %v", grant)
	}
	run := []byte(`{"title":"Check commit","criteria":"Commit receipt","requestId":"req-1"}`)
	if status, _ := call(t, "POST", url+"/runs", "", run, nil); status != 401 {
		t.Fatalf("no token: %d", status)
	}
	if status, _ := call(t, "POST", url+"/runs", token, run, map[string]string{"Origin": "http://evil.test"}); status != 403 {
		t.Fatalf("browser origin: %d", status)
	}
	status, first := call(t, "POST", url+"/runs", token, run, nil)
	if status != 202 || first["runId"] == nil {
		t.Fatalf("run: %d %v", status, first)
	}
	_, again := call(t, "POST", url+"/runs", token, run, nil)
	if fmt.Sprint(first) != fmt.Sprint(again) || h.runs.count() != 1 {
		t.Fatalf("a repeated request id made another run: %v", again)
	}
	if status, _ := call(t, "POST", url+"/runs", token, []byte(`{"title":"Other","criteria":"c","requestId":"req-1"}`), nil); status != 409 {
		t.Fatalf("same id, other input: %d", status)
	}
	if h.runs.runs[0].OwnerID != "bot-2" || h.runs.runs[0].Origin.Kind != "ci" {
		t.Fatalf("the run went to %+v", h.runs.runs[0])
	}
	if status, view := call(t, "GET", url+"/runs/"+str(first["runId"]), token, nil, nil); status != 200 || view["state"] != "running" {
		t.Fatalf("inspect %d %v", status, view)
	}
	if status, _ := call(t, "GET", url+"/runs/"+str(first["runId"])+"/export", token, nil, nil); status != 403 {
		t.Fatalf("export without the scope: %d", status)
	}
	if status, _ := call(t, "POST", url+"/runs", token, bytes.Repeat([]byte(" "), maxRequestSize+1), nil); status != 413 {
		t.Fatalf("oversized body: %d", status)
	}
	if _, err := h.s.API.Owner(ctx, map[string]any{"action": "automation.revoke", "id": grant["id"]}); err != nil {
		t.Fatal(err)
	}
	if status, _ := call(t, "POST", url+"/runs", token, run, nil); status != 401 {
		t.Fatalf("revoked: %d", status)
	}
}

func sign(key, id string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(id + "\n"))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestSignedWebhooks(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	made, err := h.s.API.Owner(ctx, map[string]any{"action": "automation.hook", "label": "Pipeline", "ownerId": "bot-1",
		"title": "Review webhook", "criteria": "Review attached build"})
	if err != nil {
		t.Fatal(err)
	}
	hook := made.(map[string]any)
	url, key := str(hook["url"]), str(hook["secret"])
	body := []byte(`{"build":"b-1"}`)
	send := func(id string, payload []byte, key string) (int, map[string]any) {
		return call(t, "POST", url, "", payload, map[string]string{"X-Godbot-Delivery": id, "X-Godbot-Signature": sign(key, id, payload)})
	}
	if status, _ := send("d-1", body, "wrong"); status != 401 {
		t.Fatalf("bad signature: %d", status)
	}
	var wg sync.WaitGroup
	results := make([]map[string]any, 2)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, out := send("d-1", body, key)
			if status != 202 {
				t.Errorf("delivery %d", status)
			}
			results[i] = out
		}()
	}
	wg.Wait()
	if fmt.Sprint(results[0]) != fmt.Sprint(results[1]) || h.runs.count() != 1 {
		t.Fatalf("concurrent repeats: %v (%d runs)", results, h.runs.count())
	}
	if event := h.runs.runs[0].Event.(map[string]any); event["build"] != "b-1" || h.runs.runs[0].Origin.Kind != "webhook" {
		t.Fatalf("event %+v", h.runs.runs[0])
	}
	if status, _ := send("d-1", []byte(`{}`), key); status != 409 {
		t.Fatalf("same delivery, other body: %d", status)
	}
	// A restart keeps the receipt.
	h.s.Close()
	h.open()
	url = strings.Replace(url, url[:strings.Index(url, "/hooks/")], h.s.API.URL(), 1)
	if status, out := send("d-1", body, key); status != 202 || fmt.Sprint(out) != fmt.Sprint(results[0]) {
		t.Fatalf("after restart: %d %v", status, out)
	}
	if _, err := h.s.API.Owner(ctx, map[string]any{"action": "automation.pauseHook", "id": hook["id"], "paused": true}); err != nil {
		t.Fatal(err)
	}
	if status, _ := send("d-2", body, key); status != 404 {
		t.Fatalf("paused hook: %d", status)
	}
}

// --- GitHub events -----------------------------------------------------------------------

func TestGitHubEventsStartOneRunPerNewEvent(t *testing.T) {
	var mu sync.Mutex
	events := []map[string]any{{"id": "3", "type": "PushEvent"}, {"id": "2", "type": "IssuesEvent"}, {"id": "1", "type": "PushEvent"}}
	requests := 0
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
		if r.URL.Path != "/repos/acme/app/events" || r.Header.Get("User-Agent") != "dsh-godbot" {
			http.NotFound(w, r)
			return
		}
		etag := fmt.Sprintf(`"%d"`, len(events))
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		_ = json.NewEncoder(w).Encode(events)
	}))
	defer fake.Close()
	home, err := store.OpenHome(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	h := &harness{t: t, home: home, clock: &fakeClock{now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		team: newFakeTeam(), runs: &fakeRuns{home: home}, github: fake.URL}
	h.open()
	ctx := context.Background()
	created, err := h.s.API.Owner(ctx, map[string]any{"action": "automation.githubCreate", "repo": "acme/app", "label": "Pushes",
		"ownerId": "bot-1", "title": "Review push", "criteria": "Record the event id", "eventType": "PushEvent", "includeLatest": true})
	if err != nil {
		t.Fatal(err)
	}
	source := created.(map[string]any)
	if source["lastId"] != "3" || h.runs.count() != 1 || h.runs.runs[0].Event.(map[string]any)["id"] != "3" || source["issue"] != nil {
		t.Fatalf("first poll: %v (%d runs)", source, h.runs.count())
	}
	mu.Lock()
	events = append([]map[string]any{{"id": "5", "type": "PushEvent"}, {"id": "4", "type": "PushEvent"}}, events...)
	mu.Unlock()
	h.clock.advance(2 * time.Minute)
	if _, err := h.s.API.Owner(ctx, map[string]any{"action": "automation.githubPoll", "id": source["id"]}); err != nil {
		t.Fatal(err)
	}
	if h.runs.count() != 3 || h.runs.runs[1].Event.(map[string]any)["id"] != "4" || h.runs.runs[2].Event.(map[string]any)["id"] != "5" {
		t.Fatalf("new events in order: %+v", h.runs.runs)
	}
	// Nothing new: the ETag answers 304 and nothing starts.
	h.clock.advance(2 * time.Minute)
	if _, err := h.s.API.Owner(ctx, map[string]any{"action": "automation.githubPoll", "id": source["id"]}); err != nil {
		t.Fatal(err)
	}
	if h.runs.count() != 3 {
		t.Fatalf("a 304 started runs: %d", h.runs.count())
	}
	if _, err := h.s.API.Owner(ctx, map[string]any{"action": "automation.githubCreate", "repo": "../etc", "label": "x", "ownerId": "bot-1", "title": "t", "criteria": "c"}); err == nil {
		t.Fatal("a malformed repository was accepted")
	}
}
