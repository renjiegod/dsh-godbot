package turns

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
)

// streamStep is a step that makes one model call through the failover policy and
// answers with what it streamed.
func streamStep(provider, model string) stepFunc {
	return func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		s, err := step.Stream(ctx, llm.Request{Provider: provider, Model: model})
		if err != nil {
			return 0, err
		}
		defer s.Close()
		var text strings.Builder
		for {
			c, err := s.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return 0, err
			}
			switch {
			case c.Type == llm.ChunkTextDelta:
				text.WriteString(c.Text)
			case c.Type == llm.ChunkFinish && c.Finish.Kind == llm.FinishAborted:
				return 0, context.Cause(ctx)
			case c.Type == llm.ChunkFinish && c.Finish.Kind == llm.FinishError:
				return 0, c.Finish.Failure
			}
		}
		if _, err := step.Append(ctx, header(step), assistant(step, llm.Text(text.String()))); err != nil {
			return 0, err
		}
		return StepCompleted, nil
	}
}

func (m *fakeModels) route(ref string, open func(ctx context.Context) *fakeStream) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.routes[ref] = open
}

func (m *fakeModels) called() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

func lastAssistantText(h *harness, id string) string {
	text := ""
	for _, event := range h.events(id) {
		if event.Type == "assistant/message" {
			var data struct {
				Message Message `json:"message"`
			}
			_ = json.Unmarshal(event.Data, &data)
			text = textOf(data.Message.Content)
		}
	}
	return text
}

func agentPolicy(trigger Trigger, timeout *int, agents ...string) func(*Bot) {
	return func(b *Bot) {
		b.Failover = &FailoverPolicy{Triggers: []Trigger{trigger}, Agents: agents, Bots: []string{}, TimeoutSeconds: timeout}
	}
}

func testBackupAgent(t *testing.T) {
	server := &llm.Failure{Code: "SERVER", Status: 503, Message: "overloaded"}
	t.Run("switches", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		b := h.bot("B", "Bea", agentPolicy(TriggerNetwork, nil, "backup/x"))
		h.models.route("main/m", func(context.Context) *fakeStream { return &fakeStream{err: server} })
		h.models.route("backup/x", func(context.Context) *fakeStream { return &fakeStream{chunks: textChunks("from the backup")} })
		h.exec.script(b, streamStep("main", "m"))
		h.prompt(b, "task")
		h.settle()
		if end := lastEnd(t, h.events(b)); end.Kind != EndCompleted || lastAssistantText(h, b) != "from the backup" {
			t.Fatalf("the step did not go on with the backup: %+v %q", end, lastAssistantText(h, b))
		}
		rows := h.e.BotState("B").FailoverHistory
		if len(rows) != 1 || rows[0].Kind != "agent" || rows[0].Status != "switched" || rows[0].From != "main/m" ||
			rows[0].Target != "backup/x" || rows[0].Trigger != TriggerNetwork {
			t.Fatalf("history %+v", rows)
		}
	})
	t.Run("published output", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		b := h.bot("B", "Bea", agentPolicy(TriggerNetwork, nil, "backup/x"))
		h.models.route("main/m", func(context.Context) *fakeStream {
			return &fakeStream{chunks: textChunks("partial")[:2], err: server}
		})
		h.exec.script(b, streamStep("main", "m"))
		h.prompt(b, "task")
		h.settle()
		if end := lastEnd(t, h.events(b)); end.Kind != EndError || end.Error.Code != "SERVER" {
			t.Fatalf("end %+v", end)
		}
		mustEqual(t, "routes", h.models.called(), []string{"main/m"})
	})
	t.Run("tool during the attempt", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		b := h.bot("B", "Bea", agentPolicy(TriggerNetwork, nil, "backup/x"))
		h.models.route("main/m", func(context.Context) *fakeStream {
			return &fakeStream{err: server, before: func(int) { h.e.NoteNativeTool(b, "native-1", "Read") }}
		})
		h.exec.script(b, streamStep("main", "m"))
		h.prompt(b, "task")
		h.settle()
		if end := lastEnd(t, h.events(b)); end.Kind != EndError {
			t.Fatalf("end %+v", end)
		}
		mustEqual(t, "routes", h.models.called(), []string{"main/m"})
	})
}

