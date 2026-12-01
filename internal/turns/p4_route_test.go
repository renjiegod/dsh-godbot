package turns

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

func refusalText(t *testing.T, err error) string {
	t.Helper()
	var refused ErrRefused
	if !errors.As(err, &refused) {
		t.Fatalf("not a refusal: %v", err)
	}
	return refused.Text
}

// SEM-REQ-001: the same named request again reads its status and sends nothing.
func testRequestReplay(t *testing.T) {
	h, _, _, a, _ := inboxPair(t)
	args := MessageBotArgs{To: "Bea", Message: "Count the scanners", RequestID: "r1"}
	first, err := h.messageBot(a, args)
	if err != nil {
		t.Fatal(err)
	}
	h.pump()
	h.settle()
	again, err := h.messageBot(a, args)
	if err != nil {
		t.Fatal(err)
	}
	var requests []InboxRow
	for _, row := range h.rows() {
		if row.Args.Role == "request" {
			requests = append(requests, row)
		}
	}
	if len(requests) != 1 || !strings.Contains(again, "message "+requests[0].ID) || !strings.HasPrefix(first, "Queued") ||
		!strings.HasPrefix(again, "Replied") || len(relays(h.events(h.e.chatOf("B")), "request")) != 1 {
		t.Fatalf("first %q again %q rows %+v", first, again, h.rows())
	}
}

// SEM-REQ-002: the same name with other content is refused.
func testRequestConflict(t *testing.T) {
	h, _, _, a, _ := inboxPair(t)
	if _, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: "Count the scanners", RequestID: "r1"}); err != nil {
		t.Fatal(err)
	}
	_, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: "Count the printers", RequestID: "r1"})
	if text := refusalText(t, err); !strings.Contains(text, `request_id "r1" was already used for a different request`) {
		t.Fatalf("refusal %q", text)
	}
	if len(h.rows()) != 1 {
		t.Fatalf("rows %+v", h.rows())
	}
}

// SEM-REQ-003: a request whose outcome is not known is not sent again, whether its
// delivery failed or the host stopped with its receipt pending.
func testRequestUncertain(t *testing.T) {
	h, store, team, a, _ := inboxPair(t)
	store.failing(FieldInbox)
	if _, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: "Count the scanners", RequestID: "r1"}); err == nil {
		t.Fatal("the delivery did not fail")
	}
	store.healthy()
	_, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: "Count the scanners", RequestID: "r1"})
	if text := refusalText(t, err); !strings.Contains(text, "is not known") || !strings.Contains(text, "so it was not sent again") {
		t.Fatalf("refusal %q", text)
	}
	// A receipt left pending by a killed host is not known either.
	key := requestIdentity("A", "chat", "r2", nil).Key
	store.put(FieldRequests, key, RequestRecord{Fingerprint: "x", Outcome: "pending", At: 1})
	h.restartWith(team)
	h.start()
	payload := requestPayload{To: "B", Message: "Count the printers", ReplyTo: "me", When: "now"}
	store.put(FieldRequests, key, RequestRecord{Fingerprint: fingerprint(payload), Outcome: "pending", At: 1})
	h.restartWith(team)
	h.start()
	_, err = h.messageBot(a, MessageBotArgs{To: "Bea", Message: "Count the printers", RequestID: "r2"})
	if text := refusalText(t, err); !strings.Contains(text, "is not known") {
		t.Fatalf("refusal %q", text)
	}
	if len(h.rows()) != 0 {
		t.Fatalf("rows %+v", h.rows())
	}
}

// SEM-REQ-004: a request that sent nothing frees its name.
func testRequestUnsent(t *testing.T) {
	h, store, _, a, _ := inboxPair(t)
	long := strings.Repeat("y", MessageInlineMax+1)
	result, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: long, RequestID: "r1"})
	if err != nil || !strings.HasPrefix(result, "Not sent: the message has") {
		t.Fatalf("%q %v", result, err)
	}
	key := requestIdentity("A", "chat", "r1", nil).Key
	var record RequestRecord
	if store.get(FieldRequests, key, &record) || h.e.requests[key] != nil {
		t.Fatalf("the name is still taken: %+v", record)
	}
	h.hooks.long = true
	again, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: long, RequestID: "r1"})
	if err != nil || !strings.HasPrefix(again, "Queued") {
		t.Fatalf("%q %v", again, err)
	}
}

