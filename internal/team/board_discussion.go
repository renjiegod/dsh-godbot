package team

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"slices"
	"sort"
	"strconv"
	"strings"
)

func (b boardRead) comments(row boardRow) []object {
	comments := []object{}
	for _, stored := range b.rowMap(b.db, "SELECT id,seq,root_id,parent_id,data FROM board_comments WHERE number=? ORDER BY seq", row.num) {
		entry := decodedObject(stored["data"])
		if entry != nil {
			entry["id"], entry["seq"], entry["rootId"], entry["parentId"] = stored["id"], stored["seq"], stored["root_id"], stored["parent_id"]
			comments = append(comments, entry)
		}
	}
	return comments
}

func commentVisible(row object, allowed map[string]object) bool {
	bot := str(row["botId"])
	return row != nil && !yes(row["deleted"]) && (bot == "" || allowed[bot] != nil)
}

func (b boardRead) discussion(row boardRow, body object) Reply {
	allowed := b.access.participants(str(row.card["room"]))
	entries := b.comments(row)
	byID := map[string]object{}
	for _, entry := range entries {
		byID[str(entry["id"])] = entry
	}
	thread := str(body["thread"])
	root := byID[thread]
	if thread != "" && (root == nil || root["parentId"] != nil) {
		return boardCommentMissing()
	}
	before := boardBefore(body)
	page := []object{}
	for _, entry := range entries {
		if number(entry["seq"]) >= before {
			continue
		}
		if thread == "" && entry["parentId"] == nil || thread != "" && entry["parentId"] != nil && str(entry["rootId"]) == thread {
			page = append(page, entry)
		}
	}
	var next any
	limit := 15
	if root != nil {
		limit = 20
	}
	if len(page) > limit {
		page = page[len(page)-limit:]
		next = page[0]["seq"]
	}
	focus := byID[str(body["focus"])]
	var focusThread any
	if focus != nil {
		focusThread = focus["rootId"]
		target := focus
		if root == nil {
			target = byID[str(focusThread)]
		} else if str(focusThread) != thread || focus["parentId"] == nil {
			target = nil
		}
		if target != nil && !slices.ContainsFunc(page, func(row object) bool { return row["id"] == target["id"] }) {
			page = append([]object{target}, page...)
		}
	}
	project := func(entry object, count bool) object {
		return b.projectComment(entry, byID, entries, allowed, count)
	}
	found := []object{}
	for _, entry := range page {
		found = append(found, project(entry, root == nil))
	}
	var projectedRoot, assignee any
	if root != nil {
		projectedRoot = project(root, true)
	}
	owner := str(row.card["owner"])
	phase := str(row.card["phase"])
	if allowed[owner] != nil && phase != "done" && phase != "history" && str(row.card["source"]) != "draft" {
		assignee = owner
	}
	bots := []object{}
	for _, bot := range b.access.bots {
		if allowed[str(bot["id"])] != nil {
			bots = append(bots, selectKeys(bot, "id", "name"))
		}
	}
	answer := object{"entries": found, "next": next, "root": projectedRoot, "focusThread": focusThread, "focusFound": focus != nil,
		"bots": bots, "assignee": assignee, "readOnly": b.boardLive == nil}
	if b.boardLive != nil {
		answer["activeRuns"] = b.boardLive.ActiveRuns(row.id)
	}
	return Success(answer)
}

func sampleCommentAllowed(row object, allowed map[string]object, field string) []object {
	result := []object{}
	for _, item := range objects(row[field]) {
		id := str(item["botId"])
		if id == "" || allowed[id] != nil {
			result = append(result, item)
		}
	}
	return result
}

