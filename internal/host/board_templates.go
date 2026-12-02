package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Team templates (src/host/team-templates.js): a portable file of Bots, groups,
// paused plans and the workflows among them (godbot-team/v1), with Bot and group
// identities replaced by references. Exported from the team or one group, checked
// in a preview, and imported idempotently per request ID. Plans stay paused drafts;
// enabling one is the scheduler's (P4.4).

const teamTemplateFormat = "godbot-team/v1"

var templateRef = regexp.MustCompile(`^[a-z][a-z0-9-]{0,45}$`)

var templateImports sync.Mutex

func templateText(value any, max int, allowEmpty bool) string {
	s, ok := value.(string)
	if !ok || utf16Length(s) > max || (!allowEmpty && strings.TrimSpace(s) == "") {
		throwRefused("模板包含无效文本或缺少名称。")
	}
	return s
}

func templateList(value any, max int) []any {
	list, ok := value.([]any)
	if value == nil {
		return []any{}
	}
	if !ok || len(list) > max {
		throwRefused("模板列表格式或长度不正确。")
	}
	return list
}

// normalizeTemplate checks a team template (team-templates.js normalize).
func normalizeTemplate(input any) object {
	data := obj(input)
	if s, ok := input.(string); ok {
		_ = json.Unmarshal([]byte(s), &data)
	}
	if str(data["format"]) != teamTemplateFormat {
		throwRefused("请选择 Godbot v1 团队模板。")
	}
	refs := map[string]bool{}
	ref := func(value any) string {
		s, ok := value.(string)
		if !ok || !templateRef.MatchString(s) || refs[s] {
			throwRefused("模板条目标识冲突。")
		}
		refs[s] = true
		return s
	}
	if data["bots"] == nil {
		throwRefused("模板列表格式或长度不正确。")
	}
	bots := []any{}
	members := map[string]bool{}
	for _, raw := range templateList(data["bots"], 60) {
		b := obj(raw)
		skills := []string{}
		for _, s := range templateList(b["skills"], 100) {
			if name := templateText(s, 80, false); !slices.Contains(skills, name) {
				skills = append(skills, name)
			}
		}
		id := ref(b["ref"])
		members[id] = true
		bots = append(bots, object{"ref": id, "name": templateText(b["name"], 40, false), "role": templateText(firstNonNilAny(b["role"], ""), 24, true),
			"instructions": templateText(firstNonNilAny(b["instructions"], ""), 32000, true), "skills": anyStrings(skills)})
	}
	if len(bots) == 0 {
		throwRefused("模板需要至少一名成员。")
	}
	rooms := []any{}
	for _, raw := range templateList(data["rooms"], 50) {
		r := obj(raw)
		roster := uniqueOrdered(strs(templateList(r["members"], 12)))
		admin := str(r["admin"])
		valid := len(roster) > 0 && (admin == "" || slices.Contains(roster, admin))
		for _, m := range roster {
			valid = valid && members[m]
		}
		if !valid {
			throwRefused("模板群组关联无效。")
		}
		mode := "admin"
		if str(r["mode"]) == "everyone" {
			mode = "everyone"
		}
		rooms = append(rooms, object{"ref": ref(r["ref"]), "name": templateText(r["name"], 60, false), "members": anyStrings(roster),
			"admin": nilIfEmpty(admin), "mode": mode})
	}
	plans := []any{}
	for _, raw := range templateList(data["plans"], 100) {
		p := obj(raw)
		if !refs[str(p["target"])] {
			throwRefused("模板计划目标无效。")
		}
		plans = append(plans, object{"target": p["target"], "title": templateText(p["title"], 120, false),
			"prompt": templateText(p["prompt"], 32000, false), "timing": p["timing"]})
	}
	var workflows []any
	for _, raw := range templateList(data["workflows"], 100) {
		graph := compileWorkflow(obj(raw), members)
		workflows = append(workflows, object{"name": graph.name, "nodes": objectsList(graph.nodes), "edges": objectsList(graph.edges)})
	}
	out := object{"format": teamTemplateFormat, "bots": bots, "rooms": rooms, "plans": plans}
	if len(workflows) > 0 {
		out["workflows"] = workflows
	}
	return out
}

func firstNonNilAny(value, fallback any) any {
	if value == nil {
		return fallback
	}
	return value
}