// SEM-REQ-005: a receipt that cannot be saved stops the delivery.
func testRequestReceiptFirst(t *testing.T) {
	h, store, _, a, _ := inboxPair(t)
	store.failing(FieldRequests)
	if _, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: "Count the scanners", RequestID: "r1"}); err == nil {
		t.Fatal("no error")
	}
	if len(h.rows()) != 0 || len(h.e.requests) != 0 {
		t.Fatalf("rows %+v requests %+v", h.rows(), h.e.requests)
	}
}

// relayRequest delivers a Bot request outside the inbox, with its work.
func relayRequest(h *harness, id, from, to, text string) {
	h.t.Helper()
	h.e.OpenWork(id, Work{From: from, To: to})
	h.deliver(Delivery{From: from, To: to, Text: text, Role: "request", ExchangeID: id, FromPart: h.e.chatOf(from)})
}

// SEM-WORK-001: a result that came back keeps the work open until a turn reads it.
func testWorkReadEndsWait(t *testing.T) {
	h := newHarness(t)
	h.start()
	b := h.bot("B", "Bea")
	h.bot("A", "Ann")
	h.bot("C", "Cy")
	h.e.OpenWork("w", Work{From: "A", To: "B"})
	h.e.OpenWork("c", Work{From: "B", To: "C", Parent: "w"})
	h.e.mu.Lock()
	h.e.closeWork("c", "Cy", "nine")
	h.e.mu.Unlock()
	if w := h.works()["w"]; !slices.Equal(w.Open, []string{"c"}) || len(w.Results) != 1 {
		t.Fatalf("work after the reply %+v", w)
	}
	h.deliver(Delivery{From: "C", To: "B", Text: "nine", Role: "reply", ReplyTo: "c", Work: "w", ExchangeID: "rep"})
	h.settle()
	if w := h.works()["w"]; len(w.Open) != 0 {
		t.Fatalf("work after the read %+v", w)
	}
	_ = b
}

// SEM-WORK-002: a message to the Bot that waits for the caller's work is not sent.
func testWorkUpstreamRefused(t *testing.T) {
	h, _, _, a, b := inboxPair(t)
	got := make(chan string, 1)
	h.exec.script(b, func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		text, err := h.e.MessageBot(ctx, b, MessageBotArgs{To: "Ann", Message: "Here is the count: nine"})
		if err != nil {
			text = err.Error()
		}
		got <- text
		return StepCompleted, nil
	})
	relayRequest(h, "w", "A", "B", "count")
	text := <-got
	h.settle()
	if !strings.HasPrefix(text, "Not sent: Ann is waiting for the result of the work you are doing") ||
		!strings.Contains(text, "goes up to Ann") || len(h.rows()) != 0 {
		t.Fatalf("result %q rows %+v", text, h.rows())
	}
	_ = a
}

// SEM-WORK-003: at a start, a wait on a deleted Bot is given up as gone.
func testWorkGoneAtStart(t *testing.T) {
	h, store, team := newInboxHarness(t)
	a := h.bot("A", "Ann")
	h.bot("X", "Xi")
	store.put(FieldWorks, "w", Work{From: "X", To: "A", Open: []string{"c"}, Results: []WorkResult{}, At: 1})
	store.put(FieldWorks, "c", Work{From: "A", To: "Gone", Parent: "w", Open: []string{}, Results: []WorkResult{}, At: 1})
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script(a, holdIgnoringStop(entered, release, say("noted")))
	h.restartWith(team)
	h.start()
	h.wait(entered)
	defer func() { close(release); h.settle() }()
	got := relays(h.events(a), "reply")
	if len(got) != 1 || !got[0].source.Abandoned || !strings.Contains(got[0].text, "is no longer on the team") {
		t.Fatalf("A read %+v", got)
	}
	w := h.works()["w"]
	if len(w.Open) != 0 || len(w.Results) != 1 || !w.Results[0].Abandoned || w.Results[0].AbandonedReason != "gone" {
		t.Fatalf("work %+v", w)
	}
}

