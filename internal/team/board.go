package team

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

var boardID = regexp.MustCompile(`^GB-[1-9][0-9]{0,14}$`)
var boardPhases = []string{"todo", "doing", "attention", "review", "done", "history"}
var boardPriority = []int64{2, 3, 4, 1, 0}

type boardAccess struct {
	bots, rooms []object
	byBot       map[string]object
	byRoom      map[string]object
}

func boardAccessOf(ws *workspace) boardAccess {
	a := boardAccess{[]object{}, []object{}, map[string]object{}, map[string]object{}}
	for _, bot := range ws.all("bots") {
		if !yes(bot["private"]) {
			a.bots = append(a.bots, selectKeys(bot, "id", "name", "sectionId"))
			a.byBot[str(bot["id"])] = bot
		}
	}
	for _, room := range ws.all("rooms") {
		visible := !yes(room["private"])
		for _, member := range stringsOf(room["members"]) {
			visible = visible && a.byBot[member] != nil
		}
		if visible {
			a.rooms = append(a.rooms, selectKeys(room, "id", "name", "sectionId"))
			a.byRoom[str(room["id"])] = room
		}
	}
	return a
}

func (a boardAccess) visible(summary object) bool {
	if summary == nil {
		return false
	}
	if id := str(summary["room"]); id != "" && a.byRoom[id] == nil {
		return false
	}
	if id := str(summary["owner"]); id != "" && a.byBot[id] == nil {
		return false
	}
	for _, ref := range stringsOf(summary["refs"]) {
		kind, id, _ := strings.Cut(ref, "/")
		if !(kind == "bot" && a.byBot[id] != nil || kind == "room" && a.byRoom[id] != nil) {
			return false
		}
	}
	return true
}

func (a boardAccess) participants(room string) map[string]object {
	if room == "" {
		return a.byBot
	}
	out := map[string]object{}
	for _, id := range stringsOf(a.byRoom[room]["members"]) {
		if bot := a.byBot[id]; bot != nil {
			out[id] = bot
		}
	}
	return out
}

type boardRow struct {
	num        int64
	id         string
	kind       string
	scope      string
	source     string
	meta, card object
}

func decodedObject(value any) object {
	var result object
	if decodeStored(str(value), &result) != nil {
		return nil
	}
	return result
}

func boardName(n int64) string { return "GB-" + strconv.FormatInt(n, 10) }

func (v *readView) boardRows(a boardAccess) []boardRow {
	rows := []boardRow{}
	for _, row := range v.rowMap(v.db, "SELECT number, kind, scope, source_id, meta, summary FROM board_cards WHERE summary IS NOT NULL ORDER BY number") {
		card := decodedObject(row["summary"])
		if !a.visible(card) {
			continue
		}
		meta := decodedObject(row["meta"])
		n := number(row["number"])
		id := boardName(n)
		delete(card, "refs")
		card["id"], card["number"], card["priority"] = id, n, number(meta["priority"])
		rows = append(rows, boardRow{n, id, str(row["kind"]), str(row["scope"]), str(row["source_id"]), meta, card})
	}
	return rows
}

func boardAssignee(meta, card object) string {
	if assignee := str(meta["assignee"]); assignee != "" {
		return assignee
	}
	if owner := str(card["owner"]); owner != "" {
		return "bot/" + owner
	}
	return ""
}

func boardPlanningDefaults() object {
	return object{"description": "", "startDate": "", "dueDate": "", "statusId": "", "assignee": "",
		"parent": "", "duplicateOf": "", "stage": 0, "blockedBy": []string{}, "labels": []string{}, "customValues": object{}}
}

type boardRead struct {
	*readView
	access boardAccess
	cards  []boardRow
	byID   map[string]boardRow
	byTask map[string]boardRow
}

