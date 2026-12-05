// Ported from src/host/claude-transcript.js,
// src/host/team-runtime/codex-execution-history.js and
// src/host/team-runtime/antigravity-tool-result.js. See THIRD_PARTY_NOTICES.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

// HistoryTurn is one past turn of a native conversation, as the CLI recorded it.
type HistoryTurn struct {
	NativeTurnID string         `json:"nativeTurnId,omitempty"`
	StartedAt    string         `json:"startedAt,omitempty"`
	EndedAt      string         `json:"endedAt,omitempty"`
	Status       string         `json:"status,omitempty"`
	Events       []HistoryEvent `json:"events"`
}

// HistoryEvent is one step of a past turn: the user's input, the agent's text or a
// tool call with its result.
type HistoryEvent struct {
	Seq  int        `json:"seq"`
	Type string     `json:"type"` // input, text, tool
	Text string     `json:"text,omitempty"`
	Tool *ToolEvent `json:"tool,omitempty"`
}

// ReadHistory reads a conversation's past turns from the CLI's own record: Claude
// Code's transcript file, Codex's thread/read. It never resumes or subscribes to
// the conversation, so reading cannot take over a live terminal. An unknown or
// unreadable record gives no turns.
func (e *Engine) ReadHistory(ctx context.Context, nativeID, cwd string) ([]HistoryTurn, error) {
	switch e.Def.Kind {
	case KindClaude:
		configDir := ""
		if e.Launch.Account != nil && e.Launch.Account.Home != "" {
			configDir = filepath.Join(e.Launch.Account.Home, ".claude")
		} else if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
			configDir = dir
		} else if home, err := os.UserHomeDir(); err == nil {
			configDir = filepath.Join(home, ".claude")
		}
		return ReadClaudeTranscript(configDir, cwd, nativeID, 32<<20)
	case KindCodex:
		c := e.proto.(*codexProto)
		p, err := c.ensure(ctx)
		if err != nil {
			return nil, err
		}
		return readCodexHistory(ctx, p, nativeID, cwd)
	}
	return nil, errors.New(e.Def.Name + " keeps no history Godbot reads")
}

var nativeUUID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var nonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// ReadClaudeTranscript reads exactly one transcript file for a conversation the
// caller has already bound to cwd. Claude Code also searches other projects on
// resume; reading history never does.
func ReadClaudeTranscript(configDir, cwd, nativeID string, maxBytes int64) ([]HistoryTurn, error) {
	if !nativeUUID.MatchString(nativeID) || !filepath.IsAbs(cwd) || !filepath.IsAbs(configDir) {
		return nil, nil
	}
	work, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, nil
	}
	project := nonAlnum.ReplaceAllString(work, "-")
	// Longer folder names use a hash Godbot does not guess.
	if len(project) > 200 {
		return nil, nil
	}
	root, err := filepath.EvalSymlinks(configDir)
	if err != nil {
		return nil, nil
	}
	folder := filepath.Join(root, "projects", project)
	if real, err := filepath.EvalSymlinks(folder); err != nil || real != folder {
		return nil, nil
	}
	path := filepath.Join(folder, nativeID+".jsonl")
	entry, err := os.Lstat(path)
	if err != nil || !entry.Mode().IsRegular() || entry.Size() == 0 || entry.Size() > maxBytes {
		return nil, nil
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !os.SameFile(info, entry) {
		return nil, nil
	}
	return parseClaudeTranscript(file, maxBytes)
}

