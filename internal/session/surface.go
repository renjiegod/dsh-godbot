package session

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/renjiegod/godbot/internal/llm"
)

// The surface is the ordered list of events that produce model-visible messages
// (dsh-session surface.ts). Each event is validated against the surface before it
// (planSurfaceEvent) and then applied; the log stays the source of truth.

// reader returns an earlier event by seq.
type reader func(seq int64) (Event, bool, error)

// fold is the surface state after a log prefix (surface.ts SurfaceFoldState).
type fold struct {
	last      int64                 // seq of the last folded event; -1 before the first
	nodes     []int64               // surface events in model-visible order
	projected map[int64]llm.Message // messages image/offload changed, by original seq
}

func newFold() *fold { return &fold{last: -1} }

func (f *fold) next() int64 { return f.last + 1 }

func (f *fold) clone() *fold {
	c := &fold{last: f.last, nodes: slices.Clone(f.nodes)}
	if f.projected != nil {
		c.projected = make(map[int64]llm.Message, len(f.projected))
		for seq, message := range f.projected {
			c.projected[seq] = message
		}
	}
	return c
}

type planKind int

const (
	planNone planKind = iota
	planAppend
	planReplace
	planProject
)

// plan is one validated transition that has not changed the fold yet.
type plan struct {
	kind             planKind
	seq              int64
	startIdx, endIdx int
	messages         map[int64]llm.Message
}

func (f *fold) apply(p plan) {
	switch p.kind {
	case planAppend:
		f.nodes = append(f.nodes, p.seq)
	case planReplace:
		f.nodes = slices.Replace(f.nodes, p.startIdx, p.endIdx+1, p.seq)
	case planProject:
		if f.projected == nil {
			f.projected = map[int64]llm.Message{}
		}
		for seq, message := range p.messages {
			f.projected[seq] = message
		}
	}
	f.last = p.seq
}

// foldLog validates a complete log from seq 0 and returns its surface and a reader
// over it.
func foldLog(log []Event) (*fold, reader, error) {
	read := func(seq int64) (Event, bool, error) {
		if seq < 0 || seq >= int64(len(log)) || log[seq].Seq != seq {
			return Event{}, false, nil
		}
		return log[seq], true, nil
	}
	f := newFold()
	for _, event := range log {
		p, err := f.plan(event, read, false)
		if err != nil {
			return nil, nil, err
		}
		f.apply(p)
	}
	return f, read, nil
}

