package host

import (
	"context"
	"slices"
	"strings"

	"github.com/renjiegod/godbot/internal/turns"
)

// A card's runs on a writable host (src/host/work-board-runs.js): the read path
// lists the assignment deliveries, comment runs and work turns; the host adds
// what runs now, and stops or retries one exact run.

var runFailure = map[string]bool{"failed": true, "stopped": true, "unknown": true, "interrupted": true, "terminal": true, "unavailable": true, "cancelled": true}
var runUnsettled = map[string]bool{"queued": true, "sending": true, "sent": true, "running": true, "waiting": true}

var errRunChanged = refusal{"bot/stale", "This run was not found or has changed."}

// liveRuns completes listed runs with their live state.
func (b *board) liveRuns(t *btx, env *boardEnv, row *cardRow, runs []object) []object {
	var task object
	if row.kind == "task" {
		task = t.get("tasks", row.source)
	}
	superseded := map[string]bool{}
	for _, run := range runs {
		if retry := str(run["retryOf"]); retry != "" {
			superseded[retry] = true
		}
	}
	for _, run := range runs {
		sessionID, id := str(run["sessionId"]), str(run["id"])
		live, running := env.live[sessionID]
		owns := running && live.work == id
		canStop, canRetry := false, false
		switch str(run["kind"]) {
		case "assignment":
			delivery := t.get("botTaskDeliveries", id)
			state := str(delivery["state"])
			if owns {
				run["turnId"] = live.turn
			}
			switch {
			case runFailure[state]:
				run["status"] = state
			case owns:
				run["status"] = "running"
			default:
				run["status"] = state
			}
			current := str(task["assignmentId"]) == id
			canStop = current && runUnsettled[state]
			canRetry = current && str(task["status"]) == "failed" && runFailure[state]
		case "comment":
			state := str(run["status"])
			if owns {
				run["turnId"] = live.turn
			}
			canStop = runUnsettled[state] && (state == "queued" || sessionID == "" || owns || state == "sent")
			canRetry = runFailure[state] && state != "unknown"
		case "work":
			canStop = str(run["status"]) == "running" && b.life.canStop(sessionID, num(run["turnId"]), row.number)
		case "group":
			if owns && sameNumber(run["turnId"], float64(live.turn)) {
				run["status"] = "running"
				canStop = len(live.works) <= 1
			}
		case "team":
			if str(run["status"]) == "running" {
				for part, turn := range env.live {
					if turn.work == id && len(turn.works) <= 1 {
						run["sessionId"], run["turnId"] = part, turn.turn
						canStop = true
						break
					}
				}
			}
			full := t.get("automationRuns", row.source)
			root := t.get(fullTasks, str(full["rootTaskId"]))
			canRetry = root != nil && str(root["workId"]) == id && num(root["attempt"]) == num(full["attempt"]) &&
				slices.Contains([]string{"failed", "stopped"}, str(root["status"])) &&
				!slices.ContainsFunc(t.forRun(fullTasks, row.source), fullRunning)
		}
		run["canStop"] = canStop
		run["canRetry"] = canRetry && !superseded[id]
	}
	return runs
}

func (l *lifecycle) canStop(sessionID string, turn, number int64) bool {
	run := l.active[sessionID]
	live, ok := l.b.liveOf(sessionID)
	return run != nil && run.turn == turn && len(run.bindings) == 1 && run.bindings[number] != nil && ok && live.turn == turn
}