func board(v *readView, endpoint string, body object) Reply {
	access := boardAccessOf(v.workspace())
	b := boardRead{v, access, v.boardRows(access), map[string]boardRow{}, map[string]boardRow{}}
	for _, row := range b.cards {
		b.byID[row.id] = row
		if row.kind == "task" {
			b.byTask[row.source] = row
		}
	}
	if endpoint == "board-view" {
		return b.view(body)
	}
	id := str(body["id"])
	row := b.byID[id]
	if id == "" {
		row = b.byTask[str(body["taskId"])]
	}
	if row.num == 0 {
		return Failure("bot/not-found", "This work item was not found or is not accessible.")
	}
	switch endpoint {
	case "board-item":
		return Success(b.detail(row, body))
	case "board-runs":
		return b.runs(row, body)
	case "board-discussion":
		return b.discussion(row, body)
	case "board-comment-file":
		return b.commentFile(row, body)
	case "board-artifacts":
		return Success(object{"artifacts": b.artifacts(row)})
	default:
		panic("unregistered board endpoint")
	}
}

func boardPeople(rows []object) []object {
	people := make([]object, 0, len(rows))
	for _, row := range rows {
		people = append(people, selectKeys(row, "id", "name"))
	}
	return people
}

func (b boardRead) catalog() object {
	labels := map[string]int{}
	for _, row := range b.cards {
		for _, name := range stringsOf(row.meta["labels"]) {
			labels[name]++
		}
	}
	list := []object{}
	for label, count := range labels {
		list = append(list, object{"name": label, "count": count})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i]["count"] == list[j]["count"] {
			return str(list[i]["name"]) < str(list[j]["name"])
		}
		return number(list[i]["count"]) > number(list[j]["count"])
	})
	owners := []object{{"id": "person/owner", "name": "Workspace owner", "kind": "person"}}
	for _, person := range b.records("humanPeople") {
		if !yes(person["disabled"]) && !yes(person["revoked"]) && person["revokedAt"] == nil && str(person["id"]) != "" && str(person["name"]) != "" {
			owners = append(owners, object{"id": "person/" + str(person["id"]), "name": person["name"], "kind": "person"})
		}
	}
	for _, bot := range b.access.bots {
		owners = append(owners, object{"id": "bot/" + str(bot["id"]), "name": bot["name"], "kind": "bot"})
	}
	for _, room := range b.access.rooms {
		owners = append(owners, object{"id": "room/" + str(room["id"]), "name": room["name"], "kind": "room"})
	}
	return object{"statuses": b.records("boardStatuses"), "properties": b.records("boardProperties"), "views": b.records("boardViews"),
		"labels": list[:min(200, len(list))], "assignees": owners}
}

func (b boardRead) matches(row boardRow, body object, terms []string) bool {
	card := row.card
	for _, key := range []string{"owner", "room", "source", "assignee", "statusId"} {
		if want := str(body[key]); want != "" {
			if want == "unassigned" && (key == "owner" || key == "assignee") {
				want = ""
			}
			if str(card[key]) != want {
				return false
			}
		}
	}
	section := str(body["section"])
	if section != "" && section != str(b.access.byBot[str(card["owner"])]["sectionId"]) && section != str(b.access.byRoom[str(card["room"])]["sectionId"]) {
		return false
	}
	if label := str(body["label"]); label != "" && !slices.Contains(stringsOf(row.meta["labels"]), label) {
		return false
	}
	for key, field := range map[string]string{"startBefore": "startDate", "dueBefore": "dueDate"} {
		if due := str(body[key]); due != "" && (str(card[field]) == "" || str(card[field]) > due) {
			return false
		}
	}
	if body["priority"] != nil {
		if p, valid := coercedInteger(body["priority"]); valid && p >= 0 && p <= 4 && number(card["priority"]) != p {
			return false
		}
	}
	if property := str(body["property"]); property != "" && str(body["propertyValue"]) != "" {
		value, found := obj(row.meta["customValues"])[property]
		if !found || !strings.EqualFold(textValue(value), str(body["propertyValue"])) {
			return false
		}
	}
	var comments []object
	for _, term := range terms {
		matched := false
		for _, value := range []any{card["title"], row.id, row.meta["description"], row.meta["criteria"]} {
			matched = matched || strings.Contains(strings.ToLower(str(value)), term)
		}
		if matched {
			continue
		}
		if comments == nil {
			comments = b.comments(row)
		}
		allowed := b.access.participants(str(card["room"]))
		for _, comment := range comments {
			if commentVisible(comment, allowed) && strings.Contains(strings.ToLower(str(comment["body"])), term) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func textValue(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return string(encodeJSJSON(value))
}

func encodeJSJSON(value any) []byte {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return unescapeLineSeparators(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
}

func boardSortKey(row boardRow, mode string) any {
	key := mode
	value := row.card[key]
	if property, ok := strings.CutPrefix(mode, "property/"); ok {
		key = "property"
		value = obj(row.meta["customValues"])[property]
	}
	switch key {
	case "title":
		return strings.ToLower(str(value))
	case "updated":
		return number(value)
	case "startDate", "dueDate", "property":
		if value == nil || value == "" {
			return int64(-99999999)
		}
		if text, ok := value.(string); ok {
			n, _ := strconv.ParseInt(strings.ReplaceAll(text, "-", ""), 10, 64)
			return -n
		}
		return number(value)
	default:
		p := number(row.card["priority"])
		if p >= 0 && p < int64(len(boardPriority)) {
			return boardPriority[p]
		}
		return int64(0)
	}
}

func boardAfter(k, cursor any, updated, cutoff, n, before int64, title bool) bool {
	if title && str(k) != str(cursor) {
		return str(k) > str(cursor)
	}
	if !title && number(k) != number(cursor) {
		return number(k) < number(cursor)
	}
	return updated < cutoff || updated == cutoff && n < before
}

func (b boardRead) view(body object) Reply {
	phases := boardPhases[:5]
	if p := str(body["phase"]); p != "" {
		phases = []string{}
		if slices.Contains(boardPhases, p) {
			phases = append(phases, p)
		}
	} else if str(body["tab"]) == "history" {
		phases = []string{"history"}
	}
	limit, _ := coercedInteger(body["limit"])
	if limit == 0 {
		limit = 30
	}
	limit = min(100, max(1, limit))
	terms := strings.Fields(strings.ToLower(head(strings.TrimSpace(str(body["search"])), 160)))
	terms = terms[:min(10, len(terms))]
	phaseRows := map[string][]boardRow{}
	counts := map[string]int{"all": 0, "mine": 0, "history": 0}
	mine := str(body["tab"]) == "mine"
	for _, row := range b.cards {
		if !b.matches(row, body, terms) {
			continue
		}
		p := str(row.card["phase"])
		needed := yes(row.card["needs"])
		if p == "history" {
			counts["history"]++
		} else {
			counts["all"]++
			if needed {
				counts["mine"]++
			}
		}
		if !mine || needed {
			phaseRows[p] = append(phaseRows[p], row)
		}
	}
	mode := str(body["sort"])
	title := mode == "title"
	columns := []object{}
	for _, phase := range phases {
		rows := phaseRows[phase]
		sort.Slice(rows, func(i, j int) bool {
			a, z := rows[i], rows[j]
			return boardAfter(boardSortKey(z, mode), boardSortKey(a, mode),
				number(z.card["updated"]), number(a.card["updated"]), z.num, a.num, title)
		})
		total := len(rows)
		cursors := obj(body["after"])
		if raw := cursors[phase]; raw != nil {
			cursor := array(raw)
			if len(cursor) != 3 || title && !isString(cursor[0]) || !title && !isInteger(cursor[0]) || !isInteger(cursor[1]) || !isInteger(cursor[2]) {
				return Failure("bot/refused", "Invalid board cursor")
			}
			rows = slices.DeleteFunc(rows, func(row boardRow) bool {
				return !boardAfter(boardSortKey(row, mode), cursor[0], number(row.card["updated"]), number(cursor[1]), row.num, number(cursor[2]), title)
			})
		}
		items := []object{}
		for _, row := range rows[:min(int(limit), len(rows))] {
			card := clone(row.card)
			if parent := str(card["parent"]); parent != "" && b.byID[parent].num == 0 {
				delete(card, "parent")
			}
			children, done := 0, 0
			for _, child := range b.cards {
				if str(child.meta["parent"]) == row.id {
					children++
					if str(child.card["phase"]) == "done" {
						done++
					}
				}
			}
			if children > 0 {
				card["children"] = object{"total": children, "done": done}
			}
			allowed := b.access.participants(str(row.card["room"]))
			commentCount := 0
			for _, comment := range b.comments(row) {
				if commentVisible(comment, allowed) {
					commentCount++
				}
			}
			if commentCount > 0 {
				card["comments"] = commentCount
			}
			items = append(items, card)
		}
		var next any
		if len(rows) > int(limit) {
			last := rows[limit-1]
			next = []any{boardSortKey(last, mode), last.card["updated"], last.num}
		}
		columns = append(columns, object{"phase": phase, "items": items, "total": total, "next": next})
	}
	revision := first(b.rowMap(b.db, "SELECT revision FROM board_version WHERE id = 1"))
	return Success(object{"columns": columns, "counts": counts, "readOnly": b.boardLive == nil, "revision": number(revision["revision"]),
		"bots": boardPeople(b.access.bots), "rooms": boardPeople(b.access.rooms), "catalog": b.catalog()})
}

func isString(value any) bool  { _, ok := value.(string); return ok }
func isInteger(value any) bool { _, ok := integer(value); return ok }

const maxSafeInt = 1<<53 - 1

func boardBefore(body object) int64 {
	if n, ok := integer(body["before"]); ok && n > 0 {
		return n
	}
	return maxSafeInt
}

func boardMillis(value any) int64 {
	if n, ok := integer(value); ok {
		return n
	}
	if at, err := time.Parse(time.RFC3339Nano, str(value)); err == nil {
		return at.UnixMilli()
	}
	return 0
}

func boardExecution(fields object, ws *workspace) object {
	if str(fields["sessionId"]) == "" || str(fields["botId"]) == "" {
		return nil
	}
	out := selectKeys(fields, "botId", "sessionId", "turnId")
	room, bot := ws.roomMembership(str(fields["sessionId"]))
	if bot == str(fields["botId"]) && room != "" {
		out["roomId"] = room
	}
	return out
}

func (b boardRead) detail(row boardRow, body object) object {
	item := clone(row.card)
	item["criteria"], item["origin"], item["events"] = str(row.meta["criteria"]), row.meta["origin"], []object{}
	item["children"], item["dependencies"], item["pending"], item["actions"] = []object{}, []object{}, []object{}, []string{}
	item["readOnly"], item["canEdit"] = true, false
	fields := boardPlanningDefaults()
	for key, fallback := range fields {
		fields[key] = nonNull(row.meta[key], fallback)
	}
	fields["assignee"] = boardAssignee(row.meta, row.card)
	item["fields"] = fields
	item["planning"] = b.planning(row, fields)
	before := boardBefore(body)
	var execution object
	switch row.kind {
	case "task":
		task := b.record("tasks", row.source)
		if task != nil {
			for key, val := range selectKeys(task, "criteria", "failure", "evidenceRevision", "revision", "attempt", "assignmentId") {
				item[key] = val
			}
			item["taskId"], item["evidence"], item["review"] = task["id"], str(task["evidence"]), str(task["review"])
			delivery := b.record("botTaskDeliveries", str(task["assignmentId"]))
			execution = boardExecution(delivery, b.workspace())
			item["execution"] = execution
			deps := []object{}
			for _, id := range stringsOf(task["dependsOn"]) {
				if dependency := b.byTask[id]; dependency.num > 0 {
					deps = append(deps, selectKeys(dependency.card, "id", "title"))
				}
			}
			item["dependencies"] = deps
			item["events"], item["eventNext"] = b.boardEvents("messages", "taskId", row.source, before, func(msg object) object {
				entry := selectKeys(msg, "kind", "text", "attempt")
				entry["at"] = msg["createdAt"]
				if actor := str(msg["from"]); actor != "" {
					entry["actor"] = actor
				}
				if n := msg["evidenceRevision"]; n != nil {
					entry["version"] = n
				}
				assign := msg["replyTo"]
				if str(msg["kind"]) == "assignment" {
					assign = msg["id"]
				}
				if exec := boardExecution(b.record("botTaskDeliveries", str(assign)), b.workspace()); exec != nil {
					entry["execution"] = exec
				}
				return entry
			})
		}
	case "room":
		task := obj(obj(b.access.byRoom[row.scope]["tasks"])[row.source])
		item["origin"], item["evidence"], item["eventNext"] = object{"roomId": row.scope}, str(task["result"]), nil
		notes := objects(task["notes"])
		end := int(min(before, int64(len(notes))))
		start := max(0, end-40)
		if start > 0 {
			item["eventNext"] = start
		}
		events := []object{}
		for _, note := range notes[start:end] {
			kind := "note"
			if note["requestId"] != nil && !yes(note["delivered"]) {
				kind = "note-delivery-unconfirmed"
			}
			events = append(events, object{"text": note["text"], "at": note["at"], "actor": "user", "kind": kind})
		}
		item["events"] = events
	case "work":
		work := obj(row.meta["work"])
		for key, value := range selectKeys(work, "attempt", "revision", "evidenceRevision") {
			item[key] = value
		}
		if state := str(work["state"]); state != "" {
			item["lifecycleState"] = state
		}
		if requirement, ok := work["requirements"]; ok {
			item["requirementsRevision"] = requirement
		}
		waits := objects(work["waits"])
		if records := obj(work["waits"]); records != nil {
			keys := make([]string, 0, len(records))
			for key := range records {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				if wait := obj(records[key]); wait != nil {
					waits = append(waits, wait)
				}
			}
		}
		pending := []object{}
		for _, wait := range waits {
			if str(wait["type"]) == "question" || str(wait["type"]) == "approval" {
				pending = append(pending, wait)
			}
		}
		item["pending"] = pending
		if str(work["clusterJobId"]) != "" {
			item["cluster"] = object{"jobId": work["clusterJobId"], "workerId": work["workerId"], "capability": work["capability"]}
		}
		execution = obj(work["execution"])
		item["execution"] = execution
		item["evidence"], item["evidenceRefs"], item["review"] = str(work["evidence"]), nonNull(work["evidenceRefs"], []string{}), str(work["review"])
		item["blocker"] = firstString(work["blocker"], first(waits)["reason"])
		item["canContinueInTerminal"] = str(row.meta["room"]) == "" && execution != nil && str(work["state"]) == "waiting" && work["terminal"] == nil
		if code := str(work["blockerCode"]); code != "" {
			item["failure"] = object{"kind": code, "reason": work["blocker"]}
		}
		if item["origin"] == nil && yes(work["root"]) && b.access.byRoom[str(row.meta["room"])] != nil {
			item["origin"] = object{"roomId": row.meta["room"]}
		}
		rows := b.rowMap(b.db, "SELECT seq,data FROM board_work_log WHERE number=? AND seq<? ORDER BY seq DESC LIMIT 41", row.num, before)
		item["events"], item["eventNext"] = pageBoardEvents(rows, func(value object) object { return value })
	case "run":
		run := b.record("automationRuns", row.source)
		item["attempt"] = run["attempt"]
		item["criteria"] = firstString(row.meta["criteria"], run["criteria"])
		item["events"], item["eventNext"] = b.boardEvents("fullTeamEvidence", "runId", row.source, before, func(msg object) object {
			out := selectKeys(msg, "kind", "attempt")
			out["at"], out["text"], out["version"] = msg["createdAt"], msg["evidence"], msg["revision"]
			return out
		})
		reports := map[string]object{}
		for _, evidence := range b.jsonRows(`SELECT data FROM records WHERE collection='fullTeamEvidence'
            AND json_extract(data,'$.runId')=? AND json_extract(data,'$.attempt')=? AND json_extract(data,'$.kind')='report' ORDER BY seq`, row.source, number(run["attempt"])) {
			reports[str(evidence["taskId"])] = evidence
		}
		children := []object{}
		for _, task := range b.jsonRows("SELECT data FROM records WHERE collection='fullTeamTasks' AND json_extract(data,'$.runId')=? ORDER BY seq", row.source) {
			if number(task["attempt"]) == number(run["attempt"]) {
				child := selectKeys(task, "id", "status", "attempt", "evidenceRevision")
				child["target"] = task["targetId"]
				child["evidence"] = str(reports[str(task["id"])]["evidence"])
				children = append(children, child)
			}
		}
		item["children"] = children
	}
	item["conversations"] = b.conversations(row, execution)
	if b.boardLive != nil {
		return b.boardLive.BoardDetail(item)
	}
	return item
}

func (b boardRead) boardEvents(collection, field, id string, before int64, project func(object) object) ([]object, any) {
	rows := b.rowMap(b.db, "SELECT seq,data FROM records WHERE collection=? AND json_extract(data,?)=? AND seq<? ORDER BY seq DESC LIMIT 41", collection, "$."+field, id, before)
	return pageBoardEvents(rows, project)
}

func pageBoardEvents(rows []object, project func(object) object) ([]object, any) {
	end := min(40, len(rows))
	out := make([]object, 0, end)
	for i := end - 1; i >= 0; i-- {
		out = append(out, project(decodedObject(rows[i]["data"])))
	}
	var next any
	if len(rows) > 40 {
		next = rows[39]["seq"]
	}
	return out, next
}

func (b boardRead) planning(row boardRow, fields object) object {
	link := func(row boardRow) object {
		result := selectKeys(row.card, "id", "title", "phase", "mark")
		result["stage"] = number(row.meta["stage"])
		return result
	}
	result := object{"pendingDispatch": row.meta["dispatchPending"] != nil,
		"audit": b.jsonRows("SELECT data FROM records WHERE collection='boardEditHistory' AND json_extract(data,'$.number')=? ORDER BY seq DESC LIMIT 30", row.num)}
	for _, key := range []string{"parent", "duplicateOf"} {
		if item := b.byID[str(row.meta[key])]; item.num != 0 {
			result[key] = link(item)
		} else {
			result[key] = nil
			delete(fields, key)
		}
	}
	deps := stringsOf(row.meta["blockedBy"])
	task := b.record("tasks", row.source)
	for _, id := range stringsOf(task["dependsOn"]) {
		if dep := b.byTask[id]; dep.num > 0 && !slices.Contains(deps, dep.id) {
			deps = append(deps, dep.id)
		}
	}
	children, duplicates, dependents, prerequisites := []object{}, []object{}, []object{}, []object{}
	waiting, restricted, completed := 0, 0, 0
	for _, id := range deps {
		if dependency := b.byID[id]; dependency.num > 0 {
			prerequisites = append(prerequisites, link(dependency))
			if str(dependency.card["phase"]) != "done" {
				waiting++
			}
		} else if boardID.MatchString(id) {
			waiting++
			restricted++
		}
	}
	visibleBlocked := []string{}
	for _, id := range stringsOf(fields["blockedBy"]) {
		if b.byID[id].num > 0 {
			visibleBlocked = append(visibleBlocked, id)
		}
	}
	fields["blockedBy"] = visibleBlocked
	for _, candidate := range b.cards {
		if str(candidate.meta["parent"]) == row.id {
			children = append(children, link(candidate))
			if str(candidate.card["phase"]) == "done" {
				completed++
			}
		}
		if str(candidate.meta["duplicateOf"]) == row.id {
			duplicates = append(duplicates, link(candidate))
		}
		if slices.Contains(stringsOf(candidate.meta["blockedBy"]), row.id) {
			dependents = append(dependents, link(candidate))
		}
	}
	result["children"], result["duplicates"], result["dependents"], result["prerequisites"] = children, duplicates, dependents, prerequisites
	result["progress"] = object{"total": len(children), "completed": completed}
	result["waiting"], result["restricted"] = waiting, restricted
	if snapshot := obj(row.meta["snapshot"]); b.byID[str(snapshot["id"])].num > 0 {
		result["snapshot"] = snapshot
	}
	return result
}

func (b boardRead) conversations(row boardRow, execution object) []object {
	allowed := b.access.participants(str(row.card["room"]))
	result := []object{}
	used := map[string]bool{}
	push := func(value object) {
		id := str(value["botId"])
		if allowed[id] == nil || used[id] {
			return
		}
		if conversation := boardExecution(value, b.workspace()); conversation != nil {
			conversation["name"] = allowed[id]["name"]
			result = append(result, conversation)
			used[id] = true
		}
	}
	push(execution)
	for _, value := range b.rowMap(b.db, `SELECT bot_id AS botId, session_id AS sessionId, turn_id AS turnId, at FROM board_work_turns WHERE number=?
		UNION ALL SELECT r.bot_id,r.session_id,r.turn_id,r.created FROM board_comment_runs r
		JOIN board_comments c ON c.id=r.comment_id WHERE r.number=? AND r.session_id IS NOT NULL AND r.turn_id IS NOT NULL
		AND COALESCE(json_extract(c.data,'$.deleted'),0)=0 ORDER BY at DESC`, row.num, row.num) {
		push(value)
	}
	return result
}