// plan validates one event at the end of the folded prefix (surface.ts
// planSurfaceEvent). A fresh event, about to be appended, also passes the payload
// rules dsh applies on write (checkData); replaying a committed log checks what
// dsh's replay checks, so a log dsh accepted folds here too.
func (f *fold) plan(e Event, read reader, fresh bool) (plan, error) {
	if e.Seq != f.next() {
		return plan{}, invalid("session event seq %d is not contiguous; expected %d", e.Seq, f.next())
	}
	if e.Type == "" {
		return plan{}, invalid("session event at seq %d has no type", e.Seq)
	}
	if !KnownTypes[e.Type] {
		// Unknown ignorable records keep their opaque metadata and change nothing
		// (surface.ts 302-306); anything else unknown was written by a newer
		// version and cannot be skipped safely (known-event-types.ts).
		if e.Ignorable {
			// Its marker stays opaque, but the line must still decode: source seqs
			// are unique earlier seqs in the v4 format (codec.ts decodeSeqRanges).
			seen := map[int64]bool{}
			for _, source := range e.SourceEventSeqs {
				if source < 0 || source >= e.Seq || seen[source] {
					return plan{}, invalid("%s at seq %d: sourceEventSeqs must contain unique earlier seqs", e.Type, e.Seq)
				}
				seen[source] = true
			}
			return plan{seq: e.Seq}, nil
		}
		if fresh {
			return plan{}, invalid("event type %q is not known; a new type must be registered or written ignorable", e.Type)
		}
		return plan{}, fmt.Errorf("%w: event type %q at seq %d is not known and not ignorable", ErrUninterpretable, e.Type, e.Seq)
	}
	op, err := surfaceOpOf(e)
	if err != nil {
		return plan{}, err
	}
	if op != nil {
		if op.Replace && (op.StartSeq >= e.Seq || op.EndSeq >= e.Seq) {
			return plan{}, invalid("surface replace at seq %d: startSeq and endSeq must reference earlier events", e.Seq)
		}
		if err := checkSources(e, nil); err != nil {
			return plan{}, err
		}
	}
	if fresh || e.Type == TypeDeveloperMessage {
		if err := checkData(e); err != nil {
			return plan{}, err
		}
	}
	if e.Type == TypeDeveloperMessage {
		if err := checkDeveloperHeader(e, read); err != nil {
			return plan{}, err
		}
	}
	if projectionTypes[e.Type] {
		messages, err := f.projectImageOffload(e, read)
		if err != nil {
			return plan{}, err
		}
		return plan{kind: planProject, seq: e.Seq, messages: messages}, nil
	}
	switch {
	case op == nil:
		return plan{seq: e.Seq}, nil
	case !op.Replace:
		return plan{kind: planAppend, seq: e.Seq}, nil
	}
	startIdx := slices.Index(f.nodes, op.StartSeq)
	if startIdx < 0 {
		return plan{}, invalid("surface replace: start seq %d not found in surface", op.StartSeq)
	}
	endIdx := slices.Index(f.nodes, op.EndSeq)
	if endIdx < 0 {
		return plan{}, invalid("surface replace: end seq %d not found in surface", op.EndSeq)
	}
	if startIdx > endIdx {
		return plan{}, invalid("surface replace: start seq %d (index %d) is after end seq %d (index %d)", op.StartSeq, startIdx, op.EndSeq, endIdx)
	}
	shadowed := f.nodes[startIdx : endIdx+1]
	if err := checkSources(e, shadowed); err != nil {
		return plan{}, err
	}
	if err := checkToolResultRewrite(e, shadowed, read); err != nil {
		return plan{}, err
	}
	if startIdx == 0 {
		// Node 0 holding the system prompt is rewritten only by a system/message
		// over exactly that node (surface.ts assertSystemHeadRewrite).
		head, ok, err := read(f.nodes[0])
		if err != nil {
			return plan{}, err
		}
		if ok && head.Type == TypeSystemMessage && (e.Type != TypeSystemMessage || len(shadowed) != 1) {
			return plan{}, invalid("surface replace: node 0 holds the system prompt and may be rewritten only by a system/message over exactly that node")
		}
	}
	return plan{kind: planReplace, seq: e.Seq, startIdx: startIdx, endIdx: endIdx}, nil
}

// surfaceOpOf checks where a surface marker may and must appear (surface.ts
// surfaceOpOf): the five message types require one, every other known type
// carries neither a marker nor source seqs.
func surfaceOpOf(e Event) (*SurfaceOp, error) {
	if !SurfaceTypes[e.Type] {
		if e.SurfaceOp != nil {
			return nil, invalid("session event %q is not surface-eligible and cannot carry surfaceOp", e.Type)
		}
		if e.SourceEventSeqs != nil {
			return nil, invalid("session event %q is not surface-eligible and cannot carry sourceEventSeqs", e.Type)
		}
		return nil, nil
	}
	if e.SurfaceOp == nil {
		return nil, invalid("session event %q is surface-eligible and requires a surfaceOp marker", e.Type)
	}
	if e.SurfaceOp.Replace && (e.SurfaceOp.StartSeq < 0 || e.SurfaceOp.EndSeq < 0) {
		return nil, invalid("session event %q carries an invalid replace surfaceOp", e.Type)
	}
	return e.SurfaceOp, nil
}

// checkSources validates cited source seqs (surface.ts assertSourceEventReferences):
// none on an assistant message, non-empty, unique, earlier, and covering every
// surface node a replacement shadows.
func checkSources(e Event, shadowed []int64) error {
	if e.Type == TypeAssistantMessage && e.SourceEventSeqs != nil {
		return invalid("assistant/message embeds its source stream and cannot carry sourceEventSeqs")
	}
	sources := map[int64]bool{}
	if e.SourceEventSeqs != nil {
		if len(e.SourceEventSeqs) == 0 {
			return invalid("sourceEventSeqs must not be empty")
		}
		for _, source := range e.SourceEventSeqs {
			if source < 0 {
				return invalid("session event %q sourceEventSeqs must contain non-negative safe integers", e.Type)
			}
			if sources[source] {
				return invalid("sourceEventSeqs must not contain duplicates")
			}
			sources[source] = true
		}
		for _, source := range e.SourceEventSeqs {
			if source >= e.Seq {
				return invalid("sourceEventSeqs must reference earlier events: %d >= current seq %d", source, e.Seq)
			}
		}
	}
	var missing []int64
	for _, seq := range shadowed {
		if !sources[seq] {
			missing = append(missing, seq)
		}
	}
	if len(missing) > 0 {
		return invalid("surface replace: sourceEventSeqs must include every shadowed surface node; missing %v", missing)
	}
	return nil
}

