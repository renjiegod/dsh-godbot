package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/semspec"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// TestSemanticCases runs the internal/tools cases of contracts/semantics/test-cases.md.
func TestSemanticCases(t *testing.T) {
	semspec.Run(t, "internal/tools", map[string]func(*testing.T){
		"SEM-CANCEL-010": testSteerPromotesShell,
		"SEM-SUB-008":    testJobNotices,
		"SEM-SUB-009":    testJobIDsAndLimit,
		"SEM-SUB-010":    testForegroundTimeoutAndAbort,
		"SEM-SUB-011":    testRestartLosesJobs,
		"SEM-APR-001":    testCardAndAnswers,
		"SEM-APR-002":    testPrivateRace,
		"SEM-APR-003":    testGroupSessionAnswers,
		"SEM-APR-004":    testAnswerChecks,
		"SEM-APR-005":    testApprovalCancel,
		"SEM-APR-006":    testPolicyNever,
		"SEM-APR-007":    testExecutionPolicies,
		"SEM-APR-011":    testAutoPresetRefused,
	})
}

func botChat(bot string) SessionInfo { return SessionInfo{Kind: Bot, BotID: bot} }

// promoted decodes a promoted bash result.
func promotedOf(t *testing.T, r loggedResult) ShellResult {
	t.Helper()
	var value ShellResult
	if err := json.Unmarshal(r.Meta, &value); err != nil {
		t.Fatalf("meta %s: %v", r.Meta, err)
	}
	if value.Kind != "promoted" || value.JobID == "" || value.Cwd == "" || value.Output == nil {
		t.Fatalf("not a promoted result: %s", r.Meta)
	}
	return value
}

func noticeCount(h *harness, id string) int {
	n := 0
	for _, kind := range h.userSources(id) {
		if kind == turns.KindToolJobs {
			n++
		}
	}
	return n
}

// SEM-CANCEL-010: a user steer into a private chat moves a running foreground
// bash to the background after a short grace; the step ends, the command goes
// on as a job and its completion arrives as a tool-jobs notice. A job the model
// kills meanwhile gives no notice.
func testSteerPromotesShell(t *testing.T) {
	t.Run("notice", func(t *testing.T) {
		h := newHarness(t)
		chat := h.session("chat", botChat("ada"))
		h.model.say(calls(call("c1", "bash", map[string]any{"description": "Wait then print", "command": "sleep 1.5; echo finished"})),
			say("I will wait for it."), say("Noted."))
		h.prompt(chat, "run it")
		eventually(t, "the command to start", func() bool { return len(h.set.jobs.Running(chat)) == 1 })
		started := time.Now()
		h.steer(chat, "while that runs, tell me a joke")
		r := h.waitResult(chat, "c1")
		value := promotedOf(t, r)
		if waited := time.Since(started); waited > 1400*time.Millisecond {
			t.Fatalf("the steer took %s to end the wait", waited)
		}
		if !strings.Contains(r.text(), "moved to background job "+value.JobID) || value.TimeoutMS <= 0 {
			t.Fatalf("promoted text %q / %+v", r.text(), value)
		}
		// The steer is read in the next step of the same turn, with the result.
		eventually(t, "the job notice", func() bool { return noticeCount(h, chat) == 1 })
		h.settle()
		if turns := len(ofType(h.events(chat), session.TypeTurnStart)); turns != 2 {
			t.Fatalf("turns %d: the idle chat should read the notice in a turn of its own", turns)
		}
		last := h.model.seen()[len(h.model.seen())-1]
		found := false
		for _, m := range last.Messages {
			for _, b := range m.Content {
				found = found || strings.Contains(b.Text, "background job "+value.JobID) && strings.Contains(b.Text, "finished")
			}
		}
		if !found {
			t.Fatal("the notice did not reach the model")
		}
	})
	t.Run("killed", func(t *testing.T) {
		h := newHarness(t)
		chat := h.session("chat", botChat("ada"))
		h.model.say(calls(call("c1", "bash", map[string]any{"description": "Long", "command": "sleep 30"})), say("ok"))
		h.prompt(chat, "run it")
		eventually(t, "the command to start", func() bool { return len(h.set.jobs.Running(chat)) == 1 })
		h.steer(chat, "stop waiting")
		value := promotedOf(t, h.waitResult(chat, "c1"))
		h.settle()
		h.model.say(calls(call("c2", "job_kill", map[string]any{"job_id": value.JobID})), say("killed"))
		h.prompt(chat, "kill it")
		if r := h.waitResult(chat, "c2"); !strings.Contains(r.text(), "requested cancellation of job "+value.JobID) {
			t.Fatalf("job_kill: %q", r.text())
		}
		eventually(t, "the job to settle", func() bool { return len(ofType(h.events(chat), "job/settled")) == 1 })
		h.settle()
		time.Sleep(100 * time.Millisecond)
		if n := noticeCount(h, chat); n != 0 {
			t.Fatalf("%d notices for a job the model killed", n)
		}
	})
	t.Run("group sessions keep the boundary", func(t *testing.T) {
		h := newHarness(t)
		member := h.session("member", SessionInfo{Kind: Bot, BotID: "ada", RoomID: "room"})
		h.model.say(calls(call("c1", "bash", map[string]any{"description": "Wait", "command": "sleep 0.4; echo done"})), say("ok"))
		h.prompt(member, "run it")
		eventually(t, "the command to start", func() bool { return len(h.set.jobs.Running(member)) == 1 })
		h.steer(member, "hello")
		r := h.waitResult(member, "c1")
		if !strings.Contains(r.text(), "done") || strings.Contains(r.text(), "background job") {
			t.Fatalf("a group member's shell moved: %q", r.text())
		}
	})
}

