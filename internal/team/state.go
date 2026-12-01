package team

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
)

var colors = []string{"deepseek", "blue", "violet", "orange", "green", "magenta", "cyan", "red", "yellow", "brown",
	"gray", "black", "aurora", "charcoal", "graphite", "rose", "sky", "tangerine", "cobalt"}

type chatPart struct {
	id        string
	startedAt any
	endedAt   int64
	cut       bool
}

func currentPart(bot object) string { return firstString(bot["sessionId"], bot["id"]) }

func partsFor(entity object, segmentKey string, currentID string) []chatPart {
	parts := []chatPart{}
	start := nonNull(entity["threadStartedAt"], nonNull(entity["startedAt"], entity["createdAt"]))
	for _, segment := range objects(entity[segmentKey]) {
		id := str(segment["sessionId"])
		if id != "" {
			parts = append(parts, chatPart{
				id: id, startedAt: start, endedAt: number(segment["endedAt"]),
				cut: yes(segment["manual"]) || yes(segment["cut"]) || str(segment["fallback"]) == "manual",
			})
			start = nonNull(segment["endedAt"], start)
		}
	}
	if currentID != "" {
		parts = append(parts, chatPart{id: currentID, startedAt: start})
	}
	return parts
}

func botThreads(bot object) [][]chatPart {
	threads := [][]chatPart{partsFor(bot, "segments", currentPart(bot))}
	open := objects(bot["openParts"])
	for i := len(open) - 1; i >= 0; i-- {
		threads = append(threads, partsFor(open[i], "segments", str(open[i]["sessionId"])))
	}
	return threads
}

func allPartIDs(bot object) []string {
	result := []string{}
	for _, thread := range botThreads(bot) {
		for _, part := range thread {
			if !slices.Contains(result, part.id) {
				result = append(result, part.id)
			}
		}
	}
	return result
}

func floorOf(parts []chatPart, index int) int {
	for i := index - 1; i >= 0; i-- {
		if parts[i].cut {
			return i + 1
		}
	}
	return 0
}

func ownConversations(bot object) []object {
	live := []object{}
	type closedConversation struct {
		row     object
		endedAt int64
	}
	var archived []closedConversation
	for threadIndex, parts := range botThreads(bot) {
		ids := []string{}
		for index, part := range parts {
			ids = append(ids, part.id)
			atTip := index == len(parts)-1
			if !part.cut && !atTip {
				continue
			}
			row := object{"id": ids[0], "head": part.id, "parts": ids}
			if atTip {
				if threadIndex == 0 {
					row["current"] = true
				} else {
					row["background"] = true
				}
				live = append(live, row)
			} else {
				archived = append(archived, closedConversation{row, part.endedAt})
			}
			ids = []string{}
		}
	}
	sort.SliceStable(archived, func(i, j int) bool { return archived[i].endedAt > archived[j].endedAt })
	for _, row := range archived {
		live = append(live, row.row)
	}
	return live
}

func avatarRef(image string) string {
	digest := sha256.Sum256([]byte(image))
	return hex.EncodeToString(digest[:8])
}

func avatar(ws *workspace, id string) Reply {
	bot := ws.entity("bots", id)
	if bot == nil {
		return Failure("bot/not-found", "Unknown Bot")
	}
	image := str(obj(bot["avatar"])["image"])
	var ref any
	if image != "" {
		ref = avatarRef(image)
	}
	return Success(object{"botId": id, "image": textOrNil(image), "ref": ref})
}

