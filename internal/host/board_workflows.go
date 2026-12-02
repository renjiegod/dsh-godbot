package host

import (
	"context"
	"slices"
	"strings"
)

// Workflows (src/host/workflows.js, src/team/workflow-graph.js): a graph of task
// nodes with parallel branches, all/any joins and conditional edges, saved per
// revision, and runs that snapshot the definition and create every task at once.
// RunWorkflow is the entry point the scheduler (P4.4) calls for a scheduled run.

type compiledWorkflow struct {
	name     string
	nodes    []object
	edges    []object
	incoming map[string][]object
	order    []string
}

func compileWorkflow(input object, owners map[string]bool) compiledWorkflow {
	nodesIn, ok := input["nodes"].([]any)
	if !ok || len(nodesIn) == 0 {
		throwRefused("A workflow needs at least one node")
	}
	edgesIn, ok := input["edges"].([]any)
	if !ok {
		throwRefused("Workflow edges must be an array")
	}
	incoming := map[string][]object{}
	outgoing := map[string][]string{}
	var nodes []object
	for _, raw := range nodesIn {
		node := obj(raw)
		id := requiredText(node["id"], "Node ID")
		if _, dup := incoming[id]; dup {
			throwRefused("Duplicate workflow node ID")
		}
		incoming[id], outgoing[id] = []object{}, []string{}
		if !owners[str(node["ownerId"])] {
			throwRefused("Workflow node owner does not belong to this team")
		}
		join := "all"
		if value, ok := node["join"]; ok && value != nil {
			join = str(value)
			if join != "all" && join != "any" {
				throwRefused("Workflow join must be all or any")
			}
		}
		nodes = append(nodes, object{"id": id, "ownerId": node["ownerId"], "title": requiredText(node["title"], "Node title"),
			"criteria": requiredText(node["criteria"], "Acceptance criteria"), "join": join})
	}
	var edges []object
	for _, raw := range edgesIn {
		edge := obj(raw)
		from, to := str(edge["from"]), str(edge["to"])
		if edge == nil || incoming[to] == nil || outgoing[from] == nil {
			throwRefused("Workflow edge references an unknown node")
		}
		if from == to {
			throwRefused("A workflow node cannot depend on itself")
		}
		if slices.ContainsFunc(incoming[to], func(other object) bool { return str(other["from"]) == from }) {
			throwRefused("Duplicate workflow edge")
		}
		when := str(edge["when"])
		if !slices.Contains([]string{"accepted", "contains", "not-contains"}, when) {
			throwRefused("Unknown workflow edge condition")
		}
		value, isText := edge["value"].(string)
		if when != "accepted" && (!isText || strings.TrimSpace(value) == "") {
			throwRefused("A text condition needs a value")
		}
		condition := object{"from": from, "to": to, "when": when}
		if when != "accepted" {
			condition["value"] = value
		}
		incoming[to] = append(incoming[to], condition)
		outgoing[from] = append(outgoing[from], to)
		edges = append(edges, condition)
	}
	remaining := map[string]int{}
	var order []string
	for _, node := range nodes {
		id := str(node["id"])
		remaining[id] = len(incoming[id])
		if remaining[id] == 0 {
			order = append(order, id)
		}
	}
	for i := 0; i < len(order); i++ {
		for _, next := range outgoing[order[i]] {
			remaining[next]--
			if remaining[next] == 0 {
				order = append(order, next)
			}
		}
	}
	if len(order) != len(nodes) {
		throwRefused("Workflow dependencies contain a cycle")
	}
	if edges == nil {
		edges = []object{}
	}
	return compiledWorkflow{name: requiredText(input["name"], "Workflow name"), nodes: nodes, edges: edges, incoming: incoming, order: order}
}

func (env *boardEnv) owners() map[string]bool {
	out := map[string]bool{}
	for _, bot := range env.visibleBots {
		out[str(bot["id"])] = true
	}
	return out
}

func objectsList(list []object) []any {
	out := make([]any, len(list))
	for i, v := range list {
		out[i] = v
	}
	return out
}