// SEM-WORK-004: a long result keeps its start in the team and the whole in a file.
func testWorkLongResult(t *testing.T) {
	h, store, team := newInboxHarness(t)
	h.bot("A", "Ann")
	h.bot("B", "Bea")
	h.start()
	h.e.OpenWork("w", Work{From: "A", To: "B"})
	h.e.OpenWork("c", Work{From: "B", To: "C", Parent: "w"})
	long := strings.Repeat("z", 2500)
	h.e.mu.Lock()
	h.e.closeWork("c", "Cy", long)
	h.e.mu.Unlock()
	var w Work
	store.get(FieldWorks, "w", &w)
	r := w.Results[0]
	if len(r.Text) != 2000 || r.Length != 2500 || r.File != "c.txt" {
		t.Fatalf("result %+v", r)
	}
	h.restartWith(team)
	h.start()
	h.e.mu.Lock()
	whole := h.e.answerText("w", "done", "Bea")
	h.e.mu.Unlock()
	if !strings.Contains(whole, "Cy:\n"+long) || strings.Contains(whole, "[cut;") {
		t.Fatalf("after restart %q", whole[:100])
	}
	if err := os.Remove(filepath.Join(h.results, "c.txt")); err != nil {
		t.Fatal(err)
	}
	h.e.mu.Lock()
	cut := h.e.answerText("w", "done", "Bea")
	h.e.mu.Unlock()
	if !strings.Contains(cut, "[cut; 2500 characters in all, the rest was not kept]") {
		t.Fatalf("without the file %q", cut[len(cut)-80:])
	}
}

// roomMember adds a Bot with a group session.
func roomMember(h *harness, botID, name, room string) string {
	h.bot(botID, name)
	id := "room-" + room + "-" + botID
	h.session(id)
	h.team.setOwner(id, Owner{Kind: GroupMember, BotID: botID, RoomID: room, RoomName: "Room " + room})
	return id
}

func roomCall(h *harness, botID, sessionID, room, exchangeID, text string) {
	h.t.Helper()
	h.deliver(Delivery{To: botID, SessionID: sessionID, Role: "room", RoomID: room, ExchangeID: exchangeID, Note: "your turn", Text: text})
}

// SEM-ROUTE-011: a group call answered with only a promise to start is asked once
// more; the promise is posted first; the retry's [PASS] still hands back.
func testPromiseOnlyRetry(t *testing.T) {
	h := newHarness(t)
	h.start()
	m := roomMember(h, "M", "Mo", "g")
	h.exec.script(m, say("收到，我先排查一下"), say("[PASS]"))
	roomCall(h, "M", m, "g", "x1", "fix the build")
	h.settle()
	if got := h.hooks.called("RoomStepText"); len(got) != 1 || !strings.Contains(got[0], "收到，我先排查一下") {
		t.Fatalf("opening %v", got)
	}
	texts := userTexts(h.turn(m, 2))
	if len(texts) != 1 || !strings.Contains(texts[0], retryPromiseText) {
		t.Fatalf("retry %v", texts)
	}
	if got := h.hooks.called("RoomWaiter"); len(got) != 1 || got[0] != "RoomWaiter x1 [PASS]" {
		t.Fatalf("waiter %v", got)
	}
	if got := h.hooks.called("LateRoomReply"); len(got) != 1 {
		t.Fatalf("late reply %v", got)
	}
	// A private chat's promise is not retried.
	b := h.bot("B", "Bea")
	h.exec.script(b, say("收到，我先排查一下"))
	h.prompt(b, "fix it")
	h.settle()
	if turnCount(h.events(b)) != 1 {
		t.Fatal("a private promise was retried")
	}
	if !PromisesWork("I'll check the logs now.") || PromisesWork("收到，我先排查过了，没有问题。") || PromisesWork("The build is green.") {
		t.Fatal("promise detection")
	}
}

