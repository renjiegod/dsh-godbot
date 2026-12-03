package session

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/renjiegod/godbot/internal/llm"
)

// ModelView projects the model-visible messages in surface order, honoring
// replacements and image offloads (SEM-LOG-004, surface.ts foldSurface and
// deriveEventMessage). log must be a complete log from seq 0. Replaced events stay
// in the log; only the view changes.
func ModelView(log []Event) ([]llm.Message, error) {
	f, _, err := foldLog(log)
	if err != nil {
		return nil, err
	}
	return (&Projection{events: log, state: f}).ModelView()
}

// Node is one surface node: the event that holds it and the message it projects.
// Visible is false for a node that projects no message (an empty system,
// developer or assistant message).
type Node struct {
	Seq     int64
	Type    string
	Message llm.Message
	Visible bool
}

// Projection is the model-visible surface of an append-only session log.
// A step owns one projection so its pre-checks, prompt and retries can share
// the same prefix. The zero value starts before sequence zero.
type Projection struct {
	events  []Event
	state   *fold
	derived map[int64]Node
}

// Events returns the validated prefix in log order. Callers must not edit it.
func (p *Projection) Events() []Event { return p.events }

// Extend validates the next committed events using the same rules as full
// replay. On error the projection ends immediately before the invalid event.
func (p *Projection) Extend(tail []Event) error {
	if p.state == nil {
		p.state = newFold()
		p.derived = make(map[int64]Node)
	}
	read := func(seq int64) (Event, bool, error) {
		if seq < 0 || seq >= int64(len(p.events)) {
			return Event{}, false, nil
		}
		return p.events[seq], true, nil
	}
	p.events = slices.Grow(p.events, len(tail))
	for _, event := range tail {
		plan, err := p.state.plan(event, read, false)
		if err != nil {
			return err
		}
		if plan.kind == planReplace {
			for _, seq := range p.state.nodes[plan.startIdx : plan.endIdx+1] {
				delete(p.derived, seq)
			}
		}
		for seq := range plan.messages {
			delete(p.derived, seq)
		}
		p.state.apply(plan)
		p.events = append(p.events, event)
	}
	return nil
}

func (f *fold) node(event Event) (Node, error) {
	node := Node{Seq: event.Seq, Type: event.Type}
	if message, ok := f.projected[event.Seq]; ok {
		node.Message, node.Visible = message, true
		return node, nil
	}
	message, err := deriveMessage(event)
	if message != nil {
		node.Message, node.Visible = *message, true
	}
	return node, err
}

func (p *Projection) node(seq int64) (Node, error) {
	if node, ok := p.derived[seq]; ok {
		return node, nil
	}
	node, err := p.state.node(p.events[seq])
	if err == nil && p.derived != nil {
		p.derived[seq] = node
	}
	return node, err
}