func projectBots(v *readView, ws *workspace, avatarRefs, sessionOrder bool) []object {
	out := []object{}
	var started map[string]int64
	if sessionOrder {
		started = map[string]int64{}
		for _, row := range v.rowMap(v.db, "SELECT id, created_at FROM sessions") {
			started[str(row["id"])] = number(row["created_at"])
		}
	}
	for _, bot := range ws.all("bots") {
		row := clone(bot)
		delete(row, "segments")
		delete(row, "kickoff")
		delete(row, "openParts")
		delete(row, "failoverHistory")
		row["sessionId"] = currentPart(bot)
		row["parts"] = partIDs(objects(bot["segments"]))
		row["conversations"] = ownConversations(bot)
		row["disabledSkills"] = nonNull(bot["disabledSkills"], []any{})
		if bot["kickoff"] != nil && bot["kickoff"] != false {
			row["waiting"] = true
		}
		if opens := objects(bot["openParts"]); len(opens) > 0 {
			parts := make([]object, 0, len(opens))
			for _, open := range opens {
				parts = append(parts, object{
					"sessionId": open["sessionId"], "startedAt": nonNull(open["startedAt"], 0),
					"parts": partIDs(objects(open["segments"])),
				})
			}
			row["openParts"] = parts
		}
		if history := objects(bot["failoverHistory"]); len(history) > 0 {
			items := make([]object, 0, min(12, len(history)))
			for _, e := range history[:min(12, len(history))] {
				items = append(items, selectKeys(e, "id", "kind", "sessionId", "from", "status", "target", "targetBotId", "targetSessionId", "roomId", "trigger", "at"))
			}
			row["failoverHistory"] = items
		}
		if avatarRefs {
			if image := str(obj(row["avatar"])["image"]); image != "" {
				photo := clone(obj(row["avatar"]))
				delete(photo, "image")
				photo["imageRef"] = avatarRef(image)
				row["avatar"] = photo
			}
		}
		if sessionOrder {
			id := str(bot["id"])
			ordered := append([]string{id}, allPartIDs(bot)...)
			sort.SliceStable(ordered, func(a, b int) bool {
				at := func(id string) int64 {
					if id == str(bot["id"]) {
						return -1
					}
					if n, ok := started[id]; ok {
						return n
					}
					return 9007199254740991
				}
				return at(ordered[a]) < at(ordered[b]) || at(ordered[a]) == at(ordered[b]) && ordered[a] < ordered[b]
			})
			row["partOrder"] = slices.Compact(ordered)
		}
		out = append(out, row)
	}
	return out
}