// saveWorkflow is workflow.save.
func (b *board) saveWorkflow(t *btx, env *boardEnv, req object) object {
	var prior object
	if req["id"] != nil {
		prior = t.require("workflows", str(req["id"]))
	}
	if prior != nil && str(prior["teamId"]) != botWorkspaceID {
		throwRefused("Workflow does not belong to this team")
	}
	if prior != nil && !sameNumber(req["expectedRevision"], prior["revision"]) {
		throwRefused("Workflow revision changed. Reopen it before saving.")
	}
	graph := compileWorkflow(req, env.owners())
	row := object{}
	for key, value := range prior {
		row[key] = value
	}
	if prior == nil {
		row = b.record(object{})
	}
	row["name"], row["nodes"], row["edges"] = graph.name, objectsList(graph.nodes), objectsList(graph.edges)
	row["teamId"] = botWorkspaceID
	row["revision"] = num(prior["revision"]) + 1
	row["updatedAt"] = b.now()
	return t.put("workflows", row)
}

// startWorkflow is workflow.run from the owner.
func (b *board) startWorkflow(t *btx, env *boardEnv, req object) object {
	requiredText(req["requestId"], "Run request ID")
	workflow := t.require("workflows", str(req["id"]))
	if str(workflow["teamId"]) != botWorkspaceID {
		throwRefused("Workflow does not belong to this team")
	}
	if !sameNumber(req["expectedRevision"], workflow["revision"]) {
		throwRefused("Workflow revision changed. Reload before running it.")
	}
	return b.startWorkflowSnapshot(t, env, workflow, "owner", object{"kind": "workflow", "actor": "owner", "triggerId": workflow["id"], "unattended": false}, nil)
}

// startWorkflowSnapshot stores the run, its definition and every task in one
// transaction; the root tasks are assigned at once.
func (b *board) startWorkflowSnapshot(t *btx, env *boardEnv, workflow object, principal string, initiator object, event any) object {
	graph := compileWorkflow(workflow, env.owners())
	run := t.put("workflowRuns", b.record(object{"workflowId": workflow["id"], "workflowRevision": workflow["revision"],
		"name": workflow["name"], "teamId": botWorkspaceID,
		"definition": object{"nodes": objectsList(graph.nodes), "edges": objectsList(graph.edges)}}))
	runID := str(run["id"])
	byID := map[string]object{}
	for _, node := range graph.nodes {
		byID[str(node["id"])] = node
	}
	taskIDs := map[string]string{}
	for _, id := range graph.order {
		node := byID[id]
		inputs := []any{}
		depends := []any{}
		for _, edge := range graph.incoming[id] {
			input := object{"taskId": taskIDs[str(edge["from"])], "when": edge["when"]}
			if value, ok := edge["value"]; ok {
				input["value"] = value
			}
			inputs = append(inputs, input)
			depends = append(depends, taskIDs[str(edge["from"])])
		}
		workflowFields := object{"workflowNodeId": id, "workflowJoin": node["join"], "workflowInputs": inputs}
		if event != nil {
			workflowFields["externalEvent"] = event
		}
		task := b.tasks.assign(t, env, object{"teamId": botWorkspaceID, "ownerId": node["ownerId"], "title": node["title"],
			"criteria": node["criteria"], "dependsOn": depends}, runID, workflowFields)
		taskIDs[id] = str(task["id"])
	}
	var roots []any
	for _, id := range graph.order {
		if len(graph.incoming[id]) == 0 {
			roots = append(roots, taskIDs[id])
		}
	}
	t.put("automationRuns", b.record(object{"id": runID, "teamId": botWorkspaceID, "principalId": principal, "initiator": initiator,
		"rootTaskId": roots[0], "rootTaskIds": roots, "workflowId": run["workflowId"], "workflowRevision": run["workflowRevision"]}))
	return b.viewRun(t, env, run)
}

