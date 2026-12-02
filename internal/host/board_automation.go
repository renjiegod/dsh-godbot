package host

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/renjiegod/godbot/internal/schedule"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

// Automation runs on the work board (src/host/automation-runs.js assignRun and
// inspectRun, workflows.js startWorkflowSnapshot): the scheduler's routines,
// webhooks, GitHub event sources and the automation API start a run here. A run
// is an automationRuns row over the board's assigned tasks; its first assignment,
// the run and the trigger's receipt commit in one board transaction, so a crash
// before the commit leaves nothing and one after it leaves the whole run.

// boardRuns implements schedule.Runs on the host's work board.
type boardRuns struct{ r *Runtime }

var errHostStopping error = &schedule.StatusError{Status: 503, Message: "Host is stopping"}

// originObject is a run origin as the automationRuns row keeps it (run-origin.js).
func originObject(origin turns.Origin) object {
	var out object
	_ = json.Unmarshal(mustJSON(origin), &out)
	return out
}

// runInitiator is the origin of a run task's turns (bot-task-workspace.js
// dispatchNext): the run's own initiator, else an unknown run's.
func runInitiator(run object, runID string) *turns.Origin {
	if initiator := obj(run["initiator"]); initiator != nil {
		var origin turns.Origin
		if json.Unmarshal(mustJSON(initiator), &origin) == nil && origin.Kind != "" {
			return &origin
		}
	}
	return &turns.Origin{Kind: "unknown", Actor: "owner", TriggerID: runID, Unattended: true}
}

// start runs fn in a board transaction for an automation trigger and hands the
// trigger's receipt the same transaction.
func (s boardRuns) start(receipt func(*store.WriteTx, string) error, fn func(t *btx, env *boardEnv) schedule.RunResult) (schedule.RunResult, error) {
	b := s.r.board
	if b == nil || b.isClosed() {
		return schedule.RunResult{}, errHostStopping
	}
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	var result schedule.RunResult
	err := b.transact(func(t *btx) {
		result = fn(t, env)
		if receipt != nil {
			must(receipt(store.WithTx(t.tx), result.RunID))
		}
	})
	if err != nil {
		return schedule.RunResult{}, err
	}
	b.schedule()
	return result, nil
}

// lead is the team's lead Bot (bot-task-workspace.js team): the first public Main
// Bot, else the first public Bot.
func (env *boardEnv) lead() string {
	for _, id := range env.mainBotIDs {
		if env.member(id) != nil {
			return id
		}
	}
	if len(env.visibleBots) > 0 {
		return str(env.visibleBots[0]["id"])
	}
	return ""
}

// Assign is assignRun: one task for the owner (the lead when none is named) in a
// new run.
func (s boardRuns) Assign(ctx context.Context, req schedule.Assignment) (schedule.RunResult, error) {
	return s.start(req.Receipt, func(t *btx, env *boardEnv) schedule.RunResult {
		b := s.r.board
		owner := req.OwnerID
		if owner == "" {
			owner = env.lead()
		}
		id := b.r.cfg.NewID()
		fields := object{}
		if req.Event != nil {
			fields["externalEvent"] = req.Event
		}
		task := b.tasks.assign(t, env, object{"teamId": botWorkspaceID, "ownerId": owner, "title": req.Title, "criteria": req.Criteria}, id, fields)
		t.put("automationRuns", b.record(object{"id": id, "teamId": botWorkspaceID, "rootTaskId": task["id"],
			"principalId": req.PrincipalID, "initiator": originObject(req.Origin)}))
		return schedule.RunResult{RunID: id, TeamID: botWorkspaceID}
	})
}

// StartWorkflow is startWorkflowSnapshot for a pinned or saved revision.
func (s boardRuns) StartWorkflow(ctx context.Context, req schedule.WorkflowStart) (schedule.RunResult, error) {
	return s.start(req.Receipt, func(t *btx, env *boardEnv) schedule.RunResult {
		workflow := object(req.Snapshot)
		if team := str(workflow["teamId"]); team != botWorkspaceID {
			throw(errors.New("Unknown teams: " + team))
		}
		view := s.r.board.startWorkflowSnapshot(t, env, workflow, req.PrincipalID, originObject(req.Origin), req.Event)
		return schedule.RunResult{RunID: str(view["id"]), TeamID: botWorkspaceID, WorkflowID: str(view["workflowId"]),
			WorkflowRevision: int(num(view["workflowRevision"]))}
	})
}

// Inspect is inspectRun: the run's tasks and state, with its reports when
// evidence is asked for.
func (s boardRuns) Inspect(ctx context.Context, principalID, runID string, evidence bool) (map[string]any, error) {
	b := s.r.board
	if b == nil {
		return nil, schedule.ErrRunsUnavailable
	}
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	var out object
	err := b.transact(func(t *btx) { out = b.inspectRun(t, env, runID, evidence) })
	return out, err
}