// SEM-SUB-008: a background job's completion: an idle owner reads it in a turn
// of its own, a running owner at its next step, a killed job never.
func testJobNotices(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		h := newHarness(t)
		chat := h.session("chat", botChat("ada"))
		h.model.say(calls(call("c1", "bash", map[string]any{"description": "Later", "command": "sleep 0.3; echo hi", "run_in_background": true})),
			say("started"), say("got it"))
		h.prompt(chat, "go")
		r := h.waitResult(chat, "c1")
		if !strings.HasPrefix(r.text(), "started background job bash-") {
			t.Fatalf("background start: %q", r.text())
		}
		eventually(t, "the notice", func() bool { return noticeCount(h, chat) == 1 })
		h.settle()
		events := h.events(chat)
		if n := len(ofType(events, session.TypeTurnStart)); n != 2 {
			t.Fatalf("%d turns: the notice should open a turn", n)
		}
		var notice struct {
			Content []llm.Block `json:"content"`
			Source  struct {
				Kind, Form, Summary string
			} `json:"source"`
		}
		messages := ofType(events, session.TypeUserMessage)
		_ = json.Unmarshal(messages[len(messages)-1].Data, &notice)
		if notice.Source.Form != "notice" || !strings.Contains(notice.Content[0].Text, "finished [status: completed, exit code: 0]. Output:\nhi") {
			t.Fatalf("notice %+v", notice)
		}
	})
	t.Run("running", func(t *testing.T) {
		h := newHarness(t)
		chat := h.session("chat", botChat("ada"))
		h.model.say(
			calls(call("c1", "bash", map[string]any{"description": "Quick", "command": "echo early", "run_in_background": true})),
			calls(call("c2", "bash", map[string]any{"description": "Wait", "command": "sleep 0.5"})),
			say("done"))
		h.prompt(chat, "go")
		h.settle()
		if n := len(ofType(h.events(chat), session.TypeTurnStart)); n != 1 {
			t.Fatalf("%d turns: a running owner reads the notice in its next step", n)
		}
		requests := h.model.seen()
		last := requests[len(requests)-1]
		joined := ""
		for _, m := range last.Messages {
			for _, b := range m.Content {
				joined += b.Text + "\n"
			}
		}
		if !strings.Contains(joined, "Output:\nearly") || noticeCount(h, chat) != 1 {
			t.Fatalf("the third step did not read the notice:\n%s", joined)
		}
	})
	t.Run("killed", func(t *testing.T) {
		h := newHarness(t)
		chat := h.session("chat", botChat("ada"))
		h.model.say(calls(call("c1", "bash", map[string]any{"description": "Long", "command": "sleep 30", "run_in_background": true})), say("started"))
		h.prompt(chat, "go")
		r := h.waitResult(chat, "c1")
		id := strings.TrimPrefix(r.text(), "started background job ")
		h.settle()
		h.model.say(calls(call("c2", "job_kill", map[string]any{"job_id": id, "reason": "not needed"})), say("killed"))
		h.prompt(chat, "kill")
		eventually(t, "the settlement", func() bool { return len(ofType(h.events(chat), "job/settled")) == 1 })
		h.settle()
		time.Sleep(100 * time.Millisecond)
		if n := noticeCount(h, chat); n != 0 {
			t.Fatalf("%d notices for a killed job", n)
		}
		var settled map[string]any
		_ = json.Unmarshal(ofType(h.events(chat), "job/settled")[0].Data, &settled)
		if settled["status"] != "killed" || settled["cause"] != "kill" || !strings.Contains(settled["detail"].(string), "not needed") {
			t.Fatalf("job/settled %v", settled)
		}
	})
}

