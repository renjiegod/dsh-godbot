package team

import (
	"strconv"
	"testing"
	"time"
)

// local-agent-usage (local-provider-usage.js localAgentUsageView): every local agent
// the page lists is a row, recorded or not; a recorded one it no longer lists is
// archived; model calls stay out; a Bot's view keeps only its own calls.
func TestLocalAgentUsageListsTheCatalogAndTalliesCalls(t *testing.T) {
	home, root := storeFixture(t)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	at := strconv.FormatInt(now.Add(-time.Hour).UnixMilli(), 10)
	old := strconv.FormatInt(now.Add(-3*24*time.Hour).UnixMilli(), 10)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES ('bots','coder',0,'{"id":"coder","name":"Coder","sessionId":"coder-part","model":"local-claude-code/default"}')`,
		`INSERT INTO entities(kind,id,position,data) VALUES ('bots','other',1,'{"id":"other","name":"Other","sessionId":"other-part"}')`,
		`INSERT INTO calls VALUES ('coder-part#1:0:0','coder-part',`+at+`,'local-claude-code','sonnet','turn',0,100,10,5,20)`,
		`INSERT INTO calls VALUES ('coder-part#2:0:0','coder-part',`+old+`,'local-claude-code','sonnet','turn',0,1,0,0,1)`,
		`INSERT INTO calls VALUES ('other-part#1:0:0','other-part',`+at+`,'local-claude-code','sonnet','turn',0,7,0,0,3)`,
		`INSERT INTO calls VALUES ('other-part#2:0:0','other-part',`+at+`,'local-acp-gone','default','turn',0,1,1,1,1)`,
		`INSERT INTO calls VALUES ('other-part#3:0:0','other-part',`+at+`,'deepseek-official','deepseek-flash','turn',0,50,0,0,50)`)
	s := NewService(NewRepository(home, root), Config{Now: func() time.Time { return now }})
	agents := []LocalAgent{{Route: "local-claude-code", Name: "Claude Code", Installed: true}, {Route: "local-goose", Name: "Goose"},
		{Route: "local-acp-agent-1", Name: "Mine", Installed: true}}
	accounts := map[string][]any{"local-claude-code": {map[string]any{"id": nil, "local": true, "managed": true, "available": true, "customName": nil, "removed": false}}}
	view := obj(value(t, s.LocalAgentUsage(t.Context(), LocalUsageRequest{Agents: agents, Accounts: accounts})))
	rows := objects(view["providers"])
	routes := []string{}
	for _, row := range rows {
		routes = append(routes, str(row["route"]))
	}
	if want := []string{"local-claude-code", "local-goose", "local-acp-agent-1", "local-acp-gone"}; len(routes) != len(want) ||
		routes[0] != want[0] || routes[1] != want[1] || routes[2] != want[2] || routes[3] != want[3] {
		t.Fatalf("rows %v, want %v", routes, want)
	}
	claude := rows[0]
	week := obj(obj(claude["periods"])["week"])
	today := obj(obj(claude["periods"])["today"])
	if number(week["reports"]) != 3 || number(today["reports"]) != 2 || number(today["tokens"]) != 145 || number(today["output"]) != 23 {
		t.Fatalf("claude tallies: week %+v today %+v", week, today)
	}
	if claude["available"] != true || claude["quotaSupported"] != true || len(objects(claude["configuredAccounts"])) != 1 {
		t.Fatalf("claude row: %+v", claude)
	}
	if goose := rows[1]; goose["available"] != false || goose["quotaSupported"] != false || obj(objects(goose["configuredAccounts"])[0])["available"] != false {
		t.Fatalf("goose row: %+v", goose)
	}
	if gone := rows[3]; gone["archived"] != true || gone["name"] != "local-acp-gone" {
		t.Fatalf("archived row: %+v", gone)
	}
	if total := obj(obj(view["totals"])["today"]); number(total["reports"]) != 3 {
		t.Fatalf("model calls must stay out of the totals: %+v", total)
	}

	mine := obj(value(t, s.LocalAgentUsage(t.Context(), LocalUsageRequest{Agents: agents, Accounts: accounts, BotID: "coder", Badge: "local-claude-code"})))
	if obj(mine["bot"])["id"] != "coder" || obj(mine["agent"])["route"] != "local-claude-code" || obj(mine["agent"])["available"] != true {
		t.Fatalf("bot view: %+v", mine)
	}
	if list := objects(mine["providers"]); len(list) != 1 || number(obj(obj(list[0]["periods"])["week"])["reports"]) != 2 {
		t.Fatalf("a Bot's view keeps its own calls: %+v", list)
	}
	fault(t, s.LocalAgentUsage(t.Context(), LocalUsageRequest{Agents: agents, BotID: "nobody"}), "bot/not-found")
}
