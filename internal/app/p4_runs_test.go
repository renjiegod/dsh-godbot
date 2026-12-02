package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// automationClient calls the automation API with a grant, the way the godbot
// command does.
type automationClient struct {
	t     *testing.T
	url   string
	token string
}

func (h *g2Host) automationGrant(scopes ...string) automationClient {
	h.t.Helper()
	return h.targetGrant("", scopes...)
}

func (h *g2Host) targetGrant(targetID string, scopes ...string) automationClient {
	h.t.Helper()
	var grant struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	request := map[string]any{"action": "automation.grant", "teamId": "godbot-workspace", "label": "CI", "scopes": scopes}
	if targetID != "" {
		request["targetId"] = targetID
	}
	if r := h.rpc("dispatch", map[string]any{"request": request}, &grant); !r.OK || grant.URL == "" || grant.Token == "" {
		h.t.Fatalf("automation.grant: %+v %+v", r, grant)
	}
	return automationClient{t: h.t, url: grant.URL, token: grant.Token}
}

func (c automationClient) do(method, path string, body any) (int, map[string]any) {
	c.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, c.url+path, reader)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp.StatusCode, out
}

type inspectedRun struct {
	RunID      string `json:"runId"`
	RootTaskID string `json:"rootTaskId"`
	WorkflowID string `json:"workflowId"`
	State      string `json:"state"`
	Tasks      []struct {
		ID               string  `json:"id"`
		WorkflowNodeID   string  `json:"workflowNodeId"`
		OwnerID          string  `json:"ownerId"`
		Status           string  `json:"status"`
		Revision         float64 `json:"revision"`
		EvidenceRevision float64 `json:"evidenceRevision"`
		Attempt          float64 `json:"attempt"`
	} `json:"tasks"`
	Reports []struct {
		Kind     string  `json:"kind"`
		Revision float64 `json:"revision"`
		Decision string  `json:"decision"`
		Evidence string  `json:"evidence"`
	} `json:"reports"`
	ExportedAt string `json:"exportedAt"`
}

func (c automationClient) inspect(path string) (int, inspectedRun) {
	c.t.Helper()
	status, raw := c.do(http.MethodGet, path, nil)
	var out inspectedRun
	data, _ := json.Marshal(raw)
	_ = json.Unmarshal(data, &out)
	return status, out
}

func lastInputHas(call fakemessages.Call, text string) bool {
	return strings.Contains(call.LastUserInput(), text)
}

