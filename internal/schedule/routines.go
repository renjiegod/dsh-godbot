// Godbot's own routines: plans that assign a Bot a task, or run a pinned
// workflow revision, once or on an interval, daily or weekly schedule in a named
// zone. Ported from Godbot 0.2.71 src/host/native-routines.js and
// src/host/routine-timing.js onto the one scheduler. See THIRD_PARTY_NOTICES.

package schedule

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

// TeamID is the one team a Godbot host runs (bot-task-workspace.js botWorkspaceId).
const TeamID = "godbot-workspace"

const (
	routineCollection = "nativeRoutines"
	maxRoutineHistory = 50
	maxRoutineText    = 32000
)

// Team is what routines and automation ask of the roster.
type Team interface {
	// Member resolves a public Bot by id, or by name ignoring case (teamMember).
	Member(address string) (string, bool)
	// Lead is the team's Main Bot ("" when none).
	Lead() string
	// Targets are the Bots and visible groups a CI grant may bind to
	// ({id: "bot/…" or "room/…", name}).
	Targets() []map[string]any
}

// RunResult is a started run.
type RunResult struct {
	RunID            string `json:"runId"`
	TeamID           string `json:"teamId"`
	WorkflowID       string `json:"workflowId,omitempty"`
	WorkflowRevision int    `json:"workflowRevision,omitempty"`
}

// Assignment starts a run with one task (automation-runs.js assignRun).
type Assignment struct {
	PrincipalID string
	OwnerID     string
	Title       string
	Criteria    string
	// Event is the external event the task carries as data (webhook, GitHub).
	Event  any
	Origin turns.Origin
	// Receipt, when set, must commit in the transaction that stores the run.
	Receipt func(w *store.WriteTx, runID string) error
}

// WorkflowStart runs a pinned workflow snapshot (workflows.js startWorkflowSnapshot).
type WorkflowStart struct {
	Snapshot    map[string]any
	PrincipalID string
	Event       any
	Origin      turns.Origin
	Receipt     func(w *store.WriteTx, runID string) error
}

// Runs starts and reads Bot task runs; the work board step implements it.
type Runs interface {
	Assign(ctx context.Context, req Assignment) (RunResult, error)
	StartWorkflow(ctx context.Context, req WorkflowStart) (RunResult, error)
	// Inspect reads one run as the automation API shows it (inspectRun);
	// principalID "" skips the principal check.
	Inspect(ctx context.Context, principalID, runID string, evidence bool) (map[string]any, error)
}

// FullTeam is optional on Runs: CI grants bound to one Bot or group run there as
// full-team runs (full-team-runs.js submit, inspect, review and reviews).
type FullTeam interface {
	SubmitFull(ctx context.Context, grant map[string]any, requestID string, input map[string]any) (map[string]any, error)
	InspectFull(ctx context.Context, grant map[string]any, runID string, exported bool) (map[string]any, error)
	// ReviewFull is automation.fullReview.
	ReviewFull(ctx context.Context, req map[string]any) (map[string]any, error)
	// FullReviews are the reports waiting for the owner (automation.list reviews).
	FullReviews(ctx context.Context) []any
}

var errFullUnavailable error = &StatusError{503, "Full-team CI runs are not available on this Godbot host yet."}

// ErrRunsUnavailable answers while no task runtime is attached.
var ErrRunsUnavailable error = &Refusal{"Bot tasks and workflow runs are not available on this Godbot host yet."}

type noRuns struct{}

func (noRuns) Assign(context.Context, Assignment) (RunResult, error) {
	return RunResult{}, ErrRunsUnavailable
}
func (noRuns) StartWorkflow(context.Context, WorkflowStart) (RunResult, error) {
	return RunResult{}, ErrRunsUnavailable
}
func (noRuns) Inspect(context.Context, string, string, bool) (map[string]any, error) {
	return nil, ErrRunsUnavailable
}

// RunOrigin is run-origin.js runOrigin.
func RunOrigin(kind, triggerID string, readOnly bool) turns.Origin {
	return turns.Origin{Kind: kind, Actor: "owner", TriggerID: triggerID, Unattended: kind != "person" && kind != "workflow", ReadOnly: readOnly}
}

