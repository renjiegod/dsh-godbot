package host

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/schedule"
	"github.com/renjiegod/godbot/internal/team"
)

// The work board on a writable host (plan P4 item 3): src/host/work-board.js and
// its modules over the same tables. Cards index their sources (assigned tasks,
// drafts, group tasks, automation runs and lifecycle work items); the read path
// (internal/team board.go) serves board-view and board-item from the stored
// summaries, and this host keeps those summaries current, adds what only a
// running team knows to an item's detail (BoardDetail), and runs board-action,
// board-comment and the work tools.
//
// Locks: board.mu serializes the board's operations. Under it the board reads the
// team state (r.mu, before a transaction opens) and writes godbot.db; it never
// calls the turn engine. Engine events reach the board through a serial queue
// (board.async) and the engine's own work runs in goroutines without board.mu,
// so the engine's lock is never taken under the board's and the board's never
// waits on the engine's.

const botWorkspaceID = "godbot-workspace"

type board struct {
	r  *Runtime
	mu sync.Mutex

	liveMu sync.Mutex
	live   map[string]*liveTurn

	queueMu   sync.Mutex
	queueCond *sync.Cond
	queue     []func()
	busy      bool

	timerMu  sync.Mutex
	timer    *time.Timer
	closed   atomic.Bool
	notified bool

	roomsDirty   atomic.Bool
	roomKeys     map[string]string
	roomsIndexed bool
	liveKeys     map[string]bool

	tasks *botTasks
	life  *lifecycle
	talk  *discussion
	full  *fullRuns
}

// liveTurn mirrors a session's running turn from its events: the turn number and
// the work its input answers (the delivery or request it was sent for), the role
// of its first input and what the Bot said in it.
type liveTurn struct {
	turn  int64
	work  string
	works []string
	role  string
	texts []string
}

func newBoard(r *Runtime) *board {
	b := &board{r: r, live: map[string]*liveTurn{}, roomKeys: map[string]string{}, liveKeys: map[string]bool{}}
	b.roomsDirty.Store(true)
	b.queueCond = sync.NewCond(&b.queueMu)
	b.tasks = newBotTasks(b)
	b.life = newLifecycle(b)
	b.talk = newDiscussion(b)
	b.full = &fullRuns{b: b}
	go b.worker()
	return b
}

// start brings the board up with the host: interrupted lifecycle work, deliveries
// a restart left uncertain, then the index.
func (b *board) start() {
	resuming := map[string]bool{}
	for _, id := range b.r.engine.RecoveryPending() {
		resuming[id] = true
	}
	restartWork := b.r.engine.RestartWorks()
	b.mu.Lock()
	b.life.recover()
	b.recoverClusterBots()
	b.tasks.restore(resuming)
	_ = b.transact(func(t *btx) { b.full.restore(t, restartWork) })
	b.talk.recover()
	b.mu.Unlock()
	b.schedule()
}

func (b *board) close() {
	b.closed.Store(true)
	b.timerMu.Lock()
	if b.timer != nil {
		b.timer.Stop()
	}
	b.timerMu.Unlock()
	b.queueMu.Lock()
	b.queueCond.Broadcast()
	b.queueMu.Unlock()
}

func (b *board) isClosed() bool { return b.closed.Load() }

// --- the serial queue for engine events -------------------------------------------

// async runs fn on the board's worker, after what was queued before it.
func (b *board) async(fn func()) {
	b.queueMu.Lock()
	b.queue = append(b.queue, fn)
	b.queueCond.Broadcast()
	b.queueMu.Unlock()
}

func (b *board) worker() {
	for {
		b.queueMu.Lock()
		for len(b.queue) == 0 && !b.closed.Load() {
			b.queueCond.Wait()
		}
		if len(b.queue) == 0 {
			b.queueMu.Unlock()
			return
		}
		fn := b.queue[0]
		b.queue = b.queue[1:]
		b.busy = true
		b.queueMu.Unlock()
		func() {
			defer func() {
				if p := recover(); p != nil {
					b.r.warn("godbot work board: %v", p)
				}
			}()
			fn()
		}()
		b.queueMu.Lock()
		b.busy = false
		b.queueCond.Broadcast()
		b.queueMu.Unlock()
	}
}

// flush waits until the events queued so far were handled.
func (b *board) flush() {
	b.queueMu.Lock()
	defer b.queueMu.Unlock()
	for (len(b.queue) > 0 || b.busy) && !b.closed.Load() {
		b.queueCond.Wait()
	}
}

// --- the engine's turns, mirrored -------------------------------------------------

func (b *board) liveOf(sessionID string) (liveTurn, bool) {
	b.liveMu.Lock()
	defer b.liveMu.Unlock()
	turn := b.live[sessionID]
	if turn == nil {
		return liveTurn{}, false
	}
	return liveTurn{turn: turn.turn, work: turn.work, works: slices.Clone(turn.works), role: turn.role, texts: slices.Clone(turn.texts)}, true
}

func (b *board) liveCopy() map[string]liveTurn {
	b.liveMu.Lock()
	defer b.liveMu.Unlock()
	out := make(map[string]liveTurn, len(b.live))
	for id, turn := range b.live {
		out[id] = liveTurn{turn: turn.turn, work: turn.work, works: slices.Clone(turn.works), role: turn.role, texts: slices.Clone(turn.texts)}
	}
	return out
}