// checkToolResultRewrite restricts a tool/result replacement to the content of
// exactly one current tool/result (surface.ts assertToolResultRewrite).
func checkToolResultRewrite(e Event, shadowed []int64, read reader) error {
	if e.Type != TypeToolResult {
		return nil
	}
	if len(shadowed) != 1 {
		return invalid("tool/result surface replacement must rewrite exactly one current node")
	}
	original, ok, err := read(shadowed[0])
	if err != nil {
		return err
	}
	if !ok || original.Type != TypeToolResult {
		return invalid("tool/result surface replacement must target a current tool/result")
	}
	withoutContent := func(data json.RawMessage) (any, error) {
		var value map[string]any
		if err := json.Unmarshal(data, &value); err != nil {
			return nil, err
		}
		if message, ok := value["message"].(map[string]any); ok {
			message["content"] = nil
		}
		return value, nil
	}
	a, errA := withoutContent(original.Data)
	b, errB := withoutContent(e.Data)
	if errA != nil || errB != nil || !jsonEqual(a, b) {
		return invalid("tool/result surface replacement may change only content")
	}
	return nil
}

func jsonEqual(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ja) == string(jb)
}

// --- payload rules --------------------------------------------------------

type object = map[string]json.RawMessage

func decodeObject(raw json.RawMessage) (object, bool) {
	var value object
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return nil, false
	}
	return value, true
}

func decodeString(raw json.RawMessage) (string, bool) {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func decodeArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	var value []json.RawMessage
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return nil, false
	}
	return value, true
}

// messageOf is where a surface event keeps its message: user/message's data is the
// message, the other four nest it under data.message.
func messageOf(e Event) (object, error) {
	data, ok := decodeObject(e.Data)
	if !ok {
		return nil, invalid("%s at seq %d: data must be an object", e.Type, e.Seq)
	}
	if e.Type == TypeUserMessage {
		return data, nil
	}
	message, ok := decodeObject(data["message"])
	if !ok {
		return nil, invalid("%s at seq %d: message must be an object", e.Type, e.Seq)
	}
	return message, nil
}

