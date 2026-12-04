package team

import (
	"crypto/sha256"
	"encoding/hex"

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

func projectBots(v *readView, ws *workspace, tails map[string]object, avatarRefs, sessionOrder bool) []object {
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
		if route := strings.SplitN(firstString(bot["model"], bot["appliedModel"]), "/", 2)[0]; strings.HasPrefix(route, "local-") {
			row["engine"] = route
		}
		for key, value := range tails[currentPart(bot)] {
			row[key] = value
		}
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
			ordered := allPartIDs(bot)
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

func projectRooms(v *readView, ws *workspace) []object {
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
		// The old host lists the stored session entries in document order.
		// The membership array can be reordered independently.
		for _, session := range v.rowMap(v.db, `SELECT member.value AS part FROM entities
			JOIN json_each(entities.data,'$.sessions') AS member
			WHERE kind='rooms' AND entities.id=? ORDER BY member.id`, room["id"]) {
			if part := str(session["part"]); part != "" {
				parts = append(parts, part)
			}
		}
		for _, segment := range v.rowMap(v.db, `SELECT json_extract(segment.value,'$.sessionId') AS part FROM entities
			JOIN json_each(entities.data,'$.segments') AS member JOIN json_each(member.value) AS segment
			WHERE kind='rooms' AND entities.id=? ORDER BY member.id, segment.id`, room["id"]) {
			if part := str(segment["part"]); part != "" {
				parts = append(parts, part)
			}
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
		keys = append(keys, string(encodeJSJSON(row)))
	}
	return strings.Join(keys, ",") + "|" + defaultModel
}

func (s *Service) state(v *readView, body object) object {
	ws := v.workspace()
	catalog, defaultModel := v.catalog()
	key := modelsKey(catalog, defaultModel)
	agentRouting := yes(body["agentRouting"])
	if agentRouting {
		v.markRoutingModels(catalog)
	}
	revision := v.revision()
	if yes(body["sessionOrder"]) {
		s.activityLoaded.Store(true)
	}
	history := s.conversationHistory(revision)
	live := s.liveView(v, ws, history)
	// Digest the same live state for old and new clients, so polling from
	// both does not keep invalidating their live cursor.
	live["agentRoutes"] = v.agentRoutes()
	digest := sha256.Sum256(encodeJSJSON(live))
	if !agentRouting {
		delete(live, "agentRoutes")
	}
	s.liveMu.Lock()
	if digest != s.liveDigest {
		s.liveDigest = digest
		s.liveSeq++
	}
	liveKey := s.liveRun + ":" + strconv.FormatUint(s.liveSeq, 10)
	s.liveMu.Unlock()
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
	privateArchives := []object{}
	for _, archive := range objects(ws.fields["privateArchives"]) {
		privateArchives = append(privateArchives, selectKeys(archive, "id", "name", "workDir"))
	}
	answer := object{
		"revision": revision, "workspaceId": ws.fields["workspaceId"], "mainBotId": textOrNil(first(main)), "mainBotIds": main,
		"bots": projectBots(v, ws, history.tails, str(body["avatars"]) == "ref", yes(body["sessionOrder"])), "rooms": projectRooms(v, ws),
		"privateArchives": privateArchives, "sections": nonNull(ws.fields["sections"], []any{}),
		"agents": ws.all("agents"), "colors": colors, "models": catalog, "defaultModel": textOrNil(defaultModel),
		"profileDefaultModel": textOrNil(defaultModel), "modelsKey": key, "liveKey": liveKey,
		"permissions": permissionView(v), "prefs": nonNull(ws.fields["prefs"], object{}),
		"browser": s.config.BrowserViews, "memory": v.memoryEnabled(),
		"learningAvailable": learningAvailable(v), "botGoals": goalViews(v),
		"capabilities": capabilityLibrary(ws), "im": imView(ws), "computer": computerView(ws),
	}
	if agentRouting {
		answer["agentRoutingAvailable"] = true
	}
	answer["btwCards"], answer["sideChats"] = botStateFiles(v, ws)
	for _, field := range []string{"exchangeTurns", "questions", "views", "closedCards", "secretRequests", "connectorRequests", "mailRequests"} {
		answer[field] = nonNull(ws.fields[field], object{})
	}
	for field, value := range live {
		answer[field] = value
	}
	return answer
}

func (s *Service) liveView(v *readView, ws *workspace, history historyView) object {
	view := object{}
	for _, name := range []string{"activity", "partsRunning", "nativeTerminals", "newSessions", "emptyParts", "partTitles",
		"partActivity", "memoryNews", "botGoalWaits", "imStatus", "imVia", "browserHolds"} {
		view[name] = object{}
	}
	view["memoryReviews"] = 0
	view["computerLive"] = object{"asks": object{}, "bots": object{}, "cursors": []any{}, "holds": object{}, "leases": []any{}}
	view["learning"], view["learningSettled"] = learningViews(v, ws)
	view["connectors"] = connectorView(v, ws)
	for key, value := range history.fields {
		if key == "partActivity" && !s.activityLoaded.Load() {
			continue
		}
		view[key] = value
	}
	statuses := object{}
	for _, bot := range ws.all("bots") {
		statuses[str(bot["id"])] = object{}
	}
	view["capabilityStatuses"] = statuses
	if s.config.Phone != nil {
		view["phone"] = s.config.Phone.View()
	} else {
		view["phone"] = phoneView(v)
	}
	view["readOnly"] = s.readOnlyValue()
	view["secretStore"], view["secrets"] = s.secretViews(v)
	view["work"] = object{"approvals": []any{}, "background": object{}, "bots": object{}, "delegated": object{}, "rooms": object{}, "steered": object{}, "turns": object{}, "waiting": object{}}
	if w := s.config.Writer; w != nil {
		for field, value := range w.Live() {
			view[field] = value
		}
	}
	return view
}

func (v *readView) memoryEnabled() bool {
	on := v.setting("host-features")["memory"]
	return on != false
}

func imView(ws *workspace) object {
	saved := obj(obj(ws.fields["im"])["connections"])
	connections := make([]object, 0, len(saved))
	for id, value := range saved {
		entry := obj(value)
		if id == "" || str(entry["id"]) != id {
			continue
		}
		connections = append(connections, IMConnectionView(entry))
	}
	if len(saved) == 0 {
		for _, entry := range ws.all("im") {
			connections = append(connections, selectKeys(entry, "id", "platform", "name", "target", "targetId", "enabled", "paused", "createdAt"))
		}
	}
	sort.SliceStable(connections, func(i, j int) bool {
		left, right := number(connections[i]["createdAt"]), number(connections[j]["createdAt"])
		if left != right {
			return left < right
		}
		return str(connections[i]["id"]) < str(connections[j]["id"])
	})
	return object{"connections": connections, "platforms": []string{"telegram", "weixin", "feishu", "dingtalk", "wecom", "qq", "discord", "slack"}}
}

// IMConnectionView projects the public view for both team state and connection
// updates. Secret references expose field names, never vault item names or values.
func IMConnectionView(entry map[string]any) map[string]any {
	public := imConnectionSettings(str(entry["platform"]))
	config := obj(entry["settings"])
	settings := object{}
	for _, key := range public {
		if text, ok := config[key].(string); ok {
			settings[key] = text
		}
	}
	references := obj(entry["secrets"])
	secretFields := make([]string, 0, len(references))
	for name := range references {
		secretFields = append(secretFields, name)
	}
	sort.Strings(secretFields)
	chats := obj(entry["chats"])
	if chats == nil {
		chats = object{}
	}
	var account any
	if values := obj(entry["account"]); values != nil {
		account = selectKeys(values, "id", "name")
	}
	return object{
		"id": entry["id"], "platform": entry["platform"], "account": account, "botId": entry["botId"],
		"settings": settings, "secrets": secretFields, "enabled": entry["enabled"] != false,
		"paired": append([]object{}, objects(entry["paired"])...), "requests": append([]object{}, objects(entry["requests"])...),
		"chats": chats, "createdAt": entry["createdAt"],
	}
}

// The versioned JS IM configuration stored public settings and secret
// references separately. Limit imports to the existing public settings.
func imConnectionSettings(platform string) []string {
	switch platform {
	case "feishu":
		return []string{"domain", "appId"}
	case "dingtalk":
		return []string{"clientId"}
	case "wecom":
		return []string{"botId"}
	case "qq":
		return []string{"appId"}
	case "weixin":
		return []string{"ilinkBotId", "baseUrl"}
	default:
		return nil
	}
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

func goalViews(v *readView) object {
	ws := v.workspace()
	out := object{}
	for _, bot := range ws.all("bots") {
		id := str(bot["id"])
		for _, conversation := range ownConversations(bot) {
			goal := ws.entity("botGoals", str(conversation["id"]))
			if goal == nil || str(goal["botId"]) != id {
				continue
			}
			result := formatBotGoal(ws, goal, conversation)
			for _, part := range stringsOf(conversation["parts"]) {
				out[part] = result
			}
		}
	}
	return out
}

// capabilityLibrary is state.capabilities.items as a list (capabilities.js
// libraryView): the items in the order they were first saved.
func capabilityLibrary(ws *workspace) []object {
	items := obj(obj(ws.fields["capabilities"])["items"])
	if items == nil {
		return objects(obj(ws.fields["capabilities"])["items"])
	}
	out := []object{}
	for _, value := range items {
		if item := obj(value); item != nil {
			out = append(out, item)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := number(out[i]["createdAt"]), number(out[j]["createdAt"])
		if a != b {
			return a < b
		}
		return str(out[i]["name"]) < str(out[j]["name"])
	})
	return out
}