func testResponseDeadline(t *testing.T) {
	one := 1
	t.Run("deadline", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		b := h.bot("B", "Bea", agentPolicy(TriggerTimeout, &one, "backup/x"))
		h.models.route("main/slow", func(context.Context) *fakeStream { return &fakeStream{block: true} })
		h.models.route("backup/x", func(context.Context) *fakeStream { return &fakeStream{chunks: textChunks("in time")} })
		h.exec.script(b, streamStep("main", "slow"))
		h.prompt(b, "task")
		h.waitFor("the deadline", func() bool { return h.timers.pending(time.Second) })
		h.timers.fire(time.Second)
		h.settle()
		if lastAssistantText(h, b) != "in time" {
			t.Fatalf("answer %q", lastAssistantText(h, b))
		}
		rows := h.e.BotState("B").FailoverHistory
		if len(rows) != 1 || rows[0].Trigger != TriggerTimeout || rows[0].Target != "backup/x" {
			t.Fatalf("history %+v", rows)
		}
	})
	t.Run("user stop", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		b := h.bot("B", "Bea", agentPolicy(TriggerTimeout, &one, "backup/x"))
		h.models.route("main/slow", func(context.Context) *fakeStream { return &fakeStream{block: true} })
		h.exec.script(b, streamStep("main", "slow"))
		h.prompt(b, "task")
		h.waitFor("the deadline", func() bool { return h.timers.pending(time.Second) })
		if err := h.e.Cancel(t.Context(), b, Cause{Kind: CauseUser}, true); err != nil {
			t.Fatal(err)
		}
		h.settle()
		mustEqual(t, "end", lastEnd(t, h.events(b)), EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseUser}})
		mustEqual(t, "routes", h.models.called(), []string{"main/slow"})
		if rows := h.e.BotState("B").FailoverHistory; len(rows) != 0 {
			t.Fatalf("history %+v", rows)
		}
	})
}

func botPolicy(targets ...string) func(*Bot) {
	return func(b *Bot) {
		b.Failover = &FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Agents: []string{}, Bots: targets}
	}
}

func (h *harness) newSessions() {
	n := 0
	h.team.newSession = func(botID, title string) (string, error) {
		n++
		id := "failover-" + itoa(n)
		h.session(id)
		return id, nil
	}
}

