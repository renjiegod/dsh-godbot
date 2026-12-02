package host

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Planning fields, board settings and the relations between work items: a port of
// src/host/work-board-planning.js and src/team/work-board-planning.js.

var (
	boardIDPattern   = regexp.MustCompile(`^GB-[1-9][0-9]{0,14}$`)
	datePattern      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	propertyPattern  = regexp.MustCompile(`^property/[\w-]{1,64}$`)
	settingKinds     = map[string]string{"status": "boardStatuses", "property": "boardProperties", "view": "boardViews"}
	boardPriorities  = map[string]bool{"0": true, "1": true, "2": true, "3": true, "4": true}
	planningKeys     = []string{"description", "labels", "startDate", "dueDate", "statusId", "assignee", "parent", "stage", "blockedBy", "duplicateOf", "customValues"}
	propertyTypes    = map[string]bool{"text": true, "number": true, "select": true, "multiSelect": true, "date": true, "checkbox": true, "url": true, "person": true, "people": true, "textList": true, "urlList": true}
	boardLayoutNames = map[string]bool{"board": true, "list": true, "table": true, "swimlane": true, "gantt": true}
	boardSortNames   = map[string]bool{"priority": true, "updated": true, "dueDate": true, "startDate": true, "title": true}
	statusPhases     = map[string]bool{"todo": true, "doing": true, "attention": true, "review": true, "done": true, "history": true}
)

var manualStatuses = map[string]object{
	"backlog":   {"name": "Backlog", "phase": "todo"},
	"todo":      {"name": "To do", "phase": "todo"},
	"doing":     {"name": "In progress", "phase": "doing"},
	"attention": {"name": "Blocked", "phase": "attention"},
	"review":    {"name": "Awaiting review", "phase": "review"},
	"done":      {"name": "Done", "phase": "done"},
	"cancelled": {"name": "Cancelled", "phase": "history"},
}

func planningDefault(key string) any {
	switch key {
	case "labels", "blockedBy":
		return []any{}
	case "stage":
		return float64(0)
	case "customValues":
		return object{}
	}
	return ""
}

// planningFields is a card's planning fields with their defaults.
func planningFields(meta object) object {
	out := object{}
	for _, key := range planningKeys {
		if value, ok := meta[key]; ok && value != nil {
			out[key] = value
		} else {
			out[key] = planningDefault(key)
		}
	}
	return out
}

func cleanText(value any, max int) string {
	s, ok := value.(string)
	if !ok {
		return ""
	}
	return utf16Head(strings.TrimSpace(strings.ReplaceAll(s, "\x00", "")), max)
}

func invalidPlanning(message string) { throwRefused(message) }

func planningDate(value any) string {
	if value == nil || value == "" {
		return ""
	}
	s, ok := value.(string)
	if !ok || !datePattern.MatchString(s) {
		invalidPlanning("Enter a valid date (YYYY-MM-DD).")
	}
	at, err := time.Parse("2006-01-02", s)
	if err != nil || at.Format("2006-01-02") != s {
		invalidPlanning("Enter a valid date (YYYY-MM-DD).")
	}
	return s
}

func planningTexts(value any, size, max int) []string {
	list, ok := value.([]any)
	if !ok || len(list) > size {
		invalidPlanning("A field has too many entries or is too long.")
	}
	out := []string{}
	seen := map[string]bool{}
	for _, item := range list {
		s, ok := item.(string)
		if !ok || utf16Length(s) > max {
			invalidPlanning("A field has too many entries or is too long.")
		}
		if text := cleanText(s, max); text != "" && !seen[text] {
			seen[text] = true
			out = append(out, text)
		}
	}
	return out
}

func planningBoardID(value any) string {
	if value == nil || value == "" {
		return ""
	}
	s, ok := value.(string)
	if !ok || !boardIDPattern.MatchString(s) {
		invalidPlanning("Choose a valid work item.")
	}
	return s
}

func planningLink(value string) string {
	u, err := url.Parse(value)
	if err != nil || u.Scheme == "" {
		invalidPlanning("Enter a valid link.")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		invalidPlanning("Links must use HTTP or HTTPS.")
	}
	return value
}

