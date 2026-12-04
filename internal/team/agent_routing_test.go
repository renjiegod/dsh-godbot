package team

import (
	"slices"
	"testing"
)

func TestAgentRoutingProjection(t *testing.T) {
	home, root := storeFixture(t)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES
			('bots','lead',0,'{"id":"lead","sessionId":"part","model":"local-codex-cli/default",
				"agentRouting":{"mode":"auto","revision":3,"profiles":[{"id":"open","name":"OpenCode","model":"local-opencode/local-model"}],
					"rules":[],"defaultCandidates":["open"]}}')`,
		`INSERT INTO records(collection,id,data) VALUES ('agent-routes','part',
			'{"sessionId":"part","profileId":"open","name":"OpenCode","model":"local-opencode/local-model","status":"running","generation":2,
				"acpSessionId":"internal","attempted":[{"profileId":"open","name":"OpenCode","status":"selected","private":"internal"}]}')`)
	s := NewService(NewRepository(home, root), Config{Context: t.Context(), Writer: nativeWriter{}})
	hello := obj(value(t, call(t, s, PhoneOwner, "hello", object{"api": []int{1}})))
	capabilities := stringsOf(hello["capabilities"])
	if !slices.Contains(capabilities, "agent-routing") || slices.Contains(capabilities, "bot-failover") {
		t.Fatalf("routing capability was not negotiated: %v", capabilities)
	}
	state := obj(value(t, call(t, s, PhoneOwner, "state", object{"agentRouting": true})))
	if state["agentRoutingAvailable"] != true {
		t.Fatalf("routing availability missing: %v", state["agentRoutingAvailable"])
	}
	models := objects(state["models"])
	open := slices.IndexFunc(models, func(row object) bool { return row["ref"] == "local-opencode/local-model" })
	codex := slices.IndexFunc(models, func(row object) bool { return row["ref"] == "local-codex-cli/default" })
	if open < 0 || codex < 0 || models[open]["agentRoutingEligible"] != true || models[codex]["agentRoutingEligible"] != nil {
		t.Fatalf("catalog did not distinguish ACP from native CLI")
	}
	route := obj(obj(state["agentRoutes"])["part"])
	attempt := first(objects(route["attempted"]))
	if route["status"] != "running" || route["acpSessionId"] != nil || attempt["status"] != "selected" || attempt["private"] != nil {
		t.Fatalf("unexpected route projection: %+v", route)
	}
	chat := obj(value(t, call(t, s, PhoneOwner, "chat", object{"botId": "lead", "partId": "part", "agentRouting": true})))
	if read := obj(chat["agentRoute"]); read["profileId"] != "open" || number(read["generation"]) != 2 {
		t.Fatalf("chat does not show the same binding: %+v", read)
	}

	legacy := obj(value(t, call(t, s, PhoneOwner, "state", object{})))
	if legacy["agentRoutes"] != nil || legacy["agentRoutingAvailable"] != nil {
		t.Fatalf("legacy state received routing details")
	}
	seed(t, home, `UPDATE records SET data=json_set(data,'$.status','completed') WHERE collection='agent-routes' AND id='part'`)
	warm := obj(value(t, call(t, s, PhoneOwner, "state", object{
		"agentRouting": true, "since": state["revision"], "models": state["modelsKey"], "live": state["liveKey"],
	})))
	if warm["unchanged"] != true || warm["liveKey"] == state["liveKey"] || obj(obj(warm["agentRoutes"])["part"])["status"] != "completed" {
		t.Fatalf("route update was not delivered through live cursor: %+v", warm)
	}
}

func TestAgentRoutingWritesRequireOwnerAndWritableHost(t *testing.T) {
	s := NewService(NewRepository(nil, nil), Config{})
	fault(t, call(t, s, RemotePeer, "set-agent-route", object{}), "bot/refused")
	fault(t, call(t, s, RemotePeer, "update-bot", object{"agentRouting": object{}}), "bot/refused")
	fault(t, call(t, s, PhoneOwner, "set-agent-route", object{}), "bot/read-only")
}
