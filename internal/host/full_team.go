package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/llm"

	"github.com/renjiegod/godbot/internal/schedule"
	"github.com/renjiegod/godbot/internal/turns"
)

// Full-team CI runs (src/host/full-team-runs.js): a CI grant bound to one Bot or
// group runs its title and acceptance criteria there as "Godbot CI" work. The
// run's root task follows that work; what its Bot hands on under it (message_bot,
// subagents, group members) becomes child tasks. Every task reports the text its
// work closed with, and the owner accepts each report or sends the whole run back
// for a new attempt (automation.fullReview, the CI page and the work board's run
// card). Data stays where the JS host kept it: automationRuns (with targetId),
// automationRequests, fullTeamTasks, fullTeamWork and fullTeamEvidence.

const (
	fullTasks    = "fullTeamTasks"
	fullWorks    = "fullTeamWork"
	fullEvidence = "fullTeamEvidence"
)

func ciMarker(id string) string { return "[Godbot CI " + id + "]" }

func statusErr(status int, message string) error {
	return &schedule.StatusError{Status: status, Message: message}
}

var errFullUnavailable = statusErr(404, "No accessible bound Bot or group for this target")

func fullRunning(row object) bool { return row != nil && str(row["status"]) == "running" }

type fullRuns struct{ b *board }

// targets are the Bots and groups a CI grant may bind to (bot-task-workspace.js targets).
func (env *boardEnv) ciTargets() []map[string]any {
	out := []map[string]any{}
	for _, bot := range env.visibleBots {
		out = append(out, map[string]any{"id": "bot/" + str(bot["id"]), "name": bot["name"]})
	}
	for _, room := range env.visibleRooms {
		out = append(out, map[string]any{"id": "room/" + str(room["id"]), "name": room["name"]})
	}
	return out
}

func (f *fullRuns) authorize(env *boardEnv, targetID string) {
	if !env.allowed[targetID] {
		throw(errFullUnavailable)
	}
}

// task writes a task row and the work it follows (FullTeamRuns.task).
func (f *fullRuns) task(t *btx, run object, id, targetID, parentTaskID, workID string) object {
	prior := t.get(fullTasks, id)
	row := object{"id": id, "createdAt": f.b.now()}
	for key, value := range prior {
		row[key] = value
	}
	evidence := float64(num(prior["evidenceRevision"]))
	for key, value := range (object{"id": id, "runId": run["id"], "teamId": run["teamId"], "targetId": targetID, "workId": workID,
		"parentTaskId": parentTaskID, "attempt": run["attempt"], "status": "running", "roomSeq": nil, "questionId": nil,
		"questionSession": nil, "waitingForChildren": false, "reviewedEvidenceRevision": nil, "boardFailureReceipt": nil,
		"evidenceRevision": evidence, "detail": nil}) {
		row[key] = value
	}
	if parentTaskID == "" {
		delete(row, "parentTaskId")
	}
	t.put(fullWorks, object{"id": workID, "taskId": id, "runId": run["id"]})
	return t.put(fullTasks, row)
}

// live is the running task that follows work id.
func (f *fullRuns) live(t *btx, id string) object {
	if id == "" {
		return nil
	}
	key := t.get(fullWorks, id)
	if key == nil {
		return nil
	}
	row := t.get(fullTasks, str(key["taskId"]))
	if fullRunning(row) && str(row["workId"]) == id {
		return row
	}
	return nil
}

func (f *fullRuns) assertIdle(t *btx, targetID string) {
	for _, row := range t.all(fullTasks) {
		if str(row["targetId"]) == targetID && fullRunning(row) {
			throw(statusErr(409, "A CI run already owns this target"))
		}
	}
}

func jsArrayJSON(values ...any) string { return string(jsonText(values)) }

