package turns

// The work tree (core/handoffs.js): a Bot's request to another Bot is a piece of
// work; what the recipient hands on while it works on it hangs below it, and the
// answer goes up only once all of that came back. Routing and recovery read it
// (turns.md §9). The tree is a durable field of the team (state.works, Store); a
// long result keeps only its start there and the whole of it in a file of its own
// (handoff-results/<id>.txt, SEM-WORK-004). A wait the user gave up, or whose
// target was deleted, settles with an explicit result (abandonWork, SEM-ROUTE-021,
// SEM-WORK-003).

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Work is one entry of state.works.
type Work struct {
	From     string       `json:"from,omitempty"`
	To       string       `json:"to,omitempty"`
	Room     string       `json:"room,omitempty"`
	Parent   string       `json:"parent,omitempty"`
	FromRoom string       `json:"fromRoom,omitempty"`
	FromPart string       `json:"fromPart,omitempty"`
	Name     string       `json:"name,omitempty"`
	Child    string       `json:"child,omitempty"`
	Open     []string     `json:"open"`
	Results  []WorkResult `json:"results"`
	Held     string       `json:"held,omitempty"`
	Late     bool         `json:"late,omitempty"`
	At       int64        `json:"at"`
}

// WorkResult is what came back for a work. A long one keeps its start in Text,
// its whole length in Length and the whole of it in File.
type WorkResult struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Text            string `json:"text"`
	Child           string `json:"child,omitempty"`
	Length          int    `json:"length,omitempty"`
	File            string `json:"file,omitempty"`
	At              int64  `json:"at"`
	Failed          bool   `json:"failed,omitempty"`
	Abandoned       bool   `json:"abandoned,omitempty"`
	AbandonedAt     int64  `json:"abandonedAt,omitempty"`
	AbandonedReason string `json:"abandonedReason,omitempty"`
}