// --- the team as the board sees it ------------------------------------------------

// boardEnv is what an operation reads of the team, taken before its transaction:
// the Bots and groups a viewer may see, questions and approvals, the live turns.
type boardEnv struct {
	bots         map[string]object
	rooms        map[string]object
	visibleBots  []object
	visibleRooms []object
	allowed      map[string]bool
	questions    object
	approvals    []object
	live         map[string]liveTurn
	mainBotIDs   []string
	chats        map[string]string
	places       map[string]agent.Place
	past         map[string]agent.Place
	// botOrder and roomOrder are the team's own order (state.json's object order).
	botOrder  []string
	roomOrder []string
}

var botEnvKeys = []string{"id", "name", "private", "sessionId", "role", "model", "appliedModel", "workDir", "sectionId",
	"openParts", "parts", "archivedConversations", "conversations", "threads", "accountProfileId"}
var roomEnvKeys = []string{"id", "name", "private", "members", "admin", "sessionId", "parts", "sessions", "tasks", "goal",
	"mode", "sectionId", "workBoardTasksRevision"}

func pick(value object, keys []string) object {
	out := object{}
	for _, key := range keys {
		if v, ok := value[key]; ok {
			out[key] = v
		}
	}
	return out
}

func (b *board) env() *boardEnv {
	env := &boardEnv{bots: map[string]object{}, rooms: map[string]object{}, allowed: map[string]bool{}, chats: map[string]string{}}
	b.r.read(func(st *teamState) {
		for _, bot := range st.all("bots") {
			copied := cloneValue(pick(bot, botEnvKeys))
			env.bots[str(bot["id"])] = copied
			env.chats[str(bot["id"])] = currentPart(bot)
			env.botOrder = append(env.botOrder, str(bot["id"]))
		}
		for _, room := range st.all("rooms") {
			env.rooms[str(room["id"])] = cloneValue(pick(room, roomEnvKeys))
			env.roomOrder = append(env.roomOrder, str(room["id"]))
		}
		env.questions = cloneValue(obj(st.fields["questions"]))
		env.mainBotIDs = st.mainBotIDs()
		env.places = maps.Clone(st.idx.places)
		env.past = maps.Clone(st.idx.past)
	})
	for _, id := range env.botOrder {
		if bot := env.bots[id]; !yes(bot["private"]) {
			env.visibleBots = append(env.visibleBots, bot)
			env.allowed["bot/"+str(bot["id"])] = true
		}
	}
	for _, id := range env.roomOrder {
		room := env.rooms[id]
		visible := !yes(room["private"])
		for _, member := range strs(room["members"]) {
			visible = visible && env.allowed["bot/"+member]
		}
		if visible {
			env.visibleRooms = append(env.visibleRooms, room)
		}
	}
	for _, room := range env.visibleRooms {
		env.allowed["room/"+str(room["id"])] = true
	}
	for _, raw := range b.r.approvalsView() {
		env.approvals = append(env.approvals, obj(raw))
	}
	env.live = b.liveCopy()
	return env
}

// sortedBots keeps the team's order of insertion as the JS object did, by the
// order the entities were loaded; the map has none, so sort by the stored order
// field when present, else by id.
func sortedBots(m map[string]object) []object {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make([]object, 0, len(m))
	for _, key := range keys {
		out = append(out, m[key])
	}
	return out
}

func (env *boardEnv) visibleBot(id string) object {
	if env.allowed["bot/"+id] {
		return env.bots[id]
	}
	return nil
}

func (env *boardEnv) visibleRoom(id string) object {
	if env.allowed["room/"+id] {
		return env.rooms[id]
	}
	return nil
}

// cardAllowed: every ref of the card's summary is a Bot or group the viewer sees.
func (env *boardEnv) cardAllowed(row *cardRow) bool {
	summary := row.summary()
	if summary == nil {
		return false
	}
	for _, ref := range strs(summary["refs"]) {
		if !env.allowed[ref] {
			return false
		}
	}
	return true
}

// chatOf is a Bot's current part.
func (env *boardEnv) chatOf(botID string) string { return env.chats[botID] }

// workOf is the work a session's running turn answers.
func (env *boardEnv) workOf(sessionID string) (string, int64, bool) {
	turn, ok := env.live[sessionID]
	if !ok {
		return "", 0, false
	}
	return turn.work, turn.turn, true
}

// --- cards -------------------------------------------------------------------------

type cardRow struct {
	number    int64
	kind      string
	scope     string
	source    string
	originKey any
	metaText  string
	summaryJS any
}

func cardOf(row object) *cardRow {
	if row == nil {
		return nil
	}
	n, _ := integer(row["number"])
	return &cardRow{number: n, kind: str(row["kind"]), scope: str(row["scope"]), source: str(row["source_id"]),
		originKey: row["origin_key"], metaText: str(row["meta"]), summaryJS: row["summary"]}
}

func (c *cardRow) meta() object {
	m := parseObject(c.metaText)
	if m == nil {
		m = object{}
	}
	return m
}

func (c *cardRow) summary() object { return parseObject(c.summaryJS) }

func (t *btx) card(number int64) *cardRow {
	return cardOf(t.row("SELECT * FROM board_cards WHERE number=?", number))
}

func (t *btx) source(kind, scope, id string) *cardRow {
	return cardOf(t.row("SELECT * FROM board_cards WHERE kind=? AND scope=? AND source_id=?", kind, scope, id))
}