// mapWorkflow maps a workflow's owners (workflow-file.js mapWorkflow).
func mapWorkflow(flow object, owners map[string]string) object {
	nodes := []any{}
	for _, node := range objects(flow["nodes"]) {
		mapped := owners[str(node["ownerId"])]
		if mapped == "" {
			throwRefused("请选择每个工作流节点的负责人。")
		}
		nodes = append(nodes, object{"id": node["id"], "title": node["title"], "criteria": node["criteria"], "ownerId": mapped, "join": node["join"]})
	}
	edges := []any{}
	for _, edge := range objects(flow["edges"]) {
		mapped := object{"from": edge["from"], "to": edge["to"], "when": edge["when"]}
		if str(edge["when"]) != "accepted" {
			mapped["value"] = edge["value"]
		}
		edges = append(edges, mapped)
	}
	return object{"name": flow["name"], "nodes": nodes, "edges": edges}
}

// exportTemplate is team-workspace.templateExport.
func (b *board) exportTemplate(roomID string) (object, error) {
	env := b.env()
	var rooms []object
	for _, id := range env.roomOrder {
		room := env.rooms[id]
		if roomID != "" && str(room["id"]) != roomID {
			continue
		}
		ok := true
		for _, member := range strs(room["members"]) {
			ok = ok && env.member(member) != nil
		}
		if ok {
			rooms = append(rooms, room)
		}
	}
	if roomID != "" && len(rooms) == 0 {
		return nil, refused("群组不存在。")
	}
	ids := map[string]string{}
	var bots []any
	var full map[string]object
	b.r.read(func(st *teamState) {
		full = map[string]object{}
		for _, bot := range st.all("bots") {
			full[str(bot["id"])] = cloneValue(pick(bot, []string{"id", "name", "role", "instructions", "godbotRequestedSkills", "private"}))
		}
	})
	for _, bot := range env.visibleBots {
		if roomID != "" && !slices.Contains(strs(rooms[0]["members"]), str(bot["id"])) {
			continue
		}
		ref := "bot-" + strconvItoa(int64(len(ids)))
		ids[str(bot["id"])] = ref
		info := full[str(bot["id"])]
		bots = append(bots, object{"ref": ref, "name": info["name"], "role": str(info["role"]), "instructions": str(info["instructions"]),
			"skills": nonNilList(info["godbotRequestedSkills"])})
	}
	var roomRows []any
	for i, room := range rooms {
		ids[str(room["id"])] = "room-" + strconvItoa(int64(i))
	}
	for _, room := range rooms {
		var members []any
		for _, m := range strs(room["members"]) {
			members = append(members, ids[m])
		}
		row := object{"ref": ids[str(room["id"])], "name": room["name"], "members": members, "mode": room["mode"]}
		if admin := ids[str(room["admin"])]; admin != "" {
			row["admin"] = admin
		}
		roomRows = append(roomRows, row)
	}
	var workflows []any
	err := b.transact(func(t *btx) {
		for _, flow := range t.all("workflows") {
			if str(flow["teamId"]) != botWorkspaceID {
				continue
			}
			all := true
			for _, node := range objects(flow["nodes"]) {
				all = all && ids[str(node["ownerId"])] != ""
			}
			if all {
				workflows = append(workflows, mapWorkflow(flow, ids))
			}
		}
	})
	if err != nil {
		return nil, err
	}
	var result object
	err = catch(func() {
		result = normalizeTemplate(plainNumbers(cloneValue(object{"format": teamTemplateFormat, "bots": nonNilAnyList(bots),
			"rooms": nonNilAnyList(roomRows), "plans": []any{}, "workflows": nonNilAnyList(workflows)})))
	})
	return result, err
}

func nonNilAnyList(list []any) []any {
	if list == nil {
		return []any{}
	}
	return list
}

func freeName(base string, taken []string, max int) string {
	used := map[string]bool{}
	for _, name := range taken {
		used[strings.ToLower(name)] = true
	}
	name := base
	for index := 1; used[strings.ToLower(name)]; {
		index++
		suffix := " " + strconvItoa(int64(index))
		name = utf16Head(base, max-len(suffix)) + suffix
	}
	return name
}

