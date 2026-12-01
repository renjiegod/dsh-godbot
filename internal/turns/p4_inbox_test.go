package turns

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
)

// inboxPair is A and B, each with a chat, on an engine that runs the Bot inbox.
func inboxPair(t *testing.T) (*harness, *memStore, *convTeam, string, string) {
	h, store, team := newInboxHarness(t)
	a := h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	h.start()
	h.pump()
	return h, store, team, a, b
}

func request(h *harness, id, from, to, text string) Delivery {
	return Delivery{From: from, To: to, SessionID: h.e.chatOf(to), FromPart: h.e.chatOf(from), Text: text, Role: "request", ExchangeID: id}
}

func (h *harness) enqueue(d Delivery, opt EnqueueOptions) *InboxRow {
	h.t.Helper()
	row, err := h.e.EnqueueBotDelivery(d, opt)
	if err != nil {
		h.t.Fatal(err)
	}
	return row
}

// blockBot marks a Bot blocked by a failure newer than any row.
func (h *harness) blockBot(id, code string) {
	h.team.mu.Lock()
	h.team.states[id] = BotState{Blocked: &Block{Code: code, At: h.clock.millis() + 1}}
	h.team.mu.Unlock()
}

func (h *harness) unblock(id string) {
	h.team.mu.Lock()
	h.team.states[id] = BotState{}
	h.team.mu.Unlock()
}

// SEM-INBOX-001: an admission that cannot be saved leaves nothing behind: no row,
// no work, no request binding.
func testInboxAdmissionSaved(t *testing.T) {
	h, store, _, a, _ := inboxPair(t)
	store.failing(FieldInbox)
	_, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: "Count the scanners", RequestID: "r1"})
	if err == nil {
		t.Fatal("the admission did not fail")
	}
	if len(h.rows()) != 0 {
		t.Fatalf("rows: %+v", h.rows())
	}
	if len(h.works()) != 0 {
		t.Fatalf("works: %+v", h.works())
	}
	var record RequestRecord
	for _, key := range sortedIDs(h.e.requests) {
		record = *h.e.requests[key]
	}
	if record.DeliveryID != "" || record.Outcome != "uncertain" {
		t.Fatalf("request record %+v", record)
	}
}

// SEM-INBOX-002: a later request of a conversation waits until the one before it
// is accepted; another conversation goes on.
func testInboxOrdered(t *testing.T) {
	h, _, _, a, b := inboxPair(t)
	c := h.bot("C", "Cy")
	h.blockBot("B", "QUOTA")
	h.enqueue(request(h, "r1", "A", "B", "first"), EnqueueOptions{})
	h.enqueue(request(h, "r2", "A", "B", "second"), EnqueueOptions{})
	h.enqueue(request(h, "r3", "A", "C", "elsewhere"), EnqueueOptions{})
	h.pump()
	h.settle()
	r1, r2 := h.rowOf("r1"), h.rowOf("r2")
	if r1.State != RowBlocked || r1.Reason != "QUOTA" || r2.State != RowQueued || r1.Sequence != 1 || r2.Sequence != 2 {
		t.Fatalf("rows %+v %+v", r1, r2)
	}
	if len(relays(h.events(b), "")) != 0 {
		t.Fatal("B got a request while the first was blocked")
	}
	if got := relayTexts(h.events(c)); len(got) != 1 || !strings.HasSuffix(got[0], "elsewhere") {
		t.Fatalf("C read %v", got)
	}
	if h.rowOf("r3").AcceptedAt == 0 {
		t.Fatalf("r3 %+v", h.rowOf("r3"))
	}
	h.unblock("B")
	h.later(time.Second)
	h.settle()
	h.pump()
	h.settle()
	got := relayTexts(h.events(b))
	if len(got) != 2 || !strings.HasSuffix(got[0], "first") || !strings.HasSuffix(got[1], "second") {
		t.Fatalf("B read %v", got)
	}
	_ = a
}