func (b boardRead) projectComment(entry object, byID map[string]object, entries []object, allowed map[string]object, count bool) object {
	id := str(entry["id"])
	bot := str(entry["botId"])
	deleted := !commentVisible(entry, allowed)
	out := selectKeys(entry, "id", "parentId", "rootId", "revision", "createdAt")
	author := "person"
	if bot != "" {
		author = "bot"
	}
	out["authorType"], out["deleted"], out["quiet"] = author, deleted, yes(entry["quiet"])
	for _, key := range []string{"botId", "author", "editedAt", "resolvedAt", "parent", "conclusion", "continuation"} {
		out[key] = nil
	}
	out["body"], out["unmatched"] = "", false
	for _, key := range []string{"annotations", "attachments", "reactions", "mentions", "runs"} {
		out[key] = []any{}
	}
	if count {
		n := 0
		for _, row := range entries {
			if str(row["rootId"]) == id && row["parentId"] != nil {
				n++
			}
		}
		out["replyCount"] = n
	}
	if parent := byID[str(entry["parentId"])]; parent != nil {
		parentSummary := object{"author": nil, "deleted": true, "excerpt": ""}
		if commentVisible(parent, allowed) {
			parentSummary = object{"author": allowed[str(parent["botId"])]["name"], "deleted": false,
				"excerpt": head(strings.Join(strings.Fields(str(parent["body"])), " "), 120)}
		}
		out["parent"] = parentSummary
	}
	if entry["parentId"] == nil {
		out["resolvedAt"] = entry["resolvedAt"]
	}
	if deleted {
		return out
	}
	out["botId"], out["author"] = entry["botId"], allowed[bot]["name"]
	out["body"], out["editedAt"], out["unmatched"] = str(entry["body"]), entry["editedAt"], yes(entry["unmatched"])
	out["annotations"], out["reactions"] = sampleCommentAllowed(entry, allowed, "annotations"), nonNull(entry["reactions"], []any{})
	for k, val := range selectKeys(entry, "activity", "conversation") {
		out[k] = val
	}
	mentions := []string{}
	for _, id := range stringsOf(entry["mentions"]) {
		if allowed[id] != nil {
			mentions = append(mentions, id)
		}
	}
	out["mentions"] = mentions
	if conclusion := byID[str(entry["conclusionId"])]; commentVisible(conclusion, allowed) {
		out["conclusion"] = object{"id": conclusion["id"], "excerpt": head(str(conclusion["body"]), 400)}
	}
	if to := str(entry["continuation"]); allowed[to] != nil {
		out["continuation"] = to
	}
	out["attachments"] = b.rowMap(b.db, `SELECT f.id,f.name,f.mime,length(f.bytes) AS size FROM board_comment_files f
		WHERE comment_id=? AND NOT EXISTS(SELECT 1 FROM board_retired_artifacts WHERE id=f.id) ORDER BY rowid`, id)
	runs := []object{}
	for _, run := range b.rowMap(b.db, "SELECT * FROM board_comment_runs WHERE comment_id=? ORDER BY rowid", id) {
		bot := allowed[str(run["bot_id"])]
		row := object{"id": run["id"], "botId": bot["id"], "name": bot["name"], "state": "unavailable",
			"sessionId": nil, "turnId": nil, "replyId": nil, "mode": nil, "reason": nil}
		if bot != nil {
			row["state"], row["sessionId"], row["turnId"], row["replyId"], row["mode"], row["reason"] =
				run["state"], run["session_id"], run["turn_id"], run["reply_id"], run["mode"], run["reason"]
		}
		runs = append(runs, row)
	}
	out["runs"] = runs
	return out
}

func boardCommentMissing() Reply {
	return Failure("bot/not-found", "The comment does not exist or is not accessible.")
}

func (b boardRead) commentFile(row boardRow, body object) Reply {
	id := str(body["commentId"])
	if yes(body["snapshot"]) {
		id = "snapshot/" + strconv.FormatInt(row.num, 10)
	} else {
		comment := first(b.jsonRows("SELECT data FROM board_comments WHERE number=? AND id=?", row.num, id))
		if !commentVisible(comment, b.access.participants(str(row.card["room"]))) {
			return boardCommentMissing()
		}
	}
	file := first(b.rowMap(b.db, "SELECT name,mime,bytes FROM board_comment_files WHERE id=? AND comment_id=?", str(body["fileId"]), id))
	binary, ok := file["bytes"].([]byte)
	if !ok {
		return boardCommentMissing()
	}
	return Success(object{"name": file["name"], "mime": file["mime"], "size": len(binary), "bytes": base64.StdEncoding.EncodeToString(binary)})
}