// TestP4RunsOnTheWorkBoard is the automation API on the writable host's work
// board (automation-runs.js): a CI run assigns the lead a task in its private
// chat, the request ID makes one run (a different input under it is refused),
// inspect shows the report waiting for review, the owner's review completes the
// run, and export carries the report and the review.
func TestP4RunsOnTheWorkBoard(t *testing.T) {
	h := newG2Host(t)
	h.start()
	marker := uniqueID("P4-run")
	h.model.Respond(func(ctx context.Context, call fakemessages.Call) any {
		if lastInputHas(call, marker) {
			return "Evidence for " + marker
		}
		return fakemessages.DefaultReply
	})
	ci := h.automationGrant("run", "inspect", "export")
	request := map[string]any{"requestId": "req-1", "title": "Check " + marker, "criteria": "Return the evidence"}
	status, first := ci.do(http.MethodPost, "/runs", request)
	runID, _ := first["runId"].(string)
	if status != http.StatusAccepted || runID == "" || first["teamId"] != "godbot-workspace" {
		t.Fatalf("POST /runs: %d %v", status, first)
	}
	if status, again := ci.do(http.MethodPost, "/runs", request); status != http.StatusAccepted || again["runId"] != runID {
		t.Fatalf("the same request again: %d %v", status, again)
	}
	changed := map[string]any{"requestId": "req-1", "title": "Something else", "criteria": "Return the evidence"}
	if status, refused := ci.do(http.MethodPost, "/runs", changed); status != http.StatusConflict {
		t.Fatalf("another input under the request ID: %d %v", status, refused)
	}

	var reported inspectedRun
	until(t, "the run waits for review", func() bool {
		status, view := ci.inspect("/runs/" + runID)
		reported = view
		return status == http.StatusOK && view.State == "needs_input" && len(view.Tasks) == 1 && view.Tasks[0].Status == "reported"
	})
	task := reported.Tasks[0]
	if reported.RootTaskID != task.ID || task.OwnerID != lead.id || task.EvidenceRevision != 1 || task.Attempt != 1 {
		t.Fatalf("inspect: %+v", reported)
	}
	// The assignment went to the lead's private chat as a CI request.
	var origin string
	for _, event := range ofType(h.events(h.part(lead.id)), session.TypeUserMessage) {
		if strings.Contains(string(event.Data), marker) {
			origin = string(event.Data)
		}
	}
	if !strings.Contains(origin, `"godbotInitiator":{`) || !strings.Contains(origin, `"kind":"ci"`) {
		t.Fatalf("the assignment's origin: %s", origin)
	}

	review := map[string]any{"action": "task.review", "teamId": "godbot-workspace", "taskId": task.ID, "approve": true,
		"evidence": "Accepted", "expectedRevision": task.Revision, "expectedEvidenceRevision": 1}
	if r := h.rpc("dispatch", map[string]any{"request": review}, nil); !r.OK {
		t.Fatalf("task.review: %+v", r)
	}
	status, exported := ci.inspect("/runs/" + runID + "/export")
	if status != http.StatusOK || exported.State != "completed" || exported.ExportedAt == "" || len(exported.Reports) != 2 {
		t.Fatalf("export: %d %+v", status, exported)
	}
	if r := exported.Reports[0]; r.Kind != "report" || r.Revision != 1 || r.Evidence != "Evidence for "+marker {
		t.Fatalf("the report: %+v", r)
	}
	if r := exported.Reports[1]; r.Kind != "ack" || r.Decision != "accepted" || r.Evidence != "Accepted" {
		t.Fatalf("the review: %+v", r)
	}
	if status, _ := ci.do(http.MethodGet, "/runs/00000000-0000-4000-8000-000000000000", nil); status != http.StatusNotFound {
		t.Fatalf("an unknown run: %d", status)
	}
}