func parseClaudeTranscript(file *os.File, maxBytes int64) ([]HistoryTurn, error) {
	var turns []HistoryTurn
	var turn *HistoryTurn
	names := map[string]string{}
	add := func(e HistoryEvent) {
		if turn == nil {
			turns = append(turns, HistoryTurn{})
			turn = &turns[len(turns)-1]
		}
		e.Seq = len(turn.Events) + 1
		turn.Events = append(turn.Events, e)
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), int(maxBytes))
	for scanner.Scan() {
		var row struct {
			Type          string                     `json:"type"`
			UUID          string                     `json:"uuid"`
			Timestamp     string                     `json:"timestamp"`
			ToolUseResult map[string]json.RawMessage `json:"toolUseResult"`
			Message       *struct {
				Content    json.RawMessage `json:"content"`
				StopReason string          `json:"stop_reason"`
			} `json:"message"`
		}
		if json.Unmarshal(bytes.TrimSpace(scanner.Bytes()), &row) != nil || row.Message == nil {
			continue
		}
		var blocks []map[string]json.RawMessage
		if json.Unmarshal(row.Message.Content, &blocks) != nil {
			if text := decode[string](row.Message.Content); text != "" {
				blocks = []map[string]json.RawMessage{{"type": json.RawMessage(`"text"`), "text": row.Message.Content}}
			}
		}
		switch row.Type {
		case "user":
			var text []string
			for _, block := range blocks {
				switch decode[string](block["type"]) {
				case "text":
					text = append(text, decode[string](block["text"]))
				case "tool_result":
					id := decode[string](block["tool_use_id"])
					status, output, code := claudeToolResult(block, row.ToolUseResult, names[id])
					add(HistoryEvent{Type: "tool", Tool: &ToolEvent{ID: id, Name: names[id], Status: status, Output: output, ExitCode: code}})
				}
			}
			if joined := strings.TrimSpace(strings.Join(text, "\n\n")); joined != "" {
				turns = append(turns, HistoryTurn{NativeTurnID: row.UUID, StartedAt: row.Timestamp})
				turn = &turns[len(turns)-1]
				add(HistoryEvent{Type: "input", Text: joined})
			}
		case "assistant":
			for _, block := range blocks {
				switch decode[string](block["type"]) {
				case "text":
					if text := decode[string](block["text"]); text != "" {
						add(HistoryEvent{Type: "text", Text: text})
					}
				case "tool_use":
					id, name := decode[string](block["id"]), decode[string](block["name"])
					names[id] = name
					add(HistoryEvent{Type: "tool", Tool: &ToolEvent{ID: id, Name: name, Title: name, Status: "running", Input: block["input"]}})
				}
			}
			if turn != nil && row.Message.StopReason == "end_turn" {
				turn.EndedAt = row.Timestamp
				turn.Status = "completed"
			}
		}
	}
	return turns, scanner.Err()
}

// codexTurn is one turn of a Codex thread as thread/read gives it.
type codexTurn struct {
	ID          string                       `json:"id"`
	Status      string                       `json:"status"`
	StartedAt   *float64                     `json:"startedAt"`
	CompletedAt *float64                     `json:"completedAt"`
	ItemsView   string                       `json:"itemsView"`
	Items       []map[string]json.RawMessage `json:"items"`
}

// DeliveryRecord is a Bot inbox delivery as the CLI recorded it: the turn whose
// input carries its marker, how that turn stands, and what the CLI said after it.
type DeliveryRecord struct {
	TurnID string
	Status string
	Text   string
}

// ReadDelivery finds the input that carries marker in a conversation's own history
// (codex-execution-history.js readBoundCodexDelivery), the newest first; turnID
// limits it to that turn. Only Codex keeps such a history; ok false when nothing
// carries the marker.
func (e *Engine) ReadDelivery(ctx context.Context, nativeID, cwd, marker, turnID string) (DeliveryRecord, bool, error) {
	if e.Def.Kind != KindCodex {
		return DeliveryRecord{}, false, errors.New(e.Def.Name + " keeps no history Godbot reads")
	}
	c := e.proto.(*codexProto)
	p, err := c.ensure(ctx)
	if err != nil {
		return DeliveryRecord{}, false, err
	}
	list, err := readCodexTurns(ctx, p, nativeID, cwd)
	if err != nil {
		return DeliveryRecord{}, false, err
	}
	for i := len(list) - 1; i >= 0; i-- {
		turn := list[i]
		if (turnID != "" && turnID != turn.ID) || (turn.ItemsView != "" && turn.ItemsView != "full") {
			continue
		}
		at := -1
		for j, item := range turn.Items {
			if decode[string](item["type"]) != "userMessage" {
				continue
			}
			var blocks []map[string]json.RawMessage
			_ = json.Unmarshal(item["content"], &blocks)
			for _, block := range blocks {
				if decode[string](block["type"]) != "text" {
					continue
				}
				for _, line := range strings.Split(strings.ReplaceAll(decode[string](block["text"]), "\r\n", "\n"), "\n") {
					if line == marker {
						at = j
					}
				}
			}
			if at >= 0 {
				break
			}
		}
		if at < 0 {
			continue
		}
		var texts []string
		for _, item := range turn.Items[at+1:] {
			switch decode[string](item["type"]) {
			case "agentMessage", "agent_message":
				if text := decode[string](item["text"]); text != "" {
					texts = append(texts, text)
				}
			}
		}
		return DeliveryRecord{TurnID: turn.ID, Status: turn.Status, Text: strings.Join(texts, "\n\n")}, true, nil
	}
	return DeliveryRecord{}, false, nil
}

