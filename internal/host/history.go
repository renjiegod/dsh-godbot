// Execution history adapted from Godbot 0.2.71
// src/host/team-runtime/execution-history.js. See THIRD_PARTY_NOTICES.

package host

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/cli"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/turns"
)

// fieldLimit bounds one stored field of a row (execution-history.js fieldLimit).
const fieldLimit = 256 * 1024

// execHistory writes history.db's execution_turns and execution_events for the
// turns a local agent CLI runs: the CLI's own tool calls never enter the session
// log (they are the CLI's, not Godbot's), so the chat, turn-process and chat-tool
// read them here, with the turn's text, input and team tool calls beside them, as
// the JS host's ExecutionHistory kept them. Turns of model-routed Bots are read
// from the session log as before.
type execHistory struct {
	r *Runtime

	mu     sync.Mutex
	active map[string]int64 // session → the CLI turn being recorded
}

func newExecHistory(r *Runtime) *execHistory {
	return &execHistory{r: r, active: map[string]int64{}}
}

// historyRow is one execution event (execution-history.js mergeEvent's fields).
type historyRow = map[string]any

var persistedFields = []string{"name", "activityKind", "status", "text", "layout", "cwd", "exitCode", "durationMs", "locations",
	"parentId", "input", "output", "changes", "error", "agent"}

func limitField(value any) (any, bool) {
	if text, ok := value.(string); ok {
		if len(text) > fieldLimit {
			return text[:fieldLimit], true
		}
		return text, false
	}
	raw, err := json.Marshal(value)
	if err == nil && len(raw) > fieldLimit {
		return string(raw[:fieldLimit]), true
	}
	return value, false
}

// merge folds an event into the stored row.
func merge(previous, next historyRow) historyRow {
	row := historyRow{}
	for key, value := range previous {
		row[key] = value
	}
	row["type"] = next["type"]
	truncated := map[string]bool{}
	for _, field := range strs(previous["truncatedFields"]) {
		truncated[field] = true
	}
	if next["type"] == "tool" {
		row["id"] = next["id"]
	}
	for _, field := range persistedFields {
		value, ok := next[field]
		if !ok || value == nil {
			continue
		}
		if field == "agent" {
			// Completion receipts can omit selection and prompt data that
			// appeared in the first notification.
			agent := object{}
			for key, detail := range obj(previous[field]) {
				agent[key] = detail
			}
			for key, detail := range obj(value) {
				agent[key] = detail
			}
			value = agent
		}
		limited, cut := limitField(value)
		row[field] = limited
		if cut || field == "agent" && yes(obj(value)["truncated"]) {
			truncated[field] = true
		} else {
			delete(truncated, field)
		}
	}
	if delta, ok := next["outputDelta"].(string); ok && next["output"] == nil {
		current, _ := row["output"].(string)
		limited, cut := limitField(current + delta)
		row["output"] = limited
		if cut {
			truncated["output"] = true
		}
	}
	delete(row, "truncatedFields")
	if len(truncated) > 0 {
		list := []any{}
		for field := range truncated {
			list = append(list, field)
		}
		row["truncatedFields"] = list
	}
	return row
}

func identityOf(row historyRow, seq int64) string {
	switch row["type"] {
	case "tool":
		if id, _ := row["id"].(string); id != "" {
			return "tool:" + id
		}
	case "text", "input", "error":
		if seq > 0 {
			return "message:" + formatRevision(seq)
		}
	}
	return ""
}

