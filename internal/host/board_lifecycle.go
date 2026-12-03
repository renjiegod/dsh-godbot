package host

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// Work items a Bot opens and works on (src/host/work-board-lifecycle.js): kind
// "work" cards with a state machine (planned, queued, running, waiting, blocked,
// review, done, cancelled), bound to the turns that work on them. A step's input is
// bound to its card before the step runs (PreStep); the turn's events start it and
// end it; the work tools (work_open, work_link, work_context, work_progress,
// work_submit) open, read and report it. Everything here runs with board.mu held.

var workEdges = map[string]map[string]string{
	"planned":   {"queue": "queued", "wait": "waiting", "cancel": "cancelled"},
	"queued":    {"start": "running", "wait": "waiting", "block": "blocked", "cancel": "cancelled"},
	"running":   {"wait": "waiting", "block": "blocked", "report": "review", "cancel": "cancelled"},
	"waiting":   {"start": "running", "wait": "waiting", "queue": "queued", "block": "blocked", "report": "review", "cancel": "cancelled"},
	"blocked":   {"start": "running", "queue": "queued", "wait": "waiting", "block": "blocked", "cancel": "cancelled"},
	"review":    {"approve": "done", "queue": "queued", "wait": "waiting", "cancel": "cancelled"},
	"done":      {"reopen": "planned"},
	"cancelled": {"reopen": "planned"},
}

var workPhase = map[string]string{"planned": "todo", "queued": "todo", "running": "doing", "waiting": "attention",
	"blocked": "attention", "review": "review", "done": "done", "cancelled": "history"}
var workMarks = map[string]string{"planned": "draft", "queued": "queued", "running": "working", "waiting": "waiting",
	"blocked": "blocked", "review": "reported", "done": "accepted", "cancelled": "cancelled"}

const noWorkSession = "No available conversation for this work item."

var informative = regexp.MustCompile(`(?i)^(?:hi|hello|hey|good (?:morning|evening)|thanks(?: a lot)?|thank you|ok(?:ay)?|got it|understood|ack(?:nowledged)?|你好|您好|谢谢|感谢|好的?|收到|明白|知道了|辛苦了)[\s.!！。~～,，]*$`)
var promise = regexp.MustCompile(`(?i)^(?:I(?:'ll| will) (?:do|check|look|start|take|work)|我(?:会|来|先)(?:处理|检查|查看|开始|跟进))[^\n。.!]*[。.!]?$`)

func isEvidence(text string) bool {
	return text != "" && text != turns.HandoffAck && !informative.MatchString(text) && !promise.MatchString(text)
}

func workTransition(state, command string) string { return workEdges[state][command] }

// lifecycleSummary is what a work item's card says (lifecycleSummary).
func lifecycleSummary(meta object) object {
	work := workOfMeta(meta)
	if work == nil {
		return nil
	}
	waits := obj(work["waits"])
	order := waitOrder(waits)
	state := str(work["state"])
	allDependencies := true
	for _, key := range order {
		allDependencies = allDependencies && str(obj(waits[key])["type"]) == "dependency"
	}
	phase := workPhase[state]
	if state == "waiting" && allDependencies {
		phase = "todo"
	}
	mark := workMarks[state]
	if state == "waiting" && len(order) > 0 {
		mark = "interaction"
		if str(obj(waits[order[0]])["type"]) == "dependency" {
			mark = "dependencies"
		}
	}
	reason := str(work["blocker"])
	var first object
	if len(order) > 0 {
		first = obj(waits[order[0]])
		if reason == "" {
			reason = str(first["reason"])
		}
	}
	hint := firstString(reason, work["progress"], work["evidence"], meta["criteria"])
	var next any = nilIfEmpty(str(meta["owner"]))
	if first != nil && first["actor"] != nil {
		next = first["actor"]
	} else if state == "review" {
		next = "user"
	}
	return object{"phase": phase, "mark": mark, "needs": state == "waiting" || state == "blocked" || state == "review",
		"lifecycleState": state, "source": work["source"], "refs": nonNilList(work["refs"]), "owner": nilIfEmpty(str(meta["owner"])),
		"room": nilIfEmpty(str(meta["room"])), "version": textNum(work["revision"]), "hint": utf16Head(strings.TrimSpace(hint), 240),
		"nextActor": next}
}

func finalState(state string) bool { return state == "done" || state == "cancelled" }

func sourceKey(kind, id string) string {
	if id == "" {
		return ""
	}
	return kind + ":" + id
}

func chatMessagePrefix(sessionID string) string {
	head := string(jsonText([]any{sessionID}))
	return "chat-message:" + head[:len(head)-1] + ","
}

func chatMessageKey(sessionID, seq string) string {
	return chatMessagePrefix(sessionID) + string(jsonText(seq)) + "]"
}

type binding struct {
	number, attempt     int64
	auxiliary           bool
	requirements        int64
	criteriaInInput     bool
	criteriaByReference bool
}

type activeInput struct {
	aliases []string
	origin  object
}

type activeRun struct {
	turn     int64
	bindings map[int64]*binding
	text     string
	input    *activeInput
}

type lifecycle struct {
	b      *board
	active map[string]*activeRun
}

func newLifecycle(b *board) *lifecycle { return &lifecycle{b: b, active: map[string]*activeRun{}} }

func (l *lifecycle) safe(text any, max int) string {
	return utf16Head(strings.TrimSpace(textOf(text)), max)
}

func workOfMeta(meta object) object { return obj(meta["work"]) }

func (l *lifecycle) state(row *cardRow) object {
	if row == nil || row.kind != "work" {
		return nil
	}
	return row.meta()
}

func (l *lifecycle) fromAlias(t *btx, key string) *binding {
	if key == "" {
		return nil
	}
	row := t.row("SELECT number,attempt FROM board_work_bindings WHERE source=?", key)
	if row == nil {
		return nil
	}
	return &binding{number: num(row["number"]), attempt: num(row["attempt"])}
}

func (l *lifecycle) bind(t *btx, key string, number, attempt int64) {
	if key != "" {
		t.exec("INSERT OR IGNORE INTO board_work_bindings VALUES(?,?,?)", key, number, attempt)
	}
}

// scoped is the open work item id names, of this Bot (bot) in this place (room).
func (l *lifecycle) scoped(t *btx, id, bot, room string, includeClosed bool) *binding {
	n := cardNumber(id)
	if n == 0 {
		return nil
	}
	meta := l.state(t.card(n))
	if meta == nil || str(meta["room"]) != room || (bot != "" && str(meta["owner"]) != bot) ||
		(!includeClosed && finalState(str(workOfMeta(meta)["state"]))) {
		return nil
	}
	return &binding{number: n, attempt: num(workOfMeta(meta)["attempt"])}
}

// write stores a work item's meta, with a log entry for kind.
func (l *lifecycle) write(t *btx, env *boardEnv, number int64, meta object, kind string, details object) {
	b := l.b
	meta["updated"] = float64(b.r.now())
	if kind != "" {
		work := workOfMeta(meta)
		work["revision"] = float64(num(work["revision"]) + 1)
		entry := object{"kind": kind, "at": meta["updated"], "actor": firstNonNil(details["actor"], "host"), "state": work["state"],
			"attempt": work["attempt"], "version": work["evidenceRevision"]}
		for _, key := range []string{"from", "text", "execution"} {
			if value := details[key]; value != nil {
				entry[key] = value
			}
		}
		t.exec("INSERT INTO board_work_log(number,data) VALUES(?,?)", number, string(jsonText(entry)))
	}
	t.saveMeta(number, meta)
	if b.project(t, env, t.card(number)) {
		b.changed(t)
	}
}

func (l *lifecycle) move(t *btx, env *boardEnv, number int64, meta object, command string, details object) bool {
	work := workOfMeta(meta)
	from := str(work["state"])
	next := workTransition(from, command)
	if next == "" {
		return false
	}
	work["state"] = next
	if details == nil {
		details = object{}
	}
	kind := firstString(details["kind"], command)
	details["from"] = from
	l.write(t, env, number, meta, kind, details)
	return true
}

type createOptions struct {
	title, criteria, description string
	origin                       object
	owner, requester, room       string
	sessionID                    string
	parent                       *binding
	initiator                    any
	source                       string
	planned, root, agentManaged  bool
}