// importTemplate is team-workspace.templateImport: the Bots and groups are made
// once per request ID, then the workflows saved over them.
func (b *board) importTemplate(ctx context.Context, input any, requestID string) (any, error) {
	if !regexp.MustCompile(`^[\da-fA-F-]{36}$`).MatchString(requestID) {
		return nil, refused("缺少有效的模板导入 ID。")
	}
	var data object
	if err := catch(func() { data = normalizeTemplate(input) }); err != nil {
		return nil, err
	}
	templateImports.Lock()
	defer templateImports.Unlock()
	sum := sha256.Sum256(jsonText(data))
	digest := hex.EncodeToString(sum[:])
	id := "template/" + requestID
	var imported object
	b.mu.Lock()
	err := b.transact(func(t *btx) {
		imported = t.get("teamTemplateImports", id)
		if imported != nil && str(imported["fingerprint"]) != digest {
			throwRefused("此导入 ID 已用于另一份模板。")
		}
		if imported == nil {
			imported = t.put("teamTemplateImports", object{"id": id, "fingerprint": digest, "nonce": b.r.cfg.NewID()})
		}
	})
	b.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if yes(imported["complete"]) {
		return imported["result"], nil
	}
	mapping := object{}
	entries := append(append([]object{}, objects(data["bots"])...), objects(data["rooms"])...)
	for _, entry := range entries {
		origin := "godbot/template/" + str(imported["nonce"]) + "/" + str(entry["ref"])
		room := entry["members"] != nil
		var found string
		var names []string
		b.r.read(func(st *teamState) {
			kind := "bots"
			if room {
				kind = "rooms"
			}
			for _, row := range st.all(kind) {
				names = append(names, str(row["name"]))
				if str(row["godbotOrigin"]) == origin {
					found = str(row["id"])
				}
			}
		})
		if found == "" {
			var created object
			var err error
			if room {
				max := 60
				var members []any
				for _, m := range strs(entry["members"]) {
					members = append(members, mapping[m])
				}
				body := object{"name": freeName(str(entry["name"]), names, max), "members": members, "mode": entry["mode"]}
				if admin := str(entry["admin"]); admin != "" {
					body["admin"] = mapping[admin]
				}
				created, err = b.r.createRoom(ctx, body)
			} else {
				created, err = b.r.createBot(ctx, botOptions{name: freeName(str(entry["name"]), names, 40), role: str(entry["role"]),
					instructions: str(entry["instructions"])})
			}
			if err != nil {
				return nil, err
			}
			found = str(created["id"])
			kind := "bots"
			if room {
				kind = "rooms"
			}
			_ = b.r.change(ctx, func(st *teamState) error {
				if row := st.entity(kind, found); row != nil {
					row["godbotOrigin"] = origin
					if !room {
						row["godbotRequestedSkills"] = entry["skills"]
					}
					st.touchEntity(kind, found)
				}
				return nil
			})
		}
		mapping[str(entry["ref"])] = found
	}
	owners := map[string]string{}
	for ref, botID := range mapping {
		owners[ref] = str(botID)
	}
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	env := b.env()
	var result object
	err = b.transact(func(t *btx) {
		workflows := []any{}
		for _, flow := range objects(data["workflows"]) {
			req := mapWorkflow(flow, owners)
			req["teamId"] = botWorkspaceID
			workflows = append(workflows, b.saveWorkflow(t, env, req)["id"])
		}
		skills := []any{}
		for _, bot := range objects(data["bots"]) {
			for _, skill := range strs(bot["skills"]) {
				skills = append(skills, object{"botId": mapping[str(bot["ref"])], "skill": skill})
			}
		}
		result = object{"mapping": mapping, "plans": []any{}, "workflows": workflows, "skills": skills}
		t.update("teamTemplateImports", id, object{"complete": true, "result": result})
	})
	return result, err
}

// template serves the team-workspace.template* actions.
func (b *board) template(ctx context.Context, req object) (any, error) {
	switch str(req["action"]) {
	case "team-workspace.templateExport":
		return b.exportTemplate(str(req["roomId"]))
	case "team-workspace.templatePreview":
		var out object
		err := catch(func() { out = normalizeTemplate(req["template"]) })
		return out, err
	case "team-workspace.templateImport":
		return b.importTemplate(ctx, req["template"], str(req["requestId"]))
	case "team-workspace.templatePlans":
		var plans []any
		b.r.read(func(st *teamState) {
			drafts := obj(st.fields["godbotPlanDrafts"])
			for _, key := range sortedKeysOf(drafts) {
				plans = append(plans, cloneValue(drafts[key]))
			}
		})
		return nonNilAnyList(plans), nil
	}
	return nil, refusal{"bot/unavailable", "This Godbot host does not run " + str(req["action"]) + " yet."}
}