var jobIDPattern = regexp.MustCompile(`^bash-[0-9a-f]{16}$`)

// SEM-SUB-009: an owner runs at most ten jobs; the eleventh is refused without
// registering; a freed slot takes a new one, numbered <kind>-<16 hex>.
func testJobIDsAndLimit(t *testing.T) {
	h := newHarness(t)
	chat := h.session("chat", botChat("ada"))
	var batch []llm.Block
	for i := range 11 {
		batch = append(batch, call(callID(i), "bash", map[string]any{"description": "Sleep", "command": "sleep 30", "run_in_background": true}))
	}
	h.model.say(calls(batch...), say("ten running"))
	h.prompt(chat, "start eleven")
	h.settle()
	refused := h.waitResult(chat, callID(10))
	if refused.code() != CodeJobLimit || !strings.Contains(refused.text(), "background job limit reached for this owner (limit: 10)") {
		t.Fatalf("the eleventh: %s %q", refused.code(), refused.text())
	}
	if n := len(ofType(h.events(chat), "job/registered")); n != 10 {
		t.Fatalf("%d jobs registered", n)
	}
	first := h.set.jobs.Running(chat)[0].ID
	h.model.say(calls(call("k", "job_kill", map[string]any{"job_id": first})), say("freed"))
	h.prompt(chat, "free one")
	eventually(t, "the kill to settle", func() bool { return len(h.set.jobs.Running(chat)) == 9 })
	h.settle()
	h.model.say(calls(call("again", "bash", map[string]any{"description": "Sleep", "command": "sleep 30", "run_in_background": true})), say("ok"))
	h.prompt(chat, "retry")
	r := h.waitResult(chat, "again")
	var value ShellResult
	_ = json.Unmarshal(r.Meta, &value)
	if value.Kind != "background" || !jobIDPattern.MatchString(value.JobID) || value.Cwd == "" {
		t.Fatalf("the retry: %s", r.Meta)
	}
	h.settle()
	var kinds []string
	for _, event := range h.events(chat) {
		if strings.HasPrefix(event.Type, "job/") {
			kinds = append(kinds, event.Type)
		}
	}
	want := append(slices.Repeat([]string{"job/registered"}, 10), "job/settled", "job/registered")
	if !slices.Equal(kinds, want) {
		t.Fatalf("job events %v", kinds)
	}
	var registered struct {
		JobID    string       `json:"jobId"`
		Owner    string       `json:"owner"`
		Kind     string       `json:"kind"`
		ToolCall *JobToolCall `json:"toolCall"`
	}
	_ = json.Unmarshal(ofType(h.events(chat), "job/registered")[0].Data, &registered)
	if !jobIDPattern.MatchString(registered.JobID) || registered.Owner != chat || registered.Kind != "bash" || registered.ToolCall.CallID != callID(0) {
		t.Fatalf("job/registered %+v", registered)
	}
}

func callID(i int) string { return "b" + string(rune('a'+i)) }