func propertyValue(def object, value any, people []object) (any, bool) {
	if value == nil || value == "" {
		return nil, false
	}
	switch str(def["kind"]) {
	case "text":
		return cleanText(value, 4000), true
	case "number":
		if _, ok := value.(float64); !ok {
			invalidPlanning("Enter a valid number.")
		}
		return value, true
	case "checkbox":
		if _, ok := value.(bool); !ok {
			invalidPlanning("Choose yes or no.")
		}
		return value, true
	case "date":
		return planningDate(value), true
	case "url":
		return planningLink(cleanText(value, 2048)), true
	case "textList":
		return anyStrings(planningTexts(value, 30, 500)), true
	case "urlList":
		list := planningTexts(value, 30, 2048)
		for _, item := range list {
			planningLink(item)
		}
		return anyStrings(list), true
	case "select":
		if s, ok := value.(string); !ok || !slices.Contains(strs(def["options"]), s) {
			invalidPlanning("Choose one of the options of this property.")
		}
		return value, true
	case "multiSelect":
		items := planningTexts(value, 30, 100)
		for _, item := range items {
			if !slices.Contains(strs(def["options"]), item) {
				invalidPlanning("Choose one of the options of this property.")
			}
		}
		return anyStrings(items), true
	case "person":
		if !slices.ContainsFunc(people, func(p object) bool { return p["id"] == value }) {
			invalidPlanning("Choose a valid member.")
		}
		return value, true
	case "people":
		ids := planningTexts(value, 30, 210)
		for _, id := range ids {
			if !slices.ContainsFunc(people, func(p object) bool { return p["id"] == id }) {
				invalidPlanning("Choose a valid member.")
			}
		}
		return anyStrings(ids), true
	}
	return nil, false
}

// boardCatalog is the board settings and the owners a viewer can pick.
func (t *btx) boardCatalog(env *boardEnv) object {
	rows := func(collection string) []any {
		out := []any{}
		for _, row := range t.rows("SELECT data FROM records WHERE collection=? ORDER BY seq", collection) {
			if value := parseObject(row["data"]); value != nil {
				out = append(out, value)
			}
		}
		return out
	}
	assignees := []any{object{"id": "person/owner", "name": "Workspace owner", "kind": "person"}}
	for _, raw := range rows("humanPeople") {
		p := obj(raw)
		if !yes(p["disabled"]) && !yes(p["revoked"]) && p["revokedAt"] == nil && str(p["id"]) != "" && str(p["name"]) != "" {
			assignees = append(assignees, object{"id": "person/" + str(p["id"]), "name": p["name"], "kind": "person"})
		}
	}
	for _, bot := range env.visibleBots {
		assignees = append(assignees, object{"id": "bot/" + str(bot["id"]), "name": bot["name"], "kind": "bot"})
	}
	for _, room := range env.visibleRooms {
		assignees = append(assignees, object{"id": "room/" + str(room["id"]), "name": room["name"], "kind": "room"})
	}
	return object{"statuses": rows("boardStatuses"), "properties": rows("boardProperties"), "views": rows("boardViews"), "assignees": assignees}
}

func statusFor(id string, statuses []any) object {
	if status, ok := manualStatuses[id]; ok {
		return status
	}
	for _, raw := range statuses {
		if status := obj(raw); str(status["id"]) == id {
			return status
		}
	}
	return nil
}