// viewRun is a run with each node's task and the run's state.
func (b *board) viewRun(t *btx, env *boardEnv, run object) object {
	tasks := t.forRun("tasks", str(run["id"]))
	byNode := map[string]object{}
	for _, task := range tasks {
		byNode[str(task["workflowNodeId"])] = task
	}
	nodes := []any{}
	for _, node := range objects(obj(run["definition"])["nodes"]) {
		task := byNode[str(node["id"])]
		nodes = append(nodes, object{"nodeId": node["id"], "taskId": task["id"], "title": task["title"], "ownerId": task["ownerId"],
			"status": task["status"], "evidence": task["evidence"], "evidenceRevision": task["evidenceRevision"], "attempt": task["attempt"]})
	}
	state, reason, pending := b.nativeRunState(t, env, run, tasks)
	status := state
	switch state {
	case "needs_input":
		status = "needs-review"
	case "failed":
		status = "blocked"
	}
	out := object{}
	for key, value := range run {
		out[key] = value
	}
	out["status"], out["reason"], out["pending"], out["nodes"] = status, reason, pending, nodes
	return out
}

// nativeRunState is native-run-state.js for the Bot workspace (no native turns or
// commands of its own: deliveries stand for them).
func (b *board) nativeRunState(t *btx, env *boardEnv, run object, tasks []object) (string, string, []any) {
	pending := []any{}
	outstanding := 0
	for _, task := range tasks {
		delivery := t.get("botTaskDeliveries", str(task["assignmentId"]))
		for _, p := range pendingFor(env, delivery) {
			pending = append(pending, object{"id": p["id"], "turnId": p["turnId"], "type": p["type"]})
		}
		if s := str(delivery["state"]); s == "queued" || ownedStates[s] {
			outstanding++
		}
	}
	anyStatus := func(statuses ...string) bool {
		return slices.ContainsFunc(tasks, func(task object) bool { return slices.Contains(statuses, str(task["status"])) })
	}
	switch {
	case slices.ContainsFunc(tasks, func(task object) bool { return str(obj(task["failure"])["kind"]) == "unknown" }):
		return "unknown", "Native completion needs reconciliation", pending
	case anyStatus("failed", "blocked"):
		return "failed", "A required task failed or was blocked", pending
	case len(pending) > 0 || anyStatus("reported", "awaiting-report"):
		reason := "A task needs evidence or owner review"
		if len(pending) > 0 {
			reason = "An interaction needs a response"
		}
		return "needs_input", reason, pending
	case len(tasks) > 0 && outstanding == 0 && !slices.ContainsFunc(tasks, func(task object) bool {
		s := str(task["status"])
		return !(s == "completed" || (str(run["workflowId"]) != "" && str(task["workflowNodeId"]) != "" && s == "skipped"))
	}):
		return "completed", "All required tasks were accepted", pending
	}
	return "running", "Work in progress", pending
}

// listWorkflows is workflow.list.
func (b *board) listWorkflows() (object, error) {
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	out := object{}
	err := b.transact(func(t *btx) {
		workflows := []any{}
		all := t.all("workflows")
		for i := len(all) - 1; i >= 0; i-- {
			if str(all[i]["teamId"]) == botWorkspaceID {
				workflows = append(workflows, all[i])
			}
		}
		runs := []any{}
		list := t.all("workflowRuns")
		for i := len(list) - 1; i >= 0; i-- {
			if str(list[i]["teamId"]) == botWorkspaceID {
				runs = append(runs, b.viewRun(t, env, list[i]))
			}
		}
		out["workflows"], out["runs"] = workflows, runs
	})
	return out, err
}

// RunWorkflow starts a saved workflow at the revision a schedule pinned (the
// scheduler's entry point, workflows.js pinWorkflow and startWorkflowSnapshot):
// the run, its tasks and its first assignments are stored in one transaction.
func (r *Runtime) RunWorkflow(ctx context.Context, workflowID string, revision int64, initiator map[string]any, event any) (map[string]any, error) {
	b := r.board
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	var view object
	err := b.transact(func(t *btx) {
		workflow := t.get("workflows", workflowID)
		if workflow == nil || str(workflow["teamId"]) != botWorkspaceID {
			throwRefused("所选工作流不属于当前团队。")
		}
		if num(workflow["revision"]) != revision {
			throwRefused("工作流版本已更新，请重新选择固定版本。")
		}
		if initiator == nil {
			initiator = object{"kind": "workflow", "actor": "owner", "triggerId": workflowID, "unattended": false}
		}
		view = b.startWorkflowSnapshot(t, env, workflow, "owner", initiator, event)
	})
	if err != nil {
		return nil, err
	}
	b.schedule()
	return view, nil
}