// SEM-ROUTE-016: a waiter gets the member's reply, failure or nothing; once it left,
// the reply or failure is a late one in the group.
func testRoomWaiter(t *testing.T) {
	h := newHarness(t)
	h.start()
	m := roomMember(h, "M", "Mo", "g")
	h.hooks.waiters = map[string]bool{"x1": true, "x2": true}
	h.exec.script(m, say("done"), fail(llm.Failure{Code: "SERVER", Message: "boom"}), say("late"), fail(llm.Failure{Code: "SERVER", Message: "boom"}))
	for _, id := range []string{"x1", "x2", "x3", "x4"} {
		roomCall(h, "M", m, "g", id, "go")
		h.settle()
	}
	got := h.hooks.called("RoomWaiter")
	want := []string{"RoomWaiter x1 done", "RoomWaiter x2 failure SERVER", "RoomWaiter x3 late", "RoomWaiter x4 failure SERVER"}
	if !slices.Equal(got, want) {
		t.Fatalf("waiters %v", got)
	}
	if late := h.hooks.called("LateRoomReply"); len(late) != 1 || !strings.Contains(late[0], "x3 late") {
		t.Fatalf("late replies %v", late)
	}
	if late := h.hooks.called("LateRoomFailure"); len(late) != 1 || !strings.Contains(late[0], "x4 SERVER") {
		t.Fatalf("late failures %v", late)
	}
}

// SEM-ROUTE-019: an answer waits for the work it handed on, and goes up with it;
// a long one as a file.
func testAnswerWithSubWork(t *testing.T) {
	for _, long := range []bool{false, true} {
		h, _, _, a, b := inboxPair(t)
		c := h.bot("C", "Cy")
		h.hooks.long = true
		result := "C counted nine"
		if long {
			result = strings.Repeat("n", MessageInlineMax)
		}
		h.exec.script(b, func(ctx context.Context, step *Step) (StepEnd, error) {
			if _, err := streamSay("")(ctx, step); err != nil {
				return 0, err
			}
			if _, err := h.e.MessageBot(ctx, b, MessageBotArgs{To: "Cy", Message: "Count the scanners at the dock"}); err != nil {
				t.Error(err)
			}
			return StepCompleted, nil
		}, streamSay("B checked it"))
		h.exec.script(c, streamSay(result))
		if _, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: "Count the scanners"}); err != nil {
			t.Fatal(err)
		}
		for range 6 {
			h.pump()
			h.settle()
		}
		var answers []relayed
		for _, r := range relays(h.events(a), "reply") {
			answers = append(answers, r)
		}
		if len(answers) != 1 {
			t.Fatalf("A read %+v", answers)
		}
		if !long {
			want := "B checked it\n\n[Handed back to Bea for this work]\n\nCy:\nC counted nine"
			if !strings.HasSuffix(answers[0].text, want) {
				t.Fatalf("answer %q", answers[0].text)
			}
		} else if len(h.hooks.called("AttachLong Answer from Bea.txt")) != 1 {
			t.Fatalf("the long answer did not go as a file: %v", h.hooks.calls)
		}
		_ = c
	}
}

// SEM-ROUTE-020: a reply that cannot be delivered is reported to its sender, and
// marked failed in the work it was for.
func testReplyDeliveryFailed(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	h.e.OpenWork("wa", Work{To: "A"})
	h.e.OpenWork("wb", Work{From: "A", To: "B", Parent: "wa"})
	h.log.failWith = func(id string, drafts []session.Draft) error {
		if id != a {
			return nil
		}
		for _, d := range drafts {
			raw := string(mustJSON(d.Data))
			if strings.Contains(raw, "Reply from") && !strings.Contains(raw, "could not send its reply") {
				return errors.New("session unavailable")
			}
		}
		return nil
	}
	h.exec.script(b, say("nine"))
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script(a, holdIgnoringStop(entered, release, say("noted")))
	h.deliver(Delivery{From: "A", To: "B", Text: "count", Role: "request", ExchangeID: "wb", FromPart: a})
	h.wait(entered)
	defer func() { close(release); h.settle() }()
	got := relays(h.events(a), "reply")
	if len(got) != 1 || !strings.Contains(got[0].text, "Bea could not send its reply to you (") || !strings.HasSuffix(got[0].text, "what it had answered:\nnine") {
		t.Fatalf("A read %+v", got)
	}
	if w := h.works()["wa"]; len(w.Results) != 1 || !w.Results[0].Failed {
		t.Fatalf("work %+v", w)
	}
}