// AbandonedWork is a wait the user gave up (state.abandonedWorks): a reply that
// arrives afterwards is known for a late answer.
type AbandonedWork struct {
	At      int64  `json:"at"`
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	Room    string `json:"room,omitempty"`
	Parent  string `json:"parent,omitempty"`
	Name    string `json:"name,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Waiting string `json:"waiting,omitempty"`
}

const abandonedKept = 100

// textLen is a text's length as JavaScript counts it.
func textLen(s string) int { return utf16Len(s) }

// headOf is the start of a text, at most n UTF-16 units (text.js headOf).
func headOf(text string, n int) string {
	units := utf16.Encode([]rune(text))
	if len(units) <= n {
		return text
	}
	return string(utf16.Decode(units[:n]))
}

// WorkObserver is optional on Hooks: the host's work board follows the works it
// opened for an assigned task or a discussion comment (bot-task-workspace.js
// botReply and botFailed, work-board-discussion.js reply). Called with the
// engine's lock held: it must not call the engine.
type WorkObserver interface {
	// WorkClosed receives the reply and the terminal outcome, when it came
	// from a turn. A failed or stopped turn can still send a notice.
	WorkClosed(id, text string, ending *EndReason)
	// WorkDropped: the work ended without an answer.
	WorkDropped(id string)
}

// WorkTracker is optional on Hooks: the work board's tracking of a Bot-to-Bot
// request (message_bot with work_intent, work-board-lifecycle.js delegate). It is
// called with the engine's lock held, before the request is stored, and must not
// call the engine; an error refuses the request.
type WorkTracker interface {
	TrackDelegation(d Delivery, senderSession, criteria, workItemID, intent string) (tracked bool, err error)
	TrackAdmissionFailed(exchangeID string)
	// FollowUpPart is the conversation a follow-up to the work item goes to; an
	// error refuses the follow-up.
	FollowUpPart(workItemID, from, to string) (string, error)
}

// WorkWatcher is optional on Hooks: full-team CI runs (full-team-runs.js attach)
// follow what a Bot hands on under the work a run opened. Called with the
// engine's lock held: it must not call the engine.
type WorkWatcher interface {
	// WorkTracked reports whether the work needs a tracked reply.
	WorkTracked(id string) bool
	// WorkTurnEnding observes a turn before routing its replies.
	WorkTurnEnding(sessionID string, turn int64, reason EndReason)
	// WorkSubagentFailed records a subagent outcome before its work closes.
	WorkSubagentFailed(id, reason string)
	// WorkOpening: a work opens under another (Parent); an error refuses it.
	WorkOpening(id string, work Work) error
	// WorkHeld: the Bot that answers a work ended its turn while what it handed
	// on is still out.
	WorkHeld(id string)
	// WorkAbandoned: the user gave up waiting for a work, before it closes with
	// the explicit result that says so.
	WorkAbandoned(id string)
}

// watchOpening asks the watcher before a work opens under another.
func (e *Engine) watchOpening(id string, work Work) error {
	watcher, ok := e.hooks.(WorkWatcher)
	if !ok || work.Parent == "" || e.works[work.Parent] == nil {
		return nil
	}
	return watcher.WorkOpening(id, work)
}

// CloseWork closes a work whose answer is text, as a turn that answered it does.
func (e *Engine) CloseWork(id, name, text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closeWork(id, name, text)
	e.saveSoon()
}

// OpenWork opens a work: a request id with who asked (From) and who answers (To),
// under the work the sender was doing (Parent).
func (e *Engine) OpenWork(id string, work Work) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.watchOpening(id, work); err != nil {
		return err
	}
	e.openWork(id, work)
	e.saveSoon()
	return nil
}

func (e *Engine) openWork(id string, work Work) {
	above := e.works[work.Parent]
	if above == nil {
		work.Parent = ""
	}
	work.Open, work.Results, work.At = []string{}, []WorkResult{}, e.now()
	e.works[id] = &work
	e.touch(FieldWorks, id)
	if above != nil {
		above.Open = append(above.Open, id)
		e.touch(FieldWorks, work.Parent)
	}
}

// Works returns a copy of the work tree.
func (e *Engine) Works() map[string]Work {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]Work, len(e.works))
	for id, work := range e.works {
		copied := *work
		copied.Open, copied.Results = slices.Clone(work.Open), slices.Clone(work.Results)
		out[id] = copied
	}
	return out
}

// LoadWorks replaces the work tree, as the team state keeps it.
func (e *Engine) LoadWorks(works map[string]Work) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id := range e.works {
		e.touch(FieldWorks, id)
	}
	e.works = map[string]*Work{}
	for id, work := range maps.Clone(works) {
		copied := work
		e.works[id] = &copied
		e.touch(FieldWorks, id)
	}
}

var plainResultName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
var keptResultName = regexp.MustCompile(`^[A-Za-z0-9_-]+\.txt$`)

// resultName is a work's file name: its id when plain, else a hash of it.
func resultName(id string) string {
	if plainResultName.MatchString(id) {
		return id + ".txt"
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:]) + ".txt"
}

// keepResult writes a long result whole to a file of its own, before the team
// file names it; "" when it is short or could not be kept.
func (e *Engine) keepResult(id, text string) string {
	if textLen(text) <= textKept || e.cfg.ResultsDir == "" || e.readOnly() {
		return ""
	}
	name := resultName(id)
	path := filepath.Join(e.cfg.ResultsDir, name)
	temp := path + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	err := os.MkdirAll(e.cfg.ResultsDir, 0o700)
	if err == nil {
		err = os.WriteFile(temp, []byte(text), 0o600)
	}
	if err == nil {
		err = os.Rename(temp, path)
	}
	if err != nil {
		e.warn("godbot: result of work %s not kept whole: %s", id, err)
		_ = os.Remove(temp)
		return ""
	}
	return name
}

// dropResult removes the copy of a result its answer already carries, unless a
// saved work still names it.
func (e *Engine) dropResult(file string) {
	if !keptResultName.MatchString(file) || e.cfg.ResultsDir == "" || e.readOnly() {
		return
	}
	for _, work := range e.works {
		if slices.ContainsFunc(work.Results, func(r WorkResult) bool { return r.File == file }) {
			return
		}
	}
	_ = os.Remove(filepath.Join(e.cfg.ResultsDir, file))
}

// resultText is a result whole when it can still be found, else its start.
func (e *Engine) resultText(result WorkResult) (string, bool) {
	if text, ok := e.whole[result.ID]; ok {
		return text, true
	}
	if result.Length == 0 {
		return result.Text, true
	}
	if keptResultName.MatchString(result.File) && e.cfg.ResultsDir != "" {
		if raw, err := os.ReadFile(filepath.Join(e.cfg.ResultsDir, result.File)); err == nil && textLen(string(raw)) == result.Length {
			return string(raw), true
		}
	}
	return result.Text, false
}

// closeWork removes a work whose answer is on its way; the result joins the work
// above it, which goes on waiting until a turn reads the answer. It returns that work.
func (e *Engine) closeWork(id, name, text string) string {
	return e.closeWorkWith(id, name, text, nil, nil)
}

func (e *Engine) closeWorkWith(id, name, text string, ending *EndReason, extra func(*WorkResult)) string {
	work := e.works[id]
	if work == nil {
		return ""
	}
	if observer, ok := e.hooks.(WorkObserver); ok {
		observer.WorkClosed(id, text, ending)
	}
	delete(e.works, id)
	e.touch(FieldWorks, id)
	for childID, child := range e.works {
		if child.Parent == id {
			child.Parent = ""
			e.touch(FieldWorks, childID)
		}
	}
	above := e.works[work.Parent]
	if above != nil {
		result := WorkResult{ID: id, Name: name, Text: headOf(text, textKept), Child: work.Child, At: e.now()}
		if n := textLen(text); n > textKept {
			result.Length = n
			result.File = e.keepResult(id, text)
		}
		if extra != nil {
			extra(&result)
		}
		above.Results = append(above.Results, result)
		e.touch(FieldWorks, work.Parent)
		e.whole[id] = text
	}
	for _, result := range work.Results {
		delete(e.whole, result.ID)
	}
	if err := e.save(false); err == nil {
		for _, result := range work.Results {
			e.dropResult(result.File)
		}
	}
	if above == nil {
		return ""
	}
	return work.Parent
}

type subRun struct{ id, parent string }

// subWorkRun is the subagent run a settlement notice names: the earliest settled
// run of that child not read yet, else a run of it still out.
func (e *Engine) subWorkRun(child string) *subRun {
	var settled *subRun
	var settledAt int64
	var live *subRun
	ids := slices.Sorted(maps.Keys(e.works))
	for _, workID := range ids {
		work := e.works[workID]
		for _, openID := range work.Open {
			at := slices.IndexFunc(work.Results, func(r WorkResult) bool { return r.ID == openID })
			name := openID
			if at >= 0 && work.Results[at].Child != "" {
				name = work.Results[at].Child
			} else if w := e.works[openID]; at < 0 && w != nil && w.Child != "" {
				name = w.Child
			}
			if name != child {
				continue
			}
			if at < 0 {
				if live == nil {
					live = &subRun{openID, workID}
				}
			} else if settled == nil || work.Results[at].At < settledAt {
				settled, settledAt = &subRun{openID, workID}, work.Results[at].At
			}
		}
	}
	if settled != nil {
		return settled
	}
	return live
}

// SettleSubWork closes a subagent run's sub-work with its closing text.
func (e *Engine) SettleSubWork(runID, text, child string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.settleSubWork(runID, text, child)
}

func (e *Engine) settleSubWork(runID, text, child string) {
	key := runID
	if e.works[key] == nil {
		key = child
	}
	work := e.works[key]
	if work == nil {
		e.lateSubWorkResult(runID, child, text)
		return
	}
	name := work.Name
	if name == "" {
		name = "subagent"
	}
	e.closeWork(key, name, text)
}

// lateSubWorkResult hands the closing text of a run whose wait was given up to the
// Bot that waited, marked late.
func (e *Engine) lateSubWorkResult(runID, child, text string) {
	late := e.takeAbandoned(runID)
	if late == nil {
		late = e.takeAbandoned(child)
	}
	if late == nil || text == "" {
		return
	}
	waiting := late.Waiting
	if waiting == "" {
		if parent := e.works[late.Parent]; parent != nil {
			waiting = parent.To
		}
	}
	if _, ok := e.botOf(waiting); !ok {
		return
	}
	name := late.Name
	if name == "" {
		name = "the subagent"
	}
	no := false
	e.deliverLater(Delivery{FromName: name, To: waiting, Text: LateAnswer + text, Role: "reply", ExchangeID: e.cfg.NewID(),
		RecordExchange: &no}, "the late result of "+name+" did not arrive")
}

// subEndText is a settled child's closing text, or why it ended without one.
func subEndText(text, reason string) string {
	if text == "" {
		if reason == "" {
			return "subagent ended without a closing message."
		}
		return "subagent ended (" + reason + ") without a closing message."
	}
	if reason == "" || reason == "completed" {
		return text
	}
	return "subagent ended (" + reason + ") before it finished. What it had written:\n" + text
}

// openSubWork hangs a subagent run under the work the parent's turn answers
// (subagent/start, SEM-SUB-004).
func (e *Engine) openSubWork(parent, child string) {
	entry := e.live[parent]
	if entry == nil || !entry.hasTurn {
		return
	}
	work := workOf(entry.info)
	self := e.selfOf(parent)
	if work == "" || self == "" || e.owner(parent).Kind != PrivateChat || !e.ownsWork(self, work) {
		return
	}
	id := e.cfg.NewID()
	sub := Work{From: self, Parent: work, Name: "subagent", Child: child}
	_ = e.watchOpening(id, sub)
	e.openWork(id, sub)
	e.saveSoon()
}

// settleSubRun closes the run of a child that is still out with its closing text.
func (e *Engine) settleSubRun(child, text, reason string) {
	for _, id := range slices.Sorted(maps.Keys(e.works)) {
		if work := e.works[id]; work.Child == child {
			if watcher, ok := e.hooks.(WorkWatcher); ok && reason != "completed" {
				watcher.WorkSubagentFailed(id, reason)
			}
			e.settleSubWork(id, subEndText(text, reason), child)
			return
		}
	}
	e.lateSubWorkResult(child, child, subEndText(text, reason))
}

func (e *Engine) dropWork(id string) {
	work := e.works[id]
	if work == nil {
		return
	}
	if observer, ok := e.hooks.(WorkObserver); ok {
		observer.WorkDropped(id)
	}
	delete(e.works, id)
	e.touch(FieldWorks, id)
	if above := e.works[work.Parent]; above != nil {
		above.Open = slices.DeleteFunc(above.Open, func(other string) bool { return other == id })
		e.touch(FieldWorks, work.Parent)
	}
	for _, result := range work.Results {
		delete(e.whole, result.ID)
	}
	if err := e.save(false); err == nil {
		for _, result := range work.Results {
			e.dropResult(result.File)
		}
	}
}

// takenWork: a result counts as received once a turn reads it.
func (e *Engine) takenWork(workID, id string) {
	work := e.works[workID]
	if work == nil || !slices.Contains(work.Open, id) {
		return
	}
	work.Open = slices.DeleteFunc(work.Open, func(other string) bool { return other == id })
	e.touch(FieldWorks, workID)
	e.saveSoon()
}

// lateWork marks a request a restart delayed.
func (e *Engine) lateWork(id string) {
	if work := e.works[id]; work != nil && !work.Late {
		work.Late = true
		e.touch(FieldWorks, id)
		e.saveSoon()
	}
}

// answerMissed marks the result whose reply never reached the asker.
func (e *Engine) answerMissed(id string) {
	for workID, work := range e.works {
		if !slices.Contains(work.Open, id) {
			continue
		}
		for i := range work.Results {
			if work.Results[i].ID == id {
				work.Results[i].Failed = true
			}
		}
		e.touch(FieldWorks, workID)
		e.saveSoon()
		return
	}
}

func (e *Engine) ownsWork(botID, workID string) bool {
	return workID != "" && e.works[workID] != nil && e.works[workID].To == botID
}

func (e *Engine) waitsWork(workID string) bool {
	work := e.works[workID]
	return work != nil && len(work.Open) > 0
}

func (e *Engine) holdWork(workID, text string) {
	if work := e.works[workID]; work != nil && text != "" {
		work.Held = headOf(text, textKept)
		e.touch(FieldWorks, workID)
		e.saveSoon()
		if watcher, ok := e.hooks.(WorkWatcher); ok {
			watcher.WorkHeld(workID)
		}
	}
}

// workAsker is who asked for a work, as the turn that answers a request sees its trigger.
func (e *Engine) workAsker(workID string) Source {
	work := e.works[workID]
	if work == nil {
		return Source{}
	}
	return Source{Kind: KindBot, Role: "request", ExchangeID: workID, SenderSessionID: work.From, SenderPart: work.FromPart, SenderRoomID: work.FromRoom}
}

// answerText is the answer that goes up: what the Bot said last for the work, then
// what came back, each result whole when its file still has it.
func (e *Engine) answerText(workID, reply, botName string) string {
	work := e.works[workID]
	said := reply
	if said == "" && work != nil {
		said = work.Held
	}
	var results []string
	if work != nil {
		for _, result := range work.Results {
			text, whole := e.resultText(result)
			cut := ""
			if !whole {
				cut = "\n[cut; " + strconv.Itoa(result.Length) + " characters in all, the rest was not kept]"
			}
			if result.Failed {
				results = append(results, result.Name+" could not send its reply to you; what it had answered:\n"+text+cut)
			} else {
				results = append(results, result.Name+":\n"+text+cut)
			}
		}
	}
	var body string
	if len(results) == 0 {
		body = said
		if body == "" {
			body = botName + " finished without a reply."
		}
	} else {
		if said == "" {
			said = botName + " finished and wrote nothing more."
		}
		body = strings.Join(append([]string{said, "[Handed back to " + botName + " for this work]"}, results...), "\n\n")
	}
	if work != nil && work.Late {
		return "[This request reached " + botName + " only after DeepSeek Harness restarted.]\n\n" + body
	}
	return body
}

// upstreamOf lists the Bots waiting for the result of these works: whoever asked
// for each, and on up.
func (e *Engine) upstreamOf(workIDs []string) map[string]bool {
	bots := map[string]bool{}
	for _, workID := range workIDs {
		seen := map[string]bool{}
		for id := workID; id != "" && !seen[id] && e.works[id] != nil; id = e.works[id].Parent {
			seen[id] = true
			if from := e.works[id].From; from != "" {
				bots[from] = true
			}
		}
	}
	return bots
}

// sameWork: two requests from one sender belong to the same work when they were
// sent for it.
func (e *Engine) sameWork(id, parent string) bool {
	have := ""
	if work := e.works[id]; work != nil {
		have = work.Parent
	}
	want := ""
	if e.works[parent] != nil {
		want = parent
	}
	return have == want
}

// forgetBotWork: a deleted Bot answers no more work and waits for none. It
// returns who waited for its answers.
func (e *Engine) forgetBotWork(botID string) []Source {
	var waiting []Source
	for _, id := range slices.Sorted(maps.Keys(e.works)) {
		if e.works[id].To == botID {
			waiting = append(waiting, e.workAsker(id))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(e.works)) {
		if work := e.works[id]; work != nil && work.From == botID && work.To != botID {
			e.dropWork(id)
		}
	}
	return waiting
}

func (e *Engine) rememberAbandoned(id string, entry AbandonedWork) {
	e.abandoned[id] = &entry
	e.touch(FieldAbandoned, id)
	if len(e.abandoned) > abandonedKept {
		ids := slices.SortedFunc(maps.Keys(e.abandoned), func(a, b string) int {
			return int(e.abandoned[a].At - e.abandoned[b].At)
		})
		for _, old := range ids[:len(ids)-abandonedKept] {
			delete(e.abandoned, old)
			e.touch(FieldAbandoned, old)
		}
	}
	e.saveSoon()
}

// takeAbandoned is the abandoned wait a late reply is for; the note is used up.
func (e *Engine) takeAbandoned(id string) *AbandonedWork {
	entry := e.abandoned[id]
	if entry == nil {
		return nil
	}
	delete(e.abandoned, id)
	e.touch(FieldAbandoned, id)
	e.saveSoon()
	return entry
}

// abandonedWork reports a reply to a wait that was given up (and uses the note up).
func (e *Engine) abandonedWork(id string) bool { return e.takeAbandoned(id) != nil }

func (e *Engine) labelOfWork(work *Work) string {
	if work.Room != "" {
		name := "a group chat"
		if e.cfg.Team != nil {
			if n := e.roomName(work.Room); n != "" {
				name = n
			}
		}
		return `the group chat "` + name + `"`
	}
	if bot, ok := e.botOf(work.To); ok {
		return bot.Name
	}
	if work.Name != "" {
		return work.Name
	}
	return "the other Bot"
}

// roomName names a group the team knows.
func (e *Engine) roomName(roomID string) string {
	if rooms, ok := e.cfg.Team.(interface{ RoomName(roomID string) string }); ok {
		return rooms.RoomName(roomID)
	}
	return ""
}

// roomExists reports a group the team still has.
func (e *Engine) roomExists(roomID string) bool {
	if rooms, ok := e.cfg.Team.(interface{ RoomExists(roomID string) bool }); ok {
		return rooms.RoomExists(roomID)
	}
	return true
}

func capitalize(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

// ErrNoWait is AbandonWork's answer for a wait that is not open.
var ErrNoWait = errors.New("that wait is not open")

// AbandonWork gives up one wait (handoffs.js abandonWork): the sub-work closes with
// an explicit result that says no reply came back, so the work above it goes on.
func (e *Engine) AbandonWork(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.abandonWork(id, "user") {
		return ErrNoWait
	}
	return nil
}

func (e *Engine) abandonWork(id, reason string) bool {
	work := e.works[id]
	if work == nil {
		return false
	}
	parent := e.works[work.Parent]
	if parent == nil || !slices.Contains(parent.Open, id) {
		return false
	}
	if watcher, ok := e.hooks.(WorkWatcher); ok {
		watcher.WorkAbandoned(id)
	}
	target := e.labelOfWork(work)
	name := work.Name
	if bot, ok := e.botOf(work.To); ok {
		name = bot.Name
	}
	if name == "" && work.Room != "" {
		name = e.roomName(work.Room)
	}
	if name == "" {
		name = "the other Bot"
	}
	text := "No reply came back from " + target + ", and the user gave up waiting for it. This counts as its result: go on with the work you were given, and say plainly that this answer is missing."
	if reason == "gone" {
		text = capitalize(target) + " is no longer on the team, so no reply can come back for the work handed to it. The user gave up waiting for that answer: this counts as its result. Go on with the work you were given, and say plainly that this answer is missing."
	}
	parentID := work.Parent
	e.rememberAbandoned(id, AbandonedWork{At: e.now(), From: work.From, To: work.To, Room: work.Room, Parent: parentID, Name: name,
		Reason: reason, Waiting: parent.To})
	at := e.now()
	e.closeWorkWith(id, name, text, nil, func(r *WorkResult) { r.Abandoned, r.AbandonedAt, r.AbandonedReason = true, at, reason })
	// The wait is over now, not when the Bot next reads the result.
	parent.Open = slices.DeleteFunc(parent.Open, func(other string) bool { return other == id })
	e.touch(FieldWorks, parentID)
	e.saveSoon()
	waiting := parent.To
	if _, ok := e.botOf(waiting); waiting != "" && ok {
		said := "No reply came back from " + target + ", and the user gave up waiting for it. This is its result: go on with the work you were given."
		if reason == "gone" {
			said = target + " is no longer on the team, so the work you handed it has no answer. The user gave up waiting for it; this is its result. Go on with the work you were given."
		}
		from := ""
		if _, ok := e.botOf(work.To); ok {
			from = work.To
		}
		no := false
		e.deliverLater(Delivery{From: from, FromName: name, To: waiting, Text: said, Role: "reply", ReplyTo: id,
			ExchangeID: e.cfg.NewID(), Work: parentID, Abandoned: true, RecordExchange: &no}, "giving up the wait was not delivered")
	}
	return true
}

// reconcileLostWorks settles, at a start, the waits whose target no longer exists
// (a deleted Bot or group), the way a user giving up does (SEM-WORK-003).
func (e *Engine) reconcileLostWorks() {
	if e.readOnly() {
		return
	}
	for _, id := range slices.Sorted(maps.Keys(e.works)) {
		work := e.works[id]
		if work == nil || work.Parent == "" || e.works[work.Parent] == nil || !slices.Contains(e.works[work.Parent].Open, id) {
			continue
		}
		gone := false
		switch {
		case work.Room != "":
			gone = !e.roomExists(work.Room)
		case work.To != "":
			_, ok := e.botOf(work.To)
			gone = !ok
		}
		if gone {
			e.abandonWork(id, "gone")
		}
	}
}

// Waits lists the open waits a Bot has on works it was asked for (the user can
// give each up with AbandonWork).
func (e *Engine) Waits(botID string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, id := range slices.Sorted(maps.Keys(e.works)) {
		work := e.works[id]
		if work.To != botID {
			continue
		}
		for _, child := range work.Open {
			if e.works[child] != nil {
				out = append(out, child)
			}
		}
	}
	return out
}
