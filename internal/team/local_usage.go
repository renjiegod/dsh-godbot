// Local agent usage, adapted from Godbot 0.2.71 src/host/local-provider-usage.js.
// See THIRD_PARTY_NOTICES.

package team

import (
	"context"
	"slices"
	"strings"
	"time"
)

// LocalAgent is one local agent the Local agents page lists, as the host found it
// (local-agents.js localAgentUsageCatalog): every built-in CLI, installed or not,
// and the user's custom ACP agents.
type LocalAgent struct {
	Route, Name string
	Installed   bool
}

// LocalUsageRequest is what local-agent-usage reads, beside the ledger.
type LocalUsageRequest struct {
	Agents []LocalAgent
	// Accounts are the provider-accounts catalog's accounts by the route whose
	// accounts they are (codex, claude, antigravity).
	Accounts map[string][]any
	// BotID keeps only that Bot's calls; Badge is the local route it runs on now.
	BotID, Badge string
}

// localQuotaKinds are the routes whose official quota a page can read
// (engines.js quotaKind).
var localQuotaKinds = map[string]string{
	"local-antigravity": "antigravity", "local-claude-code": "claude", "local-codex-cli": "codex", "local-gemini-cli": "gemini",
}

const usageDay = 24 * time.Hour

type localTotals struct{ tokens, input, cacheRead, cacheWrite, output, reports, unreported int64 }

func (t *localTotals) add(count usageCount) {
	if count[0]+count[1]+count[2]+count[3] == 0 && count[4] > 0 {
		t.unreported += count[4]
		return
	}
	t.reports += count[4]
	t.input += count[0]
	t.cacheRead += count[1]
	t.cacheWrite += count[2]
	t.output += count[3]
	t.tokens += count[0] + count[1] + count[2] + count[3]
}

func (t localTotals) json() object {
	return object{"tokens": t.tokens, "input": t.input, "cacheRead": t.cacheRead, "cacheWrite": t.cacheWrite,
		"output": t.output, "reports": t.reports, "unreported": t.unreported}
}

var localPeriods = []string{"today", "week", "month"}

type localPeriodTotals map[string]*localTotals

func newLocalPeriods() localPeriodTotals {
	out := localPeriodTotals{}
	for _, name := range localPeriods {
		out[name] = &localTotals{}
	}
	return out
}

func (p localPeriodTotals) json() object {
	out := object{}
	for name, totals := range p {
		out[name] = totals.json()
	}
	return out
}

type localHistory struct {
	start time.Time
	days  [7]localTotals
}

func (h *localHistory) json() []any {
	out := make([]any, 0, len(h.days))
	for i, day := range h.days {
		row := day.json()
		row["date"] = h.start.Add(time.Duration(i) * usageDay).Format("2006-01-02")
		out = append(out, row)
	}
	return out
}

type localModelUsage struct {
	model   string
	periods localPeriodTotals
}

type localAccountUsage struct {
	accountID   any
	attribution string
	periods     localPeriodTotals
	history     *localHistory
	models      map[string]*localModelUsage
}

type localProviderUsage struct {
	route    string
	periods  localPeriodTotals
	history  *localHistory
	accounts map[string]*localAccountUsage
}