// SEM-ROUTE-021: once the user gave up waiting, the waiting Bot is told, and the
// answer that comes later is marked late.
func testLateAnswer(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	h.e.OpenWork("wa", Work{From: "X", To: "A"})
	h.e.OpenWork("wb", Work{From: "A", To: "B", Parent: "wa"})
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script(b, holdIgnoringStop(entered, release, say("nine")))
	h.deliver(Delivery{From: "A", To: "B", Text: "count", Role: "request", ExchangeID: "wb", FromPart: a})
	h.wait(entered)
	if err := h.e.AbandonWork("wb"); err != nil {
		t.Fatal(err)
	}
	h.settle2(a)
	close(release)
	h.settle()
	got := relays(h.events(a), "reply")
	if len(got) != 2 || !strings.HasPrefix(got[0].text, "[Waiting given up · Bea did not hand back this work") ||
		!strings.Contains(got[1].text, "[Late answer: the user had already given up waiting") {
		t.Fatalf("A read %+v", got)
	}
}

// settle2 waits for one session.
func (h *harness) settle2(id string) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), 10*time.Second)
	defer cancel()
	if err := h.e.WaitIdle(ctx, id); err != nil {
		h.t.Fatal(err)
	}
}

// SEM-ROUTE-022: deleting a Bot tells each Bot that waits for it once, and stops
// its subagents.
func testDeletedBotTells(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	c := h.bot("C", "Cy")
	entered := make(chan struct{}, 1)
	h.exec.script(b, holdIgnoringStop(entered, make(chan struct{}), say("never")))
	relayRequest(h, "running", "A", "B", "first")
	h.wait(entered)
	relayRequest(h, "queued", "C", "B", "second")
	h.e.OpenWork("tree", Work{From: "A", To: "B"})
	h.hooks.mu.Lock()
	h.hooks.children[b] = []string{"child-1"}
	h.hooks.mu.Unlock()
	h.e.ReleaseBot("B", []string{b})
	h.settle2(a)
	h.settle2(c)
	text := "Bea was deleted before it could answer your message."
	countIn := func(id string) int {
		n := 0
		for _, r := range relays(h.events(id), "") {
			if strings.HasSuffix(r.text, text) {
				n++
			}
		}
		return n
	}
	if countIn(a) != 2 || countIn(c) != 1 {
		t.Fatalf("A told %d, C told %d", countIn(a), countIn(c))
	}
	if got := h.hooks.called("InterruptSubagent child-1"); len(got) != 1 {
		t.Fatalf("subagents %v", h.hooks.calls)
	}
}

// SEM-CANCEL-007: stopping a member's call cancels the turn that answers it, or
// takes the call out of its inbox; both stop its subagents.
func testStopRoomTurn(t *testing.T) {
	h := newHarness(t)
	h.start()
	m := roomMember(h, "M", "Mo", "g")
	entered := make(chan struct{}, 1)
	h.exec.script(m, hold(entered, nil))
	roomCall(h, "M", m, "g", "x1", "work")
	h.wait(entered)
	roomCall(h, "M", m, "g", "x2", "more")
	h.hooks.mu.Lock()
	h.hooks.children[m] = []string{"child-1"}
	h.hooks.mu.Unlock()
	h.e.StopRoomTurn(m, "x2")
	nextStep, nextTurn, _ := h.e.Pending(t.Context(), m)
	if len(nextStep)+len(nextTurn) != 0 {
		t.Fatal("the call is still in the inbox")
	}
	h.hooks.mu.Lock()
	h.hooks.children[m] = []string{"child-2"}
	h.hooks.mu.Unlock()
	h.e.StopRoomTurn(m, "x1")
	h.settle()
	end := lastEnd(t, h.events(m))
	if end.Kind != EndAborted || end.Reason == nil || end.Reason.Reason != ReasonStopped {
		t.Fatalf("end %+v", end)
	}
	if len(h.hooks.called("LateRoomReply")) != 0 || len(h.hooks.called("RoomWaiter x1 ")) != 1 {
		t.Fatalf("calls %v", h.hooks.calls)
	}
	if len(h.hooks.called("InterruptSubagent child-1")) != 1 || len(h.hooks.called("InterruptSubagent child-2")) != 1 {
		t.Fatalf("subagents %v", h.hooks.calls)
	}
}

