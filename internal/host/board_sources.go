package host

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// What each kind of card says on the board (src/host/work-board-sources.js): the
// summary stored with the card and, for a writable host, the actions and the
// interactions of its detail.

func clipHint(value any) string {
	return utf16Head(spaces.ReplaceAllString(textOf(value), " "), 240)
}

// textOf is String(value ?? ”).
func textOf(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	}
	return string(jsonText(value))
}

func when(phase, mark string, needs bool) object {
	return object{"phase": phase, "mark": mark, "needs": needs}
}

func mergeInto(dst object, src object) object {
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func originRefs(origin object) []string {
	var refs []string
	if id := str(origin["roomId"]); id != "" {
		refs = append(refs, "room/"+id)
	}
	if id := str(origin["botId"]); id != "" {
		refs = append(refs, "bot/"+id)
	}
	return uniqueSorted(refs)
}

// pendingFor is what a task delivery waits on: approvals of the turn it owns and
// its question (bot-task-workspace.js pendingFor).
func pendingFor(env *boardEnv, delivery object) []object {
	sessionID := str(delivery["sessionId"])
	if sessionID == "" {
		return nil
	}
	work, _, running := env.workOf(sessionID)
	owns := running && work == str(delivery["id"])
	var out []object
	if owns {
		for _, card := range env.approvals {
			if str(card["sessionId"]) == sessionID {
				out = append(out, object{"id": card["id"], "type": "permission", "status": "pending", "turnId": delivery["turnId"]})
			}
		}
	}
	question := obj(env.questions[sessionID])
	if id := str(question["id"]); id != "" && (owns || id == str(delivery["questionId"])) {
		out = append(out, object{"id": id, "type": "question", "status": "pending", "turnId": delivery["turnId"]})
	}
	return out
}

func (b *board) summarizeSource(t *btx, env *boardEnv, row *cardRow, meta object) object {
	base := object{"title": meta["title"], "owner": nilIfEmpty(str(meta["owner"])),
		"room": nilIfEmpty(firstString(meta["room"], obj(meta["origin"])["roomId"])), "source": row.kind,
		"hint": "", "updated": float64(num(meta["updated"])), "version": versionText(meta["version"])}
	refs := originRefs(obj(meta["origin"]))
	if room := str(base["room"]); room != "" {
		refs = append(refs, "room/"+room)
	}
	switch row.kind {
	case "work":
		summary := lifecycleSummary(meta)
		if summary == nil {
			return nil
		}
		return mergeInto(mergeInto(base, object{"refs": anyStrings(refs)}), summary)
	case "draft":
		if owner := str(base["owner"]); owner != "" {
			refs = append(refs, "bot/"+owner)
		}
		state := when("todo", "draft", false)
		if yes(meta["archived"]) {
			state = when("history", "archived", false)
		}
		base["refs"] = anyStrings(refs)
		base["hint"] = clipHint(meta["criteria"])
		return mergeInto(base, state)
	case "room":
		task := obj(obj(env.rooms[row.scope]["tasks"])[row.source])
		if task == nil {
			return nil
		}
		states := map[string]object{"active": when("doing", "selfActive", false), "review": when("review", "roomReview", true),
			"blocked": when("attention", "blocked", false), "done": when("done", "selfDone", false), "cancelled": when("history", "cancelled", false)}
		state, ok := states[str(task["status"])]
		if !ok {
			state = when("attention", "unknown", true)
		}
		mergeInto(base, state)
		base["title"], base["owner"], base["room"] = task["goal"], task["botId"], row.scope
		base["refs"] = []any{"room/" + row.scope, "bot/" + str(task["botId"])}
		base["updated"] = float64(millisOf(firstNonNil(task["updatedAt"], task["startedAt"])))
		base["version"] = textOf(task["updatedAt"]) + ":" + str(task["status"]) + ":" + strconvItoa(int64(len(objects(task["notes"]))))
		base["hint"] = clipHint(firstString(task["result"], task["reason"], task["progress"]))
		return base
	case "run":
		return b.runSummary(t, env, row, meta, base)
	}
	task := t.get("tasks", row.source)
	if task == nil || str(task["teamId"]) != botWorkspaceID {
		return nil
	}
	d := t.get("botTaskDeliveries", str(task["assignmentId"]))
	pending := pendingFor(env, d)
	work, _, running := env.workOf(str(d["sessionId"]))
	active := running && d != nil && work == str(d["id"])
	var progress object
	if p := obj(task["boardProgress"]); p != nil && str(p["assignmentId"]) == str(task["assignmentId"]) {
		progress = p
	}
	status := str(task["status"])
	open := slices.Contains([]string{"assigned", "working", "awaiting-report", "reported"}, status)
	var state object
	switch {
	case open && len(pending) > 0:
		state = when("attention", "interaction", true)
	case status == "reported":
		state = when("review", "reported", true)
	case open && progress != nil && yes(progress["blocked"]):
		state = when("attention", "blocked", false)
	case status == "assigned":
		if active || progress != nil {
			state = when("doing", "working", false)
		} else if str(d["state"]) == "sent" {
			state = when("todo", "sent", false)
		} else {
			state = when("todo", "queued", false)
		}
	default:
		waiting := "waiting"
		if len(listOf(task["dependsOn"])) > 0 {
			waiting = "dependencies"
		}
		failed := firstString(obj(task["failure"])["kind"], "failed")
		states := map[string]object{"waiting": when("todo", waiting, false), "working": when("doing", "working", false),
			"awaiting-report": when("doing", "awaitingReport", false), "transferring": when("doing", "transferring", false),
			"completed": when("done", "accepted", false), "skipped": when("history", "skipped", false),
			"blocked": when("attention", "blocked", false), "failed": when("attention", failed, true)}
		var ok bool
		if state, ok = states[status]; !ok {
			state = when("attention", "unknown", true)
		}
	}
	refs = append(refs, "bot/"+str(task["ownerId"]))
	for _, party := range t.rows("SELECT DISTINCT json_extract(data,'$.to[0]') AS recipient, json_extract(data,'$.from') AS sender FROM records WHERE collection='messages' AND json_extract(data,'$.taskId')=?", task["id"]) {
		for _, id := range []string{str(party["sender"]), str(party["recipient"])} {
			if id != "" && id != "user" {
				refs = append(refs, "bot/"+id)
			}
		}
	}
	for _, id := range strs(task["dependsOn"]) {
		if owner := str(t.get("tasks", id)["ownerId"]); owner != "" {
			refs = append(refs, "bot/"+owner)
		}
	}
	if requester := str(task["requesterId"]); requester != "" && requester != "user" {
		refs = append(refs, "bot/"+requester)
	}
	last := t.row("SELECT json_extract(data,'$.createdAt') AS at FROM records WHERE collection='messages' AND json_extract(data,'$.taskId')=? ORDER BY seq DESC LIMIT 1", task["id"])
	mergeInto(base, state)
	base["title"], base["owner"], base["refs"] = task["title"], task["ownerId"], anyStrings(uniqueSorted(refs))
	base["source"] = "task"
	if str(task["workflowNodeId"]) != "" {
		base["source"] = "workflow"
	}
	base["version"] = strings.Join([]string{textNum(task["revision"]), textNum(task["evidenceRevision"]), textNum(task["attempt"]),
		str(base["version"]), str(state["mark"])}, ":")
	base["hint"] = clipHint(firstString(obj(task["failure"])["reason"], task["evidence"], progress["text"], task["rework"], task["criteria"]))
	base["updated"] = float64(max(num(base["updated"]), millisOf(firstNonNil(task["updatedAt"], task["createdAt"])),
		millisOf(last["at"]), millisOf(progress["at"])))
	return base
}

// versionText is String(meta.version || 1).
func versionText(value any) string {
	if n := num(value); n != 0 {
		return strconvItoa(n)
	}
	return "1"
}

// textNum is a number as JavaScript joins it (” for undefined).
func textNum(value any) string {
	if value == nil {
		return ""
	}
	if n, ok := integer(value); ok {
		return strconvItoa(n)
	}
	return textOf(value)
}

func firstNonNil(values ...any) any {
	for _, v := range values {
		if v != nil && v != "" {
			return v
		}
	}
	return nil
}

// sourceSummary is the summary stored with a card.
func (b *board) sourceSummary(t *btx, env *boardEnv, row *cardRow, meta object) object {
	source := b.summarizeSource(t, env, row, meta)
	if source == nil {
		return nil
	}
	draft := row.kind == "draft"
	if title, ok := meta["title"]; ok && title != nil {
		source["title"] = title
	}
	source["updated"] = float64(max(num(source["updated"]), num(meta["updated"])))
	source["version"] = str(source["version"]) + ":" + strconvItoa(num(meta["version"]))
	assignee := str(meta["assignee"])
	if assignee == "" && str(source["owner"]) != "" {
		assignee = "bot/" + str(source["owner"])
	}
	source["assignee"] = assignee
	source["startDate"] = str(meta["startDate"])
	source["dueDate"] = str(meta["dueDate"])
	source["labels"] = nonNilList(meta["labels"])
	if meta["customValues"] != nil {
		source["customValues"] = meta["customValues"]
	} else {
		source["customValues"] = object{}
	}
	source["parent"] = str(meta["parent"])
	refs := strs(source["refs"])
	if strings.HasPrefix(str(meta["assignee"]), "room/") {
		refs = append(refs, str(meta["assignee"]))
	}
	refs = append(refs, strs(obj(meta["snapshot"])["refs"])...)
	source["refs"] = anyStrings(refs)
	if str(meta["duplicateOf"]) != "" {
		mergeInto(source, when("history", "duplicate", false))
	} else if draft && !yes(meta["archived"]) && str(meta["statusPhase"]) != "" {
		mark := "manual"
		if str(meta["statusId"]) == "done" {
			mark = "manualDone"
		}
		mergeInto(source, when(str(meta["statusPhase"]), mark, false))
	}
	if draft && meta["dispatchPending"] != nil && !yes(meta["archived"]) && str(meta["duplicateOf"]) == "" {
		if meta["dispatchError"] != nil {
			mergeInto(source, when("attention", "failed", true))
		} else {
			mergeInto(source, when("todo", "dependencies", false))
		}
	}
	if meta["dispatchError"] != nil && draft {
		source["hint"] = meta["dispatchError"]
	}
	source["statusId"] = ""
	if str(meta["statusPhase"]) == str(source["phase"]) {
		source["statusId"] = str(meta["statusId"])
	}
	return source
}

// runSummary summarizes an automation run with a target (full-team runs, P4.4's
// automation): kept as stored data shows it.
func (b *board) runSummary(t *btx, env *boardEnv, row *cardRow, meta, base object) object {
	run := t.get("automationRuns", row.source)
	if run == nil || str(run["targetId"]) == "" || str(run["teamId"]) != botWorkspaceID {
		return nil
	}
	all := t.forRun(fullTasks, str(run["id"]))
	current := fullAttempt(all, run)
	if len(current) == 0 {
		return nil
	}
	refs := []string{}
	for _, id := range append([]string{str(run["targetId"])}, func() []string {
		var out []string
		for _, task := range all {
			out = append(out, str(task["targetId"]))
		}
		return out
	}()...) {
		if !strings.HasPrefix(id, "subagent/") {
			refs = append(refs, id)
		}
	}
	var failed object
	reports := 0
	completed := true
	for _, task := range current {
		status := str(task["status"])
		if failed == nil && slices.Contains([]string{"unknown", "failed", "stopped"}, status) {
			failed = task
		}
		if status == "reported" {
			reports++
		}
		completed = completed && status == "completed"
	}
	pending := len(fullInteractions(env, current)) > 0
	var state object
	switch {
	case failed != nil:
		state = when("attention", str(failed["status"]), true)
	case pending:
		state = when("attention", "interaction", true)
	case reports > 0:
		state = when("review", "reported", true)
	case completed:
		state = when("done", "accepted", false)
	default:
		state = when("doing", "working", false)
	}
	target := str(run["targetId"])
	mergeInto(base, state)
	base["title"] = run["title"]
	base["owner"] = nilIfEmpty(strings.TrimPrefix(target, "bot/"))
	if !strings.HasPrefix(target, "bot/") {
		base["owner"] = nil
	}
	base["room"] = nil
	if room, ok := strings.CutPrefix(target, "room/"); ok {
		base["room"] = room
	}
	base["refs"] = anyStrings(uniqueSorted(refs))
	base["source"] = "run"
	parts := []string{textNum(run["attempt"])}
	for _, task := range current {
		parts = append(parts, str(task["id"])+"/"+str(task["status"])+"/"+textNum(task["evidenceRevision"]))
	}
	parts = append(parts, strconv.FormatBool(pending))
	base["version"] = strings.Join(parts, ":")
	hint := ""
	if failed != nil {
		hint = str(failed["detail"])
	}
	if hint == "" && reports > 0 {
		hint = "Deliveries waiting for review: " + strconvItoa(int64(reports))
	}
	if hint == "" {
		hint = str(run["criteria"])
	}
	base["hint"] = clipHint(hint)
	last := t.row("SELECT json_extract(data,'$.createdAt') AS at FROM records WHERE collection='fullTeamEvidence' AND json_extract(data,'$.runId')=? ORDER BY seq DESC LIMIT 1", run["id"])
	base["updated"] = float64(max(millisOf(run["createdAt"]), millisOf(last["at"])))
	return base
}

// parseISO reads an ISO timestamp as epoch milliseconds (Date.parse).
func parseISO(text string) (int64, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.000Z07:00", "2006-01-02"} {
		if at, err := time.Parse(layout, text); err == nil {
			return at.UnixMilli(), nil
		}
	}
	return 0, errBadTime
}