// checkData applies dsh's payload rules for an event on write
// (surface.ts validateSessionEventData; v4 codec.ts assertV4RowAdmission: message
// roles and sources, tool/result and system/message shapes, retired wrappers).
func checkData(e Event) error {
	subject := fmt.Sprintf("%s at seq %d", e.Type, e.Seq)
	if !json.Valid(e.Data) {
		return invalid("%s: data is not valid JSON", subject)
	}
	if SurfaceTypes[e.Type] {
		message, err := messageOf(e)
		if err != nil {
			return err
		}
		role, _ := decodeString(message["role"])
		if (e.Type == TypeDeveloperMessage) != (role == "developer") {
			return invalid("%s: developer/message and developer role must occur together", subject)
		}
		content, ok := decodeArray(message["content"])
		if !ok {
			return invalid("%s: message content must be an array", subject)
		}
		if source, ok := decodeObject(message["source"]); ok {
			if kind, _ := decodeString(source["kind"]); kind == "plugin" {
				return invalid("%s: message requires a producer-owned source kind", subject)
			}
		}
		additions := false
		for _, raw := range content {
			block, ok := decodeObject(raw)
			if !ok {
				continue
			}
			kind, _ := decodeString(block["type"])
			switch kind {
			case "tool-result":
				return invalid("%s: content must not contain a released tool-result wrapper", subject)
			case "tool-addition", "tool-removal":
				if role != "developer" {
					return invalid("%s: tool-change blocks require developer role", subject)
				}
				if name, _ := decodeString(block["toolName"]); name == "" {
					return invalid("%s: %s requires a nonempty toolName", subject, kind)
				}
				if kind == "tool-addition" {
					additions = true
					if _, inline := block["tool"]; inline {
						return invalid("%s: tool-addition must omit inline tool definitions", subject)
					}
				}
			}
		}
		if e.Type == TypeDeveloperMessage {
			data, _ := decodeObject(e.Data)
			_, hasHeader := data["headerSeq"]
			if _, ok := count(data["headerSeq"]); additions != ok || (!additions && hasHeader) {
				return invalid("%s: requires headerSeq exactly when tool additions are present", subject)
			}
		}
	}
	switch e.Type {
	case TypeRequestHeader:
		data, ok := decodeObject(e.Data)
		if !ok {
			return invalid("%s: data must be an object", subject)
		}
		header, ok := decodeObject(data["header"])
		if !ok {
			return invalid("%s: header must be an object", subject)
		}
		if _, ok := header["system"]; ok {
			return invalid("%s: must omit header.system; use system/message", subject)
		}
		if tools, ok := decodeArray(header["tools"]); ok && len(tools) == 0 {
			return invalid("%s: must omit empty tools", subject)
		}
		if defaults, ok := decodeObject(header["adapterDefaults"]); ok && len(defaults) == 0 {
			return invalid("%s: must omit empty adapterDefaults", subject)
		}
	case TypeToolResult:
		data, _ := decodeObject(e.Data)
		message, _ := messageOf(e)
		id, _ := decodeString(message["id"])
		if id == "" {
			return invalid("%s: requires a first-class message with a string id", subject)
		}
		if role, _ := decodeString(message["role"]); role != "tool" {
			return invalid("%s: requires a tool-role message", subject)
		}
		source, _ := decodeObject(message["source"])
		if kind, _ := decodeString(source["kind"]); kind != "tool" {
			return invalid("%s: requires a tool source", subject)
		}
		callID, _ := decodeString(message["toolCallId"])
		sourceCall, _ := decodeString(source["callId"])
		if callID == "" || callID != sourceCall {
			return invalid("%s: requires toolCallId matching its tool source", subject)
		}
		isError := false
		if raw, ok := message["isError"]; ok {
			if json.Unmarshal(raw, &isError) != nil {
				return invalid("%s: isError must be boolean when present", subject)
			}
		}
		if raw, ok := data["error"]; ok && string(raw) != "null" && !isError {
			return invalid("%s: error requires message.isError === true", subject)
		}
	case TypeSystemMessage:
		data, _ := decodeObject(e.Data)
		turn, okTurn := count(data["turn"])
		step, okStep := count(data["step"])
		if !okTurn || !okStep || turn == 0 || step == 0 {
			return invalid("%s: turn and step must be positive", subject)
		}
		message, _ := messageOf(e)
		if id, _ := decodeString(message["id"]); id == "" {
			return invalid("%s: system message requires an id", subject)
		}
	}
	return nil
}

// checkDeveloperHeader resolves tool additions against their earlier request
// header (surface.ts assertDeveloperHeader).
func checkDeveloperHeader(e Event, read reader) error {
	data, _ := decodeObject(e.Data)
	headerSeq, ok := count(data["headerSeq"])
	if !ok {
		return nil
	}
	header, found, err := read(headerSeq)
	if err != nil {
		return err
	}
	if headerSeq >= e.Seq || !found || header.Type != TypeRequestHeader {
		return invalid("developer/message headerSeq must reference an earlier request/header")
	}
	var request struct {
		Header struct {
			Tools []map[string]json.RawMessage `json:"tools"`
		} `json:"header"`
	}
	if err := json.Unmarshal(header.Data, &request); err != nil {
		return invalid("developer/message headerSeq %d: %v", headerSeq, err)
	}
	message, _ := messageOf(e)
	content, _ := decodeArray(message["content"])
	for _, raw := range content {
		block, _ := decodeObject(raw)
		if kind, _ := decodeString(block["type"]); kind != "tool-addition" {
			continue
		}
		name, _ := decodeString(block["toolName"])
		var matches []map[string]json.RawMessage
		for _, tool := range request.Header.Tools {
			if toolName, _ := decodeString(tool["name"]); toolName == name {
				matches = append(matches, tool)
			}
		}
		if len(matches) != 1 {
			return invalid("developer/message tool-addition %q must name exactly one tool in headerSeq %d", name, headerSeq)
		}
		_, described := decodeString(matches[0]["description"])
		_, parameters := decodeObject(matches[0]["parameters"])
		if !described || !parameters {
			return invalid("developer/message tool-addition %q requires a complete tool definition in headerSeq %d", name, headerSeq)
		}
		if raw, ok := matches[0]["deferLoading"]; ok && string(raw) != "true" {
			return invalid("developer/message referenced tool deferLoading must be true when present")
		}
	}
	return nil
}