// SEM-RES-010: a member's call a restart cut is delivered again as the same call,
// and the group reads that it picks up; a member that left is only marked.
func testRoomResume(t *testing.T) {
	for _, left := range []bool{false, true} {
		h := newHarness(t)
		h.start()
		m := roomMember(h, "M", "Mo", "g")
		entered := make(chan struct{}, 1)
		h.exec.script(m, holdIgnoringStop(entered, make(chan struct{}), say("never")))
		roomCall(h, "M", m, "g", "x1", "work")
		h.wait(entered)
		h.kill()
		if left {
			h.team.setOwner(m, Owner{Kind: PastPart, BotID: "M", RoomID: "g"})
		}
		h.restart()
		h.start()
		h.timers.fire(h.e.cfg.ResumeDelay)
		h.settle()
		var resumed []relayed
		for _, r := range relays(h.events(m), "room") {
			if r.source.Resumed {
				resumed = append(resumed, r)
			}
		}
		if left {
			if len(resumed) != 0 || len(h.hooks.called("MarkRestartNeedsRetry")) == 0 {
				t.Fatalf("left: resumed %+v calls %v", resumed, h.hooks.calls)
			}
			continue
		}
		if len(resumed) != 1 || resumed[0].source.ExchangeID != "x1" || !strings.Contains(resumed[0].text, "picking up after a restart") {
			t.Fatalf("resumed %+v", resumed)
		}
		if got := h.hooks.called("RoomResumed g M"); len(got) != 1 {
			t.Fatalf("calls %v", h.hooks.calls)
		}
	}
}

// SEM-SUB-004: a subagent run is work handed on: the answer waits for it and
// carries its closing text.
func testSubagentSubWork(t *testing.T) {
	h := newHarness(t)
	h.start()
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	h.exec.script(b, func(ctx context.Context, step *Step) (StepEnd, error) {
		if err := step.AppendInput(ctx); err != nil {
			return 0, err
		}
		h.e.SubagentStarted("child-1", b)
		if _, err := step.Append(ctx, header(step), assistant(step, llm.Text("A helper is on it."))); err != nil {
			return 0, err
		}
		return StepCompleted, nil
	}, say("All counted."))
	relayRequest(h, "w", "A", "B", "count")
	h.settle()
	if got := relays(h.events(a), "reply"); len(got) != 0 {
		t.Fatalf("A was answered before the helper: %+v", got)
	}
	w := h.works()["w"]
	if len(w.Open) != 1 {
		t.Fatalf("work %+v", w)
	}
	notice := Message{ID: "n1", Role: llm.RoleUser, Content: []llm.Block{llm.Text("Background subagent child-1 failed before it finished."),
		llm.Text("Its closing message:"), llm.Text("half the shelves")},
		Source: mustJSON(map[string]string{"kind": KindSubagentSettled, "senderSessionId": "child-1", "stopReason": "error"})}
	if err := h.e.SubagentSettledNotice(t.Context(), b, notice, false); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.settle()
	got := relays(h.events(a), "reply")
	if len(got) != 1 || !strings.Contains(got[0].text, "All counted.\n\n[Handed back to Bea for this work]\n\nsubagent:\nsubagent ended (error) before it finished. What it had written:\nhalf the shelves") {
		t.Fatalf("A read %+v", got)
	}
}