func (b boardRead) artifacts(row boardRow) []object {
	allowed := b.access.participants(str(row.card["room"]))
	groups := []object{}
	index := map[string]int{}
	for _, file := range b.rowMap(b.db, `SELECT f.id,f.name,f.mime,length(f.bytes) AS size,c.id AS commentId,c.data,v.version,v.created
		FROM board_comment_files f JOIN board_comments c ON c.id=f.comment_id
		LEFT JOIN board_artifact_versions v ON v.file_id=f.id
		WHERE c.number=? ORDER BY f.rowid`, row.num) {
		comment := decodedObject(file["data"])
		if !commentVisible(comment, allowed) {
			continue
		}
		digest := sha256.Sum256(encodeJSJSON([]any{file["name"], file["mime"]}))
		key := hex.EncodeToString(digest[:])
		at, known := index[key]
		if !known {
			at = len(groups)
			index[key] = at
			groups = append(groups, object{"id": key, "name": file["name"], "mime": file["mime"], "versions": []object{}})
		}
		versions := objects(groups[at]["versions"])
		item := selectKeys(file, "id", "commentId", "size")
		item["at"] = nonNull(file["created"], comment["createdAt"])
		item["version"] = nonNull(file["version"], len(versions)+1)
		groups[at]["versions"] = append(versions, item)
	}
	sort.SliceStable(groups, func(i, j int) bool {
		a, z := objects(groups[i]["versions"]), objects(groups[j]["versions"])
		return number(a[len(a)-1]["at"]) > number(z[len(z)-1]["at"])
	})
	return groups
}

func (b boardRead) boardRuns(row boardRow) []object {
	allowed := b.access.participants(str(row.card["room"]))
	result := []object{}
	push := func(run object) {
		bot := allowed[str(run["botId"])]
		if bot == nil || str(run["id"]) == "" {
			return
		}
		run["name"], run["canStop"], run["canRetry"] = bot["name"], false, false
		result = append(result, run)
	}
	for _, run := range b.rowMap(b.db, `SELECT r.id,r.bot_id AS botId,r.comment_id AS commentId,r.state AS status,r.session_id AS sessionId,
		r.turn_id AS turnId,r.reason,r.mode,r.retry_of AS retryOf,r.created AS createdAt FROM board_comment_runs r
		JOIN board_comments c ON c.id=r.comment_id WHERE r.number=? AND COALESCE(json_extract(c.data,'$.deleted'),0)=0
		ORDER BY r.created DESC,r.rowid DESC`, row.num) {
		run["kind"] = "comment"
		push(run)
	}
	switch row.kind {
	case "task":
		for _, message := range b.jsonRows(`SELECT data FROM records WHERE collection='messages' AND json_extract(data,'$.taskId')=?
			AND json_extract(data,'$.kind')='assignment' ORDER BY seq DESC`, row.source) {
			delivery := b.record("botTaskDeliveries", str(message["id"]))
			run := selectKeys(delivery, "id", "botId", "sessionId", "turnId", "reason")
			run["kind"], run["status"], run["attempt"], run["createdAt"] = "assignment", delivery["state"], message["attempt"], boardMillis(message["createdAt"])
			push(run)
		}
	case "work":
		for _, run := range b.rowMap(b.db, `SELECT number,attempt,bot_id AS botId,session_id AS sessionId,turn_id AS turnId,status,
			at AS createdAt,updated AS lastActivityAt,tools,last_tool AS lastTool FROM board_work_turns WHERE number=? ORDER BY at DESC LIMIT 100`, row.num) {
			run["kind"], run["id"] = "work", "work-turn/"+str(run["sessionId"])+"/"+strconv.FormatInt(number(run["turnId"]), 10)
			push(run)
		}
	case "room":
		task := obj(obj(b.access.byRoom[row.scope]["tasks"])[row.source])
		for _, receipt := range objects(task["boardRuns"]) {
			run := selectKeys(receipt, "sessionId", "turnId", "workId")
			run["id"] = "group/" + str(receipt["sessionId"]) + "/" + strconv.FormatInt(number(receipt["turnId"]), 10)
			run["kind"], run["roomId"], run["botId"], run["createdAt"], run["status"] = "group", row.scope, task["botId"], receipt["at"], "recorded"
			push(run)
		}
	case "run":
		b.teamRuns(row, push)
	}
	sort.SliceStable(result, func(i, j int) bool {
		iTime, jTime := number(result[i]["createdAt"]), number(result[j]["createdAt"])
		if iTime == jTime {
			return str(result[i]["id"]) > str(result[j]["id"])
		}
		return iTime > jTime
	})
	if b.boardLive != nil {
		runs := make([]map[string]any, len(result))
		for i, run := range result {
			runs[i] = run
		}
		b.boardLive.Runs(row.id, runs)
	}
	return result
}