func testBackupBot(t *testing.T) {
	serverDown := fail(llm.Failure{Code: "SERVER", Message: "down"})
	t.Run("user task", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		h.newSessions()
		a := h.bot("A", "Ann", botPolicy("B2"))
		h.bot("B2", "Bee2")
		h.exec.script(a, serverDown)
		h.exec.script("failover-1", say("done by the backup"))
		h.prompt(a, "do the task")
		h.settle()
		task := relays(h.events("failover-1"), "request")
		if len(task) != 1 || task[0].source.Audience != "user" ||
			task[0].text != "[Message from Ann · the user sees your reply here]\nAutomatic failover from Ann. Continue the task below and report the outcome.\n\ndo the task" {
			t.Fatalf("task %+v", task)
		}
		mustEqual(t, "conversations", h.team.opened, []string{"Failover · Ann"})
		rows := h.e.BotState("A").FailoverHistory
		if len(rows) != 1 || rows[0].Kind != "bot" || rows[0].Status != "completed" || rows[0].TargetBotID != "B2" ||
			rows[0].TargetSessionID != "failover-1" || rows[0].Trigger != TriggerNetwork || rows[0].From != "fake/m" ||
			rows[0].Initiator == nil || rows[0].Initiator.RootKind != "person" {
			t.Fatalf("history %+v", rows)
		}
	})
	t.Run("a Bot's request", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		h.newSessions()
		a := h.bot("A", "Ann", botPolicy("B2"))
		h.bot("B2", "Bee2")
		c := h.bot("C", "Cy")
		// C reads the user's message, then asks Ann with message_bot.
		h.exec.script(c, func(ctx context.Context, step *Step) (StepEnd, error) {
			if err := step.AppendInput(ctx); err != nil {
				return 0, err
			}
			if _, err := h.e.Deliver(ctx, Delivery{From: "C", FromPart: c, To: "A", Role: "request", Text: "the task"}); err != nil {
				return 0, err
			}
			return say("asked Ann")(ctx, step)
		})
		h.exec.script(a, serverDown)
		h.exec.script("failover-1", say("the backup's answer"))
		h.prompt(c, "ask Ann")
		h.settle()
		back := relays(h.events(c), "reply")
		if len(back) != 1 || back[0].text != "[Reply from Bee2]\nthe backup's answer" {
			t.Fatalf("replies %+v", back)
		}
	})
	refused := func(t *testing.T, setup func(h *harness, a string)) {
		h := newHarness(t)
		h.start()
		h.newSessions()
		a := h.bot("A", "Ann", botPolicy("B2"))
		h.bot("B2", "Bee2")
		setup(h, a)
		h.prompt(a, "do the task")
		h.settle()
		if rows := h.e.BotState("A").FailoverHistory; len(rows) != 0 || len(h.team.opened) != 0 {
			t.Fatalf("failed over: %+v", rows)
		}
	}
	t.Run("permission preset differs", func(t *testing.T) {
		refused(t, func(h *harness, a string) {
			h.team.setBot(Bot{ID: "B2", Name: "Bee2", Model: "fake/m", Permission: "auto"})
			h.exec.script(a, serverDown)
		})
	})
	t.Run("approval pending", func(t *testing.T) {
		refused(t, func(h *harness, a string) {
			h.hooks.waits[a] = true
			h.exec.script(a, serverDown)
		})
	})
	t.Run("second input steered in", func(t *testing.T) {
		refused(t, func(h *harness, a string) {
			entered, release := make(chan struct{}, 1), make(chan struct{})
			h.exec.script(a, func(ctx context.Context, step *Step) (StepEnd, error) {
				if err := step.AppendInput(ctx); err != nil {
					return 0, err
				}
				entered <- struct{}{}
				<-release
				return StepCompleted, nil
			}, serverDown)
			go func() {
				<-entered
				_ = h.e.Steer(context.Background(), a, userMessage("more", "and also this", Source{Kind: KindSchedule}))
				close(release)
			}()
		})
	})
}

func testStopCancelsBackup(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.newSessions()
	a := h.bot("A", "Ann", botPolicy("B2"))
	h.bot("B2", "Bee2")
	entered := make(chan struct{}, 1)
	h.exec.script(a, fail(llm.Failure{Code: "SERVER", Message: "down"}))
	h.exec.script("failover-1", hold(entered, nil))
	h.prompt(a, "do the task")
	h.wait(entered)
	stopped, err := h.e.StopChat(t.Context(), "A", "")
	if err != nil || !stopped {
		t.Fatalf("stop-chat %v %v", stopped, err)
	}
	h.settle()
	if rows := h.e.BotState("A").FailoverHistory; len(rows) != 1 || rows[0].Status != "stopped" {
		t.Fatalf("history %+v", rows)
	}
	end := lastEnd(t, h.events("failover-1"))
	if outcome, _ := OutcomeOf(end); outcome.Status != "stopped" || outcome.Cause != ReasonStopped {
		t.Fatalf("the backup's turn ended %+v", end)
	}
}

func testBackupWithoutTargetAtStart(t *testing.T) {
	h := newHarness(t)
	h.bot("A", "Ann", botPolicy("B2"))
	h.bot("B2", "Bee2")
	policy := &FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Bots: []string{"B2"}}
	if err := h.team.SaveBotState("A", BotState{FailoverHistory: []FailoverRow{
		{ID: "r1", Kind: "bot", SessionID: "chat-A", Status: "queued", Trigger: TriggerNetwork, Policy: policy},
		{ID: "r2", Kind: "bot", SessionID: "chat-A", Status: "running", Trigger: TriggerNetwork, Policy: policy, ExchangeID: "x", TargetSessionID: "s2"},
	}}); err != nil {
		t.Fatal(err)
	}
	h.start()
	if err := h.e.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows := h.e.BotState("A").FailoverHistory
	status := map[string]string{}
	for _, row := range rows {
		status[row.ID] = row.Status
	}
	mustEqual(t, "statuses", status, map[string]string{"r1": "exhausted", "r2": "running"})
}