type timeError struct{}

func (timeError) Error() string { return "not a time" }

var errBadTime = timeError{}

// --- detail: what only a running team knows ------------------------------------------

// liveDetail is the actions and interactions of a card (sourceDetail and detailFor).
func (b *board) liveDetail(t *btx, env *boardEnv, row *cardRow) object {
	meta := row.meta()
	card := row.summary()
	out := object{"actions": []any{}, "pending": []any{}}
	switch row.kind {
	case "work":
		return b.life.detail(t, env, row, meta)
	case "draft":
		actions := []string{}
		if !yes(meta["archived"]) {
			actions = []string{"edit", "dispatch", "archive"}
		}
		phase := str(card["phase"])
		if !yes(meta["archived"]) && str(meta["duplicateOf"]) == "" {
			if phase != "done" && phase != "history" {
				actions = append(actions, "complete")
			}
			if phase == "done" || phase == "history" {
				actions = append(actions, "reopen")
			}
		} else {
			actions = append(actions, "reopen")
		}
		if meta["dispatchPending"] != nil {
			actions = slices.DeleteFunc(actions, func(op string) bool { return op == "dispatch" })
			actions = append(actions, "withdraw")
		}
		out["actions"] = anyStrings(actions)
	case "room":
		task := obj(obj(env.rooms[row.scope]["tasks"])[row.source])
		if slices.Contains([]string{"active", "review", "blocked"}, str(task["status"])) {
			out["actions"] = []any{"note", "cancel"}
		}
	case "run":
		run := t.get("automationRuns", row.source)
		current := fullAttempt(t.forRun(fullTasks, row.source), run)
		pending := fullInteractions(env, current)
		out["pending"] = pending
		if len(pending) == 0 && str(card["phase"]) == "review" {
			out["actions"] = []any{"approve", "reject"}
		}
	case "task":
		task := t.get("tasks", row.source)
		if task == nil {
			return out
		}
		d := t.get("botTaskDeliveries", str(task["assignmentId"]))
		actions := []string{}
		if str(card["phase"]) == "review" {
			actions = append(actions, "approve", "reject")
		}
		status := str(task["status"])
		if status == "failed" {
			actions = append(actions, "retry")
		}
		if slices.Contains([]string{"assigned", "working", "awaiting-report", "waiting", "blocked", "reported", "failed"}, status) &&
			!slices.Contains([]string{"sent", "sending"}, str(d["state"])) {
			actions = append(actions, "transfer")
		}
		var pending []any
		for _, p := range pendingFor(env, d) {
			p["sessionId"], p["botId"] = d["sessionId"], task["ownerId"]
			pending = append(pending, p)
		}
		if pending != nil {
			out["pending"] = pending
		}
		if slices.Contains(actions, "approve") {
			blocked := len(b.pendingPrerequisites(t, env, row, meta)) > 0 ||
				num(task["boardRequirementsRevision"]) != num(task["reportRequirementsRevision"])
			out["reviewBlocked"] = blocked
			if blocked {
				actions = slices.DeleteFunc(actions, func(op string) bool { return op == "approve" })
			}
		}
		out["actions"] = anyStrings(actions)
	}
	return out
}

// BoardDetail completes a work item's detail for board-item (team.BoardLive).
func (r *Runtime) BoardDetail(item map[string]any) map[string]any {
	if r.board == nil {
		return item
	}
	b := r.board
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	item["readOnly"], item["canEdit"] = false, false
	_ = b.transact(func(t *btx) {
		row := t.card(cardNumber(str(item["id"])))
		// The public detail was read in a different snapshot. Do not decorate
		// an older card with actions or lifecycle fields from a newer revision.
		if row == nil || str(row.summary()["version"]) != str(item["version"]) {
			return
		}
		live := b.liveDetail(t, env, row)
		for key, value := range live {
			item[key] = value
		}
		planning := obj(item["planning"])
		if row.kind == "work" && slices.Contains(strs(item["actions"]), "approve") && num(planning["waiting"]) > 0 {
			item["reviewBlocked"] = true
			item["actions"] = anyStrings(slices.DeleteFunc(strs(item["actions"]), func(op string) bool { return op == "approve" }))
		}
		item["canEdit"] = true
	})
	return item
}