// SEM-INBOX-003: an update to an unread request joins it.
func testInboxUnreadMerge(t *testing.T) {
	h, _, _, a, _ := inboxPair(t)
	h.blockBot("B", "QUOTA")
	first, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: "Count the barcode scanners in the warehouse inventory"})
	if err != nil {
		t.Fatal(err)
	}
	h.pump()
	rows := h.rows()
	if len(rows) != 1 {
		t.Fatalf("rows %+v (%s)", rows, first)
	}
	row := rows[0]
	merged, err := h.messageBot(a, MessageBotArgs{To: "Bea", Message: "Also count the barcode scanners in the warehouse annex inventory"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(merged, "Your update was added to the earlier unread message.") {
		t.Fatalf("receipt %q", merged)
	}
	after := h.rows()
	if len(after) != 1 || after[0].ID != row.ID || after[0].Sequence != row.Sequence {
		t.Fatalf("rows %+v", after)
	}
	if want := row.Args.Text + "\n\n" + "Also count the barcode scanners in the warehouse annex inventory"; after[0].Args.Text != want {
		t.Fatalf("text %q", after[0].Args.Text)
	}
}

// SEM-INBOX-004: a model-routed recipient that is busy reads a request in a turn
// of its own once it is idle; nothing steers its running turn.
func testInboxWaitsForIdle(t *testing.T) {
	h, _, _, _, b := inboxPair(t)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script(b, hold(entered, release))
	h.prompt(b, "busy")
	h.wait(entered)
	d := request(h, "r1", "A", "B", "now please")
	d.Steer = true
	h.enqueue(d, EnqueueOptions{})
	h.pump()
	if h.rowOf("r1").State != RowQueued {
		t.Fatalf("row %+v", h.rowOf("r1"))
	}
	close(release)
	h.settle()
	h.pump()
	h.settle()
	if texts := userTexts(h.turn(b, 1)); slices.ContainsFunc(texts, func(s string) bool { return strings.Contains(s, "now please") }) {
		t.Fatal("the request steered the running turn")
	}
	if texts := relayTexts(h.turn(b, 2)); len(texts) != 1 || !strings.HasSuffix(texts[0], "now please") {
		t.Fatalf("turn 2 read %v", texts)
	}
}

// SEM-INBOX-006: a call refused before any input blocks the row with a backoff;
// once fixed it goes in its original order.
func testInboxRefusedBackoff(t *testing.T) {
	h, _, _, a, b := inboxPair(t)
	refusals := 2
	h.models.refuse = func(req llm.Request) error {
		h.models.mu.Lock()
		defer h.models.mu.Unlock()
		if refusals > 0 {
			refusals--
			return &llm.Failure{Code: "UNSUPPORTED_REASONING_EFFORT", Message: "effort not supported"}
		}
		return nil
	}
	h.enqueue(request(h, "r1", "A", "B", "first"), EnqueueOptions{})
	h.enqueue(request(h, "r2", "A", "B", "second"), EnqueueOptions{})
	start := h.clock.millis()
	h.pump()
	h.settle()
	r1 := h.rowOf("r1")
	if r1.State != RowBlocked || r1.Reason != "UNSUPPORTED_REASONING_EFFORT" || r1.Failures != 1 || r1.RetryAt != start+1000 {
		t.Fatalf("first refusal %+v", r1)
	}
	if lines := h.e.InboxStatusForBot("B", "A"); !slices.ContainsFunc(lines, func(l string) bool {
		return strings.Contains(l, "Blocked (UNSUPPORTED_REASONING_EFFORT)")
	}) {
		t.Fatalf("list_bots lines %v", lines)
	}
	h.later(time.Second)
	h.settle()
	r1 = h.rowOf("r1")
	if r1.Failures != 2 || r1.RetryAt != h.clock.millis()+2000 {
		t.Fatalf("second refusal %+v", r1)
	}
	h.later(2 * time.Second)
	h.settle()
	h.pump()
	h.settle()
	got := relays(h.events(b), "request")
	var order []string
	for _, r := range got {
		if !slices.Contains(order, r.source.ExchangeID) {
			order = append(order, r.source.ExchangeID)
		}
	}
	if !slices.Equal(order, []string{"r1", "r2"}) || h.rowOf("r1").AcceptedAt == 0 || h.rowOf("r2").AcceptedAt == 0 {
		t.Fatalf("order %v rows %+v", order, h.rows())
	}
	_ = a
}

// SEM-INBOX-007: an attempt the log kept but that was refused leaves the model's
// input once a new attempt is made.
func testInboxStaleAttemptFiltered(t *testing.T) {
	h, _, _, _, b := inboxPair(t)
	refused := true
	h.models.refuse = func(req llm.Request) error {
		h.models.mu.Lock()
		defer h.models.mu.Unlock()
		if refused {
			refused = false
			return &llm.Failure{Code: "UNSUPPORTED_REASONING_EFFORT"}
		}
		return nil
	}
	h.enqueue(request(h, "r1", "A", "B", "count"), EnqueueOptions{})
	h.pump()
	h.settle()
	h.later(time.Second)
	h.settle()
	var tokens []string
	for _, r := range relays(h.events(b), "request") {
		tokens = append(tokens, tokenOf(r.source))
	}
	if len(tokens) != 2 || tokens[0] == tokens[1] {
		t.Fatalf("attempts %v", tokens)
	}
	h.models.mu.Lock()
	last := h.models.requests[len(h.models.requests)-1]
	h.models.mu.Unlock()
	var sent []string
	for _, m := range last.Messages {
		if s := sourceOf(m); s.ExchangeID == "r1" {
			sent = append(sent, tokenOf(s))
		}
	}
	if !slices.Equal(sent, []string{tokens[1]}) {
		t.Fatalf("the model read attempts %v of %v", sent, tokens)
	}
}

// SEM-INBOX-008: the first content the model streams accepts the row.
func testInboxAcceptOnContent(t *testing.T) {
	h, _, _, _, _ := inboxPair(t)
	states := map[int]string{}
	h.models.routes["fake/m"] = func(context.Context) *fakeStream {
		return &fakeStream{chunks: textChunks("ok"), before: func(i int) {
			for _, row := range h.e.InboxRows() {
				if row.ID == "r1" {
					states[i] = row.State
				}
			}
		}}
	}
	h.enqueue(request(h, "r1", "A", "B", "count"), EnqueueOptions{})
	h.pump()
	h.settle()
	if states[0] != RowSending || states[1] != RowSending || states[2] != RowAccepted {
		t.Fatalf("states by chunk %v", states)
	}
}

// SEM-INBOX-009: what each row becomes when the turn that took it ends.
func testInboxTurnEnd(t *testing.T) {
	h, _, _, _, b := inboxPair(t)
	e := h.e
	turn := int64(5)
	mk := func(id, state, role string, steered bool) *InboxRow {
		t5 := turn
		row := &InboxRow{ID: id, Conversation: b, Sequence: 1, State: state, Args: Delivery{From: "A", To: "B", Role: role, ExchangeID: id},
			Attempt: &InboxAttempt{Token: "t-" + id, SessionID: b, Turn: &t5, Steered: steered}}
		if state == RowAccepted {
			row.AcceptedAt = 1
		}
		return row
	}
	end := func(reason EndReason, rows ...*InboxRow) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.inbox.rows, e.inbox.order = map[string]*InboxRow{}, nil
		for _, row := range rows {
			e.inbox.put(row)
		}
		e.inboxObserve(b, session.Event{Type: session.TypeTurnEnd, Data: mustJSON(turnEndData{Turn: turn, Reason: reason})})
	}
	stopped := mk("s", RowAccepted, "request", false)
	end(EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseUser}}, stopped)
	cut := mk("c", RowAccepted, "request", false)
	end(EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseDisposed}}, cut)
	reply := mk("r", RowAccepted, "reply", false)
	end(EndReason{Kind: EndCompleted}, reply)
	staged := mk("st", RowStaged, "request", false)
	end(EndReason{Kind: EndError, Error: &llm.Failure{Code: "SERVER"}}, staged)
	sending := mk("se", RowSending, "request", false)
	end(EndReason{Kind: EndCompleted}, sending)
	failed := mk("f", RowAccepted, "request", false)
	end(EndReason{Kind: EndError, Error: &llm.Failure{Code: "SERVER"}}, failed)
	steerCut := mk("sc", RowAccepted, "request", false)
	end(EndReason{Kind: EndAborted, Reason: &Cause{Kind: CauseHook, Reason: ReasonSteer}}, steerCut)
	check := func(what string, ok bool, row *InboxRow) {
		if !ok {
			t.Fatalf("%s: %+v", what, row)
		}
	}
	check("stopped", stopped.State == RowStopped, stopped)
	check("restart cut", cut.State == RowAccepted && cut.Check != 0 && e.inbox.startupChecks["c"], cut)
	check("reply done", reply.Done, reply)
	check("staged error", staged.State == RowBlocked && staged.RetryAt != 0 && staged.Attempt == nil, staged)
	check("sending", sending.State == RowBlocked && sending.Reason == "ENGINE_RECEIPT_UNKNOWN" && sending.Check != 0, sending)
	check("accepted failed", failed.State == RowBlocked && failed.Reason == "SERVER" && failed.RetryAt == 0, failed)
	check("steer cut", steerCut.State == RowAccepted && steerCut.Reason == "", steerCut)
}