// SEM-SUB-010: a foreground command past its timeout moves to the background as
// a job and notifies when done; a stopped turn kills it, ABORTED and no notice.
func testForegroundTimeoutAndAbort(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		h := newHarness(t)
		chat := h.session("chat", botChat("ada"))
		h.model.say(calls(call("c1", "bash", map[string]any{"description": "Slow", "command": "echo begun; sleep 0.6; echo late", "timeoutMs": 200})),
			say("it moved"), say("seen"))
		h.prompt(chat, "go")
		r := h.waitResult(chat, "c1")
		value := promotedOf(t, r)
		if value.TimeoutMS != 200 || !strings.Contains(*value.Output, "begun") ||
			!strings.HasSuffix(r.text(), "[still running after 200ms; moved to background job "+value.JobID+"]") {
			t.Fatalf("promoted %q %+v", r.text(), value)
		}
		eventually(t, "the notice", func() bool { return noticeCount(h, chat) == 1 })
		h.settle()
	})
	t.Run("abort", func(t *testing.T) {
		h := newHarness(t)
		chat := h.session("chat", botChat("ada"))
		h.model.say(calls(call("c1", "bash", map[string]any{"description": "Long", "command": "sleep 30"})))
		h.prompt(chat, "go")
		eventually(t, "the command", func() bool { return len(h.set.jobs.Running(chat)) == 1 })
		if err := h.e.Cancel(t.Context(), chat, turns.Cause{Kind: turns.CauseUser}, false); err != nil {
			t.Fatal(err)
		}
		r := h.waitResult(chat, "c1")
		if r.code() != agent.CodeToolAborted {
			t.Fatalf("result %s %q", r.code(), r.text())
		}
		h.settle()
		eventually(t, "the job to end", func() bool { return len(h.set.jobs.Running(chat)) == 0 })
		time.Sleep(100 * time.Millisecond)
		if n := noticeCount(h, chat); n != 0 || len(h.set.jobs.List(chat)) != 0 {
			t.Fatalf("notices %d, jobs %v", n, h.set.jobs.List(chat))
		}
		var settled map[string]any
		_ = json.Unmarshal(ofType(h.events(chat), "job/settled")[0].Data, &settled)
		if settled["status"] != "killed" {
			t.Fatalf("job/settled %v", settled)
		}
	})
}

// SEM-SUB-011: jobs live in the process: after a restart the table is empty and
// nothing settles or notifies; an owner released at teardown ends its jobs
// without a notice.
func testRestartLosesJobs(t *testing.T) {
	h := newHarness(t)
	chat := h.session("chat", botChat("ada"))
	h.model.say(calls(call("c1", "bash", map[string]any{"description": "Long", "command": "sleep 30", "run_in_background": true})), say("started"))
	h.prompt(chat, "go")
	h.settle()
	if len(ofType(h.events(chat), "job/registered")) != 1 || len(ofType(h.events(chat), "job/settled")) != 0 {
		t.Fatal("the job did not register")
	}
	// A new process's registry, over the same log.
	restarted := New(Config{Sessions: h.sessions, Log: h.db})
	if jobs := restarted.jobs.List(chat); len(jobs) != 0 {
		t.Fatalf("jobs after the restart: %v", jobs)
	}
	result, err := restarted.jobList(t.Context(), agent.ToolCall{SessionID: chat, Name: "job_list", Arguments: json.RawMessage(`{}`)})
	if err != nil || result.Content[0].Text != "(no background jobs)" {
		t.Fatalf("job_list after the restart: %v %v", result, err)
	}
	if n := len(ofType(h.events(chat), "job/settled")); n != 0 {
		t.Fatalf("the restart wrote %d settlements", n)
	}
	// Teardown of the owner in the old process.
	h.set.jobs.Release(chat)
	view := h.set.jobs.List(chat)[0]
	if view.Status != JobKilled {
		t.Fatalf("after teardown %+v", view)
	}
	var settled map[string]any
	_ = json.Unmarshal(ofType(h.events(chat), "job/settled")[0].Data, &settled)
	if settled["cause"] != "teardown" {
		t.Fatalf("job/settled %v", settled)
	}
	time.Sleep(100 * time.Millisecond)
	h.settle()
	if n := noticeCount(h, chat); n != 0 {
		t.Fatalf("%d notices after teardown", n)
	}
}