// readCodexTurns reads exactly the caller's saved thread with thread/read: its
// newest turns, the one running included.
func readCodexTurns(ctx context.Context, p *peer, threadID, cwd string) ([]codexTurn, error) {
	if !filepath.IsAbs(cwd) || threadID == "" {
		return nil, nil
	}
	type codexHistory struct {
		Thread struct {
			ID          string      `json:"id"`
			Cwd         string      `json:"cwd"`
			Ephemeral   bool        `json:"ephemeral"`
			HistoryMode string      `json:"historyMode"`
			Turns       []codexTurn `json:"turns"`
		} `json:"thread"`
	}
	matches := func(h codexHistory) bool {
		if h.Thread.ID != threadID || h.Thread.Ephemeral || !filepath.IsAbs(h.Thread.Cwd) {
			return false
		}
		if filepath.Clean(h.Thread.Cwd) == filepath.Clean(cwd) {
			return true
		}
		a, err1 := filepath.EvalSymlinks(h.Thread.Cwd)
		b, err2 := filepath.EvalSymlinks(cwd)
		return err1 == nil && err2 == nil && a == b
	}
	raw, err := p.request(ctx, "thread/read", map[string]any{"threadId": threadID}, 3*time.Second)
	if err != nil {
		return nil, nil
	}
	if !matches(decode[codexHistory](raw)) {
		return nil, nil
	}
	raw, err = p.request(ctx, "thread/read", map[string]any{"threadId": threadID, "includeTurns": true}, 3*time.Second)
	if err != nil {
		return nil, nil
	}
	detailed := decode[codexHistory](raw)
	if !matches(detailed) {
		return nil, nil
	}
	list := detailed.Thread.Turns
	if len(list) > 48 {
		list = list[len(list)-48:]
	}
	return list, nil
}

// readCodexHistory reads exactly the caller's saved thread with thread/read.
func readCodexHistory(ctx context.Context, p *peer, threadID, cwd string) ([]HistoryTurn, error) {
	list, err := readCodexTurns(ctx, p, threadID, cwd)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	var out []HistoryTurn
	for _, turn := range list {
		if turn.ID == "" || turn.Status == "inProgress" || (turn.ItemsView != "" && turn.ItemsView != "full") {
			continue
		}
		h := HistoryTurn{NativeTurnID: turn.ID, Status: turn.Status}
		if turn.StartedAt != nil {
			h.StartedAt = time.UnixMilli(int64(*turn.StartedAt * 1000)).UTC().Format(time.RFC3339Nano)
		}
		if turn.CompletedAt != nil {
			h.EndedAt = time.UnixMilli(int64(*turn.CompletedAt * 1000)).UTC().Format(time.RFC3339Nano)
		}
		for _, item := range turn.Items {
			kind := decode[string](item["type"])
			var event HistoryEvent
			switch kind {
			case "userMessage":
				var blocks []map[string]json.RawMessage
				_ = json.Unmarshal(item["content"], &blocks)
				var text []string
				image := false
				for _, block := range blocks {
					switch decode[string](block["type"]) {
					case "text":
						text = append(text, decode[string](block["text"]))
					case "image", "localImage":
						image = true
					}
				}
				joined := strings.Join(text, "\n\n")
				if joined == "" && image {
					joined = "[Image]"
				}
				if joined == "" {
					continue
				}
				event = HistoryEvent{Type: "input", Text: joined}
			case "agentMessage", "agent_message", "plan":
				text := decode[string](item["text"])
				if text == "" {
					continue
				}
				event = HistoryEvent{Type: "text", Text: text}
			case "reasoning", "contextCompaction", "":
				continue
			case "collabAgentToolCall", "subAgentActivity":
				event = HistoryEvent{Type: "tool", Tool: codexAgentTool(item, false)}
			default:
				var exitCode *int
				var n int
				if json.Unmarshal(item["exitCode"], &n) == nil && len(item["exitCode"]) > 0 {
					exitCode = &n
				}
				var output json.RawMessage
				if text := decode[string](item["aggregatedOutput"]); text != "" {
					output, _ = json.Marshal(text)
				}
				event = HistoryEvent{Type: "tool", Tool: &ToolEvent{ID: decode[string](item["id"]), Name: kind, Title: codexActivity(item),
					Status: toolStatusWithExitCode(firstNonEmpty(decode[string](item["status"]), "completed"), exitCode),
					Input:  firstRaw(item["arguments"], item["command"]), Output: output, ExitCode: exitCode}}
			}
			event.Seq = len(h.Events) + 1
			h.Events = append(h.Events, event)
		}
		if len(h.Events) > 0 {
			out = append(out, h)
		}
	}
	return out, nil
}

