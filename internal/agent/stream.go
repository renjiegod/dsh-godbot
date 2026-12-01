package agent

// One model attempt folded into the assistant message the session log keeps:
// dsh-llm's BlockAssembler (blocks, interrupted prefix, usage, finish) and
// AssistantStreamAccumulator (the compact `stream` records readers time
// reasoning and first tokens from).

import (
	"encoding/json"
	"strings"

	"github.com/renjiegod/godbot/internal/llm"
)

// partial is one block being assembled.
type partial struct {
	kind   llm.BlockType
	text   strings.Builder
	id     string
	name   string
	args   strings.Builder
	done   *llm.Block
	opened bool
}

// record is one compact stream record (dsh AssistantStreamRecord).
type record struct {
	Type     string          `json:"type"`
	Time0    *int64          `json:"time0,omitempty"`
	Time     *int64          `json:"time,omitempty"`
	Index    *int            `json:"index,omitempty"`
	DT       []int64         `json:"dt,omitempty"`
	Texts    []string        `json:"texts,omitempty"`
	ID       string          `json:"id,omitempty"`
	Name     *string         `json:"name,omitempty"`
	Args     []string        `json:"args,omitempty"`
	Chunk    json.RawMessage `json:"chunk,omitempty"`
	lastTime int64
}

func (r record) MarshalJSON() ([]byte, error) {
	switch r.Type {
	case "text-chunks", "reasoning-chunks":
		return json.Marshal(struct {
			Type  string   `json:"type"`
			Time0 int64    `json:"time0"`
			Index int      `json:"index"`
			DT    []int64  `json:"dt"`
			Texts []string `json:"texts"`
		}{r.Type, *r.Time0, *r.Index, nonNil(r.DT), r.Texts})
	case "tool-call-chunks":
		return json.Marshal(struct {
			Type  string   `json:"type"`
			Time0 int64    `json:"time0"`
			Index int      `json:"index"`
			DT    []int64  `json:"dt"`
			ID    string   `json:"id"`
			Name  *string  `json:"name,omitempty"`
			Args  []string `json:"args"`
		}{r.Type, *r.Time0, *r.Index, nonNil(r.DT), r.ID, r.Name, r.Args})
	}
	return json.Marshal(struct {
		Type  string          `json:"type"`
		Time  int64           `json:"time"`
		Chunk json.RawMessage `json:"chunk"`
	}{r.Type, *r.Time, r.Chunk})
}

func nonNil(values []int64) []int64 {
	if values == nil {
		return []int64{}
	}
	return values
}

// assembly is one attempt's chunks.
type assembly struct {
	blocks  map[int]*partial
	order   []int
	usage   *llm.Usage
	finish  *llm.Finish
	replay  json.RawMessage
	records []*record
}

func newAssembly() *assembly { return &assembly{blocks: map[int]*partial{}} }

func (a *assembly) block(index int, kind llm.BlockType) *partial {
	p := a.blocks[index]
	if p == nil {
		p = &partial{kind: kind}
		a.blocks[index] = p
		a.order = append(a.order, index)
	}
	if p.kind == "" {
		p.kind = kind
	}
	return p
}

// wireChunk is a chunk in dsh's StreamChunk spelling.
func wireChunk(c llm.Chunk) json.RawMessage {
	out := map[string]any{"type": string(c.Type)}
	switch c.Type {
	case llm.ChunkBlockStart:
		out["index"], out["blockType"] = c.Index, string(c.BlockType)
	case llm.ChunkBlockEnd:
		out["index"], out["block"] = c.Index, c.Block
	case llm.ChunkTextDelta, llm.ChunkReasoningDelta:
		out["index"], out["text"] = c.Index, c.Text
	case llm.ChunkToolCallDelta:
		out["index"], out["id"], out["argumentsDelta"] = c.Index, c.ID, c.ArgumentsDelta
		if c.Name != "" {
			out["name"] = c.Name
		}
	case llm.ChunkUsage:
		out["usage"] = c.Usage
	case llm.ChunkFinish:
		reason := map[string]any{"kind": "stop"}
		if c.Finish != nil {
			reason["kind"] = string(c.Finish.Kind)
			if c.Finish.Failure != nil {
				reason["failure"] = c.Finish.Failure
			}
		}
		out["reason"] = reason
		if len(c.ReplayState) > 0 {
			out["replayState"] = c.ReplayState
		}
	}
	return mustJSON(out)
}