// Refusal is a refused request with the message the page shows.
type Refusal struct{ Message string }

func (r *Refusal) Error() string { return r.Message }

func refuse(message string) error { return &Refusal{message} }

// --- routine timing (routine-timing.js) -------------------------------------------

var (
	onceInstant = regexp.MustCompile(`^(\d{4}-\d\d-\d\d)T(?:[01]\d|2[0-3]):[0-5]\d(?::[0-5]\d(?:\.\d{1,3})?)?(?:Z|[+-]\d\d:\d\d)$`)
	hourMinute  = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)
)

// NormalizeRoutineTiming checks a routine schedule: once (an instant with its
// zone), interval (1 to 525600 minutes), daily or weekly (HH:mm in an IANA zone).
func NormalizeRoutineTiming(input map[string]any) (map[string]any, error) {
	switch str(input["kind"]) {
	case "once":
		at := str(input["at"])
		m := onceInstant.FindStringSubmatch(at)
		ms, ok := ParseInstant(at)
		if m == nil || !ok {
			return nil, refuse("请选择含时区的一次性执行时间。")
		}
		if _, err := time.Parse("2006-01-02", m[1]); err != nil {
			return nil, refuse("请选择含时区的一次性执行时间。")
		}
		return map[string]any{"kind": "once", "at": FormatInstant(ms)}, nil
	case "interval":
		minutes, ok := wholeNumber(input["minutes"])
		if !ok || minutes < 1 || minutes > 525600 {
			return nil, refuse("间隔必须为 1 到 525600 分钟的整数。")
		}
		return map[string]any{"kind": "interval", "minutes": minutes}, nil
	case "daily", "weekly":
	default:
		return nil, refuse("请选择有效的执行周期。")
	}
	kind := str(input["kind"])
	clockText, _ := input["time"].(string)
	if !hourMinute.MatchString(clockText) {
		return nil, refuse("请输入 24 小时制的执行时间。")
	}
	zone, _ := input["timeZone"].(string)
	if zone == "" || strings.HasPrefix(zone, "+") || strings.HasPrefix(zone, "-") {
		return nil, refuse("请选择有效的 IANA 时区。")
	}
	if _, err := time.LoadLocation(zone); err != nil || zone == "Local" {
		return nil, refuse("请选择有效的 IANA 时区。")
	}
	timing := map[string]any{"kind": kind, "time": clockText, "timeZone": zone}
	if kind == "weekly" {
		raw := listOf(input["weekdays"]) // JSON numbers, or a schedule this package normalized
		seen := map[int64]bool{}
		var days []int64
		for _, value := range raw {
			day, ok := wholeNumber(value)
			if !ok || day < 1 || day > 7 {
				return nil, refuse("每周计划至少需要一个有效的星期。")
			}
			if !seen[day] {
				seen[day] = true
				days = append(days, day)
			}
		}
		if len(days) == 0 {
			return nil, refuse("每周计划至少需要一个有效的星期。")
		}
		slices.Sort(days)
		timing["weekdays"] = days
	}
	return timing, nil
}