func testValidateFailover(t *testing.T) {
	bots := map[string]Bot{"B": {ID: "B", Name: "Bea"}, "P": {ID: "P", Name: "Pat", Private: true}}
	check := FailoverCheck{
		Bot:          func(id string) (Bot, bool) { b, ok := bots[id]; return b, ok },
		RemoteAgent:  func(ref string) bool { return strings.HasPrefix(ref, "remote/") },
		ResolveModel: func(ref string) string { return ref },
	}
	self := Bot{ID: "A", Name: "Ann", Model: "fake/m"}
	two, zero, big := 2, 0, 601
	for _, row := range []struct {
		bot    Bot
		policy FailoverPolicy
		want   string
	}{
		{self, FailoverPolicy{Agents: []string{"x/y"}}, "Choose at least one failover trigger"},
		{self, FailoverPolicy{Triggers: []Trigger{"weather"}, Agents: []string{"x/y"}}, "Choose at least one failover trigger"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Agents: []string{"a/1", "a/2", "a/3", "a/4", "a/5", "a/6"}}, "Choose up to five distinct backup Agents and five distinct backup Bots"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Agents: []string{"a/1", "a/1"}}, "Choose up to five distinct backup Agents and five distinct backup Bots"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}}, "Choose up to five distinct backup Agents and five distinct backup Bots"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerTimeout}, Agents: []string{"x/y"}, TimeoutSeconds: &zero}, "The response deadline must be from 1 to 600 seconds and timeout recovery must be enabled"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerTimeout}, Agents: []string{"x/y"}, TimeoutSeconds: &big}, "The response deadline must be from 1 to 600 seconds and timeout recovery must be enabled"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Agents: []string{"x/y"}, TimeoutSeconds: &two}, "The response deadline must be from 1 to 600 seconds and timeout recovery must be enabled"},
		{Bot{ID: "A", Private: true}, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Bots: []string{"B"}}, "Private Bots can use backup Agents under the same Bot identity"},
		{Bot{ID: "A", Sandboxed: true}, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Agents: []string{"x/y"}}, "Sandbox-bound conversations keep their Agent binding"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Bots: []string{"P"}}, "Choose an available, non-private Bot as a backup"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Bots: []string{"A"}}, "Choose an available, non-private Bot as a backup"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Agents: []string{"remote/agent"}}, "Choose a different Agent or model available on this host"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Agents: []string{"fake/m"}}, "Choose a different Agent or model available on this host"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Agents: []string{"nomodel"}}, "Choose a different Agent or model available on this host"},
		{self, FailoverPolicy{Triggers: []Trigger{TriggerTimeout, TriggerTimeout}, Agents: []string{"x/y"}, Bots: []string{"B"}, TimeoutSeconds: &two}, ""},
	} {
		policy := row.policy
		got, err := ValidateFailover(row.bot, &policy, check)
		switch {
		case row.want == "" && err != nil:
			t.Errorf("%+v: %v", row.policy, err)
		case row.want == "" && len(got.Triggers) != 1:
			t.Errorf("triggers not deduplicated: %+v", got)
		case row.want != "" && (err == nil || err.Error() != row.want):
			t.Errorf("%+v: %v, want %q", row.policy, err, row.want)
		}
	}
	if got, err := ValidateFailover(self, nil, check); got != nil || err != nil {
		t.Errorf("a cleared policy: %v %v", got, err)
	}
	resolve := check
	resolve.ResolveModel = func(string) string { return "full/ref" }
	if _, err := ValidateFailover(self, &FailoverPolicy{Triggers: []Trigger{TriggerNetwork}, Agents: []string{"x/y"}}, resolve); err == nil || err.Error() != "Choose a full Agent or model reference" {
		t.Errorf("an unresolved reference: %v", err)
	}
}