// push folds one chunk received at time now.
func (a *assembly) push(c llm.Chunk, now int64) {
	a.accumulate(c, now)
	switch c.Type {
	case llm.ChunkBlockStart:
		p := a.block(c.Index, c.BlockType)
		p.opened = true
	case llm.ChunkTextDelta:
		a.block(c.Index, llm.BlockText).text.WriteString(c.Text)
	case llm.ChunkReasoningDelta:
		a.block(c.Index, llm.BlockReasoning).text.WriteString(c.Text)
	case llm.ChunkToolCallDelta:
		p := a.block(c.Index, llm.BlockToolCall)
		if c.ID != "" {
			p.id = c.ID
		}
		if c.Name != "" {
			p.name = c.Name
		}
		p.args.WriteString(c.ArgumentsDelta)
	case llm.ChunkBlockEnd:
		if c.Block != nil {
			block := *c.Block
			a.block(c.Index, block.Type).done = &block
		}
	case llm.ChunkUsage:
		if c.Usage != nil {
			usage := *c.Usage
			a.usage = &usage
		}
	case llm.ChunkFinish:
		if c.Finish != nil {
			finish := *c.Finish
			a.finish = &finish
		}
		if len(c.ReplayState) > 0 {
			a.replay = c.ReplayState
		}
	}
}

// accumulate keeps the compact stream: consecutive deltas of one block merge
// into one record with the gaps between them.
func (a *assembly) accumulate(c llm.Chunk, now int64) {
	var previous *record
	if n := len(a.records); n > 0 {
		previous = a.records[n-1]
	}
	switch c.Type {
	case llm.ChunkTextDelta, llm.ChunkReasoningDelta:
		kind := "text-chunks"
		if c.Type == llm.ChunkReasoningDelta {
			kind = "reasoning-chunks"
		}
		if previous != nil && previous.Type == kind && *previous.Index == c.Index && now >= previous.lastTime {
			previous.DT = append(previous.DT, now-previous.lastTime)
			previous.Texts = append(previous.Texts, c.Text)
			previous.lastTime = now
			return
		}
		index, t := c.Index, now
		a.records = append(a.records, &record{Type: kind, Time0: &t, Index: &index, Texts: []string{c.Text}, lastTime: now})
		return
	case llm.ChunkToolCallDelta:
		if c.ID != "" {
			var name *string
			if c.Name != "" {
				n := c.Name
				name = &n
			}
			sameName := previous != nil && (previous.Name == nil) == (name == nil) && (name == nil || *previous.Name == *name)
			if previous != nil && previous.Type == "tool-call-chunks" && *previous.Index == c.Index && previous.ID == c.ID && sameName && now >= previous.lastTime {
				previous.DT = append(previous.DT, now-previous.lastTime)
				previous.Args = append(previous.Args, c.ArgumentsDelta)
				previous.lastTime = now
				return
			}
			index, t := c.Index, now
			a.records = append(a.records, &record{Type: "tool-call-chunks", Time0: &t, Index: &index, ID: c.ID, Name: name, Args: []string{c.ArgumentsDelta}, lastTime: now})
			return
		}
	}
	t := now
	a.records = append(a.records, &record{Type: "chunk", Time: &t, Chunk: wireChunk(c)})
}

// stream is the compact record list for the durable event.
func (a *assembly) stream() []*record {
	if a.records == nil {
		return []*record{}
	}
	return a.records
}

// finished is the terminal reason, stop when the stream named none.
func (a *assembly) finished() llm.Finish {
	if a.finish == nil {
		return llm.Finish{Kind: llm.FinishStop}
	}
	return *a.finish
}

func (p *partial) assembled() llm.Block {
	if p.done != nil {
		return *p.done
	}
	switch p.kind {
	case llm.BlockToolCall:
		return llm.ToolCall(p.id, p.name, p.args.String())
	case llm.BlockReasoning:
		return llm.Block{Type: llm.BlockReasoning, Text: p.text.String()}
	}
	return llm.Text(p.text.String())
}

// content is the completed message's blocks, in first-seen order.
func (a *assembly) content() []llm.Block {
	out := []llm.Block{}
	for _, index := range a.order {
		block := a.blocks[index].assembled()
		if (block.Type == llm.BlockText || block.Type == llm.BlockReasoning) && block.Text == "" && a.blocks[index].done == nil {
			continue
		}
		out = append(out, block)
	}
	return out
}

// interrupted is the safe visible prefix of a cut attempt: its text and
// reasoning, never a tool call that may be incomplete.
func (a *assembly) interrupted() []llm.Block {
	out := []llm.Block{}
	for _, index := range a.order {
		p := a.blocks[index]
		if p.kind != llm.BlockText && p.kind != llm.BlockReasoning {
			continue
		}
		block := p.assembled()
		if block.Text == "" {
			continue
		}
		out = append(out, block)
	}
	return out
}

// textOf joins a message's text blocks.
func textOf(content []llm.Block) string {
	var parts []string
	for _, block := range content {
		if block.Type == llm.BlockText && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// toolCalls lists a message's tool calls.
func toolCalls(content []llm.Block) []llm.Block {
	var out []llm.Block
	for _, block := range content {
		if block.Type == llm.BlockToolCall {
			out = append(out, block)
		}
	}
	return out
}