func (t *btx) saveMeta(number int64, meta object) {
	t.exec("UPDATE board_cards SET meta=? WHERE number=?", string(jsonText(meta)), number)
}

// ensure is the card of a source, created when it has none.
func (b *board) ensure(t *btx, kind, scope, id string) *cardRow {
	if row := t.source(kind, scope, id); row != nil {
		return row
	}
	result := t.exec("INSERT INTO board_cards(kind,scope,source_id,meta,origin_key) VALUES(?,?,?,?,?)", kind, scope, id, "{}", nil)
	n, err := result.LastInsertId()
	must(err)
	return t.card(n)
}

// project stores a card's summary; true when it changed.
func (b *board) project(t *btx, env *boardEnv, row *cardRow) bool {
	if row == nil {
		return false
	}
	next := b.sourceSummary(t, env, row, row.meta())
	var text any
	if next != nil {
		text = string(jsonText(next))
	}
	if text == row.summaryJS {
		return false
	}
	t.exec("UPDATE board_cards SET summary=? WHERE number=?", text, row.number)
	return true
}

// changed bumps the board revision and, once the transaction commits, tells the
// clients (work-board feed event).
func (b *board) changed(t *btx) {
	t.exec("INSERT INTO board_version(id, revision) VALUES(1, 1) ON CONFLICT(id) DO UPDATE SET revision=revision+1")
	t.then(b.notify)
}

func (b *board) notify() {
	b.timerMu.Lock()
	if b.notified {
		b.timerMu.Unlock()
		return
	}
	b.notified = true
	b.timerMu.Unlock()
	go func() {
		time.Sleep(5 * time.Millisecond)
		b.timerMu.Lock()
		b.notified = false
		b.timerMu.Unlock()
		if !b.closed.Load() {
			b.r.publish("work-board", object{})
		}
	}()
}

// schedule syncs the board soon (work-board.js schedule, 75 ms).
func (b *board) schedule() {
	b.timerMu.Lock()
	defer b.timerMu.Unlock()
	if b.timer != nil || b.closed.Load() {
		return
	}
	b.timer = time.AfterFunc(75*time.Millisecond, func() {
		b.timerMu.Lock()
		b.timer = nil
		b.timerMu.Unlock()
		if b.closed.Load() {
			return
		}
		b.mu.Lock()
		more := b.sync()
		b.mu.Unlock()
		if more {
			b.schedule()
		}
	})
}

// teamSaved is rt.onSaved: rooms and discussions may have changed. It may run
// with the team state's lock held, so it takes no lock of the board's.
func (b *board) teamSaved() {
	b.roomsDirty.Store(true)
	b.schedule()
}

const dirtyPage = 2000

// sync brings the summaries up to date (work-board.js sync); true when more is
// left for another round. Called with board.mu held.
func (b *board) sync() bool {
	if b.isClosed() {
		return false
	}
	env := b.env()
	b.life.syncInteractions(env)
	b.life.sweep(env)
	more := false
	err := b.transact(func(t *btx) {
		changed := false
		rows := t.rows("SELECT kind,source_id FROM board_dirty LIMIT ?", dirtyPage)
		for _, dirty := range rows {
			row := b.ensure(t, str(dirty["kind"]), "", str(dirty["source_id"]))
			if b.project(t, env, row) {
				changed = true
			}
			t.exec("DELETE FROM board_dirty WHERE kind=? AND source_id=?", dirty["kind"], dirty["source_id"])
		}
		more = len(rows) == dirtyPage
		if b.roomsDirty.Swap(false) {
			if b.syncRooms(t, env) {
				changed = true
			}
		}
		active := map[string]bool{}
		for _, id := range b.tasks.activeDeliveries() {
			if delivery := t.get("botTaskDeliveries", id); str(delivery["taskId"]) != "" {
				active[str(delivery["taskId"])] = true
			}
		}
		for id := range b.liveKeys {
			active[id] = true
		}
		for id := range active {
			if row := t.source("task", "", id); row != nil && b.project(t, env, row) {
				changed = true
			}
		}
		b.liveKeys = map[string]bool{}
		for _, id := range b.tasks.activeDeliveries() {
			if delivery := t.get("botTaskDeliveries", id); str(delivery["taskId"]) != "" {
				b.liveKeys[str(delivery["taskId"])] = true
			}
		}
		for _, row := range t.cardsWhere("kind='run' AND json_extract(summary,'$.phase') IN ('doing','review','attention')") {
			if b.project(t, env, row) {
				changed = true
			}
		}
		if !more && b.releaseWaiting(t, env) {
			changed = true
		}
		if changed {
			b.changed(t)
		}
	})
	if err != nil {
		b.r.warn("godbot: work board refresh: %s", err)
		return false
	}
	return more
}

func (b *board) syncRooms(t *btx, env *boardEnv) bool {
	changed := false
	next := map[string]string{}
	for key, value := range b.roomKeys {
		next[key] = value
	}
	for _, room := range sortedBots(env.rooms) {
		roomID := str(room["id"])
		tasks := obj(room["tasks"])
		for _, id := range sortedKeysOf(tasks) {
			task := obj(tasks[id])
			key := string(jsonText([]any{roomID, id}))
			stamp := string(jsonText([]any{task["status"], task["updatedAt"], len(objects(task["notes"])), task["progress"], task["result"], task["reason"]}))
			next[key] = stamp
			if b.roomKeys[key] != stamp && b.project(t, env, b.ensure(t, "room", roomID, id)) {
				changed = true
			}
		}
	}
	var old []string
	if b.roomsIndexed {
		for key := range b.roomKeys {
			old = append(old, key)
		}
	} else {
		for _, row := range t.rows("SELECT scope,source_id FROM board_cards WHERE kind='room' AND summary IS NOT NULL") {
			old = append(old, string(jsonText([]any{row["scope"], row["source_id"]})))
		}
	}
	for _, key := range old {
		var parts []any
		_ = decode([]byte(key), &parts)
		if len(parts) != 2 {
			continue
		}
		scope, id := str(parts[0]), str(parts[1])
		if obj(obj(env.rooms[scope])["tasks"])[id] != nil {
			continue
		}
		delete(next, key)
		if row := t.source("room", scope, id); row != nil && row.summaryJS != nil {
			t.exec("UPDATE board_cards SET summary=NULL WHERE number=?", row.number)
			changed = true
		}
	}
	t.then(func() {
		b.roomKeys = next
		b.roomsIndexed = true
	})
	return changed
}

// warm syncs until the dirty queue is empty (work-board.js warm). Called with
// board.mu held.
func (b *board) warm() {
	for b.sync() {
	}
}

// --- endpoints ---------------------------------------------------------------------

// endpoint serves a board endpoint; handled false leaves the answer to the read
// path once the board is current.
func (b *board) endpoint(ctx context.Context, endpoint string, body map[string]any) (team.Reply, bool) {
	plainNumbers(body)
	switch endpoint {
	case "board-view", "board-item", "board-runs", "board-artifacts", "board-discussion", "board-comment-file":
		b.flush()
		b.mu.Lock()
		b.warm()
		b.mu.Unlock()
		return team.Reply{}, false
	case "board-action":
		value, err := b.action(ctx, body)
		if err != nil {
			return reply(nil, err), true
		}
		if value == nil {
			return team.Reply{}, false
		}
		return reply(value, nil), true
	case "board-comment":
		value, err := b.talk.action(ctx, body)
		return reply(value, err), true
	}
	return team.Reply{}, false
}

// readItem reads a card's detail as board-item answers it.
func (b *board) readItem(ctx context.Context, id string) (any, error) {
	if b.r.teamService == nil {
		return object{"id": id}, nil
	}
	answer := b.r.teamService.Call(ctx, team.BrowserOwner, team.Request{Endpoint: "board-item", Payload: jsonText(object{"id": id})})
	if !answer.OK {
		if answer.Error != nil {
			return nil, refusal{answer.Error.Code, answer.Error.Message}
		}
		return nil, errors.New("the work item could not be read")
	}
	return answer.Value, nil
}

var errDenied = refusal{"bot/not-found", "The work item does not exist or is not accessible."}
var errStale = refusal{"bot/refused", "The work item or its evidence was updated. Refresh and confirm again."}

// checkedRow is the card a request names, when the viewer may see it.
func (b *board) checkedRow(t *btx, env *boardEnv, req object) *cardRow {
	var row *cardRow
	if id := str(req["taskId"]); id != "" && str(req["id"]) == "" {
		row = t.source("task", "", id)
	} else {
		id := str(req["id"])
		if !boardIDPattern.MatchString(id) {
			throw(errDenied)
		}
		row = t.card(cardNumber(id))
	}
	if row == nil || row.summaryJS == nil || !env.cardAllowed(row) {
		throw(errDenied)
	}
	return row
}

// origin checks the conversation a card was opened from (work-board.js origin).
func (b *board) origin(env *boardEnv, input object) object {
	if input == nil {
		return nil
	}
	sessionID, botID, roomID := str(input["sessionId"]), str(input["botId"]), str(input["roomId"])
	if (botID != "") == (roomID != "") {
		throw(errDenied)
	}
	if botID != "" {
		bot := env.visibleBot(botID)
		if bot == nil || sessionID == "" || !(env.chatOf(botID) == sessionID || conversationHas(bot, sessionID)) {
			throw(errDenied)
		}
	} else {
		room := env.visibleRoom(roomID)
		if room == nil {
			throw(errDenied)
		}
		if sessionID != "" && sessionID != roomID && sessionID != roomPart(room) && !roomHasPart(room, sessionID) && !b.pastRoomPart(sessionID, roomID) {
			throw(errDenied)
		}
	}
	messageID := textField(input["messageId"], 256)
	if messageID == "" {
		throwRefused("The original message location is missing.")
	}
	out := object{"messageId": messageID}
	if botID != "" {
		out["botId"] = botID
	}
	if roomID != "" {
		out["roomId"] = roomID
	}
	if sessionID != "" {
		out["sessionId"] = sessionID
	} else {
		out["sessionId"] = roomID
	}
	if isSafeInt(input["turnId"]) {
		out["turnId"] = num(input["turnId"])
	}
	return out
}

func conversationHas(bot object, sessionID string) bool {
	for _, conversation := range ownConversations(bot) {
		if slices.Contains(conversation.Parts, sessionID) {
			return true
		}
	}
	return false
}

func roomHasPart(room object, sessionID string) bool {
	for _, part := range listOf(room["parts"]) {
		if id := firstString(obj(part)["sessionId"], part); id == sessionID {
			return true
		}
	}
	return false
}

func (b *board) pastRoomPart(sessionID, roomID string) bool {
	var ok bool
	b.r.read(func(st *teamState) {
		place, found := st.idx.past[sessionID]
		ok = found && place.RoomID == roomID
	})
	return ok
}

func (b *board) checkOwner(env *boardEnv, owner string) {
	if owner != "" && env.visibleBot(owner) == nil {
		throw(errDenied)
	}
}

// action is board-action (work-board.js action). It answers the card's detail.
func (b *board) action(ctx context.Context, req object) (any, error) {
	if b.isClosed() {
		return nil, refused("This workspace is read-only.")
	}
	requestID := textField(req["requestId"], 180)
	if requestID == "" || requestID != req["requestId"] {
		return nil, refused("This action needs a valid request ID.")
	}
	op := str(req["op"])
	b.flush()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.warm()
	digest := fingerprint(req)
	if op == "configure" || op == "bulk" {
		return b.manage(req, digest)
	}
	env := b.env()
	var number int64
	var previous object
	var runStop *object
	err := b.transact(func(t *btx) {
		previous = t.row("SELECT * FROM board_requests WHERE id=?", requestID)
		if previous != nil {
			if str(previous["fingerprint"]) != digest {
				throwRefused("This request ID was already used for another action.")
			}
			number = num(previous["number"])
			if previous["outcome"] == nil {
				row := t.card(number)
				confirmed := false
				if row != nil && row.kind == "room" {
					task := obj(obj(env.rooms[row.scope]["tasks"])[row.source])
					switch op {
					case "note":
						for _, note := range objects(task["notes"]) {
							confirmed = confirmed || (str(note["requestId"]) == requestID && yes(note["delivered"]))
						}
					case "cancel":
						confirmed = str(task["boardCancelRequest"]) == requestID
					}
				}
				if !confirmed {
					throwRefused("The last action was received, but its delivery still needs checking. See the original record.")
				}
				t.exec("UPDATE board_requests SET outcome='ok' WHERE id=?", requestID)
			}
			return
		}
		var row *cardRow
		if op != "create" {
			row = b.checkedRow(t, env, req)
			if version, ok := req["version"].(string); !ok || version != str(row.summary()["version"]) {
				throw(errStale)
			}
		}
		editOp := slices.Contains([]string{"edit-fields", "complete", "reopen", "withdraw"}, op)
		if op == "run-stop" {
			run := b.runOf(t, env, row, str(req["runId"]))
			if str(run["kind"]) == "team" && (!yes(run["canStop"]) || !sameNumber(req["turnId"], run["turnId"])) {
				throw(errRunChanged)
			}
			t.exec("INSERT INTO board_requests VALUES(?,?,?,NULL)", requestID, digest, row.number)
			number = row.number
			runStop = &run
			return
		}
		reviewRun := row != nil && row.kind == "run" && (op == "approve" || op == "reject")
		external := row != nil && row.kind != "work" && !editOp && op != "run-retry" &&
			(op == "note" || op == "cancel" || (row.kind == "run" && !reviewRun))
		if external {
			throwCode("bot/unavailable", "This Godbot host does not run "+op+" on this work item yet.")
		}
		recordRequest := func(n int64) {
			t.exec("INSERT INTO board_requests VALUES(?,?,?,?)", requestID, digest, n, "ok")
		}
		switch {
		case op == "create":
			row = b.createCard(t, env, req)
		case op == "run-retry":
			b.retryRun(t, env, row, req)
		case reviewRun:
			run := t.get("automationRuns", row.source)
			if str(row.summary()["phase"]) != "review" || textField(req["text"], 8000) == "" ||
				fullReviewTarget(t, run, str(req["childId"]), req["evidenceRevision"]) == nil {
				throw(errStale)
			}
			decision := "accept"
			if op == "reject" {
				decision = "rework"
			}
			err := catch(func() {
				_, next := b.full.review(t, env, object{"teamId": botWorkspaceID, "runId": row.source, "taskId": req["childId"],
					"revision": req["evidenceRevision"], "decision": decision, "evidence": req["text"]}, nil)
				if next != nil {
					t.then(next)
				}
			})
			var status *schedule.StatusError
			if errors.As(err, &status) {
				throwRefused(status.Message)
			}
			must(err)
		case row.kind == "work" && op != "edit-fields":
			b.life.action(t, env, row, req)
		case editOp:
			b.editCard(t, env, row, req)
		case row.kind == "draft":
			b.editDraft(t, env, row, req, op)
		default:
			b.taskAction(t, env, row, req, op)
		}
		recordRequest(row.number)
		b.project(t, env, t.card(row.number))
		b.changed(t)
		number = row.number
	})
	if err != nil {
		return nil, err
	}
	if runStop != nil {
		b.mu.Unlock()
		err := b.stopRun(ctx, number, *runStop)
		b.mu.Lock()
		_ = b.transact(func(t *btx) {
			if err != nil {
				t.exec("DELETE FROM board_requests WHERE id=? AND outcome IS NULL", requestID)
			} else {
				t.exec("UPDATE board_requests SET outcome='ok' WHERE id=?", requestID)
			}
		})
		if err != nil {
			return nil, err
		}
	}
	b.warm()
	b.mu.Unlock()
	defer b.mu.Lock()
	return b.readItem(ctx, cardID(number))
}

func (b *board) createCard(t *btx, env *boardEnv, req object) *cardRow {
	title := textField(req["title"], 160)
	if title == "" {
		throwRefused("Enter a title for the work item.")
	}
	b.checkOwner(env, str(req["owner"]))
	if room := str(req["room"]); room != "" && !env.allowed["room/"+room] {
		throw(errDenied)
	}
	origin := b.origin(env, obj(req["origin"]))
	var key any
	if origin != nil {
		key = string(jsonText([]any{firstString(origin["roomId"], origin["botId"]), origin["sessionId"], origin["messageId"]}))
		if existing := t.row("SELECT number FROM board_cards WHERE origin_key=?", key); existing != nil {
			return b.checkedRow(t, env, object{"id": cardID(num(existing["number"]))})
		}
	}
	meta := object{"title": title, "criteria": textField(req["criteria"], 8000), "owner": nilIfEmpty(str(req["owner"])),
		"room": nilIfEmpty(firstString(req["room"], origin["roomId"])), "origin": nilObject(origin), "priority": float64(0),
		"version": float64(1), "updated": float64(b.r.now())}
	editPlanning(meta, req, "draft", "todo", t.boardCatalog(env))
	if commentID := str(req["commentId"]); commentID != "" {
		if str(meta["parent"]) == "" {
			throwRefused("Choose the parent work item that holds the comment.")
		}
		meta["snapshot"] = b.talk.snapshot(t, env, str(meta["parent"]), commentID)
	}
	result := t.exec("INSERT INTO board_cards(kind,scope,source_id,meta,origin_key) VALUES(?,?,?,?,?)", "draft", "", b.r.cfg.NewID(), string(jsonText(meta)), key)
	n, err := result.LastInsertId()
	must(err)
	row := t.card(n)
	if snapshot := obj(meta["snapshot"]); len(objects(snapshot["attachments"])) > 0 {
		snapshot["attachments"] = b.talk.copySnapshotFiles(t, objects(snapshot["attachments"]), "snapshot/"+strconvItoa(n))
		t.saveMeta(n, meta)
	}
	b.assertValid(t, env, row, meta, object{})
	return row
}

func nilObject(o object) any {
	if o == nil {
		return nil
	}
	return o
}

func (b *board) editDraft(t *btx, env *boardEnv, row *cardRow, req object, op string) {
	meta := row.meta()
	if yes(meta["archived"]) || !slices.Contains([]string{"edit", "archive", "dispatch"}, op) {
		throw(errStale)
	}
	if owner, ok := req["owner"]; ok {
		o := str(owner)
		b.checkOwner(env, o)
		if o != "" || str(meta["assignee"]) == "" || strings.HasPrefix(str(meta["assignee"]), "bot/") {
			meta["owner"] = nilIfEmpty(o)
			if o != "" {
				meta["assignee"] = "bot/" + o
			} else {
				meta["assignee"] = ""
			}
		}
	}
	if assignee, ok := req["assignee"]; ok {
		editPlanning(meta, object{"assignee": assignee}, "draft", "todo", t.boardCatalog(env))
	}
	if criteria, ok := req["criteria"]; ok {
		meta["criteria"] = textField(criteria, 8000)
	}
	if title, ok := req["title"]; ok {
		meta["title"] = textField(title, 160)
		if meta["title"] == "" {
			throwRefused("Enter a title for the work item.")
		}
	}
	if priority, ok := req["priority"]; ok {
		editPlanning(meta, object{"priority": priority}, "draft", "todo", object{})
	}
	meta["updated"] = float64(b.r.now())
	meta["version"] = float64(num(meta["version"]) + 1)
	if op == "archive" {
		meta["archived"] = true
		delete(meta, "dispatchPending")
	}
	if op == "dispatch" {
		b.dispatchDraft(t, env, row, meta)
	}
	t.saveMeta(row.number, meta)
}

// dispatchOwner is the Bot a draft goes to: its Bot, or the owner Bot of its group.
func (b *board) dispatchOwner(env *boardEnv, meta object) string {
	assignee := str(meta["assignee"])
	if assignee == "" && str(meta["owner"]) != "" {
		assignee = "bot/" + str(meta["owner"])
	}
	owner := ""
	if roomID, ok := strings.CutPrefix(assignee, "room/"); ok {
		if room := env.visibleRoom(roomID); room != nil {
			owner = str(room["admin"])
		}
	} else if botID, ok := strings.CutPrefix(assignee, "bot/"); ok {
		owner = botID
	}
	if owner == "" {
		throwRefused("Choose a Bot, or a group that has an owner Bot.")
	}
	b.checkOwner(env, owner)
	return owner
}

// dispatchDraft assigns a draft: it becomes a task card, or waits for its
// prerequisites (dispatchPending).
func (b *board) dispatchDraft(t *btx, env *boardEnv, row *cardRow, meta object) {
	if yes(meta["archived"]) || str(meta["duplicateOf"]) != "" || slices.Contains([]string{"backlog", "done", "history"}, str(meta["statusId"])) ||
		slices.Contains([]string{"done", "history"}, str(meta["statusPhase"])) {
		throw(errStale)
	}
	ownerID := b.dispatchOwner(env, meta)
	if str(meta["criteria"]) == "" {
		throwRefused("Add acceptance criteria before assigning the work.")
	}
	if len(b.pendingPrerequisites(t, env, row, meta)) > 0 {
		meta["dispatchPending"] = object{"at": float64(b.r.now())}
		return
	}
	req := object{"action": "task.create", "teamId": botWorkspaceID, "title": meta["title"], "criteria": meta["criteria"],
		"ownerId": ownerID, "boardNumber": float64(row.number), "boardOrigin": meta["origin"]}
	if description := str(meta["description"]); description != "" {
		req["boardDescription"] = description
	}
	if meta["snapshot"] != nil {
		req["boardSnapshot"] = meta["snapshot"]
	}
	task := b.tasks.apply(t, env, req)
	delete(meta, "dispatchPending")
	delete(meta, "dispatchError")
	t.exec("UPDATE board_cards SET kind='task',source_id=? WHERE number=?", task["id"], row.number)
}