// SEM-APR-001: an approval card with its fields; reject keeps the tool from
// running, allow runs it once.
func testCardAndAnswers(t *testing.T) {
	h := newHarness(t, withApprovals(nil), withTestPolicy(t, TestRule{Tool: "write", Reason: "Confirm the write"}))
	dir := t.TempDir()
	chat := h.session("chat", SessionInfo{Kind: Bot, BotID: "ada", Cwd: dir})
	target := filepath.Join(dir, "note.txt")
	h.model.say(calls(call("c1", "write", map[string]any{"file_path": target, "content": "one"})),
		calls(call("c2", "write", map[string]any{"file_path": target, "content": "two"})), say("done"))
	h.prompt(chat, "write it")
	card := h.card()
	if card.ID == "" || card.SessionID != chat || card.BotID != "ada" || card.Tool != "write" || card.Reason != "Confirm the write" ||
		card.Detail.Code != target || card.At == 0 || !card.Answerable || card.RoomID != "" {
		t.Fatalf("card %+v", card)
	}
	raw, _ := json.Marshal(card)
	for _, key := range []string{`"id"`, `"sessionId"`, `"botId"`, `"tool"`, `"reason"`, `"detail"`, `"at"`, `"answerable":true`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("card JSON %s lacks %s", raw, key)
		}
	}
	h.notesMu.Lock()
	if len(h.notes) != 1 || h.notes[0] == nil || *h.notes[0] != (turns.Approval{Tool: "write", Reason: "Confirm the write"}) {
		t.Fatalf("noted %+v", h.notes)
	}
	h.notesMu.Unlock()
	if err := h.set.Approvals().Answer(card.ID, "reject"); err != nil {
		t.Fatal(err)
	}
	if r := h.waitResult(chat, "c1"); r.code() != CodeApprovalRejected || !strings.Contains(r.text(), `the user rejected tool "write"`) {
		t.Fatalf("rejected: %s %q", r.code(), r.text())
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a rejected write ran")
	}
	second := h.card()
	if err := h.set.Approvals().Answer(second.ID, "allow"); err != nil {
		t.Fatal(err)
	}
	if r := h.waitResult(chat, "c2"); r.IsError() {
		t.Fatalf("allowed: %q", r.text())
	}
	h.settle()
	if body, _ := os.ReadFile(target); string(body) != "two" {
		t.Fatalf("file %q", body)
	}
	if len(h.spy.results("c2")) != 1 {
		t.Fatal("the allowed call ran more than once")
	}
	var outcomes []string
	for _, event := range ofType(h.events(chat), "approval/decided") {
		var data map[string]string
		_ = json.Unmarshal(event.Data, &data)
		outcomes = append(outcomes, data["outcome"])
	}
	if !slices.Equal(outcomes, []string{"rejected", "allowed-once"}) || len(ofType(h.events(chat), "approval/asked")) != 2 {
		t.Fatalf("audit %v", outcomes)
	}
	h.notesMu.Lock()
	defer h.notesMu.Unlock()
	if len(h.notes) != 4 || h.notes[1] != nil || h.notes[3] != nil {
		t.Fatalf("a settled approval was not cleared: %+v", h.notes)
	}
}

func (r loggedResult) IsError() bool { return r.Message.IsError }

// recorder is an Appender that keeps what it is given.
type recorder struct {
	mu     sync.Mutex
	drafts []session.Draft
}

func (r *recorder) append(_ context.Context, drafts ...session.Draft) ([]session.Event, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drafts = append(r.drafts, drafts...)
	return nil, nil
}

func (r *recorder) outcomes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, d := range r.drafts {
		if d.Type == "approval/decided" {
			out = append(out, d.Data.(map[string]string)["outcome"])
		}
	}
	return out
}

func teamApprovals(answerer Answerer, room string) (*Approvals, *[]ApprovalEvent, *sync.Mutex) {
	var mu sync.Mutex
	var events []ApprovalEvent
	a := NewApprovals(ApprovalConfig{Owner: func(string) (Owner, bool) { return Owner{BotID: "ada", RoomID: room}, true }, Answerer: answerer})
	a.Subscribe(func(e ApprovalEvent) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	})
	return a, &events, &mu
}

func waitCards(t *testing.T, a *Approvals) Card {
	t.Helper()
	var card Card
	eventually(t, "a card", func() bool {
		if cards := a.View(); len(cards) == 1 {
			card = cards[0]
			return true
		}
		return false
	})
	return card
}

