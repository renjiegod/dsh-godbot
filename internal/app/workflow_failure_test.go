package app

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

func TestWorkflowModelFailureDoesNotBecomeEvidence(t *testing.T) {
	h := newG2Host(t)
	const decide = "E17 failure fixture decision"
	const evidence = `APPROVED after the owner retried. The earlier "could not answer your message" notice was resolved.`
	var healthy atomic.Bool
	h.model.Respond(func(_ context.Context, call fakemessages.Call) any {
		if lastInputHas(call, decide) {
			if !healthy.Load() {
				return fakemessages.Failure{Status: http.StatusBadRequest, Message: "synthetic model failure"}
			}
			return evidence
		}
		return "Fixture dependent delivered its result."
	})
	h.start()
	dispatch := func(request map[string]any, out any) reply {
		t.Helper()
		request["teamId"] = "godbot-workspace"
		return h.rpc("dispatch", map[string]any{"request": request}, out)
	}
	var flow struct {
		ID       string
		Revision float64
	}
	if r := dispatch(map[string]any{"action": "workflow.save", "name": "E17 failure fixture",
		"nodes": []any{
			map[string]any{"id": "decide", "title": decide, "ownerId": lead.id, "criteria": "Provide decision evidence."},
			map[string]any{"id": "then", "title": "E17 dependent fixture", "ownerId": lead.id, "criteria": "Provide downstream evidence."},
		},
		"edges": []any{map[string]any{"from": "decide", "to": "then", "when": "contains", "value": "APPROVED"}},
	}, &flow); !r.OK || flow.ID == "" {
		t.Fatalf("workflow.save: %+v", r.Error)
	}
	ci := h.automationGrant("run", "inspect", "export")
	status, submitted := ci.do(http.MethodPost, "/runs", map[string]any{
		"workflowId": flow.ID, "revision": flow.Revision, "requestId": "e17-model-failure",
	})
	runID, _ := submitted["runId"].(string)
	if status != http.StatusAccepted || runID == "" {
		t.Fatalf("workflow submit: %d %+v", status, submitted)
	}
	var failed inspectedRun
	until(t, "the decision receives a terminal outcome", func() bool {
		var status int
		status, failed = ci.inspect("/runs/" + runID)
		return status == http.StatusOK && len(failed.Tasks) == 2 &&
			(failed.Tasks[0].Status == "failed" || failed.Tasks[0].Status == "reported")
	})
	root := failed.Tasks[0]
	if root.WorkflowNodeID != "decide" || root.Status != "failed" || root.Attempt != 1 ||
		root.EvidenceRevision != 0 || failed.Tasks[1].Status != "blocked" {
		t.Fatalf("model failure was not isolated from task evidence and dependents: %+v", failed)
	}
	if status, exported := ci.inspect("/runs/" + runID + "/export"); status != http.StatusOK {
		t.Fatalf("export of the failed workflow: %d", status)
	} else {
		failed.Reports = exported.Reports
	}
	for _, report := range failed.Reports {
		if report.Kind == "report" {
			t.Fatalf("a failed decision emitted a report: %+v", report)
		}
	}
	healthy.Store(true)
	if r := dispatch(map[string]any{"action": "task.retry", "taskId": root.ID, "expectedRevision": root.Revision,
		"requestId": "e17-model-retry"}, nil); !r.OK {
		t.Fatalf("retry the failed assignment: %+v", r.Error)
	}
	var retried inspectedRun
	until(t, "the retried decision reports actual evidence", func() bool {
		var status int
		status, retried = ci.inspect("/runs/" + runID)
		return status == http.StatusOK && len(retried.Tasks) == 2 && retried.Tasks[0].Status == "reported"
	})
	actual := retried.Tasks[0]
	if actual.ID != root.ID || actual.EvidenceRevision != 1 || actual.Attempt != 2 {
		t.Fatalf("wrong retry identity or revision: %+v", actual)
	}
	status, exported := ci.inspect("/runs/" + runID + "/export")
	if status != http.StatusOK {
		t.Fatalf("export of the retried workflow: %d", status)
	}
	reportCount := 0
	for _, report := range exported.Reports {
		if report.Kind == "report" {
			if report.Evidence != evidence || report.Revision != 1 {
				t.Fatalf("unexpected workflow evidence after retry: %+v", report)
			}
			reportCount++
		}
	}
	if reportCount != 1 {
		t.Fatalf("expected exactly one model evidence report after retry: %+v", exported.Reports)
	}
	if r := dispatch(map[string]any{"action": "task.review", "taskId": actual.ID, "expectedRevision": actual.Revision,
		"expectedEvidenceRevision": 1, "approve": true, "requestId": "e17-model-review"}, nil); !r.OK {
		t.Fatalf("approve the recovered decision: %+v", r.Error)
	}
	until(t, "the accepted decision releases the dependent node", func() bool {
		status, run := ci.inspect("/runs/" + runID)
		return status == http.StatusOK && len(run.Tasks) == 2 &&
			run.Tasks[1].WorkflowNodeID == "then" && run.Tasks[1].Status == "reported" && run.Tasks[1].Attempt == 1
	})
}