// editPlanning applies planning fields of req to meta (editPlanning).
func editPlanning(meta, req object, rowKind, phase string, catalog object) {
	for _, key := range []string{"description", "startDate", "dueDate", "labels", "statusId", "assignee"} {
		value, ok := req[key]
		if !ok {
			continue
		}
		switch key {
		case "description":
			meta["description"] = cleanText(value, 16000)
		case "labels":
			meta["labels"] = anyStrings(planningTexts(value, 30, 64))
		case "startDate", "dueDate":
			meta[key] = planningDate(value)
		case "statusId":
			id := cleanText(value, 64)
			var status object
			if id != "" {
				status = statusFor(id, objectsAny(catalog["statuses"]))
			}
			if id != "" && (status == nil || (yes(status["archived"]) && str(meta["statusId"]) != id)) {
				invalidPlanning("Choose a valid task status.")
			}
			if status != nil && rowKind != "draft" && str(status["phase"]) != phase {
				invalidPlanning("The status of assigned work follows its current run and review.")
			}
			meta["statusId"] = id
			meta["statusPhase"] = str(status["phase"])
		case "assignee":
			id := cleanText(value, 210)
			if id != "" && !slices.ContainsFunc(objects(catalog["assignees"]), func(a object) bool { return str(a["id"]) == id }) {
				invalidPlanning("Choose an owner you can access.")
			}
			if rowKind != "draft" && str(meta["assignee"]) != id {
				invalidPlanning("Use Transfer to change the owner of assigned work.")
			}
			meta["assignee"] = id
			if rowKind == "draft" {
				if bot, ok := strings.CutPrefix(id, "bot/"); ok {
					meta["owner"] = bot
				} else {
					meta["owner"] = nil
				}
			}
		}
	}
	if start, due := str(meta["startDate"]), str(meta["dueDate"]); start != "" && due != "" && start > due {
		invalidPlanning("The start date cannot be after the due date.")
	}
	if value, ok := req["priority"]; ok {
		key := ""
		switch v := value.(type) {
		case float64:
			if v == float64(int64(v)) {
				key = strconvItoa(int64(v))
			}
		case string:
			key = v
		}
		if !boardPriorities[key] {
			invalidPlanning("Choose a valid priority.")
		}
		meta["priority"] = float64(key[0] - '0')
	}
	if req["addLabels"] != nil || req["removeLabels"] != nil {
		labels := append([]string{}, strs(meta["labels"])...)
		add := []any{}
		if req["addLabels"] != nil {
			add = anyStrings(planningTexts(req["addLabels"], 30, 64))
		}
		for _, label := range add {
			if !slices.Contains(labels, label.(string)) {
				labels = append(labels, label.(string))
			}
		}
		if req["removeLabels"] != nil {
			for _, label := range planningTexts(req["removeLabels"], 30, 64) {
				labels = slices.DeleteFunc(labels, func(s string) bool { return s == label })
			}
		}
		meta["labels"] = anyStrings(planningTexts(anyStrings(labels), 30, 64))
	}
	if raw, ok := req["customValues"]; ok && raw != nil {
		values, isObject := raw.(map[string]any)
		if !isObject {
			invalidPlanning("Invalid custom property.")
		}
		next := object{}
		for key, value := range obj(meta["customValues"]) {
			next[key] = value
		}
		var people []object
		for _, a := range objects(catalog["assignees"]) {
			if str(a["kind"]) == "person" {
				people = append(people, a)
			}
		}
		for _, key := range sortedKeysOf(values) {
			var def object
			for _, p := range objects(catalog["properties"]) {
				if str(p["id"]) == key && !yes(p["archived"]) {
					def = p
				}
			}
			if def == nil {
				invalidPlanning("This custom property was deleted or archived.")
			}
			if value, ok := propertyValue(def, values[key], people); ok {
				next[key] = value
			} else {
				delete(next, key)
			}
		}
		meta["customValues"] = next
	}
	if value, ok := req["parent"]; ok {
		meta["parent"] = planningBoardID(value)
	}
	if value, ok := req["duplicateOf"]; ok {
		meta["duplicateOf"] = planningBoardID(value)
	}
	if value, ok := req["blockedBy"]; ok {
		list := []any{}
		for _, id := range planningTexts(value, 40, 18) {
			list = append(list, planningBoardID(id))
		}
		meta["blockedBy"] = list
	}
	if value, ok := req["stage"]; ok {
		stage, isInt := integer(value)
		if !isInt || stage < 0 || stage > 99 {
			invalidPlanning("A subtask stage must be 0–99.")
		}
		meta["stage"] = float64(stage)
	}
	if num(meta["stage"]) != 0 && str(meta["parent"]) == "" {
		invalidPlanning("Choose a parent work item before setting a stage.")
	}
}

func objectsAny(value any) []any {
	list, _ := value.([]any)
	return list
}

func strconvItoa(n int64) string {
	return strings.TrimPrefix(cardID(n), "GB-")
}

// viewFilters and viewDisplay normalize a saved view.
func viewFilters(value any) object {
	in := obj(value)
	out := object{}
	for key, limit := range map[string]int{"tab": 12, "search": 160, "owner": 200, "assignee": 210, "room": 200, "source": 16,
		"section": 200, "phase": 16, "statusId": 70, "label": 64, "priority": 1, "startBefore": 10, "dueBefore": 10,
		"property": 64, "propertyValue": 250} {
		if s, ok := in[key].(string); ok {
			out[key] = utf16Head(s, limit)
		}
	}
	out["sort"] = boardSortField(str(in["sort"]))
	return out
}

func boardSortField(kind string) string {
	if boardSortNames[kind] || propertyPattern.MatchString(kind) {
		return kind
	}
	return "priority"
}

func viewDisplay(value any) object {
	in := obj(value)
	layout := str(in["layout"])
	if !boardLayoutNames[layout] {
		layout = "board"
	}
	group := str(in["groupBy"])
	if !slices.Contains([]string{"phase", "assignee", "parent", "label", "priority", "source", "status"}, group) && !propertyPattern.MatchString(group) {
		group = "phase"
	}
	return object{"layout": layout, "groupBy": group}
}