// record merges a row into the turn's events.
func (h *execHistory) record(sessionID string, turn int64, row historyRow, seq int64) {
	key := identityOf(row, seq)
	if key == "" {
		return
	}
	db := h.r.home.History
	var prior string
	_ = db.QueryRow("SELECT data FROM execution_events WHERE part=? AND turn=? AND identity=?", sessionID, turn, key).Scan(&prior)
	var previous historyRow
	if prior != "" {
		_ = json.Unmarshal([]byte(prior), &previous)
	}
	merged := merge(previous, row)
	if seq > 0 && row["type"] != "tool" {
		merged["seq"] = seq
	}
	if merged["type"] == "tool" {
		switch row["status"] {
		case "completed", "failed", "interrupted", "declined":
			merged["receivedAt"] = time.Now().UnixMilli()
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.Exec("INSERT OR IGNORE INTO execution_turns(part, turn, started_at) VALUES (?, ?, ?)", sessionID, turn, now); err != nil {
		h.r.warn("godbot: could not save the execution history: %s", err)
		return
	}
	if _, err := db.Exec(`INSERT INTO execution_events(part, turn, identity, data) VALUES (?, ?, ?, ?)
		ON CONFLICT(part, turn, identity) DO UPDATE SET data=excluded.data`, sessionID, turn, key, string(mustJSON(merged))); err != nil {
		h.r.warn("godbot: could not save the execution history: %s", err)
		return
	}
	if merged["type"] == "tool" {
		h.r.chatChanged(sessionID, turn)
		h.r.liveChanged()
	}
}

func rawValue(raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return value
}

// nativeToolName is the name the chat gives a CLI's own tool call.
func nativeToolName(tool cli.ToolEvent) string { return cli.ToolName(tool) }

func nativeAgent(agent *cli.ToolAgent) object {
	if agent == nil {
		return nil
	}
	return obj(rawValue(mustJSON(agent)))
}

// native records a CLI's own tool call (cli.ExecutorConfig.Native) and keeps it
// as the running turn's work.
func (h *execHistory) native(sessionID string, turn int64, tool cli.ToolEvent) {
	if tool.ID == "" {
		return
	}
	if tool.Late {
		if err := h.r.home.History.QueryRow(`SELECT turn FROM execution_events WHERE part=? AND identity=?
			ORDER BY turn DESC LIMIT 1`, sessionID, "tool:"+tool.ID).Scan(&turn); err != nil {
			return
		}
	} else if h.r.engine != nil {
		trace := turns.NativeTrace{ID: tool.ID, Name: nativeToolName(tool), Status: tool.Status}
		if len(tool.Input) > 0 {
			trace.Args = string(tool.Input)
		}
		h.r.engine.TraceNativeTool(sessionID, trace)
	}
	row := historyRow{"type": "tool", "id": tool.ID}
	if name := nativeToolName(tool); name != "" && name != "result" {
		row["name"] = name
	}
	switch tool.Status {
	case "", "updated":
	case "started", "pending":
		row["status"] = "running"
	default:
		row["status"] = tool.Status
	}
	for field, value := range map[string]any{"input": rawValue(tool.Input), "output": rawValue(tool.Output), "locations": rawValue(tool.Locations)} {
		if value != nil {
			row[field] = value
		}
	}
	var changes, content []any
	for _, block := range listOf(rawValue(tool.Content)) {
		if str(obj(block)["type"]) == "diff" {
			changes = append(changes, block)
		} else {
			content = append(content, block)
		}
	}
	if len(changes) > 0 {
		row["changes"] = changes
	}
	if len(content) > 0 {
		if result := row["output"]; result != nil {
			row["output"] = object{"result": result, "content": content}
		} else {
			row["output"] = content
		}
	}
	if tool.ExitCode != nil {
		row["exitCode"] = *tool.ExitCode
	}
	if tool.Kind != "" {
		row["activityKind"] = tool.Kind
	}
	if agent := nativeAgent(tool.Agent); agent != nil {
		row["agent"] = agent
	}
	if tool.Cwd != "" {
		row["cwd"] = tool.Cwd
	}
	if tool.DurationMs != nil {
		row["durationMs"] = *tool.DurationMs
	}
	if tool.OutputDelta != "" {
		row["outputDelta"] = tool.OutputDelta
	}
	h.record(sessionID, turn, row, 0)
}

// observe keeps the session events of a CLI turn beside its native calls
// (execution-history.js observe and turnEvent). It runs under the engine's lock.
func (h *execHistory) observe(sessionID string, e session.Event) {
	if e.Type == session.TypeTurnStart {
		turn, _ := turnOf(e)
		if !h.r.localSession(sessionID) {
			h.mu.Lock()
			delete(h.active, sessionID)
			h.mu.Unlock()
			return
		}
		h.mu.Lock()
		h.active[sessionID] = turn
		h.mu.Unlock()
		started := time.UnixMilli(e.Time).UTC().Format(time.RFC3339Nano)
		_, _ = h.r.home.History.Exec("INSERT OR IGNORE INTO execution_turns(part, turn, started_at) VALUES (?, ?, ?)", sessionID, turn, started)
		return
	}
	h.mu.Lock()
	turn, ok := h.active[sessionID]
	h.mu.Unlock()
	if !ok {
		return
	}
	var data struct {
		Turn    *int64          `json:"turn"`
		Message json.RawMessage `json:"message"`
		Content json.RawMessage `json:"content"`
		Source  json.RawMessage `json:"source"`
		CallID  string          `json:"callId"`
		Name    string          `json:"name"`
		Args    json.RawMessage `json:"arguments"`
		Meta    json.RawMessage `json:"meta"`
		Reason  json.RawMessage `json:"reason"`
		Stream  []struct {
			Type  string   `json:"type"`
			Texts []string `json:"texts"`
		} `json:"stream"`
	}
	_ = json.Unmarshal(e.Data, &data)
	if data.Turn != nil && *data.Turn != turn {
		return
	}
	var message struct {
		Content    []map[string]any `json:"content"`
		Source     json.RawMessage  `json:"source"`
		ToolCallID string           `json:"toolCallId"`
		IsError    bool             `json:"isError"`
	}
	_ = json.Unmarshal(data.Message, &message)
	switch e.Type {
	case session.TypeAssistantMessage:
		if row := assistantRow(message.Content); row != nil {
			h.record(sessionID, turn, row, e.Seq)
		}
	case session.TypeAssistantAttempt:
		var text strings.Builder
		for _, block := range data.Stream {
			if block.Type == "text-chunks" {
				for _, delta := range block.Texts {
					text.WriteString(delta)
				}
			}
		}
		if value := strings.TrimSpace(text.String()); value != "" {
			h.record(sessionID, turn, historyRow{"type": "text", "text": value}, e.Seq)
		}
	case session.TypeUserMessage:
		var source struct {
			Kind    string `json:"kind"`
			Role    string `json:"role"`
			Handoff bool   `json:"handoff"`
		}
		_ = json.Unmarshal(firstRaw(data.Source, message.Source), &source)
		if source.Kind != "user" && !(source.Kind == "bot" && source.Role == "request" && !source.Handoff) {
			return
		}
		var content []map[string]any
		_ = json.Unmarshal(firstRaw(data.Content, mustJSON(message.Content)), &content)
		if text := textBlocks(content); text != "" {
			h.record(sessionID, turn, historyRow{"type": "input", "text": text}, e.Seq)
		}
	case session.TypeToolCall:
		row := historyRow{"type": "tool", "id": data.CallID, "name": data.Name, "status": "running"}
		if value := rawValue(data.Args); value != nil {
			row["input"] = value
		} else if len(data.Args) > 0 {
			var text string
			if json.Unmarshal(data.Args, &text) == nil {
				row["input"] = text
			}
		}
		h.record(sessionID, turn, row, 0)
	case session.TypeToolResult:
		status := "completed"
		if message.IsError {
			status = "failed"
		}
		row := historyRow{"type": "tool", "id": firstString(message.ToolCallID, data.CallID), "status": status, "output": message.Content}
		if meta := obj(rawValue(data.Meta)); meta != nil && meta["exitCode"] != nil {
			row["exitCode"] = meta["exitCode"]
		}
		h.record(sessionID, turn, row, 0)
	case session.TypeTurnEnd:
		h.mu.Lock()
		delete(h.active, sessionID)
		h.mu.Unlock()
		var reason turns.EndReason
		_ = json.Unmarshal(data.Reason, &reason)
		if reason.Kind == turns.EndError && reason.Error != nil {
			h.record(sessionID, turn, historyRow{"type": "error", "text": firstString(reason.Error.Message, "执行失败")}, e.Seq)
		}
		ended := time.UnixMilli(e.Time).UTC().Format(time.RFC3339Nano)
		_, _ = h.r.home.History.Exec("UPDATE execution_turns SET ended_at=? WHERE part=? AND turn=?", ended, sessionID, turn)
		outcome, _ := turns.OutcomeOf(reason)
		if outcome.Status == "stopped" || outcome.Status == "interrupted" || outcome.Status == "failed" {
			_, _ = h.r.home.History.Exec(`UPDATE execution_events SET data=json_set(data, '$.status', 'interrupted') WHERE part=? AND turn=?
				AND json_extract(data, '$.status') IN ('running','pending')`, sessionID, turn)
		}
		h.r.chatChanged(sessionID, turn)
	}
}

func turnOf(e session.Event) (int64, bool) {
	var data struct {
		Turn *int64 `json:"turn"`
	}
	if json.Unmarshal(e.Data, &data) != nil || data.Turn == nil {
		return 0, false
	}
	return *data.Turn, true
}

func firstRaw(values ...json.RawMessage) json.RawMessage {
	for _, value := range values {
		if len(value) > 0 && string(value) != "null" {
			return value
		}
	}
	return nil
}

func textBlocks(content []map[string]any) string {
	var parts []string
	for _, block := range content {
		if block["type"] == "text" {
			if text, _ := block["text"].(string); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// assistantRow is an assistant message as a text row with its layout: the text,
// the team tool calls in it and the activity lines of its reasoning
// (execution-history.js assistantEvent).
func assistantRow(content []map[string]any) historyRow {
	layout := []any{}
	special := false
	for _, block := range content {
		switch block["type"] {
		case "text":
			if text, _ := block["text"].(string); text != "" {
				layout = append(layout, map[string]any{"type": "text", "text": text})
			}
		case "tool-call":
			if id, _ := block["id"].(string); id != "" {
				layout = append(layout, map[string]any{"type": "host-tool", "id": id})
				special = true
			}
		}
	}
	if special && len(mustJSON(layout)) <= fieldLimit {
		return historyRow{"type": "text", "layout": layout}
	}
	if text := textBlocks(content); text != "" {
		return historyRow{"type": "text", "text": text, "layout": []any{}}
	}
	return nil
}