// SEM-INBOX-010: stopping a conversation stops only its rows.
func testInboxStopScoped(t *testing.T) {
	h, _, team, a, b := inboxPair(t)
	other, err := team.NewBackgroundConversation(t.Context(), "B", "other")
	if err != nil {
		t.Fatal(err)
	}
	h.blockBot("B", "QUOTA")
	h.enqueue(request(h, "r1", "A", "B", "one"), EnqueueOptions{})
	d := request(h, "r2", "A", "B", "two")
	d.SessionID = other
	h.enqueue(d, EnqueueOptions{})
	h.pump()
	if _, err := h.e.StopChat(t.Context(), "B", b); err != nil {
		t.Fatal(err)
	}
	if h.rowOf("r1").State != RowStopped || h.rowOf("r2").State == RowStopped {
		t.Fatalf("rows %+v", h.rows())
	}
	_ = a
}

// SEM-INBOX-011: replying twice to one request keeps one reply row.
func testInboxReplyOnce(t *testing.T) {
	h, _, _, a, b := inboxPair(t)
	h.blockBot("A", "QUOTA")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	h.exec.script(b, streamThen(func(context.Context, *Step) {
		entered <- struct{}{}
		<-release
	}, "seventeen"))
	h.enqueue(request(h, "r1", "A", "B", "count"), EnqueueOptions{})
	h.pump()
	h.wait(entered)
	defer func() { close(release); h.settle() }()
	e := h.e
	e.mu.Lock()
	source := Source{Kind: KindBot, Role: "request", ExchangeID: "r1", SenderSessionID: "A", SenderPart: a}
	first := e.queueReply("r1", b, source, "seventeen", nil)
	second := e.queueReply("r1", b, source, "seventeen", nil)
	e.mu.Unlock()
	if !first || second {
		t.Fatalf("queueReply %v %v", first, second)
	}
	var replies int
	for _, row := range h.rows() {
		if row.ID == "reply/r1" {
			replies++
		}
	}
	if replies != 1 || h.rowOf("r1").State != RowReplied {
		t.Fatalf("rows %+v", h.rows())
	}
}

