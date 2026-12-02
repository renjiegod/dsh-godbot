package agui

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

const maxFrame = 128 << 10

// Message is a user or assistant's text as the remote agent receives it.
type Message struct {
	ID      string `json:"id"`
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Input starts one run on an agent. Its tools, context and state are empty.
type Input struct {
	ThreadID string    `json:"threadId"`
	RunID    string    `json:"runId"`
	Messages []Message `json:"messages"`
}

// Event is one supported AG-UI observation. Remote tool arguments and results
// never leave the parser. They are not local tool calls.
type Event struct {
	Kind      string
	MessageID string
	Text      string
	Tool      string
}

type Events struct {
	body           io.ReadCloser
	scanner        *bufio.Scanner
	threadID       string
	runID          string
	seen           map[string]bool
	tools          map[string]string
	count          int
	started, ended bool
}

func newEvents(body io.ReadCloser, thread, run string) *Events {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 4096), maxFrame)
	return &Events{body: body, scanner: scanner, threadID: thread, runID: run, seen: map[string]bool{}, tools: map[string]string{}}
}

func (e *Events) Close() error { return e.body.Close() }

func (e *Events) frame() (id, text string, err error) {
	var data []string
	size := 0
	for e.scanner.Scan() {
		line := e.scanner.Text()
		if line == "" {
			if len(data) > 0 {
				return id, strings.Join(data, "\n"), nil
			}
			id = ""
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch field {
		case "data":
			value = strings.TrimPrefix(value, " ")
			size += len(value) + 1
			if size > maxFrame {
				return "", "", errors.New("远程 Agent 事件过大")
			}
			data = append(data, value)
		case "id":
			id = prefix(strings.TrimSpace(value), 240)
		}
	}
	if err := e.scanner.Err(); err != nil {
		return "", "", err
	}
	if len(data) > 0 {
		return "", "", errors.New("远程 Agent 流在事件结束前断开")
	}
	return "", "", errors.New("远程 Agent 流断开，远端执行结果待核对")
}

type frameEvent struct {
	Type         string  `json:"type"`
	ThreadID     string  `json:"threadId"`
	RunID        string  `json:"runId"`
	Message      string  `json:"message"`
	MessageID    string  `json:"messageId"`
	Delta        *string `json:"delta"`
	ToolCallID   string  `json:"toolCallId"`
	ToolCallName string  `json:"toolCallName"`
	StepName     string  `json:"stepName"`
	Outcome      struct {
		Type string `json:"type"`
	} `json:"outcome"`
}

func prefix(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	// The limit is in bytes. Avoid leaving an incomplete code point at the
	// boundary of a message or event identity.
	for text[limit]&0xc0 == 0x80 {
		limit--
	}
	return text[:limit]
}

var toolName = regexp.MustCompile(`^[A-Za-z0-9_.:/-]{1,96}$`)

func safeTool(name string) string {
	if toolName.MatchString(name) {
		return name
	}
	return "tool"
}

// Next reads one event under the run's negotiated identity. No output is
// accepted before RUN_STARTED, and EOF before RUN_FINISHED is a failure.
func (e *Events) Next() (Event, error) {
	if e.ended {
		return Event{}, io.EOF
	}
	for {
		id, data, err := e.frame()
		if err != nil {
			return Event{}, err
		}
		e.count++
		if e.count > 16384 {
			return Event{}, errors.New("远程 Agent 事件数超过限制")
		}
		if id != "" {
			if e.seen[id] {
				continue
			}
			e.seen[id] = true
		}
		var row frameEvent
		if json.Unmarshal([]byte(data), &row) != nil || row.Type == "" {
			return Event{}, errors.New("远程 Agent 事件格式无效")
		}
		event, err := e.event(row)
		if event.Kind != "" || err != nil {
			return event, err
		}
	}
}

func (e *Events) event(row frameEvent) (Event, error) {
	if row.Type == "RUN_ERROR" {
		if row.Message != "" {
			return Event{}, errors.New(prefix(row.Message, 400))
		}
		return Event{}, errors.New("远程 Agent 执行失败")
	}
	matched := row.ThreadID == e.threadID && row.RunID == e.runID
	if row.Type == "RUN_STARTED" {
		if e.started || !matched {
			return Event{}, errors.New("远程 Agent 的运行标识不匹配")
		}
		e.started = true
		return Event{Kind: "running"}, nil
	}
	if !e.started {
		return Event{}, errors.New("远程 Agent 未确认运行标识")
	}
	switch row.Type {
	case "RUN_FINISHED":
		if !matched {
			return Event{}, errors.New("远程 Agent 的结束标识不匹配")
		}
		if row.Outcome.Type == "interrupt" {
			return Event{}, errors.New("远程 Agent 停在远端的人工交互，请在其服务继续处理")
		}
		e.ended = true
		return Event{Kind: "finished"}, nil
	case "TEXT_MESSAGE_CONTENT", "TEXT_MESSAGE_CHUNK":
		if row.Delta != nil {
			id := prefix(row.MessageID, 240)
			if id == "" {
				id = "default"
			}
			return Event{Kind: "text", MessageID: id, Text: *row.Delta}, nil
		}
	case "TOOL_CALL_START", "TOOL_CALL_CHUNK":
		if row.ToolCallID != "" && row.ToolCallName != "" && e.tools[row.ToolCallID] == "" {
			name := safeTool(row.ToolCallName)
			e.tools[row.ToolCallID] = name
			return Event{Kind: "tool-start", Tool: name}, nil
		}
	case "TOOL_CALL_END", "TOOL_CALL_RESULT":
		if name := e.tools[row.ToolCallID]; name != "" {
			if row.Type == "TOOL_CALL_RESULT" {
				delete(e.tools, row.ToolCallID)
				return Event{Kind: "tool-result", Tool: name}, nil
			}
			return Event{Kind: "tool-end", Tool: name}, nil
		}
	case "STEP_STARTED":
		return Event{Kind: "step-start", Tool: safeTool(row.StepName)}, nil
	case "STEP_FINISHED":
		return Event{Kind: "step-end", Tool: safeTool(row.StepName)}, nil
	}
	return Event{}, nil
}