func (p *localProviderUsage) json() object {
	keys := make([]string, 0, len(p.accounts))
	for key := range p.accounts {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	accounts := []any{}
	for _, key := range keys {
		account := p.accounts[key]
		names := make([]string, 0, len(account.models))
		for name := range account.models {
			names = append(names, name)
		}
		slices.Sort(names)
		models := []any{}
		for _, name := range names {
			var model any
			if name != "" {
				model = name
			}
			models = append(models, object{"model": model, "periods": account.models[name].periods.json()})
		}
		accounts = append(accounts, object{"accountId": account.accountID, "attribution": account.attribution,
			"periods": account.periods.json(), "history": account.history.json(), "models": models})
	}
	return object{"route": p.route, "periods": p.periods.json(), "history": p.history.json(), "accounts": accounts}
}

// LocalAgentUsage answers local-agent-usage (local-provider-usage.js
// localAgentUsageView): the local agent calls the ledger and the sessions after it
// measured, by agent, account and model, today, this week and this month (UTC),
// and the last seven UTC days. Without a Bot every local agent the page lists is a
// row, a recorded agent the page no longer lists an archived one; with a Bot only
// its own calls count, and the agent it runs on now leads.
func (s *Service) LocalAgentUsage(ctx context.Context, request LocalUsageRequest) Reply {
	return s.repo.read(ctx, func(v *readView) Reply {
		ws := v.workspace()
		var bot object
		if request.BotID != "" {
			if bot = ws.entity("bots", request.BotID); bot == nil {
				return Failure("bot/not-found", "Unknown Bot")
			}
		}
		now := s.config.Now().UTC()
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		from := map[string]time.Time{"today": today, "week": now.Add(-7 * usageDay), "month": time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)}
		historyStart := today.Add(-6 * usageDay)
		stored := map[string]string{}
		for _, row := range v.rowMap(v.db, "SELECT session, owner FROM owners") {
			stored[str(row["session"])] = str(row["owner"])
		}
		providers := map[string]*localProviderUsage{}
		combined := newLocalPeriods()
		days := &localHistory{start: historyStart}
		for _, row := range v.meterGroups() {
			provider := str(row["provider"])
			if !strings.HasPrefix(provider, "local-") || strings.HasPrefix(provider, "local-sandbox-") {
				continue
			}
			session := str(row["session"])
			if bot != nil && localUsageOwner(ws, session, stored[session]) != request.BotID {
				continue
			}
			at := time.UnixMilli(number(row["slot"]) * usageSlot.Milliseconds()).UTC()
			if at.Before(from["month"]) && at.Before(from["week"]) {
				continue
			}
			count := usageCount{number(row["input"]), number(row["cache_read"]), number(row["cache_write"]), number(row["output"]), number(row["calls"])}
			p := providers[provider]
			if p == nil {
				p = &localProviderUsage{route: provider, periods: newLocalPeriods(), history: &localHistory{start: historyStart}, accounts: map[string]*localAccountUsage{}}
				providers[provider] = p
			}
			account := p.accounts["host"]
			if account == nil {
				account = &localAccountUsage{attribution: "host", periods: newLocalPeriods(), history: &localHistory{start: historyStart}, models: map[string]*localModelUsage{}}
				p.accounts["host"] = account
			}
			name := str(row["model"])
			model := account.models[name]
			if model == nil {
				model = &localModelUsage{model: name, periods: newLocalPeriods()}
				account.models[name] = model
			}
			for period, start := range from {
				if at.Before(start) {
					continue
				}
				p.periods[period].add(count)
				account.periods[period].add(count)
				model.periods[period].add(count)
				combined[period].add(count)
			}
			if !at.Before(historyStart) {
				index := int(at.Sub(historyStart) / usageDay)
				if index >= 0 && index < len(days.days) {
					p.history.days[index].add(count)
					account.history.days[index].add(count)
					days.days[index].add(count)
				}
			}
		}
		routes := make([]string, 0, len(providers))
		for route := range providers {
			routes = append(routes, route)
		}
		slices.Sort(routes)
		spans := object{}
		for period, start := range from {
			spans[period] = object{"start": isoTime(start), "end": isoTime(now)}
		}
		answer := object{"asOf": isoTime(now), "ledgerStatus": "ready", "periods": spans, "totals": combined.json(),
			"history": days.json(), "historyScanning": false}
		listed := map[string]LocalAgent{}
		for _, agent := range request.Agents {
			listed[agent.Route] = agent
		}
		accountOf := func(route string, id any) object {
			for _, account := range request.Accounts[route] {
				if entry := obj(account); entry != nil && entry["id"] == id {
					return entry
				}
			}
			return nil
		}
		if bot != nil {
			answer["bot"] = object{"id": bot["id"], "name": bot["name"]}
			var agent any
			if request.Badge != "" {
				known, ok := listed[request.Badge]
				account := accountOf(request.Badge, nil)
				available := ok && known.Installed
				if account != nil {
					available = !yes(account["removed"]) && account["available"] != false
				}
				agent = object{"route": request.Badge, "name": firstString(known.Name, request.Badge), "accountId": nil,
					"accountName": localAccountName(account, nil), "available": available,
					"quotaSupported": localQuotaKinds[request.Badge] != ""}
			}
			answer["agent"] = agent
			rows := []any{}
			for _, route := range routes {
				row := providers[route].json()
				known, ok := listed[route]
				row["name"] = firstString(known.Name, route)
				if !ok {
					row["archived"] = true
				}
				for _, account := range objects(row["accounts"]) {
					account["name"] = localAccountName(accountOf(route, account["accountId"]), account["accountId"])
				}
				rows = append(rows, row)
			}
			answer["providers"] = rows
			return Success(answer)
		}
		rows := []any{}
		for _, agent := range request.Agents {
			row := object{}
			if recorded := providers[agent.Route]; recorded != nil {
				row = recorded.json()
				delete(providers, agent.Route)
			}
			row["route"], row["name"], row["installed"] = agent.Route, agent.Name, agent.Installed
			environments, configured := request.Accounts[agent.Route], []any{}
			for _, entry := range environments {
				account := obj(entry)
				if account == nil || yes(account["removed"]) || !(yes(account["local"]) || yes(account["managed"]) || yes(account["inUse"]) ||
					str(obj(account["identity"])["status"]) == "signed-in") {
					continue
				}
				var name any
				if custom, ok := account["customName"].(string); ok {
					name = custom
				} else if !yes(account["local"]) {
					name = account["slotName"]
				}
				configured = append(configured, object{"id": account["id"], "name": name, "available": account["available"]})
			}
			available := agent.Installed
			if environments == nil {
				configured = []any{object{"id": nil, "name": nil, "available": agent.Installed}}
			} else {
				for _, entry := range environments {
					if account := obj(entry); account != nil && !yes(account["removed"]) && yes(account["available"]) {
						available = true
					}
				}
			}
			row["configuredAccounts"], row["available"], row["quotaSupported"] = configured, available, localQuotaKinds[agent.Route] != ""
			rows = append(rows, row)
		}
		for _, route := range routes {
			if recorded := providers[route]; recorded != nil {
				row := recorded.json()
				row["name"], row["archived"] = route, true
				rows = append(rows, row)
			}
		}
		answer["providers"] = rows
		return Success(answer)
	})
}

// localUsageOwner is the Bot a session's calls belong to: the live team first (its
// own chat and earlier parts, its sessions in group chats), else the owner the
// ledger kept for it.
func localUsageOwner(ws *workspace, session, stored string) string {
	if _, member := ws.roomMembership(session); member != "" {
		return member
	}
	if owner := ws.ownerOf(session); owner != "" {
		return owner
	}
	return stored
}

// localAccountName is an account's name on the page: the owner's own name for it,
// else the sandbox's; the host CLI's account has none unless the owner named it.
func localAccountName(account object, id any) any {
	if name, ok := account["customName"].(string); ok {
		return name
	}
	if id == nil {
		return nil
	}
	if name := str(account["slotName"]); name != "" {
		return name
	}
	return id
}

func isoTime(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }
