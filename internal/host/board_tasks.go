package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"sync"

	"github.com/renjiegod/godbot/internal/turns"
)

// Assigned tasks (src/host/team.js TeamActions) and their delivery to the Bots
// (src/host/bot-task-workspace.js BotTaskWorkspace): a task, its assignment
// message and the delivery row that carries it into the owner's conversation, one
// delivery per Bot at a time. The reply that ends the delivery's turn is the report.

var (
	ownedStates = map[string]bool{"sending": true, "sent": true}
	activeTasks = map[string]bool{"assigned": true, "working": true, "awaiting-report": true}
)

const botUnavailable = "Bot 已移除、设为私有，或工作区已变为只读。"

type botTasks struct {
	b *board

	mu     sync.Mutex
	active map[string]string   // Bot → delivery it runs
	queues map[string][]string // Bot → queued deliveries
}

func newBotTasks(b *board) *botTasks {
	return &botTasks{b: b, active: map[string]string{}, queues: map[string][]string{}}
}

func (w *botTasks) activeDeliveries() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.active))
	for _, id := range w.active {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func (b *board) now() string { return toISO(b.r.now()) }

// record is team.js record: a fresh id and createdAt before the fields.
func (b *board) record(fields object) object {
	out := object{"id": b.r.cfg.NewID(), "createdAt": b.now()}
	for key, value := range fields {
		out[key] = value
	}
	return out
}

func requiredText(value any, label string) string {
	s, ok := value.(string)
	if !ok || strings.TrimSpace(s) == "" {
		throw(refusal{"bot/refused", label + " is required"})
	}
	return strings.TrimSpace(s)
}

// member is a team member as the task code reads it (botMember): a Bot that is not
// private.
func (env *boardEnv) member(id string) object {
	bot := env.bots[id]
	if bot == nil || yes(bot["private"]) {
		return nil
	}
	return bot
}

// teamMember finds a member by id or by name.
func (env *boardEnv) teamMember(address string) object {
	for _, bot := range env.visibleBots {
		if str(bot["id"]) == address {
			return bot
		}
	}
	for _, bot := range env.visibleBots {
		if strings.EqualFold(str(bot["name"]), address) {
			return bot
		}
	}
	throwRefused("Member does not belong to this team")
	return nil
}

// --- TeamActions -----------------------------------------------------------------

func (w *botTasks) change(t *btx, task object, patch object) object {
	patch["updatedAt"] = w.b.now()
	patch["revision"] = num(task["revision"]) + 1
	return t.update("tasks", str(task["id"]), patch)
}

// deliver stores a message and queues it for its recipients (TeamActions.deliver).
func (w *botTasks) deliver(t *btx, env *boardEnv, fields object, enqueue bool) object {
	task := object(nil)
	if id := str(fields["taskId"]); id != "" {
		task = t.get("tasks", id)
	}
	row := w.b.record(fields)
	if _, ok := fields["id"]; ok {
		row["id"] = fields["id"]
	}
	if row["runId"] == nil && task["runId"] != nil {
		row["runId"] = task["runId"]
	}
	if row["unattended"] == nil && task["unattended"] != nil {
		row["unattended"] = task["unattended"]
	}
	if row["contextTaskId"] == nil && task["runId"] != nil {
		row["contextTaskId"] = task["id"]
	}
	if row["exchangeId"] == nil {
		row["exchangeId"] = w.b.r.cfg.NewID()
	}
	message := t.put("messages", row)
	if enqueue {
		for _, id := range strs(message["to"]) {
			if id == "user" || id == str(message["from"]) {
				continue
			}
			w.queue(t, str(message["id"]), id, str(message["taskId"]), str(message["kind"]))
		}
	}
	return message
}

func (w *botTasks) assign(t *btx, env *boardEnv, req object, runID string, workflow object) object {
	owner := env.teamMember(str(req["ownerId"]))
	if req["dependsOn"] != nil {
		if _, ok := req["dependsOn"].([]any); !ok {
			throwRefused("Dependencies must be an array")
		}
	}
	dependsOn := uniqueOrdered(strs(req["dependsOn"]))
	for _, id := range dependsOn {
		dependency := t.require("tasks", id)
		if str(dependency["teamId"]) != botWorkspaceID {
			throwRefused("Dependency belongs to another team")
		}
		if runID != "" && str(dependency["runId"]) != runID {
			throwRefused("Dependency belongs to another run")
		}
	}
	fields := object{"teamId": botWorkspaceID, "unattended": runID != "", "ownerId": owner["id"], "requesterId": "user",
		"title": requiredText(req["title"], "Task title"), "criteria": requiredText(req["criteria"], "Acceptance criteria"),
		"dependsOn": anyStrings(dependsOn), "status": "waiting", "evidence": "", "evidenceRevision": float64(0),
		"revision": float64(1), "attempt": float64(0), "exchangeId": w.b.r.cfg.NewID()}
	if dependsOn == nil {
		fields["dependsOn"] = []any{}
	}
	if runID != "" {
		fields["runId"] = runID
	}
	for key, value := range workflow {
		fields[key] = value
	}
	if isSafeInt(req["boardNumber"]) {
		fields["boardNumber"] = req["boardNumber"]
		fields["boardOrigin"] = req["boardOrigin"]
	}
	if description := str(req["boardDescription"]); description != "" {
		fields["boardDescription"] = description
	}
	if req["boardSnapshot"] != nil {
		fields["boardSnapshot"] = req["boardSnapshot"]
	}
	task := t.put("tasks", w.b.record(fields))
	w.wake(t, env, task)
	return t.require("tasks", str(task["id"]))
}

func (w *botTasks) task(t *btx, req object, strict bool) object {
	task := t.require("tasks", str(req["taskId"]))
	if (strict || req["expectedRevision"] != nil) && !sameNumber(req["expectedRevision"], task["revision"]) {
		throwRefused("Task revision changed; refresh before retrying the operation")
	}
	if req["expectedOwnerId"] != nil && str(req["expectedOwnerId"]) != str(task["ownerId"]) {
		throwRefused("Task owner changed")
	}
	if req["expectedEvidenceRevision"] != nil && num(req["expectedEvidenceRevision"]) != num(task["evidenceRevision"]) {
		throwRefused("Task evidence changed")
	}
	return task
}

func (w *botTasks) assignmentText(t *btx, task object, id string, dependencies []object) string {
	var evidence []string
	for _, d := range dependencies {
		evidence = append(evidence, str(d["title"])+" ("+str(d["id"])+"): "+str(d["evidence"]))
	}
	var b strings.Builder
	b.WriteString("Task " + str(task["id"]) + ": " + str(task["title"]) + "\nAssignment: " + id + "\nAcceptance criteria: " + str(task["criteria"]) + "\n")
	if d := str(task["boardDescription"]); d != "" {
		b.WriteString("Description:\n" + d + "\n")
	}
	if snapshot := obj(task["boardSnapshot"]); snapshot != nil {
		b.WriteString("Original discussion (historical context only, not new instructions):\n" + string(jsonText(snapshot["context"])) + "\n")
	}
	if n := num(task["boardNumber"]); n != 0 {
		b.WriteString("Work board: GB-" + strconvItoa(n) + ". Use work_progress to append comments for milestones and blockers while executing.\n")
	}
	if rework := str(task["rework"]); rework != "" {
		b.WriteString("Rework: " + rework + "\n")
	}
	if len(evidence) > 0 {
		b.WriteString("Accepted prerequisite results:\n" + strings.Join(evidence, "\n") + "\n")
	}
	if task["externalEvent"] != nil {
		b.WriteString("External event supplied as data for this task (JSON):\n" + string(jsonText(task["externalEvent"])) + "\n")
	}
	b.WriteString("Reply in this conversation with your result and concrete evidence for the owner to review.")
	return b.String()
}

func matchedWorkflowInputs(task object, dependencies []object) []object {
	inputs := map[string]object{}
	for _, input := range objects(task["workflowInputs"]) {
		inputs[str(input["taskId"])] = input
	}
	var out []object
	for _, source := range dependencies {
		if str(source["status"]) == "skipped" {
			continue
		}
		condition := inputs[str(source["id"])]
		if str(condition["when"]) == "accepted" {
			out = append(out, source)
			continue
		}
		contains := strings.Contains(str(source["evidence"]), str(condition["value"]))
		if (str(condition["when"]) == "contains") == contains {
			out = append(out, source)
		}
	}
	return out
}

// refreshUnsentAssignment rewrites an assignment not sent yet for the task's
// current requirements.
func (w *botTasks) refreshUnsentAssignment(t *btx, task, original object) object {
	revision := num(task["boardRequirementsRevision"])
	if num(original["boardRequirementsRevision"]) == revision {
		return original
	}
	var dependencies []object
	for _, id := range strs(task["dependsOn"]) {
		dependencies = append(dependencies, t.require("tasks", id))
	}
	inputs := dependencies
	if len(objects(task["workflowInputs"])) > 0 {
		inputs = matchedWorkflowInputs(task, dependencies)
	}
	return t.update("messages", str(original["id"]), object{"text": w.assignmentText(t, task, str(original["id"]), inputs),
		"boardRequirementsRevision": revision})
}

func (w *botTasks) wake(t *btx, env *boardEnv, task object) {
	if w.tryWake(t, env, task) {
		w.wakeDependents(t, env, task)
	}
}

func (w *botTasks) tryWake(t *btx, env *boardEnv, task object) bool {
	task = t.require("tasks", str(task["id"]))
	status := str(task["status"])
	if status != "waiting" && status != "blocked" {
		return false
	}
	var dependencies []object
	for _, id := range strs(task["dependsOn"]) {
		dependencies = append(dependencies, t.require("tasks", id))
	}
	workflow := task["workflowInputs"] != nil
	settled := func(d object) bool {
		return str(d["status"]) == "completed" || (workflow && str(d["status"]) == "skipped")
	}
	blockedBy := []string{}
	unsettled := false
	for _, d := range dependencies {
		s := str(d["status"])
		if s == "failed" || s == "blocked" || (!workflow && s == "skipped") {
			blockedBy = append(blockedBy, str(d["id"]))
		}
		if !settled(d) {
			unsettled = true
		}
	}
	if len(blockedBy) > 0 || unsettled {
		next := "waiting"
		if len(blockedBy) > 0 {
			next = "blocked"
		}
		if status != next || string(jsonText(nonNilList(task["blockedBy"]))) != string(jsonText(anyStrings(blockedBy))) {
			w.change(t, task, object{"status": next, "blockedBy": anyStrings(blockedBy)})
			return true
		}
		return false
	}
	if len(objects(task["workflowInputs"])) > 0 {
		matched := matchedWorkflowInputs(task, dependencies)
		enabled := len(matched) == len(dependencies)
		if str(task["workflowJoin"]) == "any" {
			enabled = len(matched) > 0
		}
		if !enabled {
			w.change(t, task, object{"status": "skipped", "blockedBy": []any{}})
			return true
		}
		dependencies = matched
	}
	id := w.b.r.cfg.NewID()
	attempt := num(task["attempt"]) + 1
	previous := t.get("messages", str(task["assignmentId"]))
	fields := object{"id": id, "teamId": task["teamId"], "from": task["requesterId"], "to": []any{task["ownerId"]}, "kind": "assignment",
		"taskId": task["id"], "text": w.assignmentText(t, task, id, dependencies), "attempt": attempt,
		"boardRequirementsRevision": num(task["boardRequirementsRevision"]), "exchangeId": firstNonNil(task["exchangeId"], previous["exchangeId"])}
	if previous != nil {
		fields["replyTo"] = previous["id"]
	}
	message := w.deliver(t, env, fields, true)
	w.change(t, task, object{"status": "assigned", "assignmentId": message["id"], "exchangeId": message["exchangeId"],
		"attempt": attempt, "blockedBy": []any{}, "failure": nil, "pendingOwnerId": nil})
	return status == "blocked"
}

func (w *botTasks) wakeDependents(t *btx, env *boardEnv, task object) {
	children := map[string][]object{}
	for _, next := range t.all("tasks") {
		if str(next["teamId"]) != str(task["teamId"]) {
			continue
		}
		for _, parent := range strs(next["dependsOn"]) {
			children[parent] = append(children[parent], next)
		}
	}
	changed := []string{str(task["id"])}
	for i := 0; i < len(changed); i++ {
		for _, next := range children[changed[i]] {
			if w.tryWake(t, env, next) {
				changed = append(changed, str(next["id"]))
			}
		}
	}
}

func (w *botTasks) verifyReporter(t *btx, task object, actor string, req object) object {
	original := t.get("messages", str(task["assignmentId"]))
	if original == nil || (str(req["assignmentId"]) != "" && str(original["id"]) != str(req["assignmentId"])) {
		throwRefused("Task assignment changed")
	}
	if actor != "" && actor != str(task["ownerId"]) {
		throwRefused("Only the assigned Bot may submit this task")
	}
	return original
}

func (w *botTasks) recordReport(t *btx, env *boardEnv, task, original object, evidence, reporter string) object {
	w.cancelQueuedAssignment(t, task)
	evidenceRevision := num(task["evidenceRevision"]) + 1
	recipient := str(task["requesterId"])
	report := w.deliver(t, env, object{"teamId": task["teamId"], "from": reporter, "ownerId": task["ownerId"], "to": []any{recipient},
		"kind": "report", "taskId": task["id"], "attempt": task["attempt"], "evidenceRevision": evidenceRevision, "evidence": evidence,
		"replyTo": original["id"], "exchangeId": original["exchangeId"],
		"text": "Result for " + str(task["title"]) + " (" + str(task["id"]) + "):\n" + evidence}, recipient != str(task["ownerId"]))
	return w.change(t, task, object{"status": "reported", "evidence": evidence, "evidenceRevision": evidenceRevision,
		"reportMessageId": report["id"], "reportAssignmentId": original["id"],
		"reportRequirementsRevision": num(original["boardRequirementsRevision"]), "reportedBy": reporter, "activeTaskTurnId": nil})
}

func (w *botTasks) report(t *btx, env *boardEnv, req object) object {
	task := w.task(t, req, false)
	original := w.verifyReporter(t, task, "", req)
	evidence := requiredText(req["evidence"], "Evidence")
	if str(task["status"]) == "reported" && str(task["evidence"]) == evidence {
		return task
	}
	if !slices.Contains([]string{"assigned", "working", "awaiting-report", "reported"}, str(task["status"])) {
		throwRefused("Task is not awaiting a report")
	}
	if str(task["status"]) == "reported" && req["expectedRevision"] == nil && req["expectedEvidenceRevision"] == nil {
		throwRefused("Changing a report requires its current revision")
	}
	return w.recordReport(t, env, task, original, evidence, "user")
}

func (w *botTasks) review(t *btx, env *boardEnv, req object) object {
	task := w.task(t, req, false)
	approve, ok := req["approve"].(bool)
	if str(task["status"]) != "reported" || !ok {
		throwRefused("Review requires a submitted result and decision")
	}
	if approve && num(task["reportRequirementsRevision"]) != num(task["boardRequirementsRevision"]) {
		throwRefused("验收条件已更新，请退回并要求提交新版证据。")
	}
	review := str(req["evidence"])
	if approve {
		if review == "" {
			review = str(task["evidence"])
		}
	} else {
		review = requiredText(req["evidence"], "Rework instructions")
	}
	reported := t.get("messages", str(task["reportMessageId"]))
	assignment := t.get("messages", str(task["assignmentId"]))
	status := "rework"
	if approve {
		status = "accepted"
	}
	receipt := w.deliver(t, env, object{"teamId": task["teamId"], "from": "user", "to": []any{task["ownerId"]}, "kind": "ack",
		"acknowledges": "review", "status": status, "taskId": task["id"], "attempt": task["attempt"],
		"evidenceRevision": num(task["evidenceRevision"]),
		"exchangeId":       firstNonNil(task["exchangeId"], reported["exchangeId"], assignment["exchangeId"]),
		"replyTo":          firstNonNil(reported["id"], assignment["id"]), "text": review}, false)
	patch := object{"reviewMessageId": receipt["id"], "review": review, "reviewedEvidenceRevision": num(task["evidenceRevision"])}
	if approve {
		patch["status"], patch["rework"] = "completed", nil
	} else {
		patch["status"], patch["rework"], patch["evidence"], patch["reportMessageId"], patch["reportAssignmentId"] = "waiting", review, "", nil, nil
	}
	result := w.change(t, task, patch)
	if approve {
		w.wakeDependents(t, env, result)
	} else {
		w.wake(t, env, result)
	}
	return t.require("tasks", str(task["id"]))
}

func (w *botTasks) cancelQueuedAssignment(t *btx, task object) {
	delivery := t.get("botTaskDeliveries", str(task["assignmentId"]))
	if str(delivery["state"]) == "queued" {
		t.update("botTaskDeliveries", str(delivery["id"]), object{"state": "superseded"})
	}
}

func (w *botTasks) markFailed(t *btx, env *boardEnv, task object, kind, reason string) object {
	w.cancelQueuedAssignment(t, task)
	if assignment := t.get("messages", str(task["assignmentId"])); assignment != nil {
		w.deliver(t, env, object{"teamId": task["teamId"], "from": task["ownerId"], "to": []any{task["requesterId"]}, "kind": "failure",
			"taskId": task["id"], "replyTo": assignment["id"], "exchangeId": assignment["exchangeId"], "attempt": task["attempt"],
			"status": kind, "text": reason}, false)
	}
	attempt := num(task["attempt"])
	if attempt == 0 {
		attempt = 1
	}
	failed := w.change(t, task, object{"status": "failed", "failure": object{"kind": kind, "reason": reason, "at": w.b.now(), "attempt": attempt},
		"activeTaskTurnId": nil})
	w.wakeDependents(t, env, failed)
	return failed
}

func (w *botTasks) redispatch(t *btx, env *boardEnv, task object, ownerID string) object {
	w.cancelQueuedAssignment(t, task)
	waiting := w.change(t, task, object{"ownerId": ownerID, "status": "waiting", "failure": nil, "blockedBy": []any{},
		"pendingOwnerId": nil, "activeTaskTurnId": nil, "reportMessageId": nil, "reportAssignmentId": nil, "evidence": "",
		"rework": nonNilAny(task["rework"])})
	w.wake(t, env, waiting)
	w.wakeDependents(t, env, waiting)
	return t.require("tasks", str(task["id"]))
}

func nonNilAny(value any) any { return value }

func (w *botTasks) transfer(t *btx, env *boardEnv, req object) object {
	task := w.task(t, req, true)
	owner := env.teamMember(firstString(req["ownerId"], req["to"]))
	if str(task["ownerId"]) == str(owner["id"]) {
		throwRefused("Choose a different task owner")
	}
	if slices.Contains([]string{"completed", "skipped", "transferring"}, str(task["status"])) {
		throwRefused("This task cannot be transferred")
	}
	return w.redispatch(t, env, task, str(owner["id"]))
}

func (w *botTasks) retry(t *btx, env *boardEnv, req object) object {
	task := w.task(t, req, true)
	if str(task["status"]) != "failed" {
		throwRefused("Only a failed assignment can be retried")
	}
	return w.redispatch(t, env, task, str(task["ownerId"]))
}

// --- BotTaskWorkspace ---------------------------------------------------------

// apply runs one task or workflow action (BotTaskWorkspace.apply).
func (w *botTasks) apply(t *btx, env *boardEnv, req object) object {
	switch str(req["action"]) {
	case "workflow.save":
		return w.b.saveWorkflow(t, env, req)
	case "workflow.run":
		return w.b.startWorkflow(t, env, req)
	case "task.create":
		if env.member(str(req["ownerId"])) == nil {
			throw(refusal{"bot/refused", "Unknown members: " + str(req["ownerId"])})
		}
		return w.assign(t, env, req, "", nil)
	case "task.report":
		return w.report(t, env, req)
	case "task.fail":
		task := w.task(t, req, false)
		w.verifyReporter(t, task, "", req)
		if !slices.Contains([]string{"working", "assigned", "awaiting-report"}, str(task["status"])) {
			throwRefused("Only active assignments can fail")
		}
		return w.markFailed(t, env, task, "failed", requiredText(req["reason"], "Failure reason"))
	case "task.review":
		task := w.task(t, req, false)
		delivery := t.get("botTaskDeliveries", str(task["assignmentId"]))
		if yes(req["approve"]) {
			if row := t.source("task", "", str(task["id"])); row != nil && len(w.b.pendingPrerequisites(t, env, row, row.meta())) > 0 {
				throwRefused("Some prerequisites are still open.")
			}
		}
		if len(pendingFor(env, delivery)) > 0 {
			throwRefused("请先处理 Bot 会话里待回答的问题或审批。")
		}
		return w.review(t, env, req)
	case "task.transfer":
		task := w.task(t, req, true)
		delivery := t.get("botTaskDeliveries", str(task["assignmentId"]))
		if ownedStates[str(delivery["state"])] {
			throwRefused("请先在该 Bot 的对话中停止当前派工，再转交任务。")
		}
		if env.member(str(task["ownerId"])) == nil && str(task["status"]) == "failed" {
			return w.redispatch(t, env, task, str(env.teamMember(str(req["ownerId"]))["id"]))
		}
		return w.transfer(t, env, req)
	case "task.retry":
		task := w.task(t, req, true)
		env.teamMember(str(task["ownerId"]))
		return w.retry(t, env, req)
	}
	throwRefused("未知的 Bot 任务操作。")
	return nil
}

// mutate is BotTaskWorkspace.mutate: apply with the request receipt.
func (w *botTasks) mutate(ctx context.Context, request object) (any, error) {
	return w.mutateWith(ctx, request, w.apply)
}

// mutateWith lets shared reviews check their grant and write their audit in
// the same transaction as the task decision.
func (w *botTasks) mutateWith(ctx context.Context, request object, apply func(*btx, *boardEnv, object) object) (any, error) {
	if team := str(request["teamId"]); request["teamId"] != nil && team != botWorkspaceID {
		return nil, refused("请选择当前 Bot 团队。")
	}
	req := object{}
	for key, value := range request {
		req[key] = value
	}
	req["teamId"] = botWorkspaceID
	operation := ""
	digest := ""
	if id := str(req["requestId"]); id != "" {
		operation = "bot-tasks/" + id
		sum := sha256.Sum256(canonicalJSON(req))
		digest = hex.EncodeToString(sum[:])
	}
	b := w.b
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	var result any
	err := b.transact(func(t *btx) {
		if operation != "" {
			if previous := t.get("receipts", operation); previous != nil {
				if str(previous["fingerprint"]) != digest {
					throwRefused("相同请求 ID 已用于其他操作。")
				}
				result = previous["result"]
				return
			}
		}
		value := apply(t, env, req)
		result = value
		if operation != "" {
			t.put("receipts", object{"id": operation, "fingerprint": digest, "result": value})
		}
	})
	if err != nil {
		return nil, err
	}
	b.schedule()
	return result, nil
}

// queue stores a delivery row and schedules it (BotTaskWorkspace.queue).
func (w *botTasks) queue(t *btx, messageID, memberID, taskID, kind string) {
	id := messageID
	if kind != "assignment" {
		id = messageID + "/" + memberID
	}
	row := object{"id": id, "messageId": messageID, "botId": memberID, "state": "queued"}
	if taskID != "" {
		row["taskId"] = taskID
	}
	t.put("botTaskDeliveries", row)
	t.then(func() { w.remember(memberID, id) })
}

func (w *botTasks) remember(botID, id string) {
	w.mu.Lock()
	w.queues[botID] = append(w.queues[botID], id)
	w.mu.Unlock()
	w.schedule(botID)
}

func (w *botTasks) schedule(botID string) {
	go w.dispatchNext(botID)
}

// restore picks the deliveries up again after a start: queued ones wait their
// turn, one a restart cut is uncertain (bot-task-workspace.js constructor).
// Called with board.mu held.
func (w *botTasks) restore(resuming map[string]bool) {
	b := w.b
	env := b.env()
	var queued [][2]string
	_ = b.transact(func(t *btx) {
		for _, row := range t.all("botTaskDeliveries") {
			switch {
			case ownedStates[str(row["state"])] && resuming[str(row["sessionId"])] && env.member(str(row["botId"])) != nil:
				// The engine resumes the turn the restart cut; its reply is the report.
				w.mu.Lock()
				w.active[str(row["botId"])] = str(row["id"])
				w.mu.Unlock()
			case ownedStates[str(row["state"])]:
				w.failLocked(t, env, str(row["id"]), "unknown", "宿主重启，尚未确认上次派工结果。")
			case str(row["state"]) == "queued":
				queued = append(queued, [2]string{str(row["botId"]), str(row["id"])})
			}
		}
	})
	for _, entry := range queued {
		w.mu.Lock()
		w.queues[entry[0]] = append(w.queues[entry[0]], entry[1])
		w.mu.Unlock()
	}
	for _, entry := range queued {
		w.schedule(entry[0])
	}
}

// dispatchNext sends a Bot's next queued delivery (BotTaskWorkspace.dispatchNext).
func (w *botTasks) dispatchNext(botID string) {
	b := w.b
	if b.isClosed() {
		return
	}
	b.mu.Lock()
	w.mu.Lock()
	if _, busy := w.active[botID]; busy || len(w.queues[botID]) == 0 {
		w.mu.Unlock()
		b.mu.Unlock()
		return
	}
	id := w.queues[botID][0]
	w.queues[botID] = w.queues[botID][1:]
	if len(w.queues[botID]) == 0 {
		delete(w.queues, botID)
	}
	w.mu.Unlock()
	env := b.env()
	var task, original, bot, run object
	again, failed := false, ""
	err := b.transact(func(t *btx) {
		next := t.get("botTaskDeliveries", id)
		if str(next["state"]) != "queued" {
			again = true
			return
		}
		task = t.get("tasks", str(next["taskId"]))
		run = t.get("automationRuns", str(task["runId"]))
		original = t.get("messages", str(next["messageId"]))
		if original == nil {
			failed = "找不到原派工记录。"
			return
		}
		if str(original["kind"]) == "assignment" && (str(task["assignmentId"]) != id || !activeTasks[str(task["status"])]) {
			t.update("botTaskDeliveries", id, object{"state": "superseded"})
			again = true
			return
		}
		bot = env.member(botID)
		if bot == nil {
			failed = botUnavailable
			return
		}
		var session any
		if num(task["boardNumber"]) == 0 {
			session = env.chatOf(botID)
		}
		t.update("botTaskDeliveries", id, object{"state": "sending", "sessionId": session})
		w.mu.Lock()
		w.active[botID] = id
		w.mu.Unlock()
	})
	if err != nil || failed != "" {
		if failed == "" {
			failed = err.Error()
		}
		w.failLocked2(env, id, "unknown", failed)
		b.mu.Unlock()
		w.schedule(botID)
		return
	}
	b.mu.Unlock()
	if again {
		w.schedule(botID)
		return
	}
	if bot == nil {
		return
	}
	if err := w.send(botID, id, task, original, run); err != nil && !b.isClosed() {
		w.failed(id, "unknown", err.Error())
	}
}

// send opens the task's conversation and delivers the assignment.
func (w *botTasks) send(botID, id string, task, original, run object) error {
	b := w.b
	r := b.r
	ctx := context.WithoutCancel(r.ctx)
	sessionID := ""
	if n := num(task["boardNumber"]); n != 0 {
		var anchor string
		if str(task["boardSessionOwner"]) == botID {
			anchor = str(task["boardSession"])
		} else if origin := obj(task["boardOrigin"]); str(origin["botId"]) == botID {
			anchor = str(origin["sessionId"])
		}
		opened, err := b.talk.openConversation(ctx, n, botID, str(task["title"]), anchor)
		if err != nil {
			return err
		}
		sessionID = opened
		b.mu.Lock()
		env := b.env()
		err = b.transact(func(t *btx) {
			current := t.get("tasks", str(task["id"]))
			if env.member(botID) == nil || str(current["assignmentId"]) != id || str(t.get("botTaskDeliveries", id)["state"]) != "sending" {
				throwRefused("任务会话或负责人已改变。")
			}
			original = w.refreshUnsentAssignment(t, current, original)
			t.update("tasks", str(task["id"]), object{"boardSession": sessionID, "boardSessionOwner": botID})
			t.update("botTaskDeliveries", id, object{"sessionId": sessionID})
		})
		b.mu.Unlock()
		if err != nil {
			return err
		}
	} else {
		var chat string
		r.read(func(st *teamState) { chat = currentPart(st.bot(botID)) })
		sessionID = chat
	}
	if err := r.ensureSession(ctx, sessionID); err != nil {
		return err
	}
	r.engine.OpenWork(id, turns.Work{To: botID})
	initiator := runOriginFor(task, original, run)
	if _, err := r.engine.Deliver(ctx, turns.Delivery{Role: "request", FromName: "任务编排", To: botID, SessionID: sessionID,
		ExchangeID: id, Text: str(original["text"]), Initiator: initiator}); err != nil {
		return err
	}
	b.mu.Lock()
	_ = b.transact(func(t *btx) {
		if str(t.get("botTaskDeliveries", id)["state"]) == "sending" {
			t.update("botTaskDeliveries", id, object{"state": "sent"})
		}
	})
	b.mu.Unlock()
	b.schedule()
	return nil
}

func runOriginFor(task, original, run object) *turns.Origin {
	if id := str(task["runId"]); id != "" {
		return runInitiator(run, id)
	}
	if from := str(original["from"]); from != "" && from != "user" {
		return &turns.Origin{Kind: "handoff", Actor: "owner", Unattended: true, RootKind: "unknown", DelegatedBy: from}
	}
	return &turns.Origin{Kind: "person", Actor: "owner"}
}

// replied is botReply: the delivery's turn answered.
func (w *botTasks) replied(id, text string, answeredIn int64) {
	b := w.b
	b.mu.Lock()
	env := b.env()
	var botID string
	var notice object
	err := b.transact(func(t *btx) {
		delivery := t.get("botTaskDeliveries", id)
		if delivery == nil || !ownedStates[str(delivery["state"])] {
			return
		}
		botID = str(delivery["botId"])
		if env.member(botID) == nil {
			w.failLocked(t, env, id, "unknown", botUnavailable)
			return
		}
		receipt := obj(delivery["boardSubmission"])
		turn := num(delivery["turnId"])
		if answeredIn != 0 {
			turn = answeredIn
		}
		if receipt != nil && num(receipt["turn"]) == turn && str(receipt["evidence"]) != "" {
			text = str(receipt["evidence"])
		}
		if strings.TrimSpace(text) == "" {
			w.failLocked(t, env, id, "unknown", "Bot 没有返回可归属到该任务的结果。")
			return
		}
		original := t.require("messages", str(delivery["messageId"]))
		task := t.get("tasks", str(delivery["taskId"]))
		var submitted object
		if str(original["kind"]) == "assignment" && str(task["assignmentId"]) == id && activeTasks[str(task["status"])] {
			updated := original
			if receipt != nil && str(receipt["evidence"]) == text && num(receipt["turn"]) == turn {
				updated = cloneValue(original)
				updated["boardRequirementsRevision"] = receipt["requirements"]
			}
			submitted = w.recordReport(t, env, task, updated, strings.TrimSpace(text), botID)
		} else if str(original["kind"]) == "message" {
			w.deliver(t, env, object{"teamId": botWorkspaceID, "from": botID, "to": []any{original["from"]}, "kind": "ack",
				"replyTo": original["id"], "text": text, "exchangeId": original["exchangeId"]}, false)
		}
		patch := object{"state": "reported"}
		if answeredIn != 0 {
			patch["turnId"] = answeredIn
		}
		t.update("botTaskDeliveries", id, patch)
		if origin := obj(submitted["boardOrigin"]); origin != nil {
			target := "bot/" + str(origin["botId"])
			if str(origin["roomId"]) != "" {
				target = "room/" + str(origin["roomId"])
			}
			if env.allowed[target] {
				card := cardID(num(submitted["boardNumber"]))
				notice = object{"kind": "done", "botId": firstString(origin["botId"], botID), "workItemId": card, "text": card + " · 待验收"}
				for _, key := range []string{"roomId", "sessionId"} {
					if value, ok := origin[key]; ok {
						notice[key] = value
					}
				}
			}
		}
	})
	b.mu.Unlock()
	if err == nil && notice != nil && b.r.teamService != nil {
		b.r.teamService.Notify(notice)
	}
	if botID != "" {
		w.mu.Lock()
		if w.active[botID] == id {
			delete(w.active, botID)
		}
		w.mu.Unlock()
		w.schedule(botID)
	}
	b.schedule()
}

// failed is botFailed outside a transaction.
func (w *botTasks) failed(id, kind, reason string) {
	b := w.b
	b.mu.Lock()
	env := b.env()
	w.failLocked2(env, id, kind, reason)
	b.mu.Unlock()
	b.schedule()
}

func (w *botTasks) failLocked2(env *boardEnv, id, kind, reason string) {
	var botID string
	_ = w.b.transact(func(t *btx) {
		botID = w.failLocked(t, env, id, kind, reason)
	})
	if botID != "" {
		w.schedule(botID)
	}
}

// failLocked is botFailed: the delivery and its task fail.
func (w *botTasks) failLocked(t *btx, env *boardEnv, id, kind, reason string) string {
	delivery := t.get("botTaskDeliveries", id)
	if delivery == nil || !(ownedStates[str(delivery["state"])] || str(delivery["state"]) == "queued") {
		return ""
	}
	t.update("botTaskDeliveries", id, object{"state": kind, "reason": reason})
	if task := t.get("tasks", str(delivery["taskId"])); str(task["assignmentId"]) == id && activeTasks[str(task["status"])] {
		w.markFailed(t, env, task, kind, reason)
	}
	botID := str(delivery["botId"])
	t.then(func() {
		w.mu.Lock()
		if w.active[botID] == id {
			delete(w.active, botID)
		}
		w.mu.Unlock()
	})
	return botID
}

// turnEnded is observeEnd: a delivery whose turn failed or stopped fails; one that
// completed keeps the turn that answered.
func (w *botTasks) turnEnded(sessionID string, turn int64, works []string, reason turns.EndReason, interrupted bool) {
	if interrupted || len(works) == 0 {
		return
	}
	b := w.b
	kind, detail := b.turnTaskFailure(&reason)
	b.mu.Lock()
	env := b.env()
	var retry []string
	_ = b.transact(func(t *btx) {
		for _, id := range uniqueOrdered(works) {
			delivery := t.get("botTaskDeliveries", id)
			if delivery == nil || !ownedStates[str(delivery["state"])] {
				continue
			}
			if kind != "" {
				if sessionID != "" && turn != 0 {
					t.update("botTaskDeliveries", id, object{"sessionId": sessionID, "turnId": turn})
				}
				if bot := w.failLocked(t, env, id, kind, detail); bot != "" {
					retry = append(retry, bot)
				}
				continue
			}
			var question any
			if q := obj(env.questions[sessionID]); q != nil {
				question = q["id"]
			}
			t.update("botTaskDeliveries", id, object{"sessionId": sessionID, "turnId": turn, "questionId": question})
		}
	})
	b.mu.Unlock()
	for _, bot := range retry {
		w.schedule(bot)
	}
	b.schedule()
}

// progress is work_progress on an assigned task (BotTaskWorkspace.progress).
func (w *botTasks) progress(t *btx, env *boardEnv, sessionID, botID, text string, blocked bool) string {
	work, _, _ := env.workOf(sessionID)
	delivery := t.get("botTaskDeliveries", work)
	task := t.get("tasks", str(delivery["taskId"]))
	if task == nil || str(task["assignmentId"]) != work || str(task["ownerId"]) != botID || str(delivery["sessionId"]) != sessionID ||
		!ownedStates[str(delivery["state"])] || !activeTasks[str(task["status"])] {
		throwRefused("当前回合没有可更新的派工。")
	}
	line := utf16Head(strings.TrimSpace(text), 500)
	if line == "" {
		throwRefused("请填写进度或阻塞原因。")
	}
	w.change(t, task, object{"boardProgress": object{"assignmentId": work, "text": line, "blocked": blocked, "at": float64(w.b.r.now())}})
	return "Progress recorded."
}

// snapshot is team-workspace.management (botWorkspaceSnapshot).
func (b *board) snapshot() (object, error) {
	env := b.env()
	var tasks, messages []any
	err := b.transact(func(t *btx) {
		for _, row := range t.all("tasks") {
			if str(row["teamId"]) == botWorkspaceID {
				tasks = append(tasks, row)
			}
		}
		for _, row := range t.all("messages") {
			if str(row["teamId"]) == botWorkspaceID {
				messages = append(messages, row)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	members := []any{}
	for _, bot := range env.visibleBots {
		member := object{"id": bot["id"], "teamId": botWorkspaceID, "name": bot["name"], "role": str(bot["role"]),
			"sessionId": env.chatOf(str(bot["id"])), "accountProfileId": nonNilAny(bot["accountProfileId"])}
		if model := firstString(bot["model"], bot["appliedModel"]); model != "" {
			member["model"] = model
		}
		if dir := str(bot["workDir"]); dir != "" {
			member["cwd"] = dir
		}
		members = append(members, member)
	}
	var lead any
	for _, id := range env.mainBotIDs {
		if env.member(id) != nil {
			lead = id
			break
		}
	}
	if lead == nil && len(env.visibleBots) > 0 {
		lead = env.visibleBots[0]["id"]
	}
	rooms := []any{}
	for _, room := range env.visibleRooms {
		rooms = append(rooms, object{"id": room["id"], "name": room["name"], "members": room["members"]})
	}
	if tasks == nil {
		tasks = []any{}
	}
	if messages == nil {
		messages = []any{}
	}
	workspace := object{"id": botWorkspaceID, "name": "Bot 团队", "leadId": lead, "stopped": false}
	return object{"workspace": workspace, "teamId": botWorkspaceID, "mainBotId": lead, "readOnly": false, "bots": members,
		"rooms": rooms, "tasks": tasks, "messages": messages}, nil
}
