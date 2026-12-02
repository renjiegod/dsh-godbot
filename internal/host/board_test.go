package host

import (
	"slices"
	"strings"
	"testing"
)

func TestCompileWorkflowOrdersJoinsAndRefusesCycles(t *testing.T) {
	owners := map[string]bool{"a": true, "b": true}
	node := func(id, owner string) any {
		return object{"id": id, "ownerId": owner, "title": "T " + id, "criteria": "C " + id}
	}
	graph := compileWorkflow(object{"name": "Flow", "nodes": []any{node("x", "a"), node("y", "b"), node("z", "a")},
		"edges": []any{object{"from": "x", "to": "z", "when": "accepted"}, object{"from": "y", "to": "z", "when": "contains", "value": "OK"}}}, owners)
	if !slices.Equal(graph.order, []string{"x", "y", "z"}) || len(graph.incoming["z"]) != 2 || graph.nodes[2]["join"] != "all" {
		t.Fatalf("unexpected graph: %+v", graph)
	}
	for name, input := range map[string]object{
		"cycle": {"name": "F", "nodes": []any{node("x", "a"), node("y", "a")},
			"edges": []any{object{"from": "x", "to": "y", "when": "accepted"}, object{"from": "y", "to": "x", "when": "accepted"}}},
		"owner":     {"name": "F", "nodes": []any{node("x", "stranger")}, "edges": []any{}},
		"condition": {"name": "F", "nodes": []any{node("x", "a"), node("y", "a")}, "edges": []any{object{"from": "x", "to": "y", "when": "contains"}}},
	} {
		if err := catch(func() { compileWorkflow(input, owners) }); err == nil {
			t.Errorf("%s: compiled", name)
		}
	}
}

func TestMatchedWorkflowInputsFollowConditions(t *testing.T) {
	task := object{"workflowInputs": []any{
		object{"taskId": "a", "when": "contains", "value": "SHIP-OK"},
		object{"taskId": "b", "when": "not-contains", "value": "SHIP-OK"},
		object{"taskId": "c", "when": "accepted"},
	}}
	deps := []object{
		{"id": "a", "status": "completed", "evidence": "SHIP-OK 1"},
		{"id": "b", "status": "completed", "evidence": "SHIP-OK 2"},
		{"id": "c", "status": "skipped", "evidence": ""},
	}
	matched := matchedWorkflowInputs(task, deps)
	if len(matched) != 1 || matched[0]["id"] != "a" {
		t.Fatalf("matched %v", matched)
	}
}

func TestEditPlanningValidatesFields(t *testing.T) {
	catalog := object{"statuses": []any{}, "properties": []any{object{"id": "sev", "kind": "select", "options": []any{"Major"}}},
		"assignees": []any{object{"id": "bot/b1", "kind": "bot"}}}
	meta := object{}
	editPlanning(meta, object{"labels": []any{"a", "a", " b "}, "dueDate": "2026-12-15", "priority": float64(2),
		"customValues": object{"sev": "Major"}, "assignee": "bot/b1"}, "draft", "todo", catalog)
	if !slices.Equal(strs(meta["labels"]), []string{"a", "b"}) || meta["owner"] != "b1" || num(meta["priority"]) != 2 {
		t.Fatalf("meta %v", meta)
	}
	for name, req := range map[string]object{
		"date":     {"dueDate": "2026-02-30"},
		"order":    {"startDate": "2026-12-16", "dueDate": "2026-12-15"},
		"priority": {"priority": float64(9)},
		"option":   {"customValues": object{"sev": "Minor"}},
		"stage":    {"stage": float64(2)},
	} {
		if err := catch(func() { editPlanning(object{}, req, "draft", "todo", catalog) }); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCommentMentionsReadNamesOutsideCode(t *testing.T) {
	bots := []object{{"id": "w", "name": "Discussion Worker"}, {"id": "d", "name": "Discussion"}}
	ids, addressed, unmatched := commentMentions("@Discussion Worker look `@Discussion` and @nobody", bots)
	if !slices.Equal(ids, []string{"w"}) || !addressed || !unmatched {
		t.Fatalf("ids %v addressed %v unmatched %v", ids, addressed, unmatched)
	}
	if ids, addressed, _ := commentMentions("mail me@example.com", bots); len(ids) != 0 || addressed {
		t.Fatalf("an address read as a mention: %v", ids)
	}
}

func TestLifecycleSummaryAndEvidence(t *testing.T) {
	meta := object{"owner": "b", "criteria": "Check it", "work": object{"state": "waiting", "revision": float64(3),
		"waits": object{"children": object{"type": "dependency", "reason": "Waiting for required child work.", "actor": "bot"}}}}
	summary := lifecycleSummary(meta)
	if summary["phase"] != "todo" || summary["mark"] != "dependencies" || summary["version"] != "3" {
		t.Fatalf("summary %v", summary)
	}
	for _, text := range []string{"thanks", "I'll check it.", "Noted. I have my handoff note and carry on from here."} {
		if isEvidence(text) {
			t.Errorf("%q counted as evidence", text)
		}
	}
	if !isEvidence("Verified: 2 + 5 equals 7.") {
		t.Error("a result was not evidence")
	}
	if workTransition("review", "approve") != "done" || workTransition("done", "start") != "" {
		t.Error("work transitions")
	}
}

func TestNormalizeTemplateChecksReferences(t *testing.T) {
	template := object{"format": teamTemplateFormat, "bots": []any{object{"ref": "bot-0", "name": "A"}},
		"rooms":     []any{object{"ref": "room-0", "name": "R", "members": []any{"bot-0"}, "admin": "bot-0"}},
		"workflows": []any{object{"name": "F", "nodes": []any{object{"id": "n", "ownerId": "bot-0", "title": "T", "criteria": "C"}}, "edges": []any{}}}}
	out := normalizeTemplate(template)
	if len(objects(out["workflows"])) != 1 || str(objects(out["rooms"])[0]["mode"]) != "admin" {
		t.Fatalf("template %v", out)
	}
	template["rooms"] = []any{object{"ref": "bot-0", "name": "R", "members": []any{"bot-0"}}}
	if err := catch(func() { normalizeTemplate(template) }); err == nil || !strings.Contains(err.Error(), "冲突") {
		t.Fatalf("duplicate ref: %v", err)
	}
}