func notFound(message string) { throw(&schedule.StatusError{Status: 404, Message: message}) }

func (b *board) inspectRun(t *btx, env *boardEnv, runID string, evidence bool) object {
	run := t.get("automationRuns", runID)
	if run == nil || str(run["targetId"]) != "" || str(run["teamId"]) != botWorkspaceID {
		notFound("Unknown run")
	}
	tasks := t.forRun("tasks", runID)
	for _, task := range tasks {
		if env.member(str(task["ownerId"])) == nil {
			notFound("A Bot for this run is no longer accessible")
		}
	}
	state, reason, pending := b.nativeRunState(t, env, run, tasks)
	result := object{"runId": run["id"], "teamId": run["teamId"], "rootTaskId": run["rootTaskId"]}
	workflow := str(run["workflowId"]) != ""
	if workflow {
		result["workflowId"], result["workflowRevision"], result["rootTaskIds"] = run["workflowId"], run["workflowRevision"], run["rootTaskIds"]
	}
	result["createdAt"], result["state"], result["reason"] = run["createdAt"], state, reason
	views := []any{}
	for _, task := range tasks {
		view := object{"id": task["id"]}
		if task["workflowNodeId"] != nil && str(task["workflowNodeId"]) != "" {
			view["workflowNodeId"], view["dependsOn"] = task["workflowNodeId"], task["dependsOn"]
		}
		view["parentTaskId"] = task["parentTaskId"]
		view["ownerId"], view["title"], view["status"], view["revision"] = task["ownerId"], task["title"], task["status"], task["revision"]
		defined(view, "evidenceRevision", task)
		view["reviewedEvidenceRevision"] = task["reviewedEvidenceRevision"]
		defined(view, "attempt", task)
		views = append(views, view)
	}
	result["tasks"] = views
	waiting := []any{}
	for _, raw := range pending {
		item := obj(raw)
		entry := object{"id": item["id"]}
		if item["turnId"] != nil {
			entry["turnId"] = item["turnId"]
		}
		entry["type"] = item["type"]
		waiting = append(waiting, entry)
	}
	result["pending"] = waiting
	if !evidence {
		return result
	}
	var definition object
	if workflow {
		definition = obj(t.require("workflowRuns", runID)["definition"])
		result["workflowDefinition"] = definition
	}
	var reports []object
	for _, message := range t.forRun("messages", runID) {
		if str(message["kind"]) == "report" || str(message["acknowledges"]) == "review" {
			reports = append(reports, message)
		}
	}
	var sources []string
	for _, node := range objects(definition["nodes"]) {
		sources = append(sources, str(node["ownerId"]))
	}
	for _, message := range reports {
		sources = append(sources, str(message["from"]))
		sources = append(sources, strs(message["to"])...)
	}
	for _, id := range sources {
		if id != "user" && env.member(id) == nil {
			notFound("A Bot for this run is no longer accessible")
		}
	}
	rows := []any{}
	for _, m := range reports {
		row := object{"id": m["id"]}
		defined(row, "taskId", m)
		row["kind"] = m["kind"]
		if v, ok := m["evidenceRevision"]; ok {
			row["revision"] = v
		}
		row["at"] = m["createdAt"]
		if v, ok := m["status"]; ok {
			row["decision"] = v
		}
		if v, ok := m["evidence"]; ok && v != nil {
			row["evidence"] = v
		} else {
			row["evidence"] = m["text"]
		}
		defined(row, "replyTo", m)
		rows = append(rows, row)
	}
	result["reports"] = rows
	result["exportedAt"] = b.now()
	return result
}

// defined copies key from source when the source has it (JSON.stringify drops an
// undefined property).
func defined(out object, key string, source object) {
	if value, ok := source[key]; ok {
		out[key] = value
	}
}

// Full-team runs (schedule.FullTeam): CI grants bound to a Bot or group.

var _ schedule.FullTeam = boardRuns{}

func (s boardRuns) SubmitFull(ctx context.Context, grant map[string]any, requestID string, input map[string]any) (map[string]any, error) {
	if s.r.board == nil {
		return nil, errHostStopping
	}
	return s.r.board.full.Submit(ctx, grant, requestID, input)
}

func (s boardRuns) InspectFull(ctx context.Context, grant map[string]any, runID string, exported bool) (map[string]any, error) {
	if s.r.board == nil {
		return nil, schedule.ErrRunsUnavailable
	}
	return s.r.board.full.Inspect(ctx, grant, runID, exported)
}

func (s boardRuns) ReviewFull(ctx context.Context, req map[string]any) (map[string]any, error) {
	if s.r.board == nil {
		return nil, schedule.ErrRunsUnavailable
	}
	return s.r.board.full.Review(ctx, req)
}

func (s boardRuns) FullReviews(ctx context.Context) []any {
	if s.r.board == nil {
		return []any{}
	}
	return s.r.board.full.Reviews(ctx)
}
