package team

import (
	"sort"
	"strings"
	"time"
	_ "time/tzdata"
)

const usageSlot = 15 * time.Minute

func (w *workspace) roomMembership(part string) (room, bot string) {
	if part == "" {
		return "", ""
	}
	if room := w.roomOf(part); room != nil {
		return str(room["id"]), ""
	}
	for _, record := range w.all("rooms") {
		id := str(record["id"])
		for _, member := range stringsOf(record["members"]) {
			if part == str(obj(record["sessions"])[member]) {
				return id, member
			}
			for _, old := range objects(obj(record["segments"])[member]) {
				if part == str(old["sessionId"]) {
					return id, member
				}
			}
		}
	}
	return "", ""
}

func (s *Service) schedules(v *readView) Reply {
	saved := obj(v.storage("schedule"))
	tasks := []object{}
	if saved == nil {
		return Success(object{"available": false, "tasks": tasks})
	}
	ws := v.workspace()
	table := obj(obj(saved["tables"])["tasks"])
	keys := make([]string, 0, len(table))
	for key := range table {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	now := s.config.Now()
	for _, key := range keys {
		entry := obj(table[key])
		flat := clone(obj(entry["record"]))
		for k, value := range entry {
			if k != "record" {
				flat[k] = value
			}
		}
		session := str(flat["sessionId"])
		if target := obj(flat["target"]); target != nil {
			if str(target["kind"]) != "session" {
				continue
			}
			session = str(target["sessionId"])
		}
		if session == "" {
			continue
		}
		room, bot := ws.roomMembership(session)
		if bot == "" && room == "" {
			bot = ws.ownerOf(session)
		}
		if room == "" && bot == "" {
			continue
		}
		delete(flat, "remaining")
		flat["sessionId"] = session
		if room != "" {
			flat["roomId"] = room
		}
		if bot != "" {
			flat["botId"] = bot
		}
		switch str(flat["status"]) {
		case "active":
			flat["state"] = "scheduled"
			if due, err := time.Parse(time.RFC3339Nano, str(flat["scheduledAt"])); err == nil && !now.Before(due) {
				flat["state"] = "overdue"
			}
		case "paused":
			flat["state"] = "paused"
		default:
			flat["state"] = "finished"
		}
		tasks = append(tasks, flat)
	}
	sort.SliceStable(tasks, func(i, j int) bool { return str(tasks[i]["scheduledAt"]) < str(tasks[j]["scheduledAt"]) })
	return Success(object{"available": true, "tasks": tasks})
}

type usageKey struct {
	hour               string
	owner, model, kind int
}

type usageCount [5]int64

func (u *usageCount) add(other usageCount) {
	for i, count := range other {
		u[i] += count
	}
}

func (u usageCount) json() object {
	return object{"input": u[0], "cacheRead": u[1], "cacheWrite": u[2], "output": u[3], "calls": u[4]}
}

func usageOwner(ws *workspace, owner, name string) object {
	kind, id, collection := "bot", owner, "bots"
	if owner == "other" {
		return object{"key": owner, "kind": owner}
	}
	if groupID, ok := strings.CutPrefix(owner, "room:"); ok {
		kind, id, collection = "room", groupID, "rooms"
	}
	if agentID, ok := strings.CutPrefix(owner, "agent:"); ok {
		kind, id, collection = "agent", agentID, "agents"
	}
	entity := ws.entity(collection, id)
	view := object{"key": owner, "kind": kind, "id": id, "name": firstString(entity["name"], name)}
	if entity == nil {
		view["deleted"] = true
	}
	return view
}

func (s *Service) usage(v *readView, endpoint string, body object) Reply {
	ws := v.workspace()
	botID := str(body["botId"])
	if endpoint == "usage-summary" && ws.entity("bots", botID) == nil {
		return Failure("bot/not-found", "Unknown Bot")
	}
	zone := time.Local
	if name := head(str(body["timeZone"]), 64); name != "" {
		if chosen, err := time.LoadLocation(name); err == nil {
			zone = chosen
		}
	}
	hour := func(at time.Time) string { return at.Truncate(usageSlot).In(zone).Format("2006-01-02 15") }
	now := s.config.Now()
	owners, models, kinds := []object{}, []object{}, []string{}
	ownerIndex, modelIndex, kindIndex := map[string]int{}, map[string]int{}, map[string]int{}
	byRef := map[string]object{}
	catalog, _ := v.catalog()
	for _, model := range catalog {
		byRef[str(model["ref"])] = model
	}
	buckets := map[usageKey]usageCount{}
	order := []usageKey{}
	sessions := map[string]object{}
	for _, row := range v.rowMap(v.db, `SELECT c.session, c.provider, c.model, c.kind, f.kind AS stored_kind,
		c.time / 900000 AS slot, o.owner, o.name, SUM(c.input) AS input, SUM(c.cache_read) AS cache_read,
		SUM(c.cache_write) AS cache_write, SUM(c.output) AS output, COUNT(*) AS calls
		FROM calls c LEFT JOIN owners o ON o.session = c.session LEFT JOIN kinds f ON f.session = c.session
		GROUP BY c.session, c.provider, c.model, c.kind, slot
		ORDER BY c.session, c.provider, c.model, c.kind, slot`) {
		session := str(row["session"])
		owner, seen := sessions[session]
		if !seen {
			key := firstString(row["owner"], "other")
			room, member := ws.roomMembership(session)
			if room != "" && member == "" {
				key = "room:" + room
			} else if bot := firstString(member, ws.ownerOf(session)); bot != "" {
				key = bot
			}
			for _, agent := range ws.all("agents") {
				if str(agent["sessionId"]) == session || str(agent["id"]) == session {
					key = "agent:" + str(agent["id"])
					break
				}
			}
			owner = usageOwner(ws, key, str(row["name"]))
			sessions[session] = owner
		}
		ownerKey := str(owner["key"])
		ownerAt, known := ownerIndex[ownerKey]
		if !known {
			ownerAt = len(owners)
			ownerIndex[ownerKey] = ownerAt
			owners = append(owners, owner)
		}
		provider, model := str(row["provider"]), str(row["model"])
		ref := provider + "/" + model
		modelAt, known := modelIndex[ref]
		if !known {
			modelAt = len(models)
			modelIndex[ref] = modelAt
			m := object{"key": ref, "provider": provider, "model": model, "name": firstString(byRef[ref]["name"], model)}
			if name := str(byRef[ref]["providerName"]); name != "" {
				m["providerName"] = name
			}
			models = append(models, m)
		}
		kind := str(row["kind"])
		if kind == "turn" {
			kind = "chat"
			if room, _ := ws.roomMembership(session); room != "" || str(row["stored_kind"]) == "group" {
				kind = "group"
			}
		}
		kindAt, known := kindIndex[kind]
		if !known {
			kindAt = len(kinds)
			kindIndex[kind] = kindAt
			kinds = append(kinds, kind)
		}
		key := usageKey{hour(time.UnixMilli(number(row["slot"]) * usageSlot.Milliseconds())), ownerAt, modelAt, kindAt}
		count, known := buckets[key]
		if !known {
			order = append(order, key)
		}
		count.add(usageCount{number(row["input"]), number(row["cache_read"]), number(row["cache_write"]), number(row["output"]), number(row["calls"])})
		buckets[key] = count
	}
	if endpoint == "usage-summary" {
		view := object{"botId": botID, "scanning": false}
		ranges := []struct {
			tag   string
			hours time.Duration
		}{{"day", 24}, {"week", 24 * 7}, {"month", 24 * 30}}
		ownerAt, found := ownerIndex[botID]
		totals := make([]usageCount, len(models))
		for _, period := range ranges {
			threshold := hour(now.Add(-(period.hours - 1) * time.Hour))
			var count usageCount
			for key, bucket := range buckets {
				if found && key.owner == ownerAt && key.hour >= threshold {
					count.add(bucket)
					if period.tag == "month" {
						totals[key.model].add(bucket)
					}
				}
			}
			view[period.tag] = count.json()
		}
		modelTotals := []object{}
		for i, total := range totals {
			if total[4] == 0 && total[0] == 0 && total[3] == 0 {
				continue
			}
			item := total.json()
			item["key"], item["name"] = models[i]["key"], models[i]["name"]
			modelTotals = append(modelTotals, item)
		}
		view["models"] = modelTotals
		return Success(view)
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].hour < order[j].hour })
	rows := make([][]any, 0, len(order))
	for _, key := range order {
		c := buckets[key]
		rows = append(rows, []any{key.hour, key.owner, key.model, key.kind, c[0], c[1], c[2], c[3], c[4]})
	}
	return Success(object{"owners": owners, "models": models, "kinds": kinds, "rows": rows, "now": hour(now), "scanning": false})
}