func (b boardRead) teamRuns(row boardRow, push func(object)) {
	tasks := map[string]object{}
	for _, task := range b.jsonRows("SELECT data FROM records WHERE collection='fullTeamTasks' AND json_extract(data,'$.runId')=? ORDER BY seq", row.source) {
		tasks[str(task["id"])] = task
		if slices.Contains([]string{"running", "failed", "stopped", "unknown"}, str(task["status"])) {
			receipt := obj(task["boardFailureReceipt"])
			run := selectKeys(receipt, "sessionId", "turnId")
			run["botId"] = firstString(strings.TrimPrefix(str(task["targetId"]), "bot/"), receipt["botId"])
			run["id"], run["kind"], run["status"], run["reason"], run["attempt"], run["createdAt"] =
				task["workId"], "team", task["status"], task["detail"], task["attempt"], boardMillis(task["createdAt"])
			push(run)
		}
	}
	for _, record := range b.jsonRows(`SELECT data FROM records WHERE collection='fullTeamEvidence' AND json_extract(data,'$.runId')=?
		AND json_extract(data,'$.kind') IN ('report','run-failure') ORDER BY seq`, row.source) {
		task := tasks[str(record["taskId"])]
		receipt := obj(record["receipt"])
		run := selectKeys(receipt, "sessionId", "turnId")
		run["botId"] = firstString(b.workspace().ownerOf(str(receipt["sessionId"])), strings.TrimPrefix(str(task["targetId"]), "bot/"))
		run["id"], run["kind"], run["status"], run["attempt"], run["createdAt"] =
			record["id"], "team", firstString(record["status"], task["status"], "reported"), record["attempt"], boardMillis(record["createdAt"])
		if record["kind"] == "run-failure" {
			run["reason"] = record["evidence"]
		}
		push(run)
	}
}

func (b boardRead) runs(row boardRow, body object) Reply {
	found := b.boardRuns(row)
	id := str(body["runId"])
	after := str(body["after"])
	missing := func() Reply { return Failure("bot/stale", "This run was not found or has changed.") }
	find := func(want string) int {
		return slices.IndexFunc(found, func(item object) bool { return str(item["id"]) == want })
	}
	if id == "" {
		start := 0
		if after != "" {
			start = find(after) + 1
			if start == 0 {
				return missing()
			}
		}
		end := min(start+30, len(found))
		var next any
		if end < len(found) {
			next = found[end-1]["id"]
		}
		return Success(object{"runs": found[start:end], "next": next})
	}
	at := find(id)
	if at < 0 {
		return missing()
	}
	run := found[at]
	session := str(run["sessionId"])
	turn, ok := integer(run["turnId"])
	if session == "" || !ok || b.history == nil {
		return Success(object{"run": run, "events": []object{}, "unavailable": true})
	}
	endpoint := "turn-process"
	if str(body["toolId"]) != "" {
		endpoint = "chat-tool"
	}
	result := executionProjection(b.readView, endpoint, session, turn, body, false, true)
	if !result.OK {
		return result
	}
	value := obj(*result.Value)
	value["run"] = run
	return Success(value)
}