// releaseWaiting dispatches drafts whose prerequisites are done.
func (b *board) releaseWaiting(t *btx, env *boardEnv) bool {
	changed := false
	for _, row := range t.cardsWhere("kind='draft' AND json_extract(meta,'$.dispatchPending') IS NOT NULL ORDER BY number") {
		meta := row.meta()
		if len(b.pendingPrerequisites(t, env, row, meta)) > 0 {
			continue
		}
		if summary := row.summary(); summary != nil && !env.cardAllowed(row) {
			continue
		}
		t.exec("SAVEPOINT board_release")
		err := catch(func() {
			b.dispatchDraft(t, env, row, meta)
			t.saveMeta(row.number, meta)
			b.project(t, env, t.card(row.number))
		})
		if err == nil {
			t.exec("RELEASE board_release")
			changed = true
			continue
		}
		t.exec("ROLLBACK TO board_release")
		t.exec("RELEASE board_release")
		if str(meta["dispatchError"]) == err.Error() {
			continue
		}
		meta = row.meta()
		meta["dispatchError"] = err.Error()
		t.saveMeta(row.number, meta)
		changed = b.project(t, env, t.card(row.number)) || changed
	}
	return changed
}

// taskAction is review, retry and transfer of an assigned task.
func (b *board) taskAction(t *btx, env *boardEnv, row *cardRow, req object, op string) {
	detail := b.liveDetail(t, env, row)
	if !slices.Contains(strs(detail["actions"]), op) {
		throw(errStale)
	}
	task := t.require("tasks", row.source)
	request := object{"teamId": botWorkspaceID, "taskId": row.source, "expectedRevision": task["revision"],
		"expectedEvidenceRevision": float64(num(task["evidenceRevision"]))}
	switch op {
	case "approve", "reject":
		if !sameNumber(req["evidenceRevision"], task["evidenceRevision"]) {
			throw(errStale)
		}
		request["action"] = "task.review"
		request["approve"] = op == "approve"
		request["evidence"] = textField(req["text"], 8000)
		b.tasks.apply(t, env, request)
	case "retry":
		request["action"] = "task.retry"
		b.tasks.apply(t, env, request)
	case "transfer":
		meta := row.meta()
		assignee := str(req["assignee"])
		if assignee == "" && str(req["owner"]) != "" {
			assignee = "bot/" + str(req["owner"])
		}
		owner := b.dispatchOwner(env, object{"assignee": assignee, "owner": req["owner"]})
		request["action"] = "task.transfer"
		request["ownerId"] = owner
		b.tasks.apply(t, env, request)
		meta["assignee"] = assignee
		meta["version"] = float64(max(num(meta["version"]), 1) + 1)
		t.saveMeta(row.number, meta)
	default:
		throw(errStale)
	}
}

func sameNumber(a, b any) bool {
	x, okA := integer(a)
	y, okB := integer(b)
	if !okB {
		y, okB = 0, b == nil
	}
	return okA && okB && x == y
}