func (p *Projection) Surface() ([]Node, error) {
	if p.state == nil {
		return []Node{}, nil
	}
	nodes := make([]Node, 0, len(p.state.nodes))
	for _, seq := range p.state.nodes {
		node, err := p.node(seq)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

func (p *Projection) ModelView() ([]llm.Message, error) {
	if p.state == nil {
		return []llm.Message{}, nil
	}
	messages := make([]llm.Message, 0, len(p.state.nodes))
	for _, seq := range p.state.nodes {
		node, err := p.node(seq)
		if err != nil {
			return nil, err
		}
		if node.Visible {
			messages = append(messages, node.Message)
		}
	}
	return messages, nil
}

// Surface lists the surface nodes in model-visible order, the order ModelView
// projects them in, with the seq that holds each. The agent loop reads it to place
// system prompt updates and to pick compaction regions. log must be a complete log
// from seq 0.
func Surface(log []Event) ([]Node, error) {
	f, _, err := foldLog(log)
	if err != nil {
		return nil, err
	}
	return (&Projection{events: log, state: f}).Surface()
}

// Transcript returns the events people see: append-origin surface events and the
// turn records around them, never a replacement copy, so a compaction checkpoint
// does not take away conversation the user already saw (SEM-LOG-005, surface.ts
// isAppendSurfaceEvent). Unknown ignorable records are left out; a log holding an
// unknown record without the marker is refused (SEM-LOG-006). log must be a
// complete log from seq 0.
func Transcript(log []Event) ([]Event, error) {
	if _, _, err := foldLog(log); err != nil {
		return nil, err
	}
	out := make([]Event, 0, len(log))
	for _, event := range log {
		if !KnownTypes[event.Type] {
			continue
		}
		if SurfaceTypes[event.Type] && event.SurfaceOp != nil && event.SurfaceOp.Replace {
			continue
		}
		out = append(out, event)
	}
	return out, nil
}

// draftEvent turns a draft into the event it would commit at seq.
func draftEvent(d Draft, seq, now int64) (Event, error) {
	data, err := jsJSON(d.Data)
	if err != nil {
		return Event{}, fmt.Errorf("%s at seq %d: %w", d.Type, seq, err)
	}
	event := Event{Type: d.Type, Seq: seq, Time: now, Data: data, Ignorable: d.Ignorable, SurfaceOp: d.SurfaceOp}
	if d.time != 0 {
		event.Time = d.time
	}
	if d.SourceEventSeqs != nil {
		event.SourceEventSeqs = append([]int64{}, d.SourceEventSeqs...)
	}
	if d.SurfaceOp != nil {
		op := *d.SurfaceOp
		event.SurfaceOp = &op
	}
	line, err := encodeLine(event)
	if err != nil {
		return Event{}, err
	}
	event.Raw = line
	return event, nil
}

// Crash repair (dsh-session repair.ts openTurnClosers, ToolCallRecovery).

const (
	// ToolNotStarted is the code of a tool request that never reached a recorded call start.
	ToolNotStarted = "TOOL_NOT_STARTED"
	// ToolOutcomeUnknown is the code of a recorded call whose outcome was not recorded.
	ToolOutcomeUnknown = "TOOL_OUTCOME_UNKNOWN"
)

// The model-visible wording of the interrupted closers (repair.ts CLOSER_TEXT).
const (
	interruptedStarted    = "The tool call was interrupted after it was recorded, but no result was durably recorded. Its outcome is unknown. Decide whether to retry from the tool semantics: retry only if the operation is read-only or idempotent; if it may have side effects, first verify external state or ask the user. Do not retry blindly."
	interruptedNotStarted = "The tool call was interrupted before the Harness recorded it as started. Retry it if it is still needed."
)

type pendingCall struct {
	id      string
	turn    int64
	step    int64
	callSeq int64 // -1 until a tool/call records it
}

// toolRecovery tracks unanswered assistant tool requests (repair.ts ToolCallRecovery).
type toolRecovery struct {
	pending []pendingCall // assistant order
	last    *Event
}

func (r *toolRecovery) index(id string) int {
	for i, call := range r.pending {
		if call.id == id {
			return i
		}
	}
	return -1
}

func (r *toolRecovery) observe(e Event) error {
	r.last = &e
	switch e.Type {
	case TypeTurnStart, TypeTurnEnd, TypeStepEnd:
		r.pending = nil
	case TypeAssistantMessage:
		var data struct {
			Turn    int64 `json:"turn"`
			Step    int64 `json:"step"`
			Message struct {
				Content []llm.Block `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return fmt.Errorf("%w: %s at seq %d: %v", ErrUninterpretable, e.Type, e.Seq, err)
		}
		for _, block := range data.Message.Content {
			if block.Type != llm.BlockToolCall {
				continue
			}
			call := pendingCall{id: block.ID, turn: data.Turn, step: data.Step, callSeq: -1}
			if i := r.index(block.ID); i >= 0 {
				r.pending[i] = call // a JS Map keeps the first insertion position
			} else {
				r.pending = append(r.pending, call)
			}
		}
	case TypeToolCall:
		var data struct {
			CallID string `json:"callId"`
		}
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return fmt.Errorf("%w: %s at seq %d: %v", ErrUninterpretable, e.Type, e.Seq, err)
		}
		if i := r.index(data.CallID); i >= 0 {
			r.pending[i].callSeq = e.Seq
		}
	case TypeToolResult:
		var data struct {
			Turn    int64 `json:"turn"`
			Step    int64 `json:"step"`
			Message struct {
				Source struct {
					CallID string `json:"callId"`
				} `json:"source"`
			} `json:"message"`
		}
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return fmt.Errorf("%w: %s at seq %d: %v", ErrUninterpretable, e.Type, e.Seq, err)
		}
		i := r.index(data.Message.Source.CallID)
		if e.SurfaceOp != nil && !e.SurfaceOp.Replace && i >= 0 &&
			r.pending[i].turn == data.Turn && r.pending[i].step == data.Step {
			r.pending = append(r.pending[:i], r.pending[i+1:]...)
		}
	}
	return nil
}

// The closer payloads, in dsh's key order.
type closerResult struct {
	Turn    int64         `json:"turn"`
	Step    int64         `json:"step"`
	Message closerMessage `json:"message"`
	Error   closerError   `json:"error"`
}

type closerMessage struct {
	ID         string       `json:"id"`
	Role       string       `json:"role"`
	ToolCallID string       `json:"toolCallId"`
	IsError    bool         `json:"isError"`
	Source     closerSource `json:"source"`
	Content    []closerText `json:"content"`
}

type closerSource struct {
	Kind   string `json:"kind"`
	CallID string `json:"callId"`
}

type closerText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type closerError struct {
	Name string `json:"name"`
	Code string `json:"code"`
}

type closerStep struct {
	Turn int64 `json:"turn"`
	Step int64 `json:"step"`
}

type closerTurnEnd struct {
	Turn   int64 `json:"turn"`
	Reason struct {
		Kind string `json:"kind"`
	} `json:"reason"`
}

// Repair returns the events that close an interrupted last turn, in order: an
// error tool/result for every unanswered tool call (TOOL_OUTCOME_UNKNOWN with the
// call's seq when a tool/call recorded it, TOOL_NOT_STARTED when only the
// assistant asked), step/end when the step is open, and
// turn/end{reason:{kind:'interrupted'}} (SEM-LOG-007). A log whose last turn ended
// needs none. log may be any suffix that starts at or before the last
// turn/start. The drafts are meant to follow log directly: their message IDs name
// the seqs they will get, and they keep the last event's time, as dsh's do.
func Repair(log []Event) ([]Draft, error) {
	var recovery toolRecovery
	openTurn, openStep := int64(-1), int64(-1)
	for _, event := range log {
		if err := recovery.observe(event); err != nil {
			return nil, err
		}
		switch event.Type {
		case TypeTurnStart:
			turn, err := turnOf(event)
			if err != nil {
				return nil, err
			}
			openTurn, openStep = turn, -1
		case TypeTurnEnd:
			openTurn, openStep = -1, -1
		case TypeStepStart:
			var data struct {
				Step json.RawMessage `json:"step"`
			}
			step, ok := int64(0), false
			if json.Unmarshal(event.Data, &data) == nil {
				step, ok = count(data.Step)
			}
			if !ok {
				return nil, fmt.Errorf("%w: step/start at seq %d has no step number", ErrUninterpretable, event.Seq)
			}
			openStep = step
		case TypeStepEnd:
			openStep = -1
		}
	}
	if openTurn < 0 || len(log) == 0 {
		return nil, nil
	}
	last := log[len(log)-1]
	seq := last.Seq + 1
	var closers []Draft
	for _, call := range recovery.pending {
		started := call.callSeq >= 0
		result := closerResult{
			Turn: call.turn,
			Step: call.step,
			Message: closerMessage{
				ID:         fmt.Sprintf("interrupted-tool-result-%s-%d", call.id, seq),
				Role:       "tool",
				ToolCallID: call.id,
				IsError:    true,
				Source:     closerSource{Kind: "tool", CallID: call.id},
				Content:    []closerText{{Type: "text", Text: interruptedNotStarted}},
			},
			Error: closerError{Name: "ToolNotStartedError", Code: ToolNotStarted},
		}
		draft := Draft{Type: TypeToolResult, SurfaceOp: Append, time: last.Time}
		if started {
			result.Message.Content[0].Text = interruptedStarted
			result.Error = closerError{Name: "ToolOutcomeUnknownError", Code: ToolOutcomeUnknown}
			draft.SourceEventSeqs = []int64{call.callSeq}
		}
		draft.Data = result
		closers = append(closers, draft)
		seq++
	}
	if openStep >= 0 {
		closers = append(closers, Draft{Type: TypeStepEnd, Data: closerStep{Turn: openTurn, Step: openStep}, time: last.Time})
	}
	end := closerTurnEnd{Turn: openTurn}
	end.Reason.Kind = "interrupted"
	closers = append(closers, Draft{Type: TypeTurnEnd, Data: end, time: last.Time})
	return closers, nil
}