// recoveredRow sets up an accepted row whose turn completed with text, as a
// restart leaves it, for the startup check.
func recoveredRow(t *testing.T, h *harness, b string) {
	t.Helper()
	token := "tok-1"
	source := Source{Kind: KindBot, Form: "relay", Role: "request", ExchangeID: "r1", InboxAttempt: mustJSON(token), SenderName: "Ann", SenderSessionID: "A"}
	if _, err := h.db.Append(t.Context(), b,
		session.Draft{Type: session.TypeTurnStart, Data: turnData{Turn: 1}},
		session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append, Data: Message{ID: "m1", Role: llm.RoleUser, Content: []llm.Block{llm.Text("[Message from Ann]\ncount")}, Source: mustJSON(source)}},
		session.Draft{Type: session.TypeAssistantMessage, SurfaceOp: session.Append, Data: map[string]any{"turn": 1, "step": 1,
			"message": llm.Message{ID: "a1", Role: llm.RoleAssistant, Content: []llm.Block{llm.Text("seventeen")}}}},
		session.Draft{Type: session.TypeTurnEnd, Data: turnEndData{Turn: 1, Reason: EndReason{Kind: EndCompleted}}},
	); err != nil {
		t.Fatal(err)
	}
	one := int64(1)
	h.store.(*memStore).put(FieldInbox, "r1", InboxRow{ID: "r1", Conversation: b, Sequence: 1, At: 1, State: RowAccepted, AcceptedAt: 2,
		Args:    Delivery{From: "A", To: "B", SessionID: b, Role: "request", ExchangeID: "r1", Text: "count"},
		Attempt: &InboxAttempt{Token: token, SessionID: b, Turn: &one}})
}