// TestP4RunsWorkflowsAndRoutines starts a saved workflow revision through the
// automation API and a check-only routine's run now: the workflow run's tasks
// carry their nodes, a stale revision is refused, and the routine's history
// reads the run it started, whose turn is a read-only schedule turn.
func TestP4RunsWorkflowsAndRoutines(t *testing.T) {
	h := newG2Host(t)
	h.start()
	marker := uniqueID("P4-flow")
	h.model.Respond(func(ctx context.Context, call fakemessages.Call) any {
		if lastInputHas(call, marker) {
			return "Done " + marker
		}
		return fakemessages.DefaultReply
	})
	ci := h.automationGrant("run", "inspect")
	var flow struct {
		ID       string  `json:"id"`
		Revision float64 `json:"revision"`
	}
	save := map[string]any{"action": "workflow.save", "teamId": "godbot-workspace", "name": "Flow " + marker,
		"nodes": []any{map[string]any{"id": "first", "title": "First " + marker, "ownerId": lead.id, "criteria": "Say done"}},
		"edges": []any{}}
	if r := h.rpc("dispatch", map[string]any{"request": save}, &flow); !r.OK || flow.ID == "" {
		t.Fatalf("workflow.save: %+v", r)
	}
	status, started := ci.do(http.MethodPost, "/runs", map[string]any{"requestId": "flow-1", "workflowId": flow.ID, "revision": flow.Revision})
	runID, _ := started["runId"].(string)
	if status != http.StatusAccepted || runID == "" || started["workflowId"] != flow.ID || started["workflowRevision"] != flow.Revision {
		t.Fatalf("POST /runs workflow: %d %v", status, started)
	}
	until(t, "the workflow's task reports", func() bool {
		status, view := ci.inspect("/runs/" + runID)
		return status == http.StatusOK && view.WorkflowID == flow.ID && len(view.Tasks) == 1 &&
			view.Tasks[0].WorkflowNodeID == "first" && view.Tasks[0].Status == "reported" && view.State == "needs_input"
	})
	if status, stale := ci.do(http.MethodPost, "/runs", map[string]any{"requestId": "flow-2", "workflowId": flow.ID, "revision": flow.Revision + 1}); status != http.StatusConflict {
		t.Fatalf("a stale revision: %d %v", status, stale)
	}

	var routine struct {
		ID string `json:"id"`
	}
	create := map[string]any{"action": "automation.routine.create", "teamId": "godbot-workspace", "title": "Routine " + marker,
		"criteria": "Report what you checked", "ownerId": lead.id, "checkOnly": true,
		"schedule": map[string]any{"kind": "interval", "minutes": 600}}
	if r := h.rpc("dispatch", map[string]any{"request": create}, &routine); !r.OK || routine.ID == "" {
		t.Fatalf("automation.routine.create: %+v", r)
	}
	run := map[string]any{"action": "automation.routine.run", "teamId": "godbot-workspace", "id": routine.ID, "requestId": "now-1"}
	var ran struct {
		RunID string `json:"runId"`
	}
	if r := h.rpc("dispatch", map[string]any{"request": run}, &ran); !r.OK || ran.RunID == "" {
		t.Fatalf("automation.routine.run: %+v %+v", r, ran)
	}
	var history struct {
		Items []struct {
			Trigger    string `json:"trigger"`
			RunID      string `json:"runId"`
			RootTaskID string `json:"rootTaskId"`
			State      string `json:"state"`
		} `json:"items"`
	}
	until(t, "the routine's run reports", func() bool {
		r := h.rpc("dispatch", map[string]any{"request": map[string]any{"action": "automation.routine.history", "teamId": "godbot-workspace", "id": routine.ID}}, &history)
		return r.OK && len(history.Items) == 1 && history.Items[0].State == "needs_input"
	})
	if item := history.Items[0]; item.Trigger != "manual" || item.RunID != ran.RunID || item.RootTaskID == "" {
		t.Fatalf("history: %+v", history.Items)
	}
	var origin string
	for _, event := range ofType(h.events(h.part(lead.id)), session.TypeUserMessage) {
		if strings.Contains(string(event.Data), "Routine "+marker) {
			origin = string(event.Data)
		}
	}
	if !strings.Contains(origin, `"triggerId":"`+routine.ID+`"`) || !strings.Contains(origin, `"readOnly":true`) ||
		!strings.Contains(origin, `"kind":"schedule"`) {
		t.Fatalf("the routine task's origin: %s", origin)
	}
}