// create opens a work item for a source key (once).
func (l *lifecycle) create(t *btx, env *boardEnv, key string, o createOptions) *binding {
	if existing := l.fromAlias(t, key); existing != nil {
		return existing
	}
	refs := []string{}
	add := func(ref string) {
		if !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	if o.room != "" {
		add("room/" + o.room)
	}
	if o.owner != "" {
		add("bot/" + o.owner)
	}
	if o.requester != "" && o.requester != "user" {
		add("bot/" + o.requester)
	}
	if id := str(o.origin["botId"]); id != "" {
		add("bot/" + id)
	}
	if id := str(o.origin["roomId"]); id != "" {
		add("room/" + id)
	}
	if o.parent != nil {
		if parent := t.card(o.parent.number); parent != nil {
			for _, ref := range strs(parent.summary()["refs"]) {
				add(ref)
			}
		}
	}
	row := l.b.ensure(t, "work", "", key)
	title := strings.TrimSpace(spaces.ReplaceAllString(l.safe(o.title, 160), " "))
	if title == "" {
		title = "Bot work"
	}
	criteria := l.safe(o.criteria, 8000)
	if criteria == "" {
		criteria = "Deliver the requested outcome."
	}
	requester := o.requester
	if requester == "" {
		requester = "user"
	}
	work := object{"source": o.source, "refs": anyStrings(refs), "requester": requester, "state": "planned", "attempt": float64(1),
		"revision": float64(0), "requirements": float64(1), "evidenceRevision": float64(0), "waits": object{}}
	if o.sessionID != "" {
		work["sessionId"] = o.sessionID
	}
	if o.initiator != nil {
		work["initiator"] = o.initiator
	}
	if o.agentManaged {
		work["agentManaged"] = true
	}
	if o.root {
		work["waits"] = object{"round": object{"type": "dependency", "reason": "Waiting for the group round.", "actor": "bot"}}
		work["root"] = true
	}
	meta := object{"title": title, "criteria": criteria, "description": l.safe(o.description, 8000), "origin": nilObject(o.origin),
		"owner": nilIfEmpty(o.owner), "room": nilIfEmpty(o.room), "work": work}
	if o.parent != nil {
		meta["parent"] = cardID(o.parent.number)
		work["parent"], work["parentAttempt"] = float64(o.parent.number), float64(o.parent.attempt)
	}
	l.bind(t, key, row.number, 1)
	l.write(t, env, row.number, meta, "created", object{"actor": requester, "text": criteria})
	if !o.planned {
		l.move(t, env, row.number, meta, "queue", nil)
	}
	return &binding{number: row.number, attempt: 1}
}

func (l *lifecycle) workOf(t *btx, sessionID string) []*binding {
	run := l.active[sessionID]
	if run == nil {
		return nil
	}
	var out []*binding
	for _, number := range sortedNumbers(run.bindings) {
		bound := run.bindings[number]
		row := t.card(bound.number)
		meta := l.state(row)
		if row != nil && (meta == nil || (num(workOfMeta(meta)["attempt"]) == bound.attempt && !finalState(str(workOfMeta(meta)["state"])))) {
			out = append(out, bound)
		}
	}
	return out
}

func sortedNumbers(m map[int64]*binding) []int64 {
	out := make([]int64, 0, len(m))
	for n := range m {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (l *lifecycle) current(t *btx, sessionID, id string) *binding {
	options := l.workOf(t, sessionID)
	if id != "" {
		for _, item := range options {
			if cardID(item.number) == id {
				return item
			}
		}
		return nil
	}
	if len(options) == 1 {
		return options[0]
	}
	return nil
}

func (env *boardEnv) ownerOf(sessionID string) string {
	if place, ok := env.places[sessionID]; ok {
		return place.BotID
	}
	if place, ok := env.past[sessionID]; ok {
		return place.BotID
	}
	return ""
}

func (env *boardEnv) roomOf(sessionID string) string {
	if place, ok := env.places[sessionID]; ok {
		return place.RoomID
	}
	if place, ok := env.past[sessionID]; ok {
		return place.RoomID
	}
	return ""
}

// liveExecution is a running turn of the item.
func (l *lifecycle) liveExecution(t *btx, env *boardEnv, number int64) bool {
	for _, turn := range t.rows("SELECT * FROM board_work_turns WHERE number=? AND status IN ('running','background')", number) {
		if str(turn["status"]) == "running" {
			return true
		}
	}
	return false
}

func (l *lifecycle) bound(number int64) bool {
	for _, run := range l.active {
		if run.bindings[number] != nil {
			return true
		}
	}
	return false
}

func (l *lifecycle) recordTurn(t *btx, bound *binding, sessionID string, turn int64, botID, state string) {
	now := l.b.r.now()
	t.exec(`INSERT INTO board_work_turns(session_id,turn_id,number,attempt,bot_id,kind,status,at,updated)
      VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(session_id,turn_id,number) DO UPDATE SET status=excluded.status,updated=excluded.updated`,
		sessionID, turn, bound.number, bound.attempt, nilIfEmpty(botID), "turn", state, now, now)
}

// start marks a work item running in a turn.
func (l *lifecycle) start(t *btx, env *boardEnv, bound *binding, sessionID string, turn int64) {
	row := t.card(bound.number)
	if row == nil || bound.auxiliary {
		return
	}
	meta := l.state(row)
	botID := env.ownerOf(sessionID)
	if botID == "" || (meta != nil && (num(workOfMeta(meta)["attempt"]) != bound.attempt || str(meta["owner"]) != botID)) {
		return
	}
	if meta != nil && (finalState(str(workOfMeta(meta)["state"])) || str(workOfMeta(meta)["state"]) == "review") {
		return
	}
	l.recordTurn(t, bound, sessionID, turn, botID, "running")
	execution := object{"botId": botID, "sessionId": sessionID, "turnId": turn}
	l.b.talk.appendActivity(t, env, row, execution, "started", "", []any{"started", bound.attempt, sessionID}, nil)
	if meta == nil {
		return
	}
	work := workOfMeta(meta)
	exec := object{"botId": botID, "sessionId": sessionID, "turnId": turn}
	if room := str(meta["room"]); room != "" {
		exec["roomId"] = room
	}
	work["execution"] = exec
	work["sessionId"] = sessionID
	delete(work, "pendingFailover")
	waits := obj(work["waits"])
	for _, key := range []string{"report", "paused", "resume"} {
		delete(waits, key)
	}
	l.captureWaits(env, meta, sessionID)
	delete(work, "blocker")
	delete(work, "blockerCode")
	if len(obj(work["waits"])) > 0 {
		l.write(t, env, row.number, meta, "", nil)
	} else if !l.move(t, env, row.number, meta, "start", object{"actor": botID, "execution": exec}) {
		l.write(t, env, row.number, meta, "", nil)
	}
	l.refreshParent(t, env, meta)
}

func (l *lifecycle) block(t *btx, env *boardEnv, number int64, meta object, code, reason string) {
	work := workOfMeta(meta)
	work["blockerCode"], work["blocker"] = code, reason
	if l.move(t, env, number, meta, "block", object{"kind": code, "text": reason, "execution": work["execution"]}) {
		exec := obj(work["execution"])
		l.b.talk.appendActivity(t, env, t.card(number), exec, "blocked", l.safe(reason, 8000),
			[]any{"blocked", work["attempt"], exec["sessionId"], exec["turnId"], code, reason}, nil)
	}
	l.refreshParent(t, env, meta)
}

// captureWaits records the question and approvals a session waits on; it returns
// the question.
func (l *lifecycle) captureWaits(env *boardEnv, meta object, sessionID string) object {
	work := workOfMeta(meta)
	waits := obj(work["waits"])
	if waits == nil {
		waits = object{}
		work["waits"] = waits
	}
	for id, raw := range waits {
		wait := obj(raw)
		if str(wait["sessionId"]) == sessionID && (str(wait["type"]) == "question" || str(wait["type"]) == "approval") {
			delete(waits, id)
		}
	}
	add := func(id, kind, reason string) {
		wait := object{"id": id, "type": kind, "reason": reason, "sessionId": sessionID, "botId": meta["owner"], "actor": "user"}
		if room := str(meta["room"]); room != "" {
			wait["roomId"] = room
		}
		waits[id] = wait
	}
	question := obj(env.questions[sessionID])
	if id := str(question["id"]); id != "" {
		add(id, "question", "Waiting for a user answer.")
	}
	for _, card := range env.approvals {
		if str(card["sessionId"]) == sessionID {
			add(str(card["id"]), "approval", "Waiting for approval.")
		}
	}
	if str(question["id"]) == "" {
		return nil
	}
	return question
}

// stage keeps a proposed result; true when it is evidence.
func (l *lifecycle) stage(t *btx, env *boardEnv, number int64, meta object, text string, refs []string, proof object, actor string) bool {
	work := workOfMeta(meta)
	state := str(work["state"])
	if !isEvidence(text) || finalState(state) || state == "review" {
		return false
	}
	current := obj(work["proof"])
	if current != nil && str(current["text"]) == text && num(current["requirements"]) == num(work["requirements"]) &&
		string(jsonText(current["refs"])) == string(jsonText(anyStrings(refs))) {
		return true
	}
	next := object{"text": text, "refs": anyStrings(refs), "requirements": work["requirements"]}
	for key, value := range proof {
		next[key] = value
	}
	if refs == nil {
		next["refs"] = []any{}
	}
	work["proof"] = next
	l.write(t, env, number, meta, "submitted", object{"actor": actor, "text": text, "execution": work["execution"]})
	return true
}

func (l *lifecycle) childrenOf(t *btx, number int64) []*cardRow {
	return t.cardsWhere("kind='work' AND json_extract(meta,'$.work.parent')=?", number)
}

func requiredChild(meta object) bool { return workOfMeta(meta)["required"] != false }

func settledState(state string) bool { return state == "review" || state == "done" }

// report moves an item with evidence for its requirements to review.
func (l *lifecycle) report(t *btx, env *boardEnv, number int64, meta object) bool {
	work := workOfMeta(meta)
	proof := obj(work["proof"])
	if proof == nil || num(proof["requirements"]) != num(work["requirements"]) || workTransition(str(work["state"]), "report") == "" {
		return false
	}
	for _, child := range l.childrenOf(t, number) {
		childMeta := child.meta()
		if requiredChild(childMeta) && !settledState(str(workOfMeta(childMeta)["state"])) {
			return false
		}
	}
	if len(obj(work["waits"])) > 0 || l.liveExecution(t, env, number) {
		return false
	}
	work["evidence"], work["evidenceRefs"] = proof["text"], proof["refs"]
	work["evidenceRevision"] = float64(num(work["evidenceRevision"]) + 1)
	l.move(t, env, number, meta, "report", object{"text": work["evidence"], "actor": firstString(meta["owner"], "host"), "execution": work["execution"]})
	l.b.talk.appendActivity(t, env, t.card(number), obj(work["execution"]), "reported", str(work["evidence"]),
		[]any{"reported", work["evidenceRevision"]}, nil)
	if str(work["acceptancePolicy"]) == "goal" {
		l.move(t, env, number, meta, "approve", object{"actor": "goal", "text": "Verified against the goal completion policy."})
	}
	l.refreshParent(t, env, meta)
	return true
}

// refreshParent updates the parent of a work item after the item moved.
func (l *lifecycle) refreshParent(t *btx, env *boardEnv, meta object) {
	number := num(workOfMeta(meta)["parent"])
	if number == 0 {
		return
	}
	row := t.card(number)
	parent := l.state(row)
	if parent == nil || finalState(str(workOfMeta(parent)["state"])) {
		return
	}
	var children []object
	for _, child := range l.childrenOf(t, number) {
		if m := child.meta(); requiredChild(m) {
			m["number"] = child.number
			children = append(children, m)
		}
	}
	if len(children) == 0 {
		return
	}
	work := workOfMeta(parent)
	waits := obj(work["waits"])
	pending := slices.ContainsFunc(children, func(c object) bool { return !settledState(str(workOfMeta(c)["state"])) })
	if str(work["state"]) == "review" && !pending {
		return
	}
	wasWaiting := waits["children"] != nil
	if pending {
		waits["children"] = object{"type": "dependency", "reason": "Waiting for required child work.", "actor": "bot"}
	} else {
		delete(waits, "children")
	}
	if yes(work["root"]) && str(work["state"]) == "queued" && slices.ContainsFunc(children, func(c object) bool {
		return str(workOfMeta(c)["state"]) != "queued"
	}) {
		l.move(t, env, number, parent, "start", nil)
	}
	if yes(work["root"]) && str(work["source"]) != "goal" && !pending {
		var summaries []string
		allowed := strs(work["refs"])
		for _, c := range children {
			if !slices.ContainsFunc(strs(workOfMeta(c)["refs"]), func(ref string) bool { return !slices.Contains(allowed, ref) }) {
				summaries = append(summaries, cardID(num(c["number"]))+" · "+str(c["title"])+"\n"+str(workOfMeta(c)["evidence"]))
			}
		}
		summary := "Required group work has been submitted for review."
		if len(summaries) > 0 {
			summary = strings.Join(summaries, "\n\n")
		}
		l.stage(t, env, number, parent, l.safe(summary, 8000), nil, nil, "host")
	}
	if l.report(t, env, number, parent) {
		return
	}
	state := str(work["state"])
	if pending && (state == "running" || state == "queued" || state == "review") {
		l.move(t, env, number, parent, "wait", object{"text": obj(waits["children"])["reason"]})
	} else if pending != wasWaiting {
		l.write(t, env, number, parent, "dependency", nil)
	}
}

// syncInteractions keeps waiting items in step with their sessions' questions
// and approvals.
func (l *lifecycle) syncInteractions(env *boardEnv) {
	if len(l.active) == 0 {
		return
	}
	_ = l.b.transact(func(t *btx) {
		for _, sessionID := range sortedKeysOfActive(l.active) {
			run := l.active[sessionID]
			if len(run.bindings) != 1 {
				continue
			}
			var bound *binding
			for _, item := range run.bindings {
				bound = item
			}
			row := t.card(bound.number)
			meta := l.state(row)
			if meta == nil {
				continue
			}
			work := workOfMeta(meta)
			state := str(work["state"])
			if num(work["attempt"]) != bound.attempt || (state != "running" && state != "waiting") {
				continue
			}
			before := string(jsonText(work["waits"]))
			question := l.captureWaits(env, meta, sessionID)
			if string(jsonText(work["waits"])) == before {
				continue
			}
			if question != nil {
				l.bind(t, sourceKey("question", str(question["id"])), row.number, bound.attempt)
			}
			waits := obj(work["waits"])
			switch {
			case len(waits) > 0 && state == "running":
				l.move(t, env, row.number, meta, "wait", object{"text": firstWaitReason(waits)})
			case len(waits) == 0 && state == "waiting" && l.liveExecution(t, env, row.number):
				l.move(t, env, row.number, meta, "start", nil)
			default:
				l.write(t, env, row.number, meta, "interaction", nil)
			}
		}
	})
}

func sortedKeysOfActive(m map[string]*activeRun) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// firstWaitReason is the reason of the first wait, in the order they were added
// (object keys in JS keep it; the stored waits are few, by key).
func firstWaitReason(waits object) any {
	for _, key := range waitOrder(waits) {
		return obj(waits[key])["reason"]
	}
	return nil
}

func waitOrder(waits object) []string {
	keys := sortedKeysOf(waits)
	// The fixed keys come in the order the lifecycle adds them.
	rank := map[string]int{"round": 0, "prerequisites": 1, "children": 2, "report": 3, "background": 4, "progress": 5, "resume": 6, "paused": 7}
	sort.SliceStable(keys, func(i, j int) bool {
		ri, iok := rank[keys[i]]
		rj, jok := rank[keys[j]]
		if iok && jok {
			return ri < rj
		}
		return !iok && jok
	})
	return keys
}

func (l *lifecycle) sweep(env *boardEnv) {}

// recover settles what a stopped host left running (work-board-lifecycle.js recover).
func (l *lifecycle) recover() {
	b := l.b
	env := b.env()
	err := b.transact(func(t *btx) {
		open := t.rows(`SELECT DISTINCT w.number,w.attempt FROM board_work_turns w
        JOIN board_cards b ON b.number=w.number AND b.kind='work' WHERE w.status='running'
        UNION SELECT number,attempt FROM board_work_outbox WHERE state='sending'`)
		claimed := t.rows(`SELECT DISTINCT w.number,w.attempt FROM board_work_turns w
        JOIN board_cards b ON b.number=w.number AND b.kind='work' WHERE w.status='background'`)
		t.exec("UPDATE board_work_turns SET status='interrupted' WHERE status IN ('running','background')")
		t.exec("UPDATE board_work_outbox SET state='unknown' WHERE state='sending'")
		for _, entry := range open {
			row := t.card(num(entry["number"]))
			meta := l.state(row)
			if meta == nil || num(workOfMeta(meta)["attempt"]) != num(entry["attempt"]) ||
				!slices.Contains([]string{"running", "waiting", "queued"}, str(workOfMeta(meta)["state"])) {
				continue
			}
			l.restartBlocked(t, env, row.number, meta)
		}
		for _, entry := range claimed {
			row := t.card(num(entry["number"]))
			if meta := l.state(row); meta != nil && num(workOfMeta(meta)["attempt"]) == num(entry["attempt"]) {
				l.endBackgroundWait(t, env, row.number, meta)
			}
		}
	})
	if err != nil {
		b.r.warn("godbot: work board recovery: %s", err)
	}
}

// restartBlocked: a turn of the item ran when the host stopped. The host resumes
// interrupted turns, so the item waits for that continuation; when its turn picks
// up again, start moves it back to running. With nothing to resume it waits for
// the Bot's update.
func (l *lifecycle) restartBlocked(t *btx, env *boardEnv, number int64, meta object) {
	work := workOfMeta(meta)
	waits := obj(work["waits"])
	delete(waits, "background")
	if len(waits) == 0 {
		waits["resume"] = object{"type": "continuation", "reason": "The host restarted. Waiting for the interrupted turn to continue.", "actor": firstString(meta["owner"], "bot")}
	}
	if !l.move(t, env, number, meta, "wait", object{"kind": "restart", "text": firstWaitReason(waits)}) {
		l.write(t, env, number, meta, "", nil)
	}
	l.refreshParent(t, env, meta)
}

func (l *lifecycle) endBackgroundWait(t *btx, env *boardEnv, number int64, meta object) bool {
	work := workOfMeta(meta)
	waits := obj(work["waits"])
	if waits["background"] == nil {
		return false
	}
	delete(waits, "background")
	state := str(work["state"])
	if state != "running" && state != "waiting" {
		l.write(t, env, number, meta, "", nil)
		return true
	}
	if len(waits) == 0 {
		waits["report"] = reportWait(meta)
	}
	l.move(t, env, number, meta, "wait", object{"kind": "background-ended", "text": firstWaitReason(waits)})
	l.refreshParent(t, env, meta)
	return true
}

func reportWait(meta object) object {
	return object{"type": "report", "reason": "Waiting for the Bot’s evidence.", "actor": meta["owner"]}
}

// --- binding a step's input ----------------------------------------------------------

func (l *lifecycle) requestScope(env *boardEnv, sessionID string) string {
	if room := env.roomOf(sessionID); room != "" {
		return room
	}
	if bot := env.ownerOf(sessionID); bot != "" {
		return bot
	}
	return sessionID
}

func (l *lifecycle) inputAliases(env *boardEnv, sessionID string, m llm.Message, source turns.Source) []string {
	var out []string
	if m.ID != "" {
		out = append(out, "message:"+m.ID)
	}
	if source.ExchangeID != "" {
		out = append(out, "exchange:"+source.ExchangeID)
	}
	if source.Kind == turns.KindUser && source.RPCID != "" {
		out = append(out, "request:"+l.requestScope(env, sessionID)+"/"+source.RPCID)
	}
	return out
}

func (l *lifecycle) forMessage(t *btx, env *boardEnv, sessionID string, m llm.Message, source turns.Source) *binding {
	for _, alias := range l.inputAliases(env, sessionID, m, source) {
		if bound := l.fromAlias(t, alias); bound != nil {
			return bound
		}
	}
	return nil
}

func workOfSource(source turns.Source) string {
	if source.Work != "" {
		return source.Work
	}
	return source.ExchangeID
}

// existingSource is the card a relay message continues: a work item, an assigned
// task or a discussion run.
func (l *lifecycle) existingSource(t *btx, env *boardEnv, source turns.Source, bot string) *binding {
	for _, id := range uniqueOrdered([]string{source.ExchangeID, source.Work}) {
		if id == "" {
			continue
		}
		if old := l.fromAlias(t, sourceKey("exchange", id)); old != nil {
			return old
		}
		if delivery := t.get("botTaskDeliveries", id); str(delivery["taskId"]) != "" && str(delivery["botId"]) == bot {
			row := l.b.ensure(t, "task", "", str(delivery["taskId"]))
			if row.summaryJS == nil && l.b.project(t, env, row) {
				l.b.changed(t)
			}
			attempt := num(t.get("messages", id)["attempt"])
			if attempt == 0 {
				attempt = max(num(t.get("tasks", str(delivery["taskId"]))["attempt"]), 1)
			}
			l.bind(t, sourceKey("exchange", id), row.number, attempt)
			return &binding{number: row.number, attempt: attempt}
		}
		if full := t.get(fullWorks, id); full != nil {
			task := t.get(fullTasks, str(full["taskId"]))
			if task == nil || str(task["workId"]) != id || !env.allowed[str(task["targetId"])] {
				return nil
			}
			row := l.b.ensure(t, "run", "", str(full["runId"]))
			if row.summaryJS == nil && l.b.project(t, env, row) {
				l.b.changed(t)
			}
			attempt := max(num(task["attempt"]), 1)
			l.bind(t, sourceKey("exchange", id), row.number, attempt)
			return &binding{number: row.number, attempt: attempt}
		}
		if run := t.row("SELECT * FROM board_comment_runs WHERE id=?", id); run != nil && str(run["bot_id"]) == bot {
			l.bind(t, sourceKey("exchange", id), num(run["number"]), 0)
			return &binding{number: num(run["number"]), attempt: 0, auxiliary: true}
		}
	}
	return nil
}

func (l *lifecycle) messageBinding(t *btx, env *boardEnv, sessionID string, m llm.Message, source turns.Source) *binding {
	bot, room := env.ownerOf(sessionID), env.roomOf(sessionID)
	if bot == "" && room == "" {
		return nil
	}
	if prior := l.forMessage(t, env, sessionID, m, source); prior != nil {
		return prior
	}
	var bound *binding
	switch {
	case source.Kind == turns.KindBot && source.Role != "post":
		bound = l.existingSource(t, env, source, bot)
		if bound == nil && source.Role == "reply" {
			if child := l.fromAlias(t, sourceKey("exchange", source.ReplyTo)); child != nil {
				meta := l.state(t.card(child.number))
				if meta == nil || num(workOfMeta(meta)["parent"]) == 0 || num(workOfMeta(meta)["attempt"]) != child.attempt {
					return nil
				}
				bound = l.scoped(t, cardID(num(workOfMeta(meta)["parent"])), bot, room, false)
				if bound == nil || bound.attempt != num(workOfMeta(meta)["parentAttempt"]) {
					return nil
				}
			}
		}
	case source.Kind == "user-question-reply":
		var reply struct {
			CardID     string `json:"cardId"`
			QuestionID string `json:"questionId"`
		}
		_ = json.Unmarshal(m.Source, &reply)
		bound = l.fromAlias(t, sourceKey("question", firstString(reply.CardID, reply.QuestionID)))
	case source.Kind == turns.KindUser && source.RPCID != "" && t.get(fullWorks, source.RPCID) != nil:
		bound = l.existingSource(t, env, turns.Source{ExchangeID: source.RPCID}, bot)
	}
	if bound == nil {
		return nil
	}
	for _, alias := range l.inputAliases(env, sessionID, m, source) {
		l.bind(t, alias, bound.number, bound.attempt)
	}
	return bound
}

// prepareStep binds a step's input to its cards and marks each message with the
// card it works on (agent/pre-step).
func (l *lifecycle) prepareStep(env *boardEnv, sessionID string, turn, step int64, messages []llm.Message) ([]llm.Message, bool) {
	bot := env.ownerOf(sessionID)
	if (bot == "" && env.roomOf(sessionID) == "") || len(messages) == 0 {
		return nil, false
	}
	previous := l.active[sessionID]
	run := previous
	if run == nil || run.turn != turn {
		run = &activeRun{turn: turn, bindings: map[int64]*binding{}}
	}
	var out []llm.Message
	changed := false
	err := l.b.transact(func(t *btx) {
		if run != previous {
			for _, row := range t.rows("SELECT * FROM board_work_turns WHERE session_id=? AND turn_id=?", sessionID, turn) {
				run.bindings[num(row["number"])] = &binding{number: num(row["number"]), attempt: num(row["attempt"])}
			}
		}
		claimed := map[string]bool{}
		for _, m := range messages {
			source := decodeSourceOf(m)
			if source.Kind == turns.KindUser && source.RPCID != "" {
				key := l.requestScope(env, sessionID) + "/" + source.RPCID
				if claimed[key] {
					changed = true
					continue
				}
				claimed[key] = true
				digest := sha256.Sum256(jsonText(m.Content))
				print := hex.EncodeToString(digest[:])
				result := t.exec("INSERT OR IGNORE INTO board_work_input_receipts VALUES(?,?,?,?,?)", key, m.ID, sessionID, turn, print)
				if n, _ := result.RowsAffected(); n == 0 {
					receipt := t.row("SELECT * FROM board_work_input_receipts WHERE source=?", key)
					if str(receipt["fingerprint"]) != print {
						throw(refusal{"bot/stale", "This work item or its evidence has changed. Refresh and try again."})
					}
					if str(receipt["message_id"]) != m.ID || str(receipt["session_id"]) != sessionID || num(receipt["turn_id"]) != turn {
						changed = true
						continue
					}
				}
			}
			bound := l.messageBinding(t, env, sessionID, m, source)
			if bound == nil {
				out = append(out, m)
				continue
			}
			row := t.card(bound.number)
			meta := l.state(row)
			auxiliary := bound.auxiliary || bound.attempt == 0
			if meta != nil && !auxiliary {
				work := workOfMeta(meta)
				state := str(work["state"])
				if num(work["attempt"]) != bound.attempt || finalState(state) || (state == "planned" && !yes(work["root"])) {
					changed = true
					continue
				}
				if str(meta["owner"]) != bot && !yes(work["root"]) {
					throw(refusal{"bot/not-found", "This work item is unavailable in this conversation."})
				}
			}
			if bot != "" {
				prior := run.bindings[bound.number]
				var requirements int64
				if meta != nil {
					requirements = num(workOfMeta(meta)["requirements"])
				}
				text := l.safe(inputText(source, boardMessageText(m)), 8000)
				inInput := meta != nil && (str(meta["criteria"]) == text || (prior != nil && prior.requirements == requirements && prior.criteriaInInput))
				byReference := (prior != nil && prior.criteriaByReference) || source.Resumed || source.ResumeOf != "" ||
					source.Kind == "user-question-reply" || slices.Contains([]string{"resume", "reply", "background"}, source.Role)
				run.bindings[bound.number] = &binding{number: bound.number, attempt: bound.attempt, auxiliary: auxiliary,
					requirements: requirements, criteriaInInput: inInput, criteriaByReference: byReference}
			}
			out = append(out, withWorkItem(m, bound))
			changed = true
		}
	})
	if err != nil {
		l.b.r.warn("godbot: work board step: %s", err)
		return nil, false
	}
	if bot != "" {
		l.active[sessionID] = run
	}
	if !changed {
		return nil, false
	}
	if out == nil {
		out = []llm.Message{}
	}
	return out, true
}

func decodeSourceOf(m llm.Message) turns.Source {
	var source turns.Source
	if len(m.Source) > 0 {
		_ = json.Unmarshal(m.Source, &source)
	}
	return source
}

// withWorkItem adds the card reference to a message's source.
func withWorkItem(m llm.Message, bound *binding) llm.Message {
	source := object{}
	if len(m.Source) > 0 {
		_ = json.Unmarshal(m.Source, &source)
	}
	source["workItemId"] = cardID(bound.number)
	source["workAttempt"] = bound.attempt
	m.Source = jsonText(source)
	return m
}

func boardMessageText(m llm.Message) string {
	var parts []string
	for _, block := range m.Content {
		if block.Type == llm.BlockText {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

var relayHeader = regexp.MustCompile(`^\[[^\n]*\]\n`)

func inputText(source turns.Source, raw string) string {
	if source.Kind == turns.KindBot && source.Form == "relay" {
		return relayHeader.ReplaceAllString(raw, "")
	}
	return raw
}

// --- the turn's events ---------------------------------------------------------------

type messageEvent struct {
	ID      string          `json:"id"`
	Content []llm.Block     `json:"content"`
	Source  json.RawMessage `json:"source"`
}

// observe follows a session's events (work-board-lifecycle.js observe).
func (l *lifecycle) observe(env *boardEnv, sessionID string, event session.Event) {
	if env.ownerOf(sessionID) == "" && env.roomOf(sessionID) == "" {
		return
	}
	run := l.active[sessionID]
	switch event.Type {
	case session.TypeUserMessage:
		var data messageEvent
		if json.Unmarshal(event.Data, &data) != nil {
			return
		}
		m := llm.Message{ID: data.ID, Content: data.Content, Source: data.Source}
		source := decodeSourceOf(m)
		if run != nil && run.input == nil && slices.Contains([]string{"user", "schedule", "user-question-reply", turns.KindBot}, source.Kind) && data.ID != "" {
			var origin object
			if room := env.roomOf(sessionID); room != "" {
				origin = object{"roomId": room, "sessionId": firstString(roomPartOf(env, room), room), "messageId": "round/" + firstString(source.ExchangeID, data.ID)}
			} else {
				origin = object{"sessionId": sessionID, "botId": env.ownerOf(sessionID), "messageId": strconvItoa(event.Seq), "turnId": run.turn}
			}
			run.input = &activeInput{aliases: l.inputAliases(env, sessionID, m, source), origin: origin}
		}
		var marked struct {
			WorkItemID string `json:"workItemId"`
		}
		_ = json.Unmarshal(data.Source, &marked)
		number := cardNumber(marked.WorkItemID)
		if number == 0 {
			return
		}
		_ = l.b.transact(func(t *btx) {
			var bound *binding
			if run != nil {
				bound = run.bindings[number]
			}
			if bound == nil {
				bound = l.forMessage(t, env, sessionID, m, source)
			}
			if bound == nil || bound.number != number {
				return
			}
			row := t.card(number)
			if meta := l.state(row); meta != nil {
				origin := obj(meta["origin"])
				if str(origin["sessionId"]) == sessionID && str(origin["messageId"]) == data.ID {
					messageID := strconvItoa(event.Seq)
					origin["messageId"] = messageID
					if run != nil {
						origin["turnId"] = run.turn
					}
					key := string(jsonText([]any{firstString(origin["roomId"], origin["botId"]), sessionID, messageID}))
					t.exec("UPDATE OR IGNORE board_cards SET origin_key=? WHERE number=?", key, number)
					l.write(t, env, number, meta, "", nil)
				}
			}
			if run != nil {
				l.start(t, env, bound, sessionID, run.turn)
			}
			if outbox := t.row("SELECT * FROM board_work_outbox WHERE id=?", source.ExchangeID); outbox != nil &&
				num(outbox["number"]) == bound.number && num(outbox["attempt"]) == bound.attempt {
				t.exec("UPDATE board_work_outbox SET state=? WHERE id=?", "accepted", outbox["id"])
			}
		})
	case session.TypeAssistantMessage:
		if run == nil {
			return
		}
		var data struct {
			Message struct {
				Content []llm.Block `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(event.Data, &data) != nil {
			return
		}
		text := ""
		tool := false
		for _, block := range data.Message.Content {
			if block.Type == llm.BlockToolCall {
				tool = true
			}
		}
		if !tool {
			for _, block := range data.Message.Content {
				if block.Type == llm.BlockText {
					text += block.Text
				}
			}
		}
		run.text = text
	case session.TypeToolCall:
		if run == nil {
			return
		}
		var data struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(event.Data, &data)
		_ = l.b.transact(func(t *btx) {
			t.exec(`UPDATE board_work_turns SET tools=tools+1,last_tool=?,updated=? WHERE session_id=? AND turn_id=? AND status='running'`,
				l.safe(data.Name, 120), l.b.r.now(), sessionID, run.turn)
		})
	case session.TypeTurnEnd:
		var data struct {
			Turn   int64           `json:"turn"`
			Reason turns.EndReason `json:"reason"`
		}
		if json.Unmarshal(event.Data, &data) != nil || run == nil || run.turn != data.Turn {
			return
		}
		delete(l.active, sessionID)
		_ = l.b.transact(func(t *btx) { l.complete(t, env, sessionID, run, data.Reason) })
	}
}

func roomPartOf(env *boardEnv, roomID string) string {
	if room := env.rooms[roomID]; room != nil {
		return roomPart(room)
	}
	return ""
}

// complete settles each card the turn worked on.
func (l *lifecycle) complete(t *btx, env *boardEnv, sessionID string, run *activeRun, reason turns.EndReason) {
	status := endStatus(reason)
	var bindings []*binding
	for _, number := range sortedNumbers(run.bindings) {
		if bound := run.bindings[number]; !bound.auxiliary {
			bindings = append(bindings, bound)
		}
	}
	for _, bound := range bindings {
		row := t.card(bound.number)
		meta := l.state(row)
		if meta != nil && num(workOfMeta(meta)["attempt"]) != bound.attempt {
			continue
		}
		if meta != nil {
			exec := obj(workOfMeta(meta)["execution"])
			if num(exec["turnId"]) != run.turn || str(exec["sessionId"]) != sessionID {
				if exec == nil && status != "completed" && str(workOfMeta(meta)["state"]) == "queued" {
					l.block(t, env, bound.number, meta, firstString(status, "unknown"), "The engine did not start this request.")
				}
				continue
			}
		}
		execution := object{"botId": env.ownerOf(sessionID), "sessionId": sessionID, "turnId": run.turn}
		l.recordTurn(t, bound, sessionID, run.turn, env.ownerOf(sessionID), firstString(status, "unknown"))
		if meta == nil {
			continue
		}
		work := workOfMeta(meta)
		state := str(work["state"])
		if finalState(state) || state == "review" {
			continue
		}
		if status != "completed" {
			if restartCut(reason) {
				l.restartBlocked(t, env, bound.number, meta)
			} else {
				message := "The turn ended before a result was confirmed."
				if reason.Error != nil && reason.Error.Message != "" {
					message = l.safe(reason.Error.Message, 400)
				}
				l.block(t, env, bound.number, meta, firstString(status, "unknown"), message)
			}
			continue
		}
		question := l.captureWaits(env, meta, sessionID)
		if question != nil {
			l.bind(t, sourceKey("question", str(question["id"])), bound.number, bound.attempt)
		}
		waits := obj(work["waits"])
		delete(waits, "background")
		t.exec("UPDATE board_work_turns SET status='completed',updated=? WHERE number=? AND status='background'", l.b.r.now(), bound.number)
		approvalWait := false
		for _, wait := range waits {
			approvalWait = approvalWait || str(obj(wait)["type"]) == "approval"
		}
		proof := obj(work["proof"])
		if len(bindings) == 1 && bound.requirements == num(work["requirements"]) && str(work["source"]) != "goal" && !yes(work["root"]) &&
			!yes(work["agentManaged"]) && question == nil && !approvalWait && (proof == nil || num(proof["requirements"]) != num(work["requirements"])) {
			l.stage(t, env, bound.number, meta, l.safe(run.text, 8000), nil, execution, str(execution["botId"]))
		}
		if l.report(t, env, bound.number, meta) {
			continue
		}
		if len(waits) == 0 {
			if len(bindings) > 1 {
				waits["report"] = object{"type": "report", "reason": "Several requests shared a turn. Submit evidence for this work item.", "actor": meta["owner"]}
			} else {
				waits["report"] = reportWait(meta)
			}
		}
		if !l.move(t, env, bound.number, meta, "wait", object{"text": firstWaitReason(waits), "execution": execution}) {
			l.write(t, env, bound.number, meta, "", nil)
		}
		l.refreshParent(t, env, meta)
	}
}

// endStatus is turnOutcome(result).status: completed, failed, stopped.
func endStatus(reason turns.EndReason) string {
	switch reason.Kind {
	case turns.EndCompleted:
		return "completed"
	case turns.EndError:
		return "failed"
	case turns.EndAborted:
		return "stopped"
	case turns.EndBlocked:
		return "blocked"
	}
	return string(reason.Kind)
}

// restartCut: the host stopped while the turn ran (disposed), so recovery resumes it.
func restartCut(reason turns.EndReason) bool {
	return reason.Kind == turns.EndAborted && reason.Reason != nil && reason.Reason.Kind == "disposed"
}

// --- actions --------------------------------------------------------------------------

func settling(work object) bool {
	return str(work["state"]) == "blocked" && (str(work["blockerCode"]) == "unknown" || str(work["blockerCode"]) == "restart")
}

func canContinueInTerminal(work object) bool {
	waits := obj(work["waits"])
	return str(work["state"]) == "waiting" && work["terminal"] == nil && len(waits) == 1 && waits["report"] != nil
}

// detail is the actions and waits of a work item (lifecycleDetail).
func (l *lifecycle) detail(t *btx, env *boardEnv, row *cardRow, meta object) object {
	work := workOfMeta(meta)
	state := str(work["state"])
	var pending []any
	waits := obj(work["waits"])
	for _, key := range waitOrder(waits) {
		wait := obj(waits[key])
		if kind := str(wait["type"]); kind == "question" || kind == "approval" {
			pending = append(pending, wait)
		}
	}
	var actions []string
	if state == "planned" {
		actions = append(actions, "dispatch")
	}
	if state == "review" {
		actions = append(actions, "approve", "reject")
	}
	if state == "blocked" && !settling(work) {
		actions = append(actions, "retry")
	}
	source := str(work["source"])
	if state == "waiting" && len(pending) == 0 && str(meta["owner"]) != "" && source != "goal" && source != "group" {
		actions = append(actions, "retry")
	}
	if finalState(state) {
		actions = append(actions, "reopen")
	} else if !yes(work["root"]) && source != "goal" && state != "running" {
		actions = append(actions, "cancel")
	}
	if slices.Contains([]string{"planned", "waiting", "blocked", "review"}, state) && !settling(work) && len(pending) == 0 && source != "group" {
		actions = append(actions, "transfer")
	}
	if work["clusterJobId"] != nil && str(meta["owner"]) == "" {
		actions = slices.DeleteFunc(actions, func(action string) bool {
			return action == "dispatch" || action == "retry" || (action == "transfer" && (state == "waiting" || state == "queued"))
		})
	}
	if pending == nil {
		pending = []any{}
	}
	return object{"actions": anyStrings(actions), "pending": pending,
		"canContinueInTerminal": str(meta["room"]) == "" && work["execution"] != nil && canContinueInTerminal(work)}
}

func (l *lifecycle) resetAttempt(meta object, reason string) {
	work := workOfMeta(meta)
	if str(work["state"]) != "planned" {
		work["attempt"] = float64(num(work["attempt"]) + 1)
	}
	work["waits"] = object{}
	for _, key := range []string{"blocker", "blockerCode", "proof", "execution", "pendingFailover"} {
		delete(work, key)
	}
	work["review"], work["evidence"], work["evidenceRefs"] = reason, "", []any{}
}

// queue sends a work item to its Bot again (dispatch, retry, reject, transfer).
func (l *lifecycle) queue(t *btx, env *boardEnv, row *cardRow, meta object, reason string) {
	if str(meta["owner"]) == "" || str(meta["criteria"]) == "" {
		throwRefused("Choose an owner and acceptance criteria before dispatch.")
	}
	l.resetAttempt(meta, reason)
	work := workOfMeta(meta)
	id := "board-work/" + l.b.r.cfg.NewID()
	attempt := num(work["attempt"])
	l.bind(t, sourceKey("exchange", id), row.number, attempt)
	parts := []string{cardID(row.number) + " · " + str(meta["title"]), "Acceptance criteria: " + str(meta["criteria"])}
	if d := str(meta["description"]); d != "" {
		parts = append(parts, "Request: "+d)
	}
	if reason != "" {
		parts = append(parts, "Review or retry note: "+reason)
	}
	t.exec("INSERT INTO board_work_outbox VALUES(?,?,?,'queued',?)", id, row.number, attempt, strings.Join(parts, "\n\n"))
	if len(l.b.pendingPrerequisites(t, env, row, meta)) > 0 {
		obj(work["waits"])["prerequisites"] = object{"type": "dependency", "reason": "Waiting for prerequisites.", "actor": "host"}
		if !l.move(t, env, row.number, meta, "wait", object{"actor": "user", "text": nilIfEmpty(reason)}) {
			throw(errStale)
		}
	} else if !l.move(t, env, row.number, meta, "queue", object{"actor": "user", "text": nilIfEmpty(reason)}) {
		throw(errStale)
	}
	l.refreshParent(t, env, meta)
	t.then(l.b.pumpSoon)
}

// action is a board action on a work item (work-board-lifecycle.js action).
func (l *lifecycle) action(t *btx, env *boardEnv, row *cardRow, req object) {
	meta := l.state(row)
	if meta == nil {
		throw(errDenied)
	}
	op := str(req["op"])
	reason := l.safe(req["text"], 8000)
	work := workOfMeta(meta)
	current := l.detail(t, env, row, meta)
	if !slices.Contains(strs(current["actions"]), op) || l.liveExecution(t, env, row.number) || l.bound(row.number) {
		throw(errStale)
	}
	switch op {
	case "approve", "reject":
		if !sameNumber(req["evidenceRevision"], work["evidenceRevision"]) || num(obj(work["proof"])["requirements"]) != num(work["requirements"]) {
			throw(errStale)
		}
		if op == "approve" {
			if len(l.b.pendingPrerequisites(t, env, row, meta)) > 0 || len(obj(work["waits"])) > 0 {
				throw(errStale)
			}
			for _, child := range l.childrenOf(t, row.number) {
				if m := child.meta(); requiredChild(m) && !settledState(str(workOfMeta(m)["state"])) {
					throw(errStale)
				}
			}
			work["review"] = reason
			if !l.move(t, env, row.number, meta, "approve", object{"actor": "user", "text": nilIfEmpty(reason)}) {
				throw(errStale)
			}
			l.refreshParent(t, env, meta)
			return
		}
		if reason == "" {
			throwRefused("Describe what the Bot should revise.")
		}
		if work["clusterJobId"] != nil && str(meta["owner"]) == "" {
			l.move(t, env, row.number, meta, "wait", object{"kind": "rework", "text": reason, "actor": "user"})
			l.block(t, env, row.number, meta, "cluster", reason)
			return
		}
		l.queue(t, env, row, meta, reason)
	case "dispatch", "retry":
		l.queue(t, env, row, meta, reason)
	case "transfer":
		owner := str(req["owner"])
		if bot, ok := strings.CutPrefix(str(req["assignee"]), "bot/"); ok {
			owner = bot
		}
		l.b.checkOwner(env, owner)
		room := str(meta["room"])
		if owner == "" || owner == str(meta["owner"]) || (room != "" && !slices.Contains(strs(env.rooms[room]["members"]), owner)) {
			throw(errDenied)
		}
		if settling(work) {
			throw(errStale)
		}
		delete(work, "clusterJobId")
		delete(work, "workerId")
		delete(work, "capability")
		meta["owner"], meta["assignee"] = owner, "bot/"+owner
		if refs := strs(work["refs"]); !slices.Contains(refs, "bot/"+owner) {
			work["refs"] = anyStrings(append(refs, "bot/"+owner))
		}
		if room != "" {
			work["sessionId"] = str(obj(env.rooms[room]["sessions"])[owner])
		} else {
			work["sessionId"] = env.chatOf(owner)
		}
		if reason == "" {
			reason = "Transferred by the workspace owner."
		}
		l.queue(t, env, row, meta, reason)
	case "cancel", "reopen":
		if !l.move(t, env, row.number, meta, op, object{"actor": "user", "text": nilIfEmpty(reason)}) {
			throw(errStale)
		}
		if op == "cancel" {
			if id := str(work["clusterJobId"]); id != "" {
				t.exec("UPDATE cluster_jobs SET state='cancelled',summary=?,updatedAt=? WHERE id=? AND state IN ('queued','claimed','running')", "The card was cancelled.", l.b.r.now(), id)
			}
			t.exec("UPDATE board_work_outbox SET state='cancelled' WHERE number=? AND state='queued'", row.number)
		} else {
			work["attempt"] = float64(num(work["attempt"]) + 1)
			work["waits"] = object{}
			for _, key := range []string{"proof", "blocker", "blockerCode", "execution"} {
				delete(work, key)
			}
			work["evidence"], work["evidenceRefs"] = "", []any{}
			l.write(t, env, row.number, meta, "", nil)
		}
		l.refreshParent(t, env, meta)
	default:
		throw(errStale)
	}
}

// requirements: the owner edited the title, criteria or description.
func (l *lifecycle) requirements(t *btx, env *boardEnv, row *cardRow, before, next object) {
	if str(before["title"]) == str(next["title"]) && str(before["criteria"]) == str(next["criteria"]) && str(before["description"]) == str(next["description"]) {
		return
	}
	if str(next["criteria"]) == "" {
		throwRefused("A work item needs acceptance criteria.")
	}
	work := workOfMeta(next)
	work["requirements"] = float64(num(work["requirements"]) + 1)
	previous := str(work["state"])
	if previous == "review" {
		work["state"] = workTransition(previous, "wait")
		obj(work["waits"])["report"] = object{"type": "report", "reason": "Waiting for evidence against the updated requirements.", "actor": next["owner"]}
	}
	l.write(t, env, row.number, next, "requirements", object{"actor": "user", "from": previous, "text": next["criteria"]})
	if id := str(work["clusterJobId"]); id != "" {
		if job := t.row("SELECT * FROM cluster_jobs WHERE id=?", id); job != nil && clusterActive(job) {
			l.b.endClusterAttempt(t, env, job, "superseded", "The requirements changed. Queue a new attempt after checking the worker.")
			return
		}
		if previous == "review" {
			delete(obj(work["waits"]), "report")
			l.block(t, env, row.number, next, "cluster", "The requirements changed. Queue a new attempt.")
			return
		}
	}
	l.refreshParent(t, env, next)
}

// --- the outbox: deliveries of queued work items ---------------------------------------

func (b *board) pumpSoon() { go b.pump() }

// pump delivers queued work items to their Bots.
func (b *board) pump() {
	b.mu.Lock()
	env := b.env()
	type send struct {
		id, owner, sessionID, text string
		number, attempt            int64
		initiator                  any
	}
	var sends []send
	_ = b.transact(func(t *btx) {
		for _, entry := range t.rows("SELECT * FROM board_work_outbox WHERE state='queued' ORDER BY rowid LIMIT 32") {
			row := t.card(num(entry["number"]))
			meta := b.life.state(row)
			if meta != nil && str(workOfMeta(meta)["state"]) == "waiting" && num(workOfMeta(meta)["attempt"]) == num(entry["attempt"]) &&
				obj(workOfMeta(meta)["waits"])["prerequisites"] != nil {
				if len(b.pendingPrerequisites(t, env, row, meta)) > 0 {
					continue
				}
				delete(obj(workOfMeta(meta)["waits"]), "prerequisites")
				b.life.move(t, env, row.number, meta, "queue", object{"kind": "prerequisites-resolved"})
			}
			if meta == nil || str(workOfMeta(meta)["state"]) != "queued" || num(workOfMeta(meta)["attempt"]) != num(entry["attempt"]) {
				t.exec("UPDATE board_work_outbox SET state='cancelled' WHERE id=?", entry["id"])
				continue
			}
			work := workOfMeta(meta)
			sessionID := firstString(work["sessionId"], env.chatOf(str(meta["owner"])))
			allowed := true
			for _, ref := range strs(work["refs"]) {
				allowed = allowed && env.allowed[ref]
			}
			if sessionID == "" || !allowed {
				t.exec("UPDATE board_work_outbox SET state='failed' WHERE id=?", entry["id"])
				b.life.block(t, env, row.number, meta, "failed", noWorkSession)
				continue
			}
			t.exec("UPDATE board_work_outbox SET state='sending' WHERE id=?", entry["id"])
			sends = append(sends, send{id: str(entry["id"]), owner: str(meta["owner"]), sessionID: sessionID, text: str(entry["text"]),
				number: row.number, attempt: num(entry["attempt"]), initiator: work["initiator"]})
		}
	})
	b.mu.Unlock()
	for _, s := range sends {
		ctx := b.r.ctx
		err := b.r.ensureSession(ctx, s.sessionID)
		if err == nil {
			var initiator *turns.Origin
			if raw := obj(s.initiator); raw != nil {
				initiator = &turns.Origin{}
				_ = json.Unmarshal(jsonText(raw), initiator)
			}
			_, err = b.r.engine.Deliver(ctx, turns.Delivery{Role: "continue", To: s.owner, SessionID: s.sessionID, ExchangeID: s.id,
				Text: s.text, Initiator: initiator})
		}
		b.mu.Lock()
		env := b.env()
		_ = b.transact(func(t *btx) {
			if str(t.row("SELECT state FROM board_work_outbox WHERE id=?", s.id)["state"]) != "sending" {
				return
			}
			if err == nil {
				t.exec("UPDATE board_work_outbox SET state='staged' WHERE id=?", s.id)
				return
			}
			t.exec("UPDATE board_work_outbox SET state='unknown' WHERE id=?", s.id)
			row := t.card(s.number)
			if meta := b.life.state(row); meta != nil && num(workOfMeta(meta)["attempt"]) == s.attempt && str(workOfMeta(meta)["state"]) == "queued" {
				b.life.block(t, env, s.number, meta, "unknown", "Delivery needs checking before this work can be retried.")
			}
		})
		b.mu.Unlock()
	}
}

// --- the work tools ---------------------------------------------------------------------

func reference(bound *binding) object {
	return object{"workItemId": cardID(bound.number), "workAttempt": bound.attempt}
}

// agentTurn is the running turn a work tool is called in.
func (l *lifecycle) agentTurn(sessionID string) *activeRun {
	run := l.active[sessionID]
	live, ok := l.b.liveOf(sessionID)
	if run == nil || !ok || live.turn != run.turn {
		throw(refusal{"bot/stale", "This work item or its evidence has changed. Refresh and try again."})
	}
	return run
}

func (l *lifecycle) bindAgentInput(t *btx, run *activeRun, bound *binding) {
	if run.input == nil {
		return
	}
	for _, alias := range run.input.aliases {
		l.bind(t, alias, bound.number, bound.attempt)
	}
	if origin := run.input.origin; origin != nil {
		l.bind(t, chatMessageKey(str(origin["sessionId"]), str(origin["messageId"])), bound.number, bound.attempt)
	}
}

func (l *lifecycle) openForAgent(t *btx, env *boardEnv, sessionID, botID string, parent *binding, args object, callID string) object {
	title, criteria := l.safe(args["title"], 160), l.safe(args["criteria"], 8000)
	if title == "" || criteria == "" || callID == "" {
		throwRefused("Provide a title and acceptance criteria.")
	}
	if str(args["id"]) != "" && parent == nil {
		throw(refusal{"bot/not-found", "This work item is unavailable in this conversation."})
	}
	run := l.agentTurn(sessionID)
	key := sourceKey("tool", string(jsonText([]any{sessionID, run.turn, callID})))
	if previous := l.fromAlias(t, key); previous != nil {
		out := reference(previous)
		out["requirementsRevision"] = workOfMeta(l.state(t.card(previous.number)))["requirements"]
		return out
	}
	room := env.roomOf(sessionID)
	var origin object
	if parent != nil {
		origin = obj(l.state(t.card(parent.number))["origin"])
	} else if run.input != nil {
		origin = run.input.origin
	}
	source := "chat"
	if room != "" {
		source = "group"
	}
	bound := l.create(t, env, key, createOptions{title: title, criteria: criteria, description: str(args["description"]), owner: botID,
		sessionID: sessionID, room: room, requester: botID, origin: origin, parent: parent, planned: parent != nil, source: source,
		agentManaged: true})
	row := t.card(bound.number)
	meta := l.state(row)
	if parent != nil {
		if args["required"] != true {
			workOfMeta(meta)["required"] = false
			l.write(t, env, row.number, meta, "", nil)
		}
		l.refreshParent(t, env, meta)
	} else {
		if origin != nil {
			key := string(jsonText([]any{firstString(origin["roomId"], origin["botId"]), origin["sessionId"], origin["messageId"]}))
			t.exec("UPDATE OR IGNORE board_cards SET origin_key=? WHERE number=?", key, bound.number)
		}
		l.start(t, env, bound, sessionID, run.turn)
		l.bindAgentInput(t, run, bound)
	}
	requirements := num(workOfMeta(l.state(t.card(bound.number)))["requirements"])
	if parent == nil {
		bound.requirements = requirements
		t.then(func() { run.bindings[bound.number] = bound })
	}
	out := reference(bound)
	out["requirementsRevision"] = requirements
	return out
}

func (l *lifecycle) linkForAgent(t *btx, env *boardEnv, sessionID, botID, id string) object {
	run := l.agentTurn(sessionID)
	bound := l.scoped(t, id, botID, env.roomOf(sessionID), false)
	if bound == nil {
		throw(refusal{"bot/not-found", "This work item is unavailable in this conversation."})
	}
	current := run.bindings[bound.number]
	row := t.card(bound.number)
	meta := l.state(row)
	work := workOfMeta(meta)
	receipt := reference(bound)
	receipt["requirementsRevision"] = work["requirements"]
	if current != nil && current.attempt == bound.attempt && !current.auxiliary {
		return receipt
	}
	waits := obj(work["waits"])
	awaiting := str(work["state"]) == "waiting" && work["terminal"] == nil && len(waits) > 0
	for key := range waits {
		awaiting = awaiting && (key == "report" || key == "progress")
	}
	if yes(work["root"]) || str(work["source"]) == "goal" || l.liveExecution(t, env, row.number) || (str(work["state"]) != "planned" && !awaiting) {
		throwRefused("Only a planned work item or one awaiting your update can be picked up in this turn.")
	}
	if len(l.b.pendingPrerequisites(t, env, row, meta)) > 0 {
		throwRefused("The work item is still waiting for prerequisites.")
	}
	work["agentManaged"] = true
	if str(work["state"]) == "planned" {
		l.move(t, env, row.number, meta, "queue", object{"actor": botID})
	} else {
		l.write(t, env, row.number, meta, "", nil)
	}
	l.start(t, env, bound, sessionID, run.turn)
	l.bindAgentInput(t, run, bound)
	bound.requirements = num(work["requirements"])
	t.then(func() { run.bindings[bound.number] = bound })
	return receipt
}

func (l *lifecycle) progressComment(t *btx, env *boardEnv, row *cardRow, execution object, args object, callID string, parent object) object {
	body := l.safe(args["text"], 8000)
	if body == "" {
		throwRefused("Record a milestone or a blocker.")
	}
	activity := "progress"
	if args["blocked"] == true {
		activity = "blocked"
	}
	var key []any
	if callID != "" {
		key = []any{"progress", execution["sessionId"], execution["turnId"], callID}
	}
	return l.b.talk.appendActivity(t, env, row, execution, activity, body, key, parent)
}

func (l *lifecycle) progressOnRun(t *btx, env *boardEnv, sessionID, botID string, item *binding, args object, callID string) object {
	if item == nil {
		return nil
	}
	row := t.card(item.number)
	run := l.active[sessionID]
	live, ok := l.b.liveOf(sessionID)
	if row == nil || run == nil || !ok || run.turn != live.turn {
		return nil
	}
	execution := object{"botId": botID, "sessionId": sessionID, "turnId": run.turn}
	parent := l.b.talk.progressThread(t, row, execution, live)
	roomID := env.roomOf(sessionID)
	roomWork := roomID != "" && ((row.kind == "room" && row.scope == roomID) || str(row.meta()["room"]) == roomID)
	if item.auxiliary && parent == nil && !roomWork {
		return nil
	}
	comment := l.progressComment(t, env, row, execution, args, callID, parent)
	if comment == nil {
		return nil
	}
	if !yes(comment["replayed"]) && parent == nil && row.kind == "task" && !item.auxiliary {
		l.b.tasks.progress(t, env, sessionID, botID, l.safe(args["text"], 500), args["blocked"] == true)
	}
	out := reference(item)
	out["commentId"], out["recorded"] = comment["id"], true
	return out
}

// tool runs a work tool for a Bot's session (work-board-lifecycle.js tool).
func (l *lifecycle) tool(env *boardEnv, sessionID, op string, args object, callID string) (any, error) {
	botID := env.ownerOf(sessionID)
	if botID == "" {
		return nil, refusal{"bot/not-found", "This work item is unavailable in this conversation."}
	}
	var result any
	err := l.b.transact(func(t *btx) {
		id := str(args["id"])
		item := l.current(t, sessionID, id)
		if item == nil && op == "context" {
			item = l.scoped(t, id, botID, env.roomOf(sessionID), true)
		}
		if op == "context" && id == "" && item == nil {
			refs := []any{}
			for _, bound := range l.workOf(t, sessionID) {
				refs = append(refs, reference(bound))
			}
			result = object{"workItems": refs}
			return
		}
		switch op {
		case "open":
			result = l.openForAgent(t, env, sessionID, botID, item, args, callID)
			return
		case "link":
			result = l.linkForAgent(t, env, sessionID, botID, id)
			return
		}
		if item == nil {
			if op == "progress" {
				var auxiliary *binding
				if run := l.active[sessionID]; run != nil {
					var list []*binding
					for _, number := range sortedNumbers(run.bindings) {
						list = append(list, run.bindings[number])
					}
					if id != "" {
						for _, bound := range list {
							if bound.auxiliary && cardID(bound.number) == id {
								auxiliary = bound
							}
						}
					} else if len(list) == 1 && list[0].auxiliary {
						auxiliary = list[0]
					}
				}
				if comment := l.progressOnRun(t, env, sessionID, botID, auxiliary, args, callID); comment != nil || id == "" {
					if comment != nil {
						result = comment
					}
					return
				}
			}
			throwRefused("Choose a work item from the current turn with work_context.")
		}
		row := t.card(item.number)
		meta := l.state(row)
		if op == "progress" && (meta == nil || item.auxiliary) {
			if comment := l.progressOnRun(t, env, sessionID, botID, item, args, callID); comment != nil {
				result = comment
			}
			return
		}
		if meta == nil {
			if op == "context" {
				out := reference(item)
				for key, value := range row.summary() {
					if key != "refs" {
						out[key] = value
					}
				}
				result = out
				return
			}
			if row.kind != "task" {
				throw(refusal{"bot/not-found", "This work item is unavailable in this conversation."})
			}
			result = l.submitTask(t, env, sessionID, botID, row, item, args)
			return
		}
		work := workOfMeta(meta)
		if str(meta["owner"]) != botID || num(work["attempt"]) != item.attempt {
			throw(refusal{"bot/not-found", "This work item is unavailable in this conversation."})
		}
		if op == "context" {
			out := reference(item)
			out["state"], out["requirementsRevision"], out["title"], out["criteria"] = work["state"], work["requirements"], meta["title"], meta["criteria"]
			out["checkpoint"], out["parent"] = work["progress"], meta["parent"]
			pending := []any{}
			waits := obj(work["waits"])
			for _, key := range waitOrder(waits) {
				pending = append(pending, waits[key])
			}
			out["pending"] = pending
			children := []any{}
			for _, child := range l.childrenOf(t, row.number) {
				m := child.meta()
				if !slices.ContainsFunc(strs(workOfMeta(m)["refs"]), func(ref string) bool { return !slices.Contains(strs(work["refs"]), ref) }) {
					children = append(children, object{"id": cardID(child.number), "title": m["title"], "state": workOfMeta(m)["state"]})
				}
			}
			out["children"] = children
			result = out
			return
		}
		if op == "submit" && !sameNumber(args["requirements_revision"], work["requirements"]) {
			throw(refusal{"bot/stale", "This work item or its evidence has changed. Refresh and try again."})
		}
		if state := str(work["state"]); state != "running" && state != "waiting" {
			throw(refusal{"bot/stale", "This work item or its evidence has changed. Refresh and try again."})
		}
		if op == "submit" {
			text := l.safe(args["summary"], 8000)
			var refs []string
			if list, ok := args["evidence_refs"].([]any); ok {
				for _, value := range list[:min(10, len(list))] {
					if ref := l.safe(value, 500); ref != "" && !slices.Contains(refs, ref) {
						refs = append(refs, ref)
					}
				}
			}
			if !l.stage(t, env, row.number, meta, text, refs, obj(work["execution"]), botID) {
				throwRefused("Summarize the verified result.")
			}
			delete(obj(work["waits"]), "report")
			l.write(t, env, row.number, meta, "", nil)
			out := reference(item)
			out["evidenceRevision"], out["submitted"] = work["evidenceRevision"], true
			result = out
			return
		}
		execution := obj(work["execution"])
		run := l.active[sessionID]
		if str(execution["sessionId"]) != sessionID || run == nil || num(execution["turnId"]) != run.turn {
			throw(refusal{"bot/stale", "This work item or its evidence has changed. Refresh and try again."})
		}
		comment := l.progressComment(t, env, row, execution, args, callID, nil)
		if comment == nil {
			throw(refusal{"bot/not-found", "This work item is unavailable in this conversation."})
		}
		out := reference(item)
		out["commentId"], out["recorded"] = comment["id"], true
		result = out
		if yes(comment["replayed"]) {
			return
		}
		progress := l.safe(args["text"], 500)
		work["progress"] = progress
		waits := obj(work["waits"])
		if args["blocked"] == true {
			actor := botID
			if str(args["next_actor"]) == "user" {
				actor = "user"
			}
			waits["progress"] = object{"type": "blocker", "reason": progress, "actor": actor}
			l.move(t, env, row.number, meta, "wait", object{"kind": "progress", "actor": botID, "text": progress})
		} else {
			delete(waits, "progress")
			if str(work["state"]) == "waiting" && len(waits) == 0 {
				l.move(t, env, row.number, meta, "start", object{"kind": "progress", "actor": botID, "text": progress})
			} else {
				l.write(t, env, row.number, meta, "progress", object{"actor": botID, "text": progress})
			}
		}
	})
	return result, err
}

// submitTask is work_submit on an assigned task: the evidence the delivery's
// reply reports.
func (l *lifecycle) submitTask(t *btx, env *boardEnv, sessionID, botID string, row *cardRow, item *binding, args object) object {
	stale := refusal{"bot/stale", "This work item or its evidence has changed. Refresh and try again."}
	task := t.get("tasks", row.source)
	delivery := t.get("botTaskDeliveries", str(task["assignmentId"]))
	if delivery == nil || str(delivery["sessionId"]) != sessionID || str(task["ownerId"]) != botID || item.attempt != num(task["attempt"]) ||
		(args["requirements_revision"] != nil && !sameNumber(args["requirements_revision"], float64(num(task["boardRequirementsRevision"])))) {
		throw(stale)
	}
	evidence := l.safe(args["summary"], 8000)
	if !isEvidence(evidence) {
		throwRefused("Summarize the verified result.")
	}
	live, ok := l.b.liveOf(sessionID)
	if !ok || live.work != str(task["assignmentId"]) {
		throw(stale)
	}
	t.update("botTaskDeliveries", str(delivery["id"]), object{"boardSubmission": object{"evidence": evidence,
		"requirements": num(task["boardRequirementsRevision"]), "turn": live.turn}})
	out := reference(item)
	out["submitted"] = true
	return out
}

// delegate opens the child work item of a Bot-to-Bot request (work_intent
// delegate) or binds a follow-up to the item it continues.
func (l *lifecycle) delegate(t *btx, env *boardEnv, d turns.Delivery, senderSession, criteria, workItemID, intent string) *binding {
	if intent != "delegate" && intent != "follow-up" {
		return nil
	}
	key := sourceKey("exchange", d.ExchangeID)
	if existing := l.fromAlias(t, key); existing != nil {
		return existing
	}
	if intent == "follow-up" {
		bound := l.scoped(t, workItemID, d.To, "", false)
		var meta object
		if bound != nil {
			meta = l.state(t.card(bound.number))
		}
		if bound == nil || meta == nil || str(workOfMeta(meta)["requester"]) != d.From {
			throw(refusal{"bot/not-found", "This work item is unavailable in this conversation."})
		}
		l.bind(t, key, bound.number, bound.attempt)
		return bound
	}
	var parent *binding
	if senderSession != "" {
		parent = l.current(t, senderSession, "")
	}
	var origin object
	if d.FromPart != "" {
		origin = object{"sessionId": d.FromPart, "botId": d.From, "messageId": d.ExchangeID}
	}
	source := "delegation"
	if d.RoomID != "" {
		source = "group"
	}
	return l.create(t, env, key, createOptions{title: firstString(d.Title, d.Text), criteria: firstString(criteria, d.Text), description: d.Text,
		origin: origin, owner: d.To, requester: d.From, sessionID: d.SessionID, room: d.RoomID, source: source, parent: parent})
}

// toolsetCheck keeps the agent import used by the step hook's signature.
var _ = agent.Place{}