func partIDs(parts []object) []string {
	ids := []string{}
	for _, part := range parts {
		if id := str(part["sessionId"]); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func roomPart(room object) string { return firstString(room["sessionId"], room["id"]) }

func projectRooms(ws *workspace) []object {
	out := []object{}
	for _, room := range ws.all("rooms") {
		view := clone(room)
		for _, key := range []string{"log", "seen", "paused", "sessions", "segments", "parts"} {
			delete(view, key)
		}
		view["sessionId"] = roomPart(room)
		own := partIDs(objects(room["parts"]))
		view["ownParts"] = own
		parts := []string{}
		for _, member := range stringsOf(room["members"]) {
			if part := str(obj(room["sessions"])[member]); part != "" {
				parts = append(parts, part)
			}
		}
		for _, member := range stringsOf(room["members"]) {
			parts = append(parts, partIDs(objects(obj(room["segments"])[member]))...)
		}
		view["parts"] = append(parts, own...)
		log := objects(room["log"])
		for i := len(log) - 1; i >= 0; i-- {
			if _, present := log[i]["kind"]; present {
				continue
			}
			last := log[i]
			who, text := str(last["who"]), str(last["text"])
			if who != "" && who != "User" {
				text = who + "：" + text
			}
			view["lastAt"] = last["time"]
			view["preview"] = text
			break
		}
		out = append(out, view)
	}
	return out
}

func modelsKey(catalog []object, defaultModel string) string {
	keys := make([]string, 0, len(catalog))
	for _, entry := range catalog {
		row := []any{entry["ref"], yes(entry["needsKey"]), entry["reasoning"], entry["input"], entry["options"]}
		encoded, _ := json.Marshal(row)
		keys = append(keys, string(encoded))
	}
	return strings.Join(keys, ",") + "|" + defaultModel
}

func (s *Service) state(v *readView, body object) object {
	ws := v.workspace()
	catalog, defaultModel := v.catalog()
	key := modelsKey(catalog, defaultModel)
	revision := v.revision()
	seq := s.liveSeq.Load()
	liveKey := s.boot + ":" + strconv.FormatUint(seq, 10)
	live := s.liveView(v, ws)
	if since, ok := integer(body["since"]); ok && since == revision {
		if model, present := body["models"]; !present || str(model) == key {
			answer := object{"revision": revision, "unchanged": true, "liveKey": liveKey}
			if str(body["live"]) != liveKey {
				for field, value := range live {
					answer[field] = value
				}
			}
			return answer
		}
	}
	main := stringsOf(ws.fields["mainBotIds"])
	if id := str(ws.fields["mainBotId"]); len(main) == 0 && id != "" {
		main = []string{id}
	}
	answer := object{
		"revision": revision, "workspaceId": ws.fields["workspaceId"], "mainBotId": textOrNil(first(main)), "mainBotIds": main,
		"bots": projectBots(v, ws, str(body["avatars"]) == "ref", yes(body["sessionOrder"])), "rooms": projectRooms(ws),
		"privateArchives": nonNull(ws.fields["privateArchives"], []any{}), "sections": nonNull(ws.fields["sections"], []any{}),
		"agents": ws.all("agents"), "colors": colors, "models": catalog, "defaultModel": textOrNil(defaultModel),
		"profileDefaultModel": textOrNil(defaultModel), "modelsKey": key, "liveKey": liveKey,
		"permissions": permissionView(v), "prefs": nonNull(ws.fields["prefs"], object{}),
		"browser": s.config.BrowserViews, "memory": v.memoryEnabled(),
		"learningAvailable": object{"skills": false, "agentsMd": false}, "botGoals": goalViews(ws),
		"capabilities": ws.all("capabilities"), "im": imView(ws), "computer": computerView(ws),
	}
	for _, field := range []string{"exchangeTurns", "questions", "views", "closedCards", "secretRequests", "connectorRequests", "mailRequests"} {
		answer[field] = nonNull(ws.fields[field], object{})
	}
	for field, value := range live {
		answer[field] = value
	}
	return answer
}

func (s *Service) liveView(v *readView, ws *workspace) object {
	view := object{}
	for _, name := range []string{"activity", "partsRunning", "nativeTerminals", "newSessions", "emptyParts", "partTitles",
		"partActivity", "memoryNews", "memoryReviews", "learning", "learningSettled", "connectors", "capabilityStatuses",
		"botGoalWaits", "imStatus", "imVia", "computerLive", "browserHolds", "btwCards", "sideChats"} {
		view[name] = object{}
	}
	view["phone"] = phoneView(v)
	view["readOnly"] = readOnlyReason
	view["secretStore"] = s.secretStatus(v)
	view["secrets"] = s.secretMetadata(v)
	view["work"] = object{"approvals": []any{}, "background": object{}, "bots": object{}, "delegated": object{}, "rooms": object{}, "steered": object{}, "turns": object{}, "waiting": object{}}
	return view
}

func (v *readView) memoryEnabled() bool {
	on := v.setting("host-features")["memory"]
	return on != false
}

func imView(ws *workspace) object {
	connections := []object{}
	for _, entry := range ws.all("im") {
		connections = append(connections, selectKeys(entry, "id", "platform", "name", "target", "targetId", "enabled", "paused", "createdAt"))
	}
	return object{"connections": connections, "platforms": []string{"telegram", "weixin", "feishu", "dingtalk", "wecom", "qq", "discord", "slack"}}
}

func phoneView(v *readView) object {
	view := object{"on": false, "pairing": nil, "phones": []any{}, "pushAvailable": false, "pushEnabled": true, "server": "", "status": "off"}
	saved := v.setting("phone")
	phones := []object{}
	for _, entry := range objects(saved["phones"]) {
		phones = append(phones, selectKeys(entry, "id", "name", "pairedAt", "lastSeen", "available", "deviceId"))
	}
	view["phones"] = phones
	for _, key := range []string{"server", "pushEnabled"} {
		if value, ok := saved[key]; ok {
			view[key] = value
		}
	}
	return view
}

func goalViews(ws *workspace) object {
	out := object{}
	for _, goal := range ws.all("botGoals") {
		if id := str(goal["anchor"]); id != "" {
			out[id] = goal
		}
	}
	return out
}