// NextRoutineTime is the first occurrence after the instant after: an interval
// keeps its anchor's phase, a daily or weekly plan its wall clock in its zone.
func NextRoutineTime(schedule map[string]any, after, anchor int64) (int64, bool) {
	switch str(schedule["kind"]) {
	case "once":
		at, ok := ParseInstant(str(schedule["at"]))
		return at, ok && at > after
	case "interval":
		minutes, _ := wholeNumber(schedule["minutes"])
		period := minutes * 60_000
		if period <= 0 {
			return 0, false
		}
		steps := floorDiv(after-anchor, period) + 1
		return anchor + steps*period, true
	case "daily", "weekly":
	default:
		return 0, false
	}
	loc, err := time.LoadLocation(str(schedule["timeZone"]))
	if err != nil {
		return 0, false
	}
	var h, m int
	if _, err := fmtSscanClock(str(schedule["time"]), &h, &m); err != nil {
		return 0, false
	}
	match := dateMatch(everyDate)
	if str(schedule["kind"]) == "weekly" {
		var days []int
		for _, value := range listOf(schedule["weekdays"]) {
			if day, ok := wholeNumber(value); ok {
				days = append(days, int(day))
			}
		}
		match = weekdaySet(days)
	}
	return nextMatching(clockOf(h, m, 0, 0), loc, after, match, nil)
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// --- routines -------------------------------------------------------------------

// Routines are the routine plans.
type Routines struct{ s *Scheduler }

type routine = map[string]any

func (r *Routines) all(ctx context.Context) ([]routine, error) {
	rows, err := r.s.cfg.Home.ReadRecords(ctx, routineCollection)
	if err != nil {
		return nil, err
	}
	out := make([]routine, 0, len(rows))
	for _, row := range rows {
		var doc routine
		if json.Unmarshal(row.Data, &doc) == nil && doc != nil {
			out = append(out, doc)
		}
	}
	return out, nil
}

func (r *Routines) get(ctx context.Context, id string) (routine, error) {
	raw, ok, err := r.s.cfg.Home.ReadRecord(ctx, routineCollection, id)
	if err != nil {
		return nil, err
	}
	var doc routine
	if !ok || json.Unmarshal(raw, &doc) != nil || doc == nil || str(doc["teamId"]) != TeamID {
		return nil, refuse("该团队没有这项自动化任务。")
	}
	return doc, nil
}

func putRoutine(w *store.WriteTx, row routine) error {
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return w.PutRecord(routineCollection, str(row["id"]), data)
}

// publicRoutine is a routine without its history, with its pinned workflow named.
func publicRoutine(row routine) map[string]any {
	out := map[string]any{}
	for key, value := range row {
		if key != "history" && key != "seq" && key != "workflowSnapshot" {
			out[key] = value
		}
	}
	if snapshot := obj(row["workflowSnapshot"]); snapshot != nil {
		out["workflowId"], out["workflowName"], out["workflowRevision"] = snapshot["id"], snapshot["name"], snapshot["revision"]
	}
	return out
}

// Workflows lists the team's saved workflows ({id, name, revision}).
func (r *Routines) Workflows(ctx context.Context) []map[string]any {
	rows, err := r.s.cfg.Home.ReadRecords(ctx, "workflows")
	out := []map[string]any{}
	if err != nil {
		return out
	}
	for _, row := range rows {
		var doc map[string]any
		if json.Unmarshal(row.Data, &doc) == nil && str(doc["teamId"]) == TeamID {
			out = append(out, map[string]any{"id": doc["id"], "name": doc["name"], "revision": doc["revision"]})
		}
	}
	return out
}

// PinWorkflow is workflows.js pinWorkflow: a saved revision's snapshot.
func (r *Routines) PinWorkflow(ctx context.Context, id string, revision any) (map[string]any, error) {
	raw, ok, err := r.s.cfg.Home.ReadRecord(ctx, "workflows", id)
	if err != nil {
		return nil, err
	}
	var workflow map[string]any
	if !ok || json.Unmarshal(raw, &workflow) != nil || str(workflow["teamId"]) != TeamID {
		return nil, refuse("所选工作流不属于当前团队。")
	}
	want, _ := wholeNumber(revision)
	have, _ := wholeNumber(workflow["revision"])
	if want != have {
		return nil, refuse("工作流版本已更新，请重新选择固定版本。")
	}
	return map[string]any{"id": id, "teamId": TeamID, "name": workflow["name"], "revision": workflow["revision"],
		"nodes": workflow["nodes"], "edges": workflow["edges"]}, nil
}

// settings checks a routine's fields (native-routines.js settings).
func (r *Routines) settings(ctx context.Context, req, prior map[string]any) (map[string]any, error) {
	title := strings.TrimSpace(str(req["title"]))
	if title == "" {
		return nil, refuse("任务说明 is required")
	}
	var schedule map[string]any
	if req["schedule"] == nil && prior != nil {
		schedule = obj(prior["schedule"])
	} else {
		var err error
		if schedule, err = NormalizeRoutineTiming(obj(req["schedule"])); err != nil {
			return nil, err
		}
	}
	if utf16Len(title) > maxRoutineText {
		return nil, refuse("任务说明最多 32000 字。")
	}
	checkOnly := req["checkOnly"] == true
	if req["checkOnly"] == nil && prior != nil {
		checkOnly = prior["checkOnly"] == true
	}
	target := firstNonEmpty(str(req["target"]), str(prior["target"]), "member")
	if target == "workflow" {
		pinned := obj(prior["workflowSnapshot"])
		var snapshot map[string]any
		reqRevision, _ := wholeNumber(req["workflowRevision"])
		pinnedRevision, _ := wholeNumber(pinned["revision"])
		if pinned != nil && str(pinned["id"]) == str(req["workflowId"]) && pinnedRevision == reqRevision {
			snapshot = pinned
		} else {
			var err error
			if snapshot, err = r.PinWorkflow(ctx, str(req["workflowId"]), req["workflowRevision"]); err != nil {
				return nil, err
			}
		}
		for _, node := range listOf(snapshot["nodes"]) {
			if _, ok := r.s.cfg.Team.Member(str(obj(node)["ownerId"])); !ok {
				return nil, refuse("Member does not belong to this team")
			}
		}
		return map[string]any{"title": title, "schedule": schedule, "target": target, "checkOnly": checkOnly,
			"ownerId": nil, "criteria": nil, "workflowSnapshot": snapshot}, nil
	}
	if target != "member" {
		return nil, refuse("无法识别自动化任务的执行类型。")
	}
	criteria := strings.TrimSpace(str(req["criteria"]))
	if criteria == "" {
		return nil, refuse("验收条件 is required")
	}
	if utf16Len(criteria) > maxRoutineText {
		return nil, refuse("验收条件最多 32000 字。")
	}
	owner, ok := r.s.cfg.Team.Member(str(req["ownerId"]))
	if !ok {
		return nil, refuse("Member does not belong to this team")
	}
	return map[string]any{"title": title, "schedule": schedule, "target": target, "checkOnly": checkOnly,
		"criteria": criteria, "ownerId": owner, "workflowSnapshot": nil}, nil
}

func (r *Routines) future(schedule map[string]any, now, anchor int64) (int64, error) {
	next, ok := NextRoutineTime(schedule, now, anchor)
	if !ok {
		return 0, refuse("请选择未来的一次性执行时间。")
	}
	return next, nil
}

type routineRequest struct{ id, fingerprint string }

var errRoutineReplay = errors.New("routine request already committed")

const routineReceiptPrefix = "bot-tasks/"

// HasReceipt checks whether a request from an older host can be replayed.
// Owner verifies the request fingerprint when it returns the recorded result.
func (r *Routines) HasReceipt(ctx context.Context, requestID string) (bool, error) {
	_, found, err := r.s.cfg.Home.ReadRecord(ctx, "receipts", routineReceiptPrefix+requestID)
	return found, err
}

func (request routineRequest) replay(ctx context.Context, home *store.Home) (any, bool, error) {
	if request.id == "" {
		return nil, false, nil
	}
	raw, found, err := home.ReadRecord(ctx, "receipts", request.id)
	if !found || err != nil {
		return nil, found, err
	}
	var receipt struct {
		Fingerprint string `json:"fingerprint"`
		Result      any    `json:"result"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, true, err
	}
	if receipt.Fingerprint != request.fingerprint {
		return nil, true, refuse("相同请求 ID 已用于其他操作。")
	}
	return receipt.Result, true, nil
}

func (request routineRequest) save(w *store.WriteTx, result any) error {
	if request.id == "" {
		return nil
	}
	// Another writer may have committed between the first lookup and this
	// transaction. Roll back this writer's effects and replay the winner.
	if _, found, err := w.Record("receipts", request.id); err != nil {
		return err
	} else if found {
		return errRoutineReplay
	}
	raw, err := json.Marshal(map[string]any{"id": request.id, "fingerprint": request.fingerprint, "result": result})
	if err != nil {
		return err
	}
	return w.PutRecord("receipts", request.id, raw)
}

// Owner serves the automation.routine.* actions. Mutations with a request id
// are idempotent (bot-task-workspace.js mutate).
func (r *Routines) Owner(ctx context.Context, req map[string]any) (any, error) {
	action := strings.TrimPrefix(str(req["action"]), "automation.routine.")
	if action == "list" || action == "history" {
		return r.apply(ctx, action, req, routineRequest{})
	}
	var out any
	err := r.s.serialize(ctx, func(ctx context.Context) error {
		var request routineRequest
		if id := str(req["requestId"]); id != "" {
			request = routineRequest{id: routineReceiptPrefix + id, fingerprint: digest(req)}
		}
		result, found, err := request.replay(ctx, r.s.cfg.Home)
		if found || err != nil {
			out = result
			return err
		}
		out, err = r.apply(ctx, action, req, request)
		if errors.Is(err, errRoutineReplay) {
			out, _, err = request.replay(ctx, r.s.cfg.Home)
		}
		return err
	})
	if err == nil && action != "history" {
		r.s.requestDrive()
	}
	return out, err
}

func (r *Routines) apply(ctx context.Context, action string, req map[string]any, request routineRequest) (any, error) {
	if action == "list" {
		rows, err := r.all(ctx)
		if err != nil {
			return nil, err
		}
		routines := []map[string]any{}
		for _, row := range rows {
			if str(row["teamId"]) == TeamID {
				routines = append(routines, publicRoutine(row))
			}
		}
		return map[string]any{"routines": routines, "workflows": r.Workflows(ctx)}, nil
	}
	now := r.s.now()
	if action == "create" {
		fields, err := r.settings(ctx, req, nil)
		if err != nil {
			return nil, err
		}
		next, err := r.future(obj(fields["schedule"]), now, now)
		if err != nil {
			return nil, err
		}
		row := routine{"id": r.s.cfg.NewID(), "createdAt": isoNow(r.s), "teamId": TeamID}
		for key, value := range fields {
			row[key] = value
		}
		for key, value := range map[string]any{"status": "active", "nextAt": next, "revision": 1, "anchor": now,
			"lastAt": nil, "lastError": nil, "history": []any{}} {
			row[key] = value
		}
		return r.saveMutation(ctx, row, false, request)
	}
	row, err := r.get(ctx, str(req["id"]))
	if err != nil {
		return nil, err
	}
	switch action {
	case "history":
		return map[string]any{"items": r.history(ctx, row)}, nil
	case "run":
		requestID := strings.TrimSpace(str(req["requestId"]))
		if requestID == "" || len(str(req["requestId"])) > 256 {
			return nil, refuse("手动执行需要有效的请求 ID。")
		}
		entry := map[string]any{"id": str(req["requestId"]), "trigger": "manual", "dueAt": now, "at": now}
		result, err := r.dispatch(ctx, row, entry, nil, request)
		if err != nil {
			return nil, err
		}
		// The answer is JSON, the same whether it was made now or replayed.
		var out map[string]any
		raw, _ := json.Marshal(result)
		_ = json.Unmarshal(raw, &out)
		return out, nil
	}
	if revision, ok := wholeNumber(req["revision"]); ok && req["revision"] != nil {
		if current, _ := wholeNumber(row["revision"]); current != revision {
			return nil, refuse("任务配置已变更，请刷新后重试。")
		}
	}
	patch := map[string]any{}
	switch action {
	case "update":
		fields, err := r.settings(ctx, req, row)
		if err != nil {
			return nil, err
		}
		for key, value := range fields {
			patch[key] = value
		}
		if !sameJSON(row["schedule"], fields["schedule"]) {
			next, err := r.future(obj(fields["schedule"]), now, now)
			if err != nil {
				return nil, err
			}
			patch["anchor"] = now
			if str(row["status"]) == "paused" {
				patch["nextAt"], patch["status"] = nil, "paused"
			} else {
				patch["nextAt"], patch["status"] = next, "active"
			}
		}
	case "pause":
		if str(row["status"]) != "active" {
			return nil, refuse("当前计划无法暂停。")
		}
		patch["status"], patch["nextAt"] = "paused", nil
	case "resume":
		if str(row["status"]) != "paused" {
			return nil, refuse("当前计划无法恢复。")
		}
		anchor, _ := wholeNumber(row["anchor"])
		next, err := r.future(obj(row["schedule"]), now, anchor)
		if err != nil {
			return nil, err
		}
		patch["status"], patch["nextAt"] = "active", next
	case "delete":
		return r.saveMutation(ctx, row, true, request)
	default:
		return nil, refuse("未知的自动化操作。")
	}
	revision, _ := wholeNumber(row["revision"])
	patch["revision"] = revision + 1
	for key, value := range patch {
		row[key] = value
	}
	return r.saveMutation(ctx, row, false, request)
}

func (r *Routines) saveMutation(ctx context.Context, row routine, deleted bool, request routineRequest) (any, error) {
	result := publicRoutine(row)
	if deleted {
		result["status"], result["nextAt"] = "deleted", nil
	}
	err := r.s.cfg.Home.Write(ctx, func(w *store.WriteTx) error {
		if err := request.save(w, result); err != nil {
			return err
		}
		if deleted {
			return w.DeleteRecord(routineCollection, str(row["id"]))
		}
		return putRoutine(w, row)
	})
	if err != nil {
		return nil, err
	}
	r.s.changed()
	return result, nil
}

// history reads a routine's occurrences with each run's state.
func (r *Routines) history(ctx context.Context, row routine) []any {
	items := []any{}
	for _, raw := range listOf(row["history"]) {
		entry := obj(raw)
		if entry == nil {
			continue
		}
		runID := str(entry["runId"])
		if runID == "" {
			items = append(items, entry)
			continue
		}
		view, err := r.s.cfg.Runs.Inspect(ctx, "", runID, false)
		if err != nil {
			items = append(items, entry)
			continue
		}
		out := map[string]any{}
		for key, value := range entry {
			out[key] = value
		}
		out["rootTaskId"], out["state"], out["reason"] = view["rootTaskId"], view["state"], view["reason"]
		if view["workflowId"] != nil {
			out["workflowId"], out["workflowRevision"] = view["workflowId"], view["workflowRevision"]
			nodes := []any{}
			for _, task := range listOf(view["tasks"]) {
				t := obj(task)
				if t["workflowNodeId"] == nil {
					continue
				}
				nodes = append(nodes, map[string]any{"nodeId": t["workflowNodeId"], "taskId": t["id"], "title": t["title"],
					"status": t["status"], "evidenceRevision": t["evidenceRevision"], "reviewedEvidenceRevision": t["reviewedEvidenceRevision"]})
			}
			out["nodes"] = nodes
		}
		items = append(items, out)
	}
	return items
}

// dispatch starts one occurrence's run and records it in the same transaction;
// patch also applies there (the next occurrence of a scheduled one).
func (r *Routines) dispatch(ctx context.Context, row routine, entry map[string]any, patch map[string]any, request routineRequest) (RunResult, error) {
	origin := RunOrigin("schedule", str(row["id"]), row["checkOnly"] == true)
	snapshot := obj(row["workflowSnapshot"])
	revision, _ := wholeNumber(snapshot["revision"])
	receipt := func(w *store.WriteTx, runID string) error {
		if err := request.save(w, RunResult{RunID: runID, TeamID: TeamID, WorkflowID: str(snapshot["id"]), WorkflowRevision: int(revision)}); err != nil {
			return err
		}
		recorded := map[string]any{}
		for key, value := range entry {
			recorded[key] = value
		}
		recorded["runId"] = runID
		return putRoutine(w, withOccurrence(row, recorded, patch))
	}
	var result RunResult
	var err error
	if str(row["target"]) == "workflow" {
		result, err = r.s.cfg.Runs.StartWorkflow(ctx, WorkflowStart{Snapshot: snapshot,
			PrincipalID: str(row["id"]), Origin: origin, Receipt: receipt})
		if err == nil {
			result.WorkflowID, result.WorkflowRevision = str(snapshot["id"]), int(revision)
		}
	} else {
		result, err = r.s.cfg.Runs.Assign(ctx, Assignment{PrincipalID: str(row["id"]), OwnerID: str(row["ownerId"]),
			Title: str(row["title"]), Criteria: str(row["criteria"]), Origin: origin, Receipt: receipt})
	}
	if err == nil {
		r.s.changed()
	}
	return result, err
}

// withOccurrence records one occurrence at the head of the history (50 kept).
func withOccurrence(row routine, entry, patch map[string]any) routine {
	out := routine{}
	for key, value := range row {
		out[key] = value
	}
	for key, value := range patch {
		out[key] = value
	}
	if snapshot := obj(row["workflowSnapshot"]); snapshot != nil {
		entry["workflowId"], entry["workflowRevision"] = snapshot["id"], snapshot["revision"]
	}
	history := append([]any{entry}, listOf(row["history"])...)
	if len(history) > maxRoutineHistory {
		history = history[:maxRoutineHistory]
	}
	out["history"] = history
	out["lastAt"] = entry["at"]
	out["lastError"] = entry["reason"]
	return out
}

// due runs every routine whose time came, once: after downtime it jumps to the
// next original slot instead of replaying each missed one.
func (r *Routines) due(ctx context.Context) (int64, bool) {
	rows, err := r.all(ctx)
	if err != nil {
		r.s.warn("Godbot 自动化调度稍后重试：%s", err)
		return r.s.now() + 30_000, true
	}
	now := r.s.now()
	next, found := int64(0), false
	for _, row := range rows {
		if str(row["status"]) != "active" || row["nextAt"] == nil {
			continue
		}
		dueAt, _ := wholeNumber(row["nextAt"])
		if dueAt > now {
			if !found || dueAt < next {
				next, found = dueAt, true
			}
			continue
		}
		if r.s.stopping() {
			return 0, false
		}
		anchor, _ := wholeNumber(row["anchor"])
		patch := map[string]any{}
		if at, ok := NextRoutineTime(obj(row["schedule"]), now, anchor); ok {
			patch["nextAt"] = at
			if !found || at < next {
				next, found = at, true
			}
		} else {
			revision, _ := wholeNumber(row["revision"])
			patch["nextAt"], patch["status"], patch["revision"] = nil, "finished", revision+1
		}
		entry := map[string]any{"id": "scheduled/" + jsNumber(dueAt), "trigger": "scheduled", "dueAt": dueAt, "at": now}
		if _, err := r.dispatch(ctx, row, entry, patch, routineRequest{}); err != nil {
			entry["state"], entry["reason"] = "failed", err.Error()
			saved := withOccurrence(row, entry, patch)
			if werr := r.s.cfg.Home.Write(ctx, func(w *store.WriteTx) error { return putRoutine(w, saved) }); werr != nil {
				r.s.warn("Godbot 自动化调度稍后重试：%s", werr)
				return r.s.now() + 30_000, true
			}
			r.s.changed()
		}
	}
	return next, found
}

// --- JSON helpers -----------------------------------------------------------------

func str(v any) string {
	s, _ := v.(string)
	return s
}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func listOf(v any) []any {
	switch list := v.(type) {
	case []any:
		return list
	case []map[string]any:
		out := make([]any, len(list))
		for i, item := range list {
			out[i] = item
		}
		return out
	case []int64:
		out := make([]any, len(list))
		for i, item := range list {
			out[i] = item
		}
		return out
	}
	return nil
}

// wholeNumber reads a JSON integer (float64, json.Number or an int type).
func wholeNumber(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n != float64(int64(n)) {
			return 0, false
		}
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

func jsNumber(n int64) string {
	data, _ := json.Marshal(n)
	return string(data)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func isoNow(s *Scheduler) string { return FormatInstant(s.now()) }

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// digest is a request's sha256 over JSON with sorted keys (bot-task-workspace.js digest).
func digest(req map[string]any) string {
	sum := sha256.Sum256([]byte(canonicalJSON(req)))
	return hex.EncodeToString(sum[:])
}

func canonicalJSON(v any) string {
	switch value := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			parts = append(parts, jsString(key)+":"+canonicalJSON(value[key]))
		}
		return "{" + strings.Join(parts, ",") + "}"
	case []any:
		parts := make([]string, 0, len(value))
		for _, item := range value {
			parts = append(parts, canonicalJSON(item))
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	return jsJSON(v)
}

func fmtSscanClock(text string, h, m *int) (int, error) {
	if !hourMinute.MatchString(text) {
		return 0, errors.New("not HH:mm")
	}
	*h = int(text[0]-'0')*10 + int(text[1]-'0')
	*m = int(text[3]-'0')*10 + int(text[4]-'0')
	return 2, nil
}
