package team

import (
	"reflect"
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

// Sandbox workspaces of the same account share its journal, even when a Bot's
// current account changes. One attempt counts once and a measured zero is valid.
func TestLocalProviderJournalSeparatesAccountsAndAttemptGaps(t *testing.T) {
	home, root := storeFixture(t)
	now := time.Date(2026, 12, 2, 12, 7, 0, 0, time.UTC)
	at := strconv.FormatInt(now.UnixMilli(), 10)
	future := strconv.FormatInt(now.Add(time.Minute).UnixMilli(), 10)
	seed(t, home,
		`INSERT INTO entities(kind,id,position,data) VALUES ('bots','worker',0,'{"id":"worker","name":"Worker","sessionId":"worker-part"}')`,
		`INSERT INTO calls VALUES ('host-part#1:1:0','host-part',`+at+`,'local-antigravity','default','turn',0,4,1,0,2)`,
		`INSERT INTO calls VALUES ('worker-part#1:1:0','worker-part',`+at+`,'local-sandbox-antigravity-alpha_w_123456789abcdef0','default','turn',0,100,0,0,1)`,
		`INSERT INTO calls VALUES ('future#1:1:0','future',`+future+`,'local-antigravity','default','turn',0,999,0,0,0)`,
		`INSERT INTO records(collection,id,data) VALUES ('usageReceipts','worker-part#1:1:0','{"id":"worker-part#1:1:0","provider":"local-sandbox-antigravity-alpha","model":"default","time":`+at+`,"input":10,"cacheRead":20,"output":2,"owner":"worker"}')`,
		`INSERT INTO records(collection,id,data) VALUES ('localUsageGaps','worker-part#1:1:0','{"id":"worker-part#1:1:0","provider":"local-sandbox-antigravity-alpha","model":"default","time":`+at+`,"missing":true,"owner":"worker"}')`,
		`INSERT INTO records(collection,id,data) VALUES ('usageReceipts','old-worker#2:1:0','{"id":"old-worker#2:1:0","provider":"local-sandbox-antigravity-alpha_w_0000000000000000","model":"default","time":`+at+`,"input":0,"owner":"worker"}')`,
		`INSERT INTO records(collection,id,data) VALUES ('localUsageGaps','old-worker#3:1:1','{"id":"old-worker#3:1:1","provider":"local-sandbox-antigravity-beta","model":"default","time":`+at+`,"missing":true,"owner":"worker"}')`)
	s := NewService(NewRepository(home, root), Config{Now: func() time.Time { return now }})
	request := LocalUsageRequest{JournalOnly: true}
	view := obj(value(t, s.LocalAgentUsage(t.Context(), request)))
	providers := objects(view["providers"])
	if len(providers) != 1 || providers[0]["route"] != "local-antigravity" {
		t.Fatalf("journal records should share one provider: %+v", providers)
	}
	accounts := objects(providers[0]["accounts"])
	if len(accounts) != 3 || accounts[0]["accountId"] != nil || accounts[1]["accountId"] != "alpha" || accounts[2]["accountId"] != "beta" {
		t.Fatalf("expected three independent accounts: %+v", accounts)
	}
	tally := func(entry object, tokens, reports, missing int64) {
		t.Helper()
		period := obj(obj(entry["periods"])["today"])
		if number(period["tokens"]) != tokens || number(period["reports"]) != reports || number(period["unreported"]) != missing {
			t.Fatalf("expected %d tokens, %d reports, %d gaps: %+v", tokens, reports, missing, period)
		}
	}
	tally(accounts[0], 7, 1, 0)
	tally(accounts[1], 32, 2, 0)
	tally(accounts[2], 0, 0, 1)
	tally(providers[0], 39, 3, 1)

	request.RefreshHistory = true
	refreshed := obj(value(t, s.LocalAgentUsage(t.Context(), request)))
	if refreshed["historyScanning"] != false || !reflect.DeepEqual(refreshed["providers"], view["providers"]) {
		t.Fatalf("refresh changed the journal: %+v", refreshed)
	}

	botView := obj(value(t, s.LocalAgentUsage(t.Context(), LocalUsageRequest{
		BotID: "worker", Badge: "local-sandbox-antigravity-beta_w_0123456789abcdef",
		Agents:   []LocalAgent{{Route: "local-antigravity", Name: "Antigravity", Installed: true}},
		Accounts: map[string][]any{"local-antigravity": {object{"id": "beta", "customName": "Current account", "available": true}}},
	})))
	agent := obj(botView["agent"])
	if agent["route"] != "local-antigravity" || agent["accountId"] != "beta" || agent["accountName"] != "Current account" || agent["available"] != true {
		t.Fatalf("wrong current account badge: %+v", agent)
	}
	tally(objects(botView["providers"])[0], 32, 2, 1)
}