// mutateBoardCatalog changes a board setting (statuses, properties, saved views).
func (b *board) mutateBoardCatalog(t *btx, req object) object {
	collection, ok := settingKinds[str(req["kind"])]
	if !ok {
		invalidPlanning("Unknown board setting.")
	}
	var prior object
	if id := str(req["id"]); id != "" {
		prior = t.require(collection, id)
	}
	if prior != nil && num(prior["revision"]) != num(req["revision"]) {
		invalidPlanning("The board settings were updated. Open them again.")
	}
	if str(req["op"]) == "remove" {
		if prior == nil {
			invalidPlanning("That setting was not found.")
		}
		if str(req["kind"]) == "view" {
			t.remove(collection, str(prior["id"]))
		} else {
			t.update(collection, str(prior["id"]), object{"archived": true, "revision": num(prior["revision"]) + 1})
		}
		return object{"id": prior["id"]}
	}
	id := str(prior["id"])
	if id == "" {
		id = b.r.cfg.NewID()
	}
	name := cleanText(req["name"], 70)
	if name == "" || slices.ContainsFunc(t.all(collection), func(entry object) bool {
		return str(entry["id"]) != id && !yes(entry["archived"]) && str(entry["name"]) == name
	}) {
		invalidPlanning("Enter a name that is not in use.")
	}
	fields := object{"id": id, "name": name, "revision": num(prior["revision"]) + 1, "archived": false}
	switch str(req["kind"]) {
	case "status":
		phase := str(req["phase"])
		if !statusPhases[phase] {
			invalidPlanning("Choose a status category.")
		}
		if prior != nil && str(prior["phase"]) != phase {
			invalidPlanning("The category of an existing status cannot change.")
		}
		fields["phase"] = phase
	case "property":
		kind := str(req["propertyType"])
		if !propertyTypes[kind] {
			invalidPlanning("Choose a property type.")
		}
		if prior != nil && str(prior["kind"]) != kind {
			invalidPlanning("The type of an existing property cannot change.")
		}
		fields["kind"] = kind
		if kind == "select" || kind == "multiSelect" {
			options := planningTexts(nonNilList(req["options"]), 40, 100)
			if len(options) == 0 {
				invalidPlanning("Add at least one option.")
			}
			fields["options"] = anyStrings(options)
		}
	case "view":
		fields["visibility"] = "private"
		if str(req["visibility"]) == "shared" {
			fields["visibility"] = "shared"
		}
		fields["filters"] = viewFilters(req["filters"])
		fields["display"] = viewDisplay(req["display"])
	}
	return t.put(collection, fields)
}

func nonNilList(value any) any {
	if value == nil {
		return []any{}
	}
	return value
}

// --- relations (BoardRelations) --------------------------------------------------

// cardByID is the card a GB id names, nil when none.
func (t *btx) cardByID(id string) *cardRow {
	n := cardNumber(id)
	if n == 0 {
		return nil
	}
	return t.card(n)
}

func (t *btx) cardsWhere(query string, args ...any) []*cardRow {
	var out []*cardRow
	for _, row := range t.rows("SELECT * FROM board_cards WHERE "+query, args...) {
		out = append(out, cardOf(row))
	}
	return out
}

func (b *board) childrenOf(t *btx, id string) []*cardRow {
	return t.cardsWhere("json_extract(meta,'$.parent')=? ORDER BY json_extract(meta,'$.stage'),number", id)
}

func (b *board) peers(t *btx, meta object) []string {
	if str(meta["parent"]) == "" || num(meta["stage"]) == 0 {
		return nil
	}
	var out []string
	for _, row := range b.childrenOf(t, str(meta["parent"])) {
		p := row.meta()
		if num(p["stage"]) > 0 && num(p["stage"]) < num(meta["stage"]) {
			out = append(out, cardID(row.number))
		}
	}
	return out
}

func (b *board) prerequisites(t *btx, row *cardRow, meta object) []string {
	out := append([]string{}, strs(meta["blockedBy"])...)
	out = append(out, b.peers(t, meta)...)
	if row.kind == "task" {
		for _, id := range strs(t.get("tasks", row.source)["dependsOn"]) {
			if reference := t.source("task", "", id); reference != nil {
				out = append(out, cardID(reference.number))
			}
		}
	}
	return uniqueOrdered(out)
}