// TestFullTeamRunBoardActions covers the run card's exact-turn stop and retry and
// prevents an owner action from applying a superseded child evidence revision.
func TestFullTeamRunBoardActions(t *testing.T) {
	h := newG2Host(t)
	h.start()
	title := uniqueID("Full-team board")
	const criteria = "Return a receipt from the next attempt"
	var used atomic.Int32
	h.model.Respond(func(ctx context.Context, call fakemessages.Call) any {
		if !lastInputHas(call, title) {
			return fakemessages.DefaultReply
		}
		if used.Add(1) == 1 {
			<-ctx.Done()
			return nil
		}
		return "Evidence for " + title
	})

	ci := h.targetGrant("bot/"+lead.id, "run", "inspect")
	status, submitted := ci.do(http.MethodPost, "/runs", map[string]any{"requestId": "board-stop", "title": title, "criteria": criteria})
	runID, _ := submitted["runId"].(string)
	if status != http.StatusAccepted || runID == "" {
		t.Fatalf("submit full-team run: %d %+v", status, submitted)
	}

	type child struct {
		ID               string  `json:"id"`
		Status           string  `json:"status"`
		Evidence         string  `json:"evidence"`
		EvidenceRevision float64 `json:"evidenceRevision"`
	}
	type card struct {
		ID       string   `json:"id"`
		Version  string   `json:"version"`
		Phase    string   `json:"phase"`
		Criteria string   `json:"criteria"`
		Actions  []string `json:"actions"`
		Children []child  `json:"children"`
	}
	type boardRun struct {
		ID       string  `json:"id"`
		Session  string  `json:"sessionId"`
		Turn     float64 `json:"turnId"`
		CanStop  bool    `json:"canStop"`
		CanRetry bool    `json:"canRetry"`
	}
	var item card
	until(t, "the full-team work board card", func() bool {
		var view struct {
			Columns []struct {
				Items []card `json:"items"`
			} `json:"columns"`
		}
		h.call("board-view", map[string]any{"search": title}, &view)
		for _, column := range view.Columns {
			for _, match := range column.Items {
				if match.ID != "" {
					item = match
					return true
				}
			}
		}
		return false
	})
	var running boardRun
	until(t, "the running full-team turn can stop", func() bool {
		var view struct {
			Runs []boardRun `json:"runs"`
		}
		h.call("board-runs", map[string]any{"id": item.ID}, &view)
		for _, run := range view.Runs {
			if run.CanStop {
				running = run
				return true
			}
		}
		return false
	})
	if running.Session != h.part(lead.id) {
		t.Fatalf("wrong execution session: %+v", running)
	}
	act := func(op, requestID string, fields map[string]any) reply {
		h.call("board-item", map[string]any{"id": item.ID}, &item)
		fields["id"], fields["version"], fields["op"], fields["requestId"] = item.ID, item.Version, op, requestID
		return h.try("board-action", fields)
	}
	if wrong := act("run-stop", "wrong-turn", map[string]any{"runId": running.ID, "turnId": running.Turn + 1}); wrong.OK {
		t.Fatal("a stale turn number stopped the CI run")
	}
	if stopped := act("run-stop", "stop-current", map[string]any{"runId": running.ID, "turnId": running.Turn}); !stopped.OK {
		t.Fatalf("stop the current CI turn: %+v", stopped.Error)
	}
	until(t, "the stopped run can retry", func() bool {
		var view struct {
			Runs []boardRun `json:"runs"`
		}
		h.call("board-runs", map[string]any{"id": item.ID}, &view)
		return slices.ContainsFunc(view.Runs, func(run boardRun) bool { return run.ID == running.ID && run.CanRetry })
	})
	if retried := act("run-retry", "retry-current", map[string]any{"runId": running.ID}); !retried.OK {
		t.Fatalf("retry the stopped root: %+v", retried.Error)
	}
	until(t, "the same card receives the retried evidence", func() bool {
		h.call("board-item", map[string]any{"id": item.ID}, &item)
		return item.Phase == "review" && len(item.Children) == 1 && item.Children[0].Status == "reported"
	})
	if item.Criteria != criteria || item.Children[0].Evidence != "Evidence for "+title || !slices.Contains(item.Actions, "approve") {
		t.Fatalf("missing criteria, evidence or review action: %+v", item)
	}

	report := item.Children[0]
	if old := act("approve", "stale-approval", map[string]any{"childId": report.ID, "evidenceRevision": report.EvidenceRevision - 1, "text": "Stale evidence"}); old.OK || old.Error == nil || old.Error.Code != "bot/refused" {
		t.Fatalf("a stale evidence revision must be refused: %+v", old)
	}
	if accepted := act("approve", "accept-current", map[string]any{"childId": report.ID, "evidenceRevision": report.EvidenceRevision, "text": "Accepted the current evidence"}); !accepted.OK {
		t.Fatalf("accept the current report: %+v", accepted.Error)
	}
	status, result := ci.inspect("/runs/" + runID)
	if status != http.StatusOK || result.State != "completed" || len(result.Tasks) != 1 || result.Tasks[0].Attempt != 2 {
		t.Fatalf("retry should complete the same run on attempt 2: %d %+v", status, result)
	}
}