// AntigravityToolResult is a generic tool call's recorded result.
type AntigravityToolResult struct {
	Output string
	Error  string
}

var (
	antigravityCallID = regexp.MustCompile(`^call_\d{1,24}$`)
	secretTool        = regexp.MustCompile(`(?:^|_)request_secret$`)
)

// ReadAntigravityToolResult reads a generic tool call's recorded result from
// Antigravity 1.5.13's conversation database, where the ACP receipt carries none.
// It matches the call by the ACP tool id of Godbot's own session, never by a file
// name in the call's arguments; an unfamiliar format gives nothing.
func ReadAntigravityToolResult(configDir, nativeID, toolID, toolName, status string) (*AntigravityToolResult, bool) {
	if !nativeUUID.MatchString(nativeID) || !antigravityCallID.MatchString(toolID) || (status != "completed" && status != "failed") ||
		toolName == "" || secretTool.MatchString(toolName) {
		return nil, false
	}
	path := filepath.Join(configDir, "conversations", nativeID+".db")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<20 {
		return nil, false
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return nil, false
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA trusted_schema = OFF"); err != nil {
		return nil, false
	}
	var cascades []string
	rows, err := db.Query("SELECT cascade_id FROM trajectory_meta LIMIT 2")
	if err != nil {
		return nil, false
	}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			cascades = append(cascades, id)
		}
	}
	rows.Close()
	if len(cascades) != 1 || cascades[0] != nativeID {
		return nil, false
	}
	const maxRecord = 4 << 20
	rows, err = db.Query(`SELECT metadata, error_details, step_payload FROM steps
		WHERE step_type=132 AND step_format=0 AND status IN (3, 7) AND instr(metadata, ?) > 0
		AND length(metadata) <= ? AND length(step_payload) <= ? AND coalesce(length(error_details), 0) <= ? LIMIT 12`,
		[]byte(toolID), maxRecord, maxRecord, maxRecord)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	type step struct{ metadata, errorDetails, payload []byte }
	var steps []step
	for rows.Next() {
		var s step
		if rows.Scan(&s.metadata, &s.errorDetails, &s.payload) == nil {
			steps = append(steps, s)
		}
	}
	if len(steps) == 12 {
		return nil, false
	}
	var match *step
	for i := range steps {
		call, ok1 := protoField(steps[i].metadata, 4)
		trajectory, ok2 := protoField(steps[i].metadata, 20)
		if !ok1 || !ok2 {
			continue
		}
		id, _ := protoText(call, 1)
		name, _ := protoText(call, 2)
		cascade, _ := protoText(trajectory, 4)
		if id == toolID && name == toolName && cascade == nativeID {
			if match != nil {
				return nil, false
			}
			match = &steps[i]
		}
	}
	if match == nil {
		return nil, false
	}
	result := &AntigravityToolResult{}
	found := false
	if outer, ok := protoField(match.payload, 140); ok {
		if inner, ok := protoField(outer, 2); ok {
			if text, ok := protoText(inner, 1); ok {
				result.Output, found = text, true
			}
		}
	}
	if text, ok := protoText(match.errorDetails, 2); ok {
		result.Error, found = text, true
	}
	return result, found
}

// protoField returns the first length-delimited field with the number in a
// protobuf message.
func protoField(data []byte, number uint64) ([]byte, bool) {
	offset := 0
	varint := func() (uint64, error) {
		var value uint64
		for shift := uint(0); shift < 70 && offset < len(data); shift += 7 {
			b := data[offset]
			offset++
			value |= uint64(b&0x7f) << shift
			if b < 0x80 {
				return value, nil
			}
		}
		return 0, errors.New("invalid varint")
	}
	for offset < len(data) {
		tag, err := varint()
		if err != nil {
			return nil, false
		}
		switch tag & 7 {
		case 0:
			if _, err := varint(); err != nil {
				return nil, false
			}
		case 1:
			offset += 8
		case 5:
			offset += 4
		case 2:
			length, err := varint()
			if err != nil || uint64(offset)+length > uint64(len(data)) {
				return nil, false
			}
			end := offset + int(length)
			if tag>>3 == number {
				return data[offset:end], true
			}
			offset = end
		default:
			return nil, false
		}
	}
	return nil, false
}

func protoText(data []byte, number uint64) (string, bool) {
	value, ok := protoField(data, number)
	if !ok || !utf8.Valid(value) {
		return "", false
	}
	return string(value), true
}