// Runs is the read path's hook for board-runs (team.BoardLive).
func (r *Runtime) Runs(id string, runs []map[string]any) []map[string]any {
	b := r.board
	if b == nil {
		return runs
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	list := make([]object, len(runs))
	copy(list, runs)
	_ = b.transact(func(t *btx) {
		if row := t.card(cardNumber(id)); row != nil {
			b.liveRuns(t, env, row, list)
		}
	})
	return runs
}

// ActiveRuns is board-discussion's activeRuns (team.BoardLive).
func (r *Runtime) ActiveRuns(id string) map[string]any {
	b := r.board
	out := object{}
	if b == nil {
		return out
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	_ = b.transact(func(t *btx) {
		if row := t.card(cardNumber(id)); row != nil {
			out = b.activeRuns(t, env, row)
		}
	})
	return out
}

// runList is every run of a card with its live state (WorkBoardRuns.read).
func (b *board) runList(t *btx, env *boardEnv, row *cardRow) []object {
	allowed := env.commentTargets(row.summary())
	var runs []object
	push := func(run object) {
		if bot := allowed[str(run["botId"])]; bot != nil && str(run["id"]) != "" {
			run["name"] = bot["name"]
			runs = append(runs, run)
		}
	}
	for _, run := range t.rows(`SELECT r.* FROM board_comment_runs r JOIN board_comments c ON c.id=r.comment_id
      WHERE r.number=? AND COALESCE(json_extract(c.data,'$.deleted'),0)=0 ORDER BY r.created DESC,r.rowid DESC`, row.number) {
		push(object{"id": run["id"], "kind": "comment", "commentId": run["comment_id"], "botId": run["bot_id"], "sessionId": run["session_id"],
			"turnId": run["turn_id"], "status": run["state"], "reason": run["reason"], "mode": run["mode"], "retryOf": run["retry_of"], "createdAt": run["created"]})
	}
	switch row.kind {
	case "run":
		run := t.get("automationRuns", row.source)
		for _, task := range t.forRun(fullTasks, row.source) {
			status := str(task["status"])
			if num(task["attempt"]) != num(run["attempt"]) || !slices.Contains([]string{"running", "failed", "stopped", "unknown"}, status) {
				continue
			}
			receipt := obj(task["boardFailureReceipt"])
			botID := str(receipt["botId"])
			if bot, ok := strings.CutPrefix(str(task["targetId"]), "bot/"); ok {
				botID = bot
			}
			push(object{"id": task["workId"], "kind": "team", "botId": botID, "sessionId": receipt["sessionId"],
				"turnId": receipt["turnId"], "status": status, "reason": task["detail"], "attempt": task["attempt"],
				"createdAt": millisOf(task["createdAt"])})
		}
	case "work":
		for _, turn := range t.rows("SELECT * FROM board_work_turns WHERE number=? ORDER BY at DESC,turn_id DESC LIMIT 100", row.number) {
			push(object{"id": "work-turn/" + str(turn["session_id"]) + "/" + strconvItoa(num(turn["turn_id"])), "kind": "work", "number": row.number,
				"botId": turn["bot_id"], "sessionId": turn["session_id"], "turnId": turn["turn_id"], "status": turn["status"], "attempt": turn["attempt"],
				"createdAt": turn["at"], "lastActivityAt": turn["updated"], "tools": turn["tools"], "lastTool": turn["last_tool"]})
		}
	case "task":
		for _, record := range t.rows(`SELECT data FROM records WHERE collection='messages' AND json_extract(data,'$.taskId')=?
        AND json_extract(data,'$.kind')='assignment' ORDER BY seq DESC`, row.source) {
			message := parseObject(record["data"])
			delivery := t.get("botTaskDeliveries", str(message["id"]))
			if delivery == nil {
				continue
			}
			push(object{"id": delivery["id"], "kind": "assignment", "botId": delivery["botId"], "sessionId": delivery["sessionId"],
				"turnId": delivery["turnId"], "status": delivery["state"], "reason": delivery["reason"], "attempt": message["attempt"],
				"createdAt": millisOf(message["createdAt"])})
		}
	}
	slices.SortStableFunc(runs, func(a, z object) int {
		if x, y := num(a["createdAt"]), num(z["createdAt"]); x != y {
			if y > x {
				return 1
			}
			return -1
		}
		return strings.Compare(str(z["id"]), str(a["id"]))
	})
	return b.liveRuns(t, env, row, runs)
}

// activeRuns: per Bot, the run of this card that runs now.
func (b *board) activeRuns(t *btx, env *boardEnv, row *cardRow) object {
	out := object{}
	for _, run := range b.runList(t, env, row) {
		if str(run["kind"]) == "group" {
			continue
		}
		live, ok := env.live[str(run["sessionId"])]
		if !ok || live.work != str(run["id"]) || out[str(run["botId"])] != nil {
			continue
		}
		out[str(run["botId"])] = object{"runId": run["id"], "turnId": live.turn, "steer": !b.r.localSession(str(run["sessionId"]))}
	}
	for _, run := range b.runList(t, env, row) {
		if str(run["kind"]) != "work" || str(run["status"]) != "running" || out[str(run["botId"])] != nil {
			continue
		}
		if live, ok := env.live[str(run["sessionId"])]; ok && sameNumber(run["turnId"], float64(live.turn)) {
			out[str(run["botId"])] = object{"runId": run["id"], "turnId": live.turn, "steer": !b.r.localSession(str(run["sessionId"]))}
		}
	}
	return out
}

func (b *board) runOf(t *btx, env *boardEnv, row *cardRow, id string) object {
	for _, run := range b.runList(t, env, row) {
		if str(run["id"]) == id {
			return run
		}
	}
	throw(errRunChanged)
	return nil
}

// stopRun stops one exact run: its turn when it runs, else its queued input.
func (b *board) stopRun(ctx context.Context, number int64, run object) error {
	if !yes(run["canStop"]) {
		return errRunChanged
	}
	sessionID := str(run["sessionId"])
	id := str(run["id"])
	r := b.r
	if str(run["kind"]) == "team" {
		turn := num(run["turnId"])
		if sessionID == "" || !r.engine.StopWorkTurn(sessionID, id, turn) {
			return errRunChanged
		}
		b.full.endLocked(id, "stopped", "Stopped from the work board.", object{
			"sessionId": sessionID, "turnId": turn, "botId": run["botId"],
		})
		return nil
	}
	if sessionID != "" {
		if live, ok := b.liveOf(sessionID); ok && (live.work == id || str(run["kind"]) == "work") {
			if run["turnId"] != nil && !sameNumber(run["turnId"], float64(live.turn)) {
				return errRunChanged
			}
			if err := r.engine.Cancel(ctx, sessionID, turns.Cause{Kind: turns.CauseUser}, true); err != nil {
				return err
			}
		} else if str(run["kind"]) == "work" {
			return errRunChanged
		} else {
			pending, next, _ := r.engine.Pending(ctx, sessionID)
			for _, m := range append(pending, next...) {
				if workOfSource(decodeSourceOf(m)) == id {
					_, _ = r.engine.Remove(ctx, sessionID, m.ID)
				}
			}
		}
	}
	b.afterStop(id)
	return nil
}

// afterStop records a stopped run on its delivery or comment.
func (b *board) afterStop(id string) {
	switch {
	case isCommentRun(id):
		b.mu.Lock()
		_ = b.transact(func(t *btx) { b.talk.stopRun(t, id) })
		b.mu.Unlock()
	case strings.HasPrefix(id, "work-turn/"):
	default:
		b.tasks.failed(id, "stopped", "Stopped from the work board.")
	}
	b.schedule()
}

// retryRun is run-retry.
func (b *board) retryRun(t *btx, env *boardEnv, row *cardRow, req object) {
	run := b.runOf(t, env, row, str(req["runId"]))
	if !yes(run["canRetry"]) {
		throw(errRunChanged)
	}
	if str(run["kind"]) == "comment" {
		t.exec(`INSERT INTO board_comment_runs (id,number,comment_id,bot_id,state,created,mode,bound_id,bound_turn,retry_of)
      VALUES(?,?,?,?,'queued',?,?,?,?,?)`, commentRunPrefix+b.r.cfg.NewID(), row.number, run["commentId"], run["botId"], b.r.now(), "queue", nil, nil, run["id"])
		t.then(func() { go b.talk.schedule() })
		return
	}
	if str(run["kind"]) == "team" {
		b.full.retryRoot(t, row.source, str(run["id"]))
		return
	}
	task := t.require("tasks", row.source)
	b.tasks.apply(t, env, object{"action": "task.retry", "teamId": botWorkspaceID, "taskId": task["id"], "expectedRevision": task["revision"]})
}