// editCard is edit-fields, complete, reopen and withdraw (work-board.js editCard).
func (b *board) editCard(t *btx, env *boardEnv, row *cardRow, req object) {
	before := row.meta()
	meta := row.meta()
	base := row.summary()
	op := str(req["op"])
	var nextOwner string
	switch op {
	case "complete":
		if row.kind != "draft" || yes(meta["archived"]) || str(meta["duplicateOf"]) != "" || slices.Contains([]string{"done", "history"}, str(base["phase"])) {
			throw(errStale)
		}
		if len(b.pendingPrerequisites(t, env, row, meta)) > 0 {
			throwRefused("Some prerequisites are still open.")
		}
		meta["statusId"], meta["statusPhase"] = "done", "done"
		delete(meta, "dispatchPending")
	case "reopen":
		if row.kind != "draft" || (str(meta["duplicateOf"]) == "" && !slices.Contains([]string{"done", "history"}, str(base["phase"]))) {
			throw(errStale)
		}
		meta["archived"], meta["duplicateOf"], meta["statusId"], meta["statusPhase"] = false, "", "todo", "todo"
	case "withdraw":
		if row.kind != "draft" || meta["dispatchPending"] == nil {
			throw(errStale)
		}
		delete(meta, "dispatchPending")
		delete(meta, "dispatchError")
	default:
		input := object{}
		for key, value := range req {
			input[key] = value
		}
		current := str(meta["assignee"])
		if current == "" {
			current = "bot/" + str(base["owner"])
		}
		if row.kind == "task" && str(input["assignee"]) != "" && str(input["assignee"]) != current {
			nextOwner = b.dispatchOwner(env, object{"assignee": input["assignee"]})
			meta["assignee"] = input["assignee"]
			delete(input, "assignee")
		} else if row.kind != "draft" && input["assignee"] != nil && str(input["assignee"]) == current {
			delete(input, "assignee")
		}
		if list, ok := input["blockedBy"].([]any); ok {
			for _, id := range strs(before["blockedBy"]) {
				if b.visibleCard(t, env, id) == nil {
					list = append(list, id)
				}
			}
			input["blockedBy"] = list
		}
		editPlanning(meta, input, row.kind, str(base["phase"]), t.boardCatalog(env))
		if req["title"] != nil {
			meta["title"] = textField(req["title"], 160)
			if meta["title"] == "" {
				throwRefused("Enter a title for the work item.")
			}
		}
		if req["criteria"] != nil {
			meta["criteria"] = textField(req["criteria"], 8000)
			if meta["criteria"] == "" && row.kind == "task" {
				throwRefused("Assigned work needs acceptance criteria.")
			}
		}
		if row.kind == "draft" && str(meta["statusPhase"]) == "done" && len(b.pendingPrerequisites(t, env, row, meta)) > 0 {
			throwRefused("Some prerequisites are still open.")
		}
		if row.kind == "draft" && (str(meta["duplicateOf"]) != "" || str(meta["statusId"]) == "backlog" ||
			slices.Contains([]string{"done", "history"}, str(meta["statusPhase"]))) {
			delete(meta, "dispatchPending")
		}
	}
	if row.kind == "task" {
		task := t.require("tasks", row.source)
		title := firstString(meta["title"], task["title"])
		criteria := str(task["criteria"])
		if c, ok := meta["criteria"].(string); ok {
			criteria = c
		}
		description := str(task["boardDescription"])
		if d, ok := meta["description"].(string); ok {
			description = d
		}
		if title != str(task["title"]) || criteria != str(task["criteria"]) || description != str(task["boardDescription"]) {
			task = b.tasks.change(t, task, object{"title": title, "criteria": criteria, "boardDescription": description,
				"boardRequirementsRevision": num(task["boardRequirementsRevision"]) + 1})
		}
		if nextOwner != "" && str(task["ownerId"]) != nextOwner {
			b.tasks.apply(t, env, object{"action": "task.transfer", "teamId": botWorkspaceID, "taskId": task["id"],
				"expectedRevision": task["revision"], "ownerId": nextOwner})
		}
	}
	audit := func(m object) object {
		out := planningFields(m)
		out["title"] = firstString(m["title"], base["title"])
		out["criteria"] = str(m["criteria"])
		out["priority"] = num(m["priority"])
		out["archived"] = yes(m["archived"])
		out["pendingDispatch"] = m["dispatchPending"] != nil
		return out
	}
	was, next := audit(before), audit(meta)
	var changes []any
	for _, key := range sortedKeysOf(next) {
		if string(jsonText(next[key])) != string(jsonText(was[key])) {
			changes = append(changes, object{"field": key, "before": was[key], "after": next[key]})
		}
	}
	if len(changes) == 0 {
		return
	}
	meta["version"] = float64(num(before["version"]) + 1)
	meta["updated"] = float64(b.r.now())
	b.savePlanning(t, env, row, before, meta)
	if row.kind == "work" {
		b.life.requirements(t, env, row, before, meta)
	}
	t.put("boardEditHistory", object{"id": b.r.cfg.NewID(), "number": row.number, "at": meta["updated"],
		"reason": textField(req["reason"], 1000), "changes": changes})
}

// manage is configure and bulk (work-board.js manage).
func (b *board) manage(req object, digest string) (any, error) {
	env := b.env()
	var result any
	err := b.transact(func(t *btx) {
		if prior := t.get("boardManagementRequests", str(req["requestId"])); prior != nil {
			if str(prior["fingerprint"]) != digest {
				throwRefused("This request ID was already used for another action.")
			}
			result = prior["result"]
			return
		}
		if str(req["op"]) == "configure" {
			entry := obj(req["entry"])
			if entry == nil {
				entry = object{}
			}
			result = b.mutateBoardCatalog(t, entry)
		} else {
			items := objects(req["items"])
			if list, ok := req["items"].([]any); !ok || len(list) > 100 || len(list) == 0 {
				throwRefused("Select 1–100 work items.")
			}
			applied, rejected := []any{}, []any{}
			for _, item := range items {
				id := str(item["id"])
				if slices.Contains(applied, any(id)) {
					continue
				}
				t.exec("SAVEPOINT board_bulk_item")
				err := catch(func() {
					row := b.checkedRow(t, env, object{"id": id})
					if str(item["version"]) != str(row.summary()["version"]) {
						throw(errStale)
					}
					patch := object{}
					for key, value := range obj(req["patch"]) {
						patch[key] = value
					}
					patch["op"] = "edit-fields"
					b.editCard(t, env, row, patch)
					b.project(t, env, t.card(row.number))
					applied = append(applied, id)
				})
				if err != nil {
					t.exec("ROLLBACK TO board_bulk_item")
					rejected = append(rejected, object{"id": id, "reason": err.Error()})
				}
				t.exec("RELEASE board_bulk_item")
			}
			result = object{"applied": applied, "rejected": rejected}
		}
		t.put("boardManagementRequests", object{"id": req["requestId"], "fingerprint": digest, "result": result})
		b.changed(t)
	})
	if err != nil {
		return nil, err
	}
	b.schedule()
	return cloneValue(result), nil
}