func uniqueOrdered(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// visibleCard is a linked card the viewer may see (BoardRelations.visible).
func (b *board) visibleCard(t *btx, env *boardEnv, id string) object {
	row := t.cardByID(id)
	if row == nil || !env.cardAllowed(row) {
		return nil
	}
	summary := row.summary()
	return object{"id": id, "title": summary["title"], "phase": summary["phase"], "mark": summary["mark"], "stage": num(row.meta()["stage"])}
}

// pendingPrerequisites are the prerequisites of a card not settled yet.
func (b *board) pendingPrerequisites(t *btx, env *boardEnv, row *cardRow, meta object) []string {
	var task object
	if row.kind == "task" {
		task = t.get("tasks", row.source)
	}
	var out []string
	for _, id := range b.prerequisites(t, row, meta) {
		candidate := b.visibleCard(t, env, id)
		if candidate == nil {
			out = append(out, id)
			continue
		}
		if str(candidate["phase"]) == "done" {
			continue
		}
		source := t.cardByID(id)
		if str(candidate["mark"]) == "skipped" && task != nil && task["workflowInputs"] != nil && slices.Contains(strs(task["dependsOn"]), source.source) {
			continue
		}
		if str(candidate["mark"]) == "duplicate" {
			if original := b.visibleCard(t, env, str(source.meta()["duplicateOf"])); original != nil && str(original["phase"]) == "done" {
				continue
			}
		}
		out = append(out, id)
	}
	return out
}

// assertValid checks the links of a card's planning (BoardRelations.assertValid).
func (b *board) assertValid(t *btx, env *boardEnv, row *cardRow, meta, before object) {
	self := cardID(row.number)
	links := []string{str(meta["parent"]), str(meta["duplicateOf"])}
	links = append(links, strs(meta["blockedBy"])...)
	for _, id := range links {
		if id == "" {
			continue
		}
		if id == self {
			invalidPlanning("A work item cannot link to itself.")
		}
		if str(before["parent"]) != id && str(before["duplicateOf"]) != id && !slices.Contains(strs(before["blockedBy"]), id) {
			b.checkedRow(t, env, object{"id": id})
		}
	}
	seen := map[string]bool{self: true}
	for parent := str(meta["parent"]); parent != ""; {
		if seen[parent] {
			invalidPlanning("Parent and child work items cannot form a loop.")
		}
		seen[parent] = true
		next := t.cardByID(parent)
		parent = ""
		if next != nil {
			parent = str(next.meta()["parent"])
		}
	}
	if dup := str(meta["duplicateOf"]); dup != "" {
		original := t.cardByID(dup)
		if (original != nil && str(original.meta()["duplicateOf"]) != "") ||
			len(t.cardsWhere("json_extract(meta,'$.duplicateOf')=? LIMIT 1", self)) > 0 {
			invalidPlanning("A duplicate can point to only one original work item.")
		}
		if str(before["duplicateOf"]) == "" && row.kind != "draft" && !slices.Contains([]string{"done", "history"}, str(row.summary()["phase"])) {
			invalidPlanning("End the current assignment before marking this as a duplicate.")
		}
	}
	expanded, visiting := map[string]bool{}, map[string]bool{}
	var walk func(id string)
	walk = func(id string) {
		if visiting[id] {
			invalidPlanning("Prerequisites cannot form a loop.")
		}
		if expanded[id] {
			return
		}
		current := t.cardByID(id)
		if current == nil {
			return
		}
		visiting[id] = true
		linked := current.meta()
		for _, next := range b.prerequisites(t, current, linked) {
			walk(next)
		}
		if dup := str(linked["duplicateOf"]); dup != "" {
			walk(dup)
		}
		delete(visiting, id)
		expanded[id] = true
	}
	walk(self)
	for _, family := range uniqueOrdered([]string{str(meta["parent"]), str(before["parent"])}) {
		if family == "" {
			continue
		}
		for _, child := range b.childrenOf(t, family) {
			walk(cardID(child.number))
		}
	}
}

// savePlanning stores a card's meta and checks changed links.
func (b *board) savePlanning(t *btx, env *boardEnv, row *cardRow, before, meta object) {
	t.saveMeta(row.number, meta)
	for _, key := range []string{"parent", "stage", "blockedBy", "duplicateOf"} {
		if string(jsonText(before[key])) != string(jsonText(meta[key])) {
			b.assertValid(t, env, t.card(row.number), meta, before)
			return
		}
	}
}