// --- image/offload --------------------------------------------------------

// projectImageOffload validates an image/offload decision and returns the
// messages it changes (dsh-compaction-image-offload projection.ts): each target
// is a current user/message or tool/result node, its image indexes strictly
// increasing, every selected image present and not yet offloaded.
func (f *fold) projectImageOffload(e Event, read reader) (map[int64]llm.Message, error) {
	var data map[string]json.RawMessage
	var targets []json.RawMessage
	if json.Unmarshal(e.Data, &data) != nil || len(data) != 1 || json.Unmarshal(data["targets"], &targets) != nil || len(targets) == 0 {
		return nil, invalid("image/offload: data must contain a nonempty targets array")
	}
	messages := map[int64]llm.Message{}
	for _, raw := range targets {
		target, ok := decodeObject(raw)
		seq, okSeq := count(target["seq"])
		indexes, okIndexes := decodeArray(target["imageIndexes"])
		if !ok || len(target) != 2 || !okSeq || !okIndexes || len(indexes) == 0 {
			return nil, invalid("image/offload: each target must contain a seq and nonempty imageIndexes")
		}
		if _, dup := messages[seq]; dup {
			return nil, invalid("image/offload: duplicate target seq %d", seq)
		}
		if !slices.Contains(f.nodes, seq) {
			return nil, invalid("image/offload: target seq %d is not a current surface node", seq)
		}
		source, found, err := read(seq)
		if err != nil {
			return nil, err
		}
		if !found || (source.Type != TypeUserMessage && source.Type != TypeToolResult) {
			return nil, invalid("image/offload: target seq %d must be user/message or tool/result", seq)
		}
		selected := make([]int64, 0, len(indexes))
		previous := int64(-1)
		for _, rawIndex := range indexes {
			index, ok := count(rawIndex)
			if !ok || index <= previous {
				return nil, invalid("image/offload: imageIndexes must be strictly increasing non-negative safe integers")
			}
			selected = append(selected, index)
			previous = index
		}
		message, ok := f.projected[seq]
		if !ok {
			derived, err := deriveMessage(source)
			if err != nil {
				return nil, err
			}
			if derived == nil {
				return nil, invalid("image/offload: target seq %d has no message", seq)
			}
			message = *derived
		}
		changed, err := offloadImages(message, selected)
		if err != nil {
			return nil, err
		}
		messages[seq] = changed
	}
	return messages, nil
}

// offloadImages marks the selected image occurrences offloaded (project-message.ts).
func offloadImages(message llm.Message, indexes []int64) (llm.Message, error) {
	content := slices.Clone(message.Content)
	image, selected := int64(0), 0
	for i, block := range content {
		if block.Type != llm.BlockImage {
			continue
		}
		if selected < len(indexes) && image == indexes[selected] {
			if block.Offloaded {
				return llm.Message{}, invalid("image/offload: image index %d is already offloaded", image)
			}
			content[i].Offloaded = true
			selected++
		}
		image++
	}
	if selected != len(indexes) {
		return llm.Message{}, invalid("image/offload: image index %d does not exist", indexes[selected])
	}
	message.Content = content
	return message, nil
}

// deriveMessage projects one event to the message it contributes, or nil
// (surface.ts deriveEventMessage): user/message's data is the message; empty
// system, developer and assistant messages contribute none.
func deriveMessage(e Event) (*llm.Message, error) {
	if !SurfaceTypes[e.Type] {
		return nil, nil
	}
	var message llm.Message
	if e.Type == TypeUserMessage {
		if err := json.Unmarshal(e.Data, &message); err != nil {
			return nil, fmt.Errorf("%w: %s at seq %d: %v", ErrUninterpretable, e.Type, e.Seq, err)
		}
		return &message, nil
	}
	var data struct {
		Message llm.Message `json:"message"`
	}
	if err := json.Unmarshal(e.Data, &data); err != nil {
		return nil, fmt.Errorf("%w: %s at seq %d: %v", ErrUninterpretable, e.Type, e.Seq, err)
	}
	if e.Type != TypeToolResult && len(data.Message.Content) == 0 {
		return nil, nil
	}
	return &data.Message, nil
}
