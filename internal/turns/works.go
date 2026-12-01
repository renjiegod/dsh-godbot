package turns

// The work tree (core/handoffs.js): a Bot's request to another Bot is a piece of
// work; what the recipient hands on while it works on it hangs below it, and the
// answer goes up only once all of that came back. This is the part routing and
// recovery read (turns.md §9). Keeping long results in files of their own, giving
// up a wait and the views are P4's (SEM-WORK-*); so is keeping the tree in the
// team state, which Works and LoadWorks hand over.

import (
	"maps"
	"slices"
	"strings"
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

// WorkResult is what came back for a work.
type WorkResult struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Text   string `json:"text"`
	Child  string `json:"child,omitempty"`
	Failed bool   `json:"failed,omitempty"`
	At     int64  `json:"at"`
}

// OpenWork opens a work: a request id with who asked (From) and who answers (To),
// under the work the sender was doing (Parent).
func (e *Engine) OpenWork(id string, work Work) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.openWork(id, work)
}

func (e *Engine) openWork(id string, work Work) {
	above := e.works[work.Parent]
	if above == nil {
		work.Parent = ""
	}
	work.Open, work.Results, work.At = []string{}, []WorkResult{}, e.now()
	e.works[id] = &work
	if above != nil {
		above.Open = append(above.Open, id)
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
	e.works = map[string]*Work{}
	for id, work := range maps.Clone(works) {
		copied := work
		e.works[id] = &copied
	}
}

// closeWork removes a work whose answer is on its way; the result joins the work
// above it, which goes on waiting until a turn reads the answer. It returns that work.
func (e *Engine) closeWork(id, name, text string) string {
	work := e.works[id]
	if work == nil {
		return ""
	}
	delete(e.works, id)
	for _, child := range e.works {
		if child.Parent == id {
			child.Parent = ""
		}
	}
	above := e.works[work.Parent]
	if above == nil {
		return ""
	}
	kept := text
	if runes := []rune(kept); len(runes) > textKept {
		kept = string(runes[:textKept])
	}
	above.Results = append(above.Results, WorkResult{ID: id, Name: name, Text: kept, Child: work.Child, At: e.now()})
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
	key := runID
	if e.works[key] == nil {
		key = child
	}
	work := e.works[key]
	if work == nil {
		return
	}
	name := work.Name
	if name == "" {
		name = "subagent"
	}
	e.closeWork(key, name, text)
}

func (e *Engine) dropWork(id string) {
	work := e.works[id]
	if work == nil {
		return
	}
	delete(e.works, id)
	if above := e.works[work.Parent]; above != nil {
		above.Open = slices.DeleteFunc(above.Open, func(other string) bool { return other == id })
	}
}

// takenWork: a result counts as received once a turn reads it.
func (e *Engine) takenWork(workID, id string) {
	if work := e.works[workID]; work != nil {
		work.Open = slices.DeleteFunc(work.Open, func(other string) bool { return other == id })
	}
}

// lateWork marks a request a restart delayed.
func (e *Engine) lateWork(id string) {
	if work := e.works[id]; work != nil {
		work.Late = true
	}
}

// answerMissed marks the result whose reply never reached the asker.
func (e *Engine) answerMissed(id string) {
	for _, work := range e.works {
		if !slices.Contains(work.Open, id) {
			continue
		}
		for i := range work.Results {
			if work.Results[i].ID == id {
				work.Results[i].Failed = true
			}
		}
		return
	}
}

// abandonedWork reports a wait the user gave up (P4: abandonWork); none yet.
func (e *Engine) abandonedWork(string) bool { return false }

func (e *Engine) ownsWork(botID, workID string) bool {
	return workID != "" && e.works[workID] != nil && e.works[workID].To == botID
}

func (e *Engine) waitsWork(workID string) bool {
	work := e.works[workID]
	return work != nil && len(work.Open) > 0
}

func (e *Engine) holdWork(workID, text string) {
	if work := e.works[workID]; work != nil && text != "" {
		if runes := []rune(text); len(runes) > textKept {
			text = string(runes[:textKept])
		}
		work.Held = text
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
// what came back.
func (e *Engine) answerText(workID, reply, botName string) string {
	work := e.works[workID]
	said := reply
	if said == "" && work != nil {
		said = work.Held
	}
	var results []string
	if work != nil {
		for _, result := range work.Results {
			if result.Failed {
				results = append(results, result.Name+" could not send its reply to you; what it had answered:\n"+result.Text)
			} else {
				results = append(results, result.Name+":\n"+result.Text)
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