func sha256Text(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// Submit is POST /runs with a grant bound to a target (FullTeamRuns.submit).
func (f *fullRuns) Submit(ctx context.Context, principal map[string]any, requestID string, input map[string]any) (map[string]any, error) {
	b := f.b
	if b.isClosed() {
		return nil, errHostStopping
	}
	if strings.TrimSpace(requestID) == "" || len(requestID) > 256 || input["ownerId"] != nil {
		return nil, statusErr(400, "A request ID is required. The grant specifies the full-team target.")
	}
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	var out object
	var dispatch object
	err := b.transact(func(t *btx) {
		title := requiredText(input["title"], "Task title")
		criteria := requiredText(input["criteria"], "Acceptance criteria")
		targetID := str(principal["targetId"])
		f.authorize(env, targetID)
		receipt := jsArrayJSON(principal["id"], requestID)
		fingerprint := sha256Text(jsArrayJSON(targetID, title, criteria))
		if prior := t.get("automationRequests", receipt); prior != nil {
			if str(prior["fingerprint"]) != fingerprint {
				throw(statusErr(409, "Request ID already used for different input"))
			}
			out = object{"runId": prior["runId"], "teamId": botWorkspaceID, "targetId": targetID}
			return
		}
		f.assertIdle(t, targetID)
		rootTaskID, runID := b.r.cfg.NewID(), b.r.cfg.NewID()
		run := b.record(object{"id": runID, "rootTaskId": rootTaskID, "teamId": botWorkspaceID, "principalId": principal["id"],
			"targetId": targetID, "title": title, "criteria": criteria, "attempt": float64(1)})
		t.put("automationRuns", run)
		t.put("automationRequests", object{"id": receipt, "fingerprint": fingerprint, "runId": runID})
		f.task(t, run, rootTaskID, targetID, "", rootTaskID)
		dispatch = run
		out = object{"runId": runID, "teamId": botWorkspaceID, "targetId": targetID}
	})
	if err != nil {
		return nil, err
	}
	if dispatch != nil {
		f.dispatch(dispatch, str(dispatch["rootTaskId"]), "")
	}
	b.schedule()
	return out, nil
}

// dispatch sends a run's root work to its target (FullTeamRuns.dispatch).
func (f *fullRuns) dispatch(run object, work, feedback string) {
	r := f.b.r
	kind, id, _ := strings.Cut(str(run["targetId"]), "/")
	initiator := schedule.RunOrigin("ci", str(run["principalId"]), false)
	lines := []string{ciMarker(work), str(run["title"]), "Acceptance criteria: " + str(run["criteria"])}
	if feedback != "" {
		lines = append(lines, "Owner requested a revision: "+feedback)
	}
	text := strings.Join(lines, "\n")
	go func() {
		ctx := context.WithoutCancel(r.ctx)
		var err error
		if kind == "room" {
			r.engine.OpenWork(work, turns.Work{Room: id})
			err = r.postCI(ctx, id, work, text, initiator)
		} else {
			var chat string
			r.read(func(st *teamState) { chat = currentPart(st.bot(id)) })
			if err = r.ensureSession(ctx, chat); err == nil {
				r.engine.OpenWork(work, turns.Work{To: id})
				_, err = r.engine.Deliver(ctx, turns.Delivery{Role: "request", FromName: "Godbot CI", To: id, SessionID: chat,
					ExchangeID: work, Text: text, Initiator: &initiator})
			}
		}
		if err != nil && !f.b.isClosed() {
			f.b.async(func() { f.endLocked(work, "unknown", "Delivery could not be confirmed", nil) })
		}
	}()
}

// endLocked ends the running task that follows work id (FullTeamRuns.end).
func (f *fullRuns) endLocked(id, status, detail string, receipt object) {
	b := f.b
	b.mu.Lock()
	_ = b.transact(func(t *btx) { f.end(t, id, status, detail, receipt) })
	b.mu.Unlock()
	b.schedule()
}

func (f *fullRuns) end(t *btx, id, status, detail string, receipt object) {
	row := f.live(t, id)
	if row == nil {
		return
	}
	patch := object{"status": status, "detail": detail}
	if receipt != nil {
		patch["boardFailureReceipt"] = receipt
	}
	t.update(fullTasks, str(row["id"]), patch)
}

// report records the text a task's work closed with (FullTeamRuns.report).
func (f *fullRuns) report(t *btx, id, text string, receipt object) {
	row := f.live(t, id)
	if row == nil {
		return
	}
	if strings.TrimSpace(text) == "" {
		f.end(t, id, "unknown", "No attributable evidence was returned", nil)
		return
	}
	revision := float64(num(row["evidenceRevision"]) + 1)
	t.put(fullEvidence, f.b.record(object{"runId": row["runId"], "taskId": row["id"], "kind": "report", "revision": revision,
		"attempt": row["attempt"], "evidence": text, "receipt": receipt}))
	t.update(fullTasks, str(row["id"]), object{"status": "reported", "waitingForChildren": false, "evidenceRevision": revision})
}

// --- the engine's works ------------------------------------------------------------

// opening is the openWork hook: a work opened under a run's task becomes its
// child task; a Bot or group the run may not reach refuses it.
func (f *fullRuns) opening(t *btx, env *boardEnv, id string, work turns.Work) error {
	parent := f.live(t, work.Parent)
	if parent == nil {
		return nil
	}
	target := "subagent/" + work.Child
	switch {
	case work.To != "":
		target = "bot/" + work.To
	case work.Room != "":
		target = "room/" + work.Room
	}
	if work.Child == "" && !env.allowed[target] {
		return errFullUnavailable
	}
	run := t.require("automationRuns", str(parent["runId"]))
	f.task(t, run, id, target, str(parent["id"]), id)
	return nil
}

// closed is the closeWork hook: a Bot's or subagent's work answered.
func (f *fullRuns) closed(t *btx, id, text string) {
	if row := f.live(t, id); row != nil && !strings.HasPrefix(str(row["targetId"]), "room/") {
		source := "handoff"
		if strings.HasPrefix(str(row["targetId"]), "subagent/") {
			source = "subagent"
		}
		f.report(t, id, text, object{"workId": id, "source": source})
	}
}

// held is the holdWork hook: the Bot finished its turn while what it handed on is out.
func (f *fullRuns) held(t *btx, id string) {
	if row := f.live(t, id); row != nil {
		t.update(fullTasks, str(row["id"]), object{"waitingForChildren": true})
	}
}

// turnOutcome is observed before routing removes the live work or queues its reply.
func (f *fullRuns) turnOutcome(t *btx, env *boardEnv, sessionID string, turn int64, live liveTurn, reason turns.EndReason) {
	row := f.live(t, live.work)
	if row == nil {
		return
	}
	work := str(row["workId"])
	if q := obj(env.questions[sessionID]); str(q["id"]) != "" {
		t.update(fullTasks, str(row["id"]), object{"questionId": q["id"], "questionSession": sessionID})
	}
	for _, other := range live.works {
		if other != work && !isCommentRun(other) {
			f.end(t, work, "unknown", "Mixed requests in one Godbot turn", nil)
			return
		}
	}
	switch reason.Kind {
	case turns.EndError, turns.EndAborted:
		detail := "DSH turn stopped"
		status := "stopped"
		if reason.Kind == turns.EndError {
			status, detail = "failed", "DSH model turn failed"
			if reason.Error != nil && reason.Error.Message != "" {
				detail = reason.Error.Message
			}
		}
		f.end(t, work, status, utf16Head(f.b.r.redactStored(detail), 500),
			object{"sessionId": sessionID, "turnId": turn, "botId": env.ownerOf(sessionID)})
		return
	}
}

// turnEnded follows a group member's receipt and closes its work outside the board lock.
func (f *fullRuns) turnEnded(t *btx, env *boardEnv, sessionID string, turn int64, live liveTurn) func() {
	if live.role != "room" || f.live(t, live.work) == nil {
		return nil
	}
	work := live.work
	f.report(t, work, strings.Join(live.texts, "\n\n"), object{"source": "group-member-turn", "sessionId": sessionID,
		"exchangeId": work, "turnId": turn})
	name := str(env.bots[env.ownerOf(sessionID)]["name"])
	if name == "" {
		name = "Group member"
	}
	said := strings.Join(live.texts, "\n")
	return func() { f.b.r.engine.CloseWork(work, name, said) }
}

// --- inspect, review, retry ----------------------------------------------------------

func fullAttempt(tasks []object, run object) []object {
	var current []object
	for _, task := range tasks {
		if num(task["attempt"]) == num(run["attempt"]) {
			current = append(current, task)
		}
	}
	return current
}

// fullInteractions ties each pending owner input to the work that requested it.
func fullInteractions(env *boardEnv, tasks []object) []object {
	pending := []object{}
	for _, task := range tasks {
		target := str(task["targetId"])
		add := func(id any, kind, sessionID string) {
			item := object{"id": id, "type": kind, "sessionId": sessionID}
			if botID, ok := strings.CutPrefix(target, "bot/"); ok {
				item["botId"] = botID
			}
			if roomID, ok := strings.CutPrefix(target, "room/"); ok {
				item["roomId"] = roomID
			}
			pending = append(pending, item)
		}
		for _, approval := range env.approvals {
			sessionID := str(approval["sessionId"])
			if work := str(task["workId"]); work != "" && env.live[sessionID].work == work {
				add(approval["id"], "approval", sessionID)
			}
		}
		sessionID, questionID := str(task["questionSession"]), str(task["questionId"])
		if questionID != "" && str(obj(env.questions[sessionID])["id"]) == questionID {
			add(questionID, "question", sessionID)
		}
	}
	return pending
}

// view is FullTeamRuns.inspect for a principal (a grant, or the run itself).
func (f *fullRuns) view(t *btx, env *boardEnv, principal object, runID string, exported bool) object {
	run := t.get("automationRuns", runID)
	if run == nil || str(run["targetId"]) == "" || str(run["teamId"]) != botWorkspaceID || str(run["targetId"]) != str(principal["targetId"]) {
		throw(statusErr(404, "Unknown run"))
	}
	f.authorize(env, str(run["targetId"]))
	current := fullAttempt(t.forRun(fullTasks, runID), run)
	reachable := func(rows []object) {
		for _, row := range rows {
			if target := str(row["targetId"]); !strings.HasPrefix(target, "subagent/") && !env.allowed[target] {
				throw(errFullUnavailable)
			}
		}
	}
	reachable(current)
	pending := []any{}
	for _, interaction := range fullInteractions(env, current) {
		pending = append(pending, object{"id": interaction["id"], "type": interaction["type"]})
	}
	has := func(status string) bool {
		return slices.ContainsFunc(current, func(row object) bool { return str(row["status"]) == status })
	}
	state, reason := "running", "Godbot work in progress"
	switch {
	case has("unknown"):
		state, reason = "unknown", "Godbot outcome needs reconciliation"
	case has("failed"):
		state, reason = "failed", "A required Godbot turn failed"
	case has("stopped"):
		state, reason = "stopped", "Required work stopped"
	case len(pending) > 0 || has("reported"):
		state, reason = "needs_input", "Owner review required"
		if len(pending) > 0 {
			reason = "An owner approval is pending"
		}
	case len(current) > 0 && !slices.ContainsFunc(current, func(row object) bool { return str(row["status"]) != "completed" }):
		state, reason = "completed", "Owner accepted every work receipt"
	}
	tasks := []any{}
	for _, row := range current {
		tasks = append(tasks, row)
	}
	result := object{"runId": runID, "targetId": run["targetId"], "rootTaskId": run["rootTaskId"], "teamId": run["teamId"],
		"state": state, "reason": reason, "tasks": tasks, "pending": pending}
	if exported {
		reachable(t.forRun(fullTasks, runID))
		reports := []any{}
		for _, row := range t.forRun(fullEvidence, runID) {
			reports = append(reports, row)
		}
		result["reports"] = reports
	}
	return result
}

// Inspect is GET /runs/<id> with a bound grant.
func (f *fullRuns) Inspect(ctx context.Context, principal map[string]any, runID string, exported bool) (map[string]any, error) {
	b := f.b
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	var out object
	err := b.transact(func(t *btx) { out = f.view(t, env, principal, runID, exported) })
	return out, err
}

func fullReviewTarget(t *btx, run object, taskID string, revision any) object {
	task := t.get(fullTasks, taskID)
	if task != nil && str(task["runId"]) == str(run["id"]) && num(task["attempt"]) == num(run["attempt"]) &&
		str(task["status"]) == "reported" && sameNumber(task["evidenceRevision"], revision) {
		return task
	}
	return nil
}

// review is FullTeamRuns.review; applied runs in its transaction (the board's
// request receipt).
func (f *fullRuns) review(t *btx, env *boardEnv, req object, applied func()) (object, func()) {
	run := t.require("automationRuns", str(req["runId"]))
	if str(run["targetId"]) == "" || str(run["teamId"]) != str(req["teamId"]) {
		throw(errFullUnavailable)
	}
	view := f.view(t, env, run, str(run["id"]), false)
	if len(listOf(view["pending"])) > 0 {
		throw(statusErr(409, "An owner interaction is outstanding"))
	}
	task := fullReviewTarget(t, run, str(req["taskId"]), req["revision"])
	if task == nil {
		throw(statusErr(409, "Evidence has changed"))
	}
	decision := str(req["decision"])
	if _, ok := req["decision"].(string); !ok || (decision != "accept" && decision != "rework") {
		throw(statusErr(400, "Unknown decision"))
	}
	if decision == "accept" && str(task["questionId"]) != "" {
		throw(statusErr(409, "The Bot requested an answer. Start a revision using the answered conversation."))
	}
	feedback := requiredText(req["evidence"], "Review evidence")
	if decision == "rework" {
		f.assertIdle(t, str(run["targetId"]))
		if slices.ContainsFunc(t.forRun(fullTasks, str(run["id"])), fullRunning) {
			throw(statusErr(409, "Wait for outstanding work before starting a revision"))
		}
	}
	t.put(fullEvidence, f.b.record(object{"runId": run["id"], "taskId": task["id"], "kind": "review", "revision": task["evidenceRevision"],
		"attempt": run["attempt"], "decision": decision, "evidence": feedback}))
	if applied != nil {
		applied()
	}
	out := object{"reviewed": task["id"], "revision": task["evidenceRevision"]}
	if decision == "accept" {
		t.update(fullTasks, str(task["id"]), object{"status": "completed", "reviewedEvidenceRevision": task["evidenceRevision"]})
		return out, nil
	}
	revised := t.update("automationRuns", str(run["id"]), object{"attempt": float64(num(run["attempt"]) + 1)})
	work := f.b.r.cfg.NewID()
	f.task(t, revised, str(run["rootTaskId"]), str(run["targetId"]), "", work)
	return out, func() { f.dispatch(revised, work, feedback) }
}

// Review is automation.fullReview.
func (f *fullRuns) Review(ctx context.Context, req map[string]any) (map[string]any, error) {
	b := f.b
	b.flush()
	b.mu.Lock()
	env := b.env()
	var out object
	var next func()
	err := b.transact(func(t *btx) { out, next = f.review(t, env, req, nil) })
	b.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if next != nil {
		next()
	}
	b.schedule()
	return out, nil
}

// retryRoot is the run card's run-retry (FullTeamRuns.retryBoardRoot).
func (f *fullRuns) retryRoot(t *btx, runID, workID string) {
	run := t.require("automationRuns", runID)
	task := t.require(fullTasks, str(run["rootTaskId"]))
	previous := t.forRun(fullTasks, runID)
	if str(task["workId"]) != workID || num(task["attempt"]) != num(run["attempt"]) ||
		!slices.Contains([]string{"failed", "stopped"}, str(task["status"])) || slices.ContainsFunc(previous, fullRunning) {
		throw(statusErr(409, "This run is no longer ready to retry"))
	}
	f.assertIdle(t, str(run["targetId"]))
	t.put(fullEvidence, f.b.record(object{"runId": runID, "taskId": task["id"], "kind": "run-failure", "attempt": task["attempt"],
		"evidence": task["detail"], "receipt": task["boardFailureReceipt"], "status": task["status"]}))
	next := t.update("automationRuns", runID, object{"attempt": float64(num(run["attempt"]) + 1)})
	work := f.b.r.cfg.NewID()
	f.task(t, next, str(run["rootTaskId"]), str(run["targetId"]), "", work)
	t.then(func() { f.dispatch(next, work, "") })
}

// reviews are the reports waiting for the owner (FullTeamRuns.reviews).
func (f *fullRuns) reviews(t *btx, env *boardEnv) []any {
	out := []any{}
	for _, task := range t.all(fullTasks) {
		if str(task["teamId"]) != botWorkspaceID || str(task["status"]) != "reported" {
			continue
		}
		run := t.get("automationRuns", str(task["runId"]))
		if run == nil || num(run["attempt"]) != num(task["attempt"]) || !env.allowed[str(run["targetId"])] {
			continue
		}
		rows := t.forRun(fullTasks, str(run["id"]))
		if slices.ContainsFunc(rows, func(row object) bool {
			target := str(row["targetId"])
			return !strings.HasPrefix(target, "subagent/") && !env.allowed[target]
		}) {
			continue
		}
		var latest object
		for _, row := range t.forRun(fullEvidence, str(run["id"])) {
			if str(row["taskId"]) == str(task["id"]) && str(row["kind"]) == "report" {
				latest = row
			}
		}
		review := object{"runId": run["id"], "taskId": task["id"], "title": run["title"], "targetId": task["targetId"],
			"revision": task["evidenceRevision"]}
		if latest != nil {
			review["evidence"] = latest["evidence"]
		}
		out = append(out, review)
	}
	return out
}

// Reviews is automation.list's reviews.
func (f *fullRuns) Reviews(ctx context.Context) []any {
	b := f.b
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	out := []any{}
	_ = b.transact(func(t *btx) { out = f.reviews(t, env) })
	return out
}

// restore ends, at a start, the tasks whose work a restart cut and no turn resumes.
func (f *fullRuns) restore(t *btx, restartWork map[string]bool) {
	for _, task := range t.all(fullTasks) {
		if !fullRunning(task) || restartWork[str(task["workId"])] {
			continue
		}
		t.update(fullTasks, str(task["id"]), object{"status": "unknown", "detail": "Host restarted before the Godbot receipt"})
	}
}

// --- group targets --------------------------------------------------------------

// postCI posts a run's work into a group as the user (sendUser with the run's
// origin): the group's round answers it.
func (r *Runtime) postCI(ctx context.Context, roomID, work, text string, initiator turns.Origin) error {
	sessionID, err := r.target(roomID)
	if err != nil {
		return err
	}
	if err := r.ensureSession(ctx, sessionID); err != nil {
		return err
	}
	r.engine.RegisterPrompt(work, initiator)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return r.engine.Prompt(ctx, turns.PromptRequest{RequestID: work, SessionID: sessionID, Mode: turns.ModeQueue,
		Content: []llm.Block{llm.Text(text)}})
}

// roomRows are the running tasks of runs bound to a group.
func (f *fullRuns) roomRows(t *btx, roomID string) []object {
	var out []object
	for _, row := range t.all(fullTasks) {
		if fullRunning(row) && str(row["targetId"]) == "room/"+roomID {
			out = append(out, row)
		}
	}
	return out
}

// memberDelivery is the deliver hook for a group round's member: inside a round
// a run's post opened, the member's turn becomes a child task of the run.
func (f *fullRuns) memberDelivery(roomID string, startSeq int64, d *turns.Delivery) error {
	b := f.b
	b.flush()
	b.mu.Lock()
	env := b.env()
	var opened, refused string
	var principal string
	err := b.transact(func(t *btx) {
		for _, row := range f.roomRows(t, roomID) {
			if num(row["roomSeq"]) == 0 || num(row["roomSeq"]) != startSeq {
				continue
			}
			if !env.allowed["bot/"+d.To] {
				f.end(t, str(row["workId"]), "unknown", "Group access changed during the run", nil)
				refused = str(row["workId"])
				return
			}
			opened = str(row["workId"])
			principal = str(t.get("automationRuns", str(row["runId"]))["principalId"])
			return
		}
	})
	b.mu.Unlock()
	if err != nil {
		return err
	}
	if refused != "" {
		b.schedule()
		return errFullUnavailable
	}
	if opened != "" {
		if err := b.r.engine.OpenWork(d.ExchangeID, turns.Work{Parent: opened, To: d.To}); err != nil {
			return err
		}
		d.Work = d.ExchangeID
		origin := schedule.RunOrigin("ci", principal, false)
		d.Initiator = &origin
	}
	return nil
}

// ledgerLine follows a group's book (the ledger append hook): the post a run made
// fixes its round, and the round's end reports the run's group task.
func (f *fullRuns) ledgerLine(book string, entry object) {
	roomID, ok := strings.CutPrefix(book, "group-")
	if !ok {
		return
	}
	b := f.b
	b.mu.Lock()
	var closing []string
	_ = b.transact(func(t *btx) {
		for _, row := range f.roomRows(t, roomID) {
			seq := num(entry["seq"])
			sourceMatches := str(entry["botId"]) != ""
			if str(row["parentTaskId"]) == "" {
				sourceMatches = yes(entry["session"]) && str(entry["botId"]) == ""
			}
			lines := strings.SplitN(str(entry["text"]), "\n", 3)
			if len(lines) > 2 {
				lines = lines[:2]
			}
			roomSeq := num(row["roomSeq"])
			if seq != 0 && sourceMatches && roomSeq == 0 && slices.Contains(lines, ciMarker(str(row["workId"]))) {
				t.update(fullTasks, str(row["id"]), object{"roomSeq": seq})
				continue
			}
			from, to := num(entry["from"]), num(entry["to"])
			if str(entry["event"]) != "round" || roomSeq == 0 || from > roomSeq || to < roomSeq {
				continue
			}
			work := str(row["workId"])
			receipt := object{"source": "group-ledger", "book": book, "from": entry["from"], "to": entry["to"], "workId": work}
			mixed := slices.ContainsFunc(b.r.ledger.lines(book), func(line object) bool {
				at := num(line["seq"])
				return at >= from && at <= to && yes(line["session"]) && at != roomSeq && str(line["botId"]) == ""
			})
			attempt := num(row["attempt"])
			switch {
			case mixed || from != roomSeq:
				f.end(t, work, "unknown", "Another post shared this group round", nil)
			case yes(entry["stopped"]):
				f.end(t, work, "stopped", "Group round was stopped", nil)
			case len(listOf(entry["failed"])) > 0:
				f.end(t, work, "failed", "Group member failed", nil)
			case !slices.ContainsFunc(t.forRun(fullTasks, str(row["runId"])), func(task object) bool {
				return str(task["parentTaskId"]) == str(row["id"]) && num(task["attempt"]) == attempt
			}):
				f.end(t, work, "unknown", "No attributable group member turn", nil)
			default:
				f.report(t, work, "Group round "+strconvItoa(num(entry["from"]))+"–"+strconvItoa(num(entry["to"])), receipt)
				if str(row["parentTaskId"]) == "" {
					closing = append(closing, work)
				}
			}
		}
	})
	b.mu.Unlock()
	for _, work := range closing {
		b.r.engine.CloseWork(work, "Godbot CI", "")
	}
	b.schedule()
}

// lines reads a book's records (core/ledger.js range reads them by seq).
func (l *ledger) lines(book string) []object {
	l.mu.Lock()
	defer l.mu.Unlock()
	raw, err := os.ReadFile(filepath.Join(l.dir, ledgerFile(book)))
	if err != nil {
		return nil
	}
	var out []object
	for _, line := range strings.Split(string(raw), "\n") {
		if record := parseObject(line); record != nil {
			out = append(out, record)
		}
	}
	return out
}

// inTransaction runs fn in a board transaction under the board's lock.
func (f *fullRuns) inTransaction(fn func(t *btx)) {
	b := f.b
	b.mu.Lock()
	_ = b.transact(fn)
	b.mu.Unlock()
	b.schedule()
}