// SEM-APR-002: a private chat's card races dsh's own answerer; the first wins,
// the other is withdrawn, and a later team answer is stale.
func testPrivateRace(t *testing.T) {
	t.Run("dsh card first", func(t *testing.T) {
		answer := make(chan Outcome)
		a, events, mu := teamApprovals(func(ctx context.Context, _ ApprovalRequest) (Outcome, error) {
			select {
			case o := <-answer:
				return o, nil
			case <-ctx.Done():
				return Cancelled, nil
			}
		}, "")
		log := &recorder{}
		done := make(chan Outcome, 1)
		go func() {
			o, _ := a.Request(t.Context(), ApprovalRequest{SessionID: "chat", ToolName: "bash", Append: log.append})
			done <- o
		}()
		card := waitCards(t, a)
		answer <- AllowedOnce
		if o := <-done; o != AllowedOnce {
			t.Fatalf("outcome %s", o)
		}
		if len(a.View()) != 0 {
			t.Fatal("the team card stayed open")
		}
		err := a.Answer(card.ID, "reject")
		var stale *Error
		if !errors.As(err, &stale) || stale.Code != CodeBotStale {
			t.Fatalf("a late team answer: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(*events) != 2 || (*events)[1].Kind != "settled" || (*events)[1].Outcome != AllowedOnce {
			t.Fatalf("events %+v", *events)
		}
	})
	t.Run("team first", func(t *testing.T) {
		withdrawn := make(chan struct{})
		a, _, _ := teamApprovals(func(ctx context.Context, _ ApprovalRequest) (Outcome, error) {
			<-ctx.Done()
			close(withdrawn)
			return Rejected, nil
		}, "")
		log := &recorder{}
		done := make(chan Outcome, 1)
		go func() {
			o, _ := a.Request(t.Context(), ApprovalRequest{SessionID: "chat", ToolName: "bash", Append: log.append})
			done <- o
		}()
		card := waitCards(t, a)
		if err := a.Answer(card.ID, "allow"); err != nil {
			t.Fatal(err)
		}
		if o := <-done; o != AllowedOnce {
			t.Fatalf("outcome %s", o)
		}
		select {
		case <-withdrawn:
		case <-time.After(5 * time.Second):
			t.Fatal("the dsh card was not withdrawn")
		}
		if err := a.Answer(card.ID, "allow"); err == nil {
			t.Fatal("a second answer counted")
		}
		if got := log.outcomes(); !slices.Equal(got, []string{"allowed-once"}) {
			t.Fatalf("decided %v", got)
		}
	})
	t.Run("dsh answerer fails", func(t *testing.T) {
		a, _, _ := teamApprovals(func(context.Context, ApprovalRequest) (Outcome, error) { return "", errors.New("card broke") }, "")
		o, err := a.Request(t.Context(), ApprovalRequest{SessionID: "chat", ToolName: "bash", Append: (&recorder{}).append})
		if err != nil || o != Unavailable || len(a.View()) != 0 {
			t.Fatalf("outcome %s %v, cards %v", o, err, a.View())
		}
	})
}

// SEM-APR-003: a member's group session is answered only from the team side;
// dsh's answerer is never asked and the member yields its round.
func testGroupSessionAnswers(t *testing.T) {
	asked := make(chan struct{}, 1)
	yielded := make(chan string, 1)
	a := NewApprovals(ApprovalConfig{
		Owner:         func(string) (Owner, bool) { return Owner{BotID: "ada", RoomID: "room"}, true },
		Answerer:      func(context.Context, ApprovalRequest) (Outcome, error) { asked <- struct{}{}; return AllowedOnce, nil },
		YieldRoomTurn: func(id string) { yielded <- id },
	})
	done := make(chan Outcome, 1)
	go func() {
		o, _ := a.Request(t.Context(), ApprovalRequest{SessionID: "member", ToolName: "bash", Append: (&recorder{}).append})
		done <- o
	}()
	card := waitCards(t, a)
	if card.RoomID != "room" {
		t.Fatalf("card %+v", card)
	}
	if id := <-yielded; id != "member" {
		t.Fatalf("yielded %q", id)
	}
	select {
	case <-done:
		t.Fatal("the request settled without an answer")
	case <-time.After(50 * time.Millisecond):
	}
	if err := a.Answer(card.ID, "reject"); err != nil {
		t.Fatal(err)
	}
	if o := <-done; o != Rejected {
		t.Fatalf("outcome %s", o)
	}
	select {
	case <-asked:
		t.Fatal("dsh's answerer was asked for a group session")
	default:
	}
}

// SEM-APR-004: answers are checked.
func testAnswerChecks(t *testing.T) {
	a, _, _ := teamApprovals(nil, "")
	err := a.Answer("missing", "allow")
	var e *Error
	if !errors.As(err, &e) || e.Code != CodeBotStale || e.Message != "This approval is no longer open" {
		t.Fatalf("unknown id: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, _ = a.Request(ctx, ApprovalRequest{SessionID: "chat", ToolName: "bash", Append: (&recorder{}).append})
	}()
	card := waitCards(t, a)
	err = a.Answer(card.ID, "maybe")
	if !errors.As(err, &e) || e.Code != CodeBotInvalid || e.Message != "Choose allow or reject" {
		t.Fatalf("bad choice: %v", err)
	}
	if len(a.View()) != 1 {
		t.Fatal("a bad answer closed the card")
	}
}

// SEM-APR-005: a stopped turn and a member leaving its group both settle the
// card as cancelled; the stopped call never runs and ends before dispatch.
func testApprovalCancel(t *testing.T) {
	t.Run("stopped turn", func(t *testing.T) {
		h := newHarness(t, withApprovals(nil), withTestPolicy(t, TestRule{Tool: "bash", Reason: "Confirm"}))
		chat := h.session("chat", botChat("ada"))
		marker := filepath.Join(t.TempDir(), "ran")
		h.model.say(calls(call("c1", "bash", map[string]any{"description": "Touch", "command": "touch " + marker})))
		h.prompt(chat, "go")
		h.card()
		if err := h.e.Cancel(t.Context(), chat, turns.Cause{Kind: turns.CauseUser}, false); err != nil {
			t.Fatal(err)
		}
		r := h.waitResult(chat, "c1")
		h.settle()
		own := h.spy.results("c1")
		if len(own) != 1 || own[0].Error == nil || own[0].Error.Code != agent.CodeToolAbortedBeforeCall {
			t.Fatalf("the tool's own result %+v", own)
		}
		if !r.IsError() || (r.code() != agent.CodeToolAborted && r.code() != agent.CodeToolAbortedBeforeCall) {
			t.Fatalf("logged %s %q", r.code(), r.text())
		}
		var decided map[string]string
		_ = json.Unmarshal(ofType(h.events(chat), "approval/decided")[0].Data, &decided)
		if decided["outcome"] != "cancelled" || len(h.set.Approvals().View()) != 0 {
			t.Fatalf("decided %v", decided)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("a cancelled call ran")
		}
	})
	t.Run("left the group", func(t *testing.T) {
		h := newHarness(t, withApprovals(nil), withTestPolicy(t, TestRule{Tool: "bash", Reason: "Confirm"}))
		member := h.session("member", SessionInfo{Kind: Bot, BotID: "ada", RoomID: "room"})
		h.model.say(calls(call("c1", "bash", map[string]any{"description": "Echo", "command": "echo hi"})), say("ok"))
		h.prompt(member, "go")
		h.card()
		h.set.Approvals().Cancel(member)
		r := h.waitResult(member, "c1")
		// The turn goes on, so dsh's pipeline reports the cancelled approval.
		if r.code() != CodeApprovalCancelled {
			t.Fatalf("result %s %q", r.code(), r.text())
		}
		var decided map[string]string
		_ = json.Unmarshal(ofType(h.events(member), "approval/decided")[0].Data, &decided)
		if decided["outcome"] != "cancelled" {
			t.Fatalf("decided %v", decided)
		}
	})
}

// SEM-APR-006: under the never policy every request is rejected without a card.
func testPolicyNever(t *testing.T) {
	h := newHarness(t, withApprovals(nil), withTestPolicy(t, TestRule{Tool: "bash", Reason: "Confirm"}))
	chat := h.session("chat", botChat("ada"))
	if err := h.set.Presets().Set(t.Context(), chat, "danger-full-access", func(ctx context.Context, drafts ...session.Draft) ([]session.Event, error) {
		return h.db.Append(ctx, chat, drafts...)
	}); err != nil {
		t.Fatal(err)
	}
	opened := 0
	h.set.Approvals().Subscribe(func(e ApprovalEvent) {
		if e.Kind == "open" {
			opened++
		}
	})
	h.model.say(calls(call("c1", "bash", map[string]any{"description": "Echo", "command": "echo hi"})), say("ok"))
	h.prompt(chat, "go")
	r := h.waitResult(chat, "c1")
	h.settle()
	if r.code() != CodeApprovalRejected || opened != 0 {
		t.Fatalf("result %s, cards %d", r.code(), opened)
	}
	var decided map[string]string
	_ = json.Unmarshal(ofType(h.events(chat), "approval/decided")[0].Data, &decided)
	if decided["outcome"] != "rejected" {
		t.Fatalf("decided %v", decided)
	}
}

// SEM-APR-007: an ask rule approves and runs with its audit; a rule changed
// while the card waited refuses the call; a read-only origin may not write.
func testExecutionPolicies(t *testing.T) {
	var mu sync.Mutex
	rules := []Rule{{ID: "r1", Name: "写文件", Tool: "write", Origin: "any", Effect: "ask", Enabled: true}}
	origin := turns.Origin{Kind: "person", Actor: "owner"}
	var audit []AuditEntry
	gov := &Governance{
		Rules:  func() []Rule { mu.Lock(); defer mu.Unlock(); return slices.Clone(rules) },
		Origin: func(string) turns.Origin { mu.Lock(); defer mu.Unlock(); return origin },
		Audit:  func(e AuditEntry) error { mu.Lock(); defer mu.Unlock(); audit = append(audit, e); return nil },
	}
	h := newHarness(t, withApprovals(nil), func(_ *harness, cfg *Config) { cfg.Governance = gov })
	dir := t.TempDir()
	chat := h.session("chat", SessionInfo{Kind: Bot, BotID: "ada", Cwd: dir})
	target := filepath.Join(dir, "a.txt")
	phases := func() []string {
		mu.Lock()
		defer mu.Unlock()
		var out []string
		for _, e := range audit {
			out = append(out, e.Phase+":"+e.Decision.Decision+":"+e.Effect)
		}
		audit = nil
		return out
	}

	h.model.say(calls(call("c1", "write", map[string]any{"file_path": target, "content": "x"})), say("ok"))
	h.prompt(chat, "write")
	card := h.card()
	if card.Reason != "写文件 · person · write" {
		t.Fatalf("reason %q", card.Reason)
	}
	_ = h.set.Approvals().Answer(card.ID, "allow")
	if r := h.waitResult(chat, "c1"); r.IsError() {
		t.Fatalf("approved write: %q", r.text())
	}
	h.settle()
	if got := phases(); !slices.Equal(got, []string{"decision:ask:", "answer:ask:approved"}) {
		t.Fatalf("audit %v", got)
	}

	h.model.say(calls(call("c2", "write", map[string]any{"file_path": target, "content": "y"})), say("ok"))
	h.prompt(chat, "again")
	card = h.card()
	mu.Lock()
	rules = []Rule{{ID: "r2", Name: "禁止写", Tool: "write", Origin: "any", Effect: "deny", Enabled: true}}
	mu.Unlock()
	_ = h.set.Approvals().Answer(card.ID, "allow")
	if r := h.waitResult(chat, "c2"); !strings.Contains(r.text(), "审批等待期间执行策略已改变，请重试") {
		t.Fatalf("changed rule: %q", r.text())
	}
	h.settle()
	if got := phases(); !slices.Equal(got, []string{"decision:ask:", "answer:ask:approved", "rechecked:deny:"}) {
		t.Fatalf("audit %v", got)
	}
	if body, _ := os.ReadFile(target); string(body) != "x" {
		t.Fatalf("file %q", body)
	}

	mu.Lock()
	rules = nil
	origin = turns.Origin{Kind: "schedule", ReadOnly: true, Unattended: true}
	mu.Unlock()
	h.model.say(calls(call("c3", "write", map[string]any{"file_path": target, "content": "z"}),
		call("c4", "read", map[string]any{"file_path": target})), say("ok"))
	h.prompt(chat, "check")
	if r := h.waitResult(chat, "c3"); !strings.Contains(r.text(), "此自动化只检查并反馈") {
		t.Fatalf("read-only origin: %q", r.text())
	}
	if r := h.waitResult(chat, "c4"); r.IsError() {
		t.Fatalf("a read under a read-only origin: %q", r.text())
	}
}

// SEM-APR-011: auto is a per-session review mode, never a Bot's or a group's.
func testAutoPresetRefused(t *testing.T) {
	p := NewPresets(nil, PresetOptions{})
	_, err := p.CheckBotPreset("auto", "a Bot's")
	if err == nil || err.Error() != "Auto review applies to one Session only and cannot be a Bot's permission" {
		t.Fatalf("auto for a Bot: %v", err)
	}
	if _, err := p.CheckBotPreset(" auto ", "a group's"); err == nil || !strings.HasSuffix(err.Error(), "cannot be a group's permission") {
		t.Fatalf("auto for a group: %v", err)
	}
	options, def := p.Catalog()
	var names []string
	for _, o := range options {
		names = append(names, o.Name)
	}
	if !slices.Equal(names, []string{"read-only", "workspace-write", "danger-full-access"}) || def != "workspace-write" {
		t.Fatalf("catalog %v default %s", names, def)
	}
	if name, err := p.CheckBotPreset("read-only", "a Bot's"); err != nil || name != "read-only" {
		t.Fatalf("read-only: %v", err)
	}
	if _, err := p.CheckBotPreset("yolo", "a Bot's"); err == nil {
		t.Fatal("an unknown preset was accepted")
	}
}
