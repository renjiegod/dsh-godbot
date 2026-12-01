package team

import (
	"slices"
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
		for key, value := range selectKeys(entry, "target", "involvedSessionIds", "status", "createdAt", "updatedAt", "lastDelivery", "sessionId") {
			flat[key] = value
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
		if flat["involvedSessionIds"] == nil {
			flat["involvedSessionIds"] = []string{session}
		}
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
	actualDate := func(task object) string {
		return firstString(obj(task["lastDelivery"])["deliveredAt"], task["updatedAt"], task["createdAt"], task["scheduledAt"])
	}
	sort.SliceStable(tasks, func(i, j int) bool {
		a, b := tasks[i], tasks[j]
		active, other := str(a["status"]) == "active", str(b["status"]) == "active"
		if active != other {
			return active
		}
		if active && str(a["scheduledAt"]) != str(b["scheduledAt"]) {
			return str(a["scheduledAt"]) < str(b["scheduledAt"])
		}
		if !active && actualDate(a) != actualDate(b) {
			return actualDate(a) > actualDate(b)
		}
		return str(a["id"]) < str(b["id"])
	})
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
	parents := map[string]string{}
	for _, row := range v.rowMap(v.db, "SELECT id,parent_id FROM sessions WHERE parent_id IS NOT NULL") {
		parents[str(row["id"])] = str(row["parent_id"])
	}
	stored := map[string]object{}
	for _, row := range v.rowMap(v.db, "SELECT session,owner,name FROM owners") {
		stored[str(row["session"])] = row
	}
	for _, row := range v.meterGroups() {
		session := str(row["session"])
		owner, seen := sessions[session]
		if !seen {
			root := session
			for depth := 0; depth < 32 && parents[root] != ""; depth++ {
				root = parents[root]
			}
			key, label := firstString(row["owner"], "other"), str(row["name"])
			for _, id := range []string{session, root} {
				room, member := ws.roomMembership(id)
				switch {
				case room != "" && member == "":
					key = "room:" + room
				default:
					key = firstString(member, ws.ownerOf(id), key)
				}
				for _, agent := range ws.all("agents") {
					if str(agent["sessionId"]) == id || str(agent["id"]) == id || slices.Contains(stringsOf(agent["sessions"]), id) {
						key = "agent:" + str(agent["id"])
						break
					}
				}
				if key != "other" {
					break
				}
			}
			if key == "other" {
				key, label = firstString(stored[root]["owner"], key), firstString(stored[root]["name"], label)
			}
			owner = usageOwner(ws, key, label)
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
			if _, member := ws.roomMembership(session); member != "" || str(row["stored_kind"]) == "group" {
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