// SEM-INBOX-012: a reply that fails to be prepared is retried in 5 s; the request
// does not go back to the queue.
func testInboxReplyRetry(t *testing.T) {
	h, store, team := newInboxHarness(t)
	h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	recoveredRow(t, h, b)
	h.hooks.finishErr = errors.New("attachment store unavailable")
	h.restartWith(team)
	h.start()
	h.pump()
	row := h.rowOf("r1")
	if row.State != RowAccepted || row.Check != h.clock.millis()+5000 {
		t.Fatalf("row after failure %+v", row)
	}
	if turnCount(h.events(b)) != 1 {
		t.Fatal("the request was delivered again")
	}
	h.hooks.mu.Lock()
	h.hooks.finishErr = nil
	h.hooks.mu.Unlock()
	h.later(5 * time.Second)
	if h.rowOf("r1").State != RowReplied {
		t.Fatalf("row %+v", h.rowOf("r1"))
	}
	var reply InboxRow
	if !store.get(FieldInbox, "reply/r1", &reply) || !strings.Contains(reply.Args.Text, "seventeen") {
		t.Fatalf("reply %+v", reply)
	}
}

// SEM-INBOX-013: an old inflight Bot request becomes a row that is checked; with no
// turn that took it, it is delivered again.
func testInboxLegacy(t *testing.T) {
	h, _, team := newInboxHarness(t)
	h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	doc := Inflight{Turns: map[string]TurnRecord{}, Inputs: map[string][]InputItem{}, Queued: map[string][]QueuedItem{
		b: {{At: 5, Args: Delivery{From: "A", To: "B", Text: "legacy", Role: "request", ExchangeID: "old-1"}}},
	}}
	if err := h.journal.Save(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	h.restartWith(team)
	h.start()
	e := h.e
	e.mu.Lock()
	row := *e.inbox.rows["old-1"]
	e.mu.Unlock()
	if !row.LegacyInput || row.Reason != "CHECKING_LEGACY_DELIVERY" || row.Attempt == nil || !row.Attempt.Legacy {
		t.Fatalf("migrated row %+v", row)
	}
	h.pump()
	// The row waits for the restart recovery of its session, which does not send
	// it again.
	h.timers.fire(e.cfg.ResumeDelay)
	h.settle()
	h.later(time.Second)
	h.settle()
	if got := relays(h.events(b), "request"); len(got) != 1 || got[0].source.ExchangeID != "old-1" || tokenOf(got[0].source) == "" {
		t.Fatalf("B read %+v", got)
	}
	if h.rowOf("old-1").AcceptedAt == 0 {
		t.Fatalf("row %+v", h.rowOf("old-1"))
	}
}

// SEM-INBOX-014: a staged copy in the log whose turn was refused before input is
// no acceptance: the copy goes, the row is queued again and delivered.
func testInboxLoggedIsNotAccepted(t *testing.T) {
	h, store, team := newInboxHarness(t)
	h.bot("A", "Ann")
	b := h.bot("B", "Bea")
	source := Source{Kind: KindBot, Form: "relay", Role: "request", ExchangeID: "r1", InboxAttempt: mustJSON("tok-1"), SenderName: "Ann", SenderSessionID: "A"}
	if _, err := h.db.Append(t.Context(), b,
		session.Draft{Type: session.TypeTurnStart, Data: turnData{Turn: 1}},
		session.Draft{Type: session.TypeUserMessage, SurfaceOp: session.Append, Data: Message{ID: "m1", Role: llm.RoleUser, Content: []llm.Block{llm.Text("[Message from Ann]\ncount")}, Source: mustJSON(source)}},
		session.Draft{Type: session.TypeTurnEnd, Data: turnEndData{Turn: 1, Reason: EndReason{Kind: EndError, Error: &llm.Failure{Code: "UNSUPPORTED_REASONING_EFFORT"}}}},
	); err != nil {
		t.Fatal(err)
	}
	one := int64(1)
	store.put(FieldInbox, "r1", InboxRow{ID: "r1", Conversation: b, Sequence: 1, At: 1, State: RowStaged,
		Args:    Delivery{From: "A", To: "B", SessionID: b, Role: "request", ExchangeID: "r1", Text: "count"},
		Attempt: &InboxAttempt{Token: "tok-1", SessionID: b, Turn: &one}})
	h.restartWith(team)
	h.start()
	h.pump()
	h.settle()
	h.pump()
	h.settle()
	got := relays(h.events(b), "request")
	if len(got) != 2 || tokenOf(got[1].source) == "tok-1" {
		t.Fatalf("B read %+v", got)
	}
	if h.rowOf("r1").AcceptedAt == 0 {
		t.Fatalf("row %+v", h.rowOf("r1"))
	}
}

// SEM-INBOX-015: only the recipient's turn that executes an accepted request
// records its progress, cleaned and cut to 500.
func testInboxProgress(t *testing.T) {
	h, _, _, a, b := inboxPair(t)
	results := make(chan [2]bool, 1)
	h.exec.script(b, streamThen(func(ctx context.Context, step *Step) {
		mine, err1 := h.e.RecordInboxProgress(b, "half  done\n"+strings.Repeat("x", 600), false)
		theirs, err2 := h.e.RecordInboxProgress(a, "not mine", false)
		if err1 != nil || err2 != nil {
			t.Errorf("progress: %v %v", err1, err2)
		}
		results <- [2]bool{mine, theirs}
	}, "done"))
	h.enqueue(request(h, "r1", "A", "B", "count"), EnqueueOptions{})
	h.pump()
	got := <-results
	h.settle()
	if !got[0] || got[1] {
		t.Fatalf("recorded %v", got)
	}
	p := h.rowOf("r1").Progress
	if p == nil || !strings.HasPrefix(p.Text, "half done x") || utf16Len(p.Text) != 500 {
		t.Fatalf("progress %+v", p)
	}
}

// SEM-INBOX-016: an accepted request a restart cut is picked up again with its
// exchange, and answered once it completes.
func testInboxAcceptedResume(t *testing.T) {
	h, _, team, a, b := inboxPair(t)
	entered := make(chan struct{}, 1)
	h.exec.script(b, streamThen(func(ctx context.Context, step *Step) {
		entered <- struct{}{}
		<-ctx.Done()
	}, "never"))
	h.enqueue(request(h, "r1", "A", "B", "count"), EnqueueOptions{OpenWork: &Work{From: "A", To: "B"}})
	h.pump()
	h.wait(entered)
	if h.rowOf("r1").State != RowAccepted {
		t.Fatalf("row %+v", h.rowOf("r1"))
	}
	h.kill()
	h.restartWith(team)
	h.exec.script(b, streamSay("seventeen"))
	h.start()
	h.pump()
	h.timers.fire(h.e.cfg.ResumeDelay)
	h.settle()
	h.pump()
	h.settle()
	h.pump()
	h.settle()
	var resumed []relayed
	for _, r := range relays(h.events(b), "request") {
		if r.source.Resumed {
			resumed = append(resumed, r)
		}
	}
	if len(resumed) != 1 || resumed[0].source.ExchangeID != "r1" ||
		!strings.Contains(resumed[0].text, "Continue the work associated with message r1 in this conversation.") {
		t.Fatalf("resumed %+v", resumed)
	}
	if row := h.rowOf("r1"); row.State != RowReplied || row.Resume == nil {
		t.Fatalf("row %+v", row)
	}
	if got := relays(h.events(a), "reply"); len(got) != 1 || !strings.Contains(got[0].text, "seventeen") {
		t.Fatalf("A read %+v", got)
	}
}

// unused keeps json imported for helpers that marshal rows.
var _ = json.Marshal
