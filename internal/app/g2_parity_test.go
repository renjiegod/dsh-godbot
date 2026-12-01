package app

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/renjiegod/godbot/internal/semspec"
	"github.com/renjiegod/godbot/internal/testutil/fakemessages"
)

// Model-request parity (docs/go-rewrite/g2-e2e-map.md §2): the requests a Go host
// sends the fixture model must match, semantically, the ones the frozen JS
// 0.2.71 host sent in the golden traces: the model, the message sequence without
// system messages and without the setup, handoff and dsh driver blocks the
// comparison ignores (test/e2e/compare-golden.mjs modelRequests), tool calls with
// their names and arguments, and the offered tool names.

var (
	setupText      = regexp.MustCompile(`^\[Bot team setup\]|^\[Message from You · DeepSeek Harness restarted before it could reach you\] The user just created you`)
	scheduleChange = regexp.MustCompile(`^\[SCHEDULE CHANGE\]\s+A scheduled task involving this session was changed`)
	driverReminder = regexp.MustCompile(`^(?:<system-reminder>\n(?:The following information describes your current session|A skill is a reusable set of task-specific instructions)|Time sampled while preparing turn|You are an AI agent powered by DeepSeek Harness\.)`)
	auxiliaryText  = regexp.MustCompile(`(?m)^(?:Generate the session title from this JSON array|Your conversation is long|MEMORY\.md has \d+ of \d+ characters|The work, oldest first)`)
	aliasPattern   = regexp.MustCompile(`<(?:id|device|tmp|port):\d+>|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
)

// modelRequest is one model call as the golden traces record it.
type modelRequest struct {
	Model    string           `json:"model"`
	Messages []map[string]any `json:"messages"`
	Tools    []any            `json:"tools"` // golden: names; Go: {name, …}
}

func keepModelText(text string) bool {
	emptyHandoff := strings.HasPrefix(text, "[Handoff · new conversation]\n") && strings.Contains(text, "\n(none: this conversation starts fresh)\n")
	return !emptyHandoff && !setupText.MatchString(text) && !scheduleChange.MatchString(text) && !driverReminder.MatchString(text)
}

// userContent drops the blocks the comparison ignores and cache_control marks.
func userContent(content any) []any {
	if text, ok := content.(string); ok {
		if keepModelText(text) {
			return []any{map[string]any{"type": "text", "text": text}}
		}
		return nil
	}
	var out []any
	for _, raw := range content.([]any) {
		block, _ := raw.(map[string]any)
		if block["type"] == "text" && !keepModelText(block["text"].(string)) {
			continue
		}
		copied := map[string]any{}
		for k, v := range block {
			if k != "cache_control" {
				copied[k] = v
			}
		}
		out = append(out, copied)
	}
	return out
}

func assistantContent(content any) []any {
	if text, ok := content.(string); ok {
		return []any{map[string]any{"type": "text", "text": text}}
	}
	var out []any
	for _, raw := range content.([]any) {
		block, _ := raw.(map[string]any)
		copied := map[string]any{}
		for k, v := range block {
			if k != "cache_control" && k != "signature" {
				copied[k] = v
			}
		}
		// A thinking block is the provider's replay state, not conversation.
		if copied["type"] == "thinking" || copied["type"] == "redacted_thinking" {
			continue
		}
		out = append(out, copied)
	}
	return out
}

// semanticMessages is compare-golden.mjs semanticMessages, then consecutive
// messages of one role joined (the Messages wire reads them as one turn; dsh's
// adapter joined them, Go's sends them apart).
func semanticMessages(messages []map[string]any) []map[string]any {
	var result []map[string]any
	skipped := false
	for _, message := range messages {
		role, _ := message["role"].(string)
		if role == "system" {
			continue
		}
		if role == "assistant" && skipped {
			skipped = false
			continue
		}
		var content []any
		if role == "user" {
			content = userContent(message["content"])
		} else {
			content = assistantContent(message["content"])
		}
		skipped = role == "user" && len(content) == 0
		if skipped {
			continue
		}
		if n := len(result); n > 0 && result[n-1]["role"] == role {
			result[n-1]["content"] = append(result[n-1]["content"].([]any), content...)
			continue
		}
		result = append(result, map[string]any{"role": role, "content": content})
	}
	return result
}

func toolNames(tools []any) []string {
	var names []string
	for _, tool := range tools {
		switch t := tool.(type) {
		case string:
			names = append(names, t)
		case map[string]any:
			names = append(names, t["name"].(string))
		}
	}
	slices.Sort(names)
	return names
}

// conversational is modelRequests' filter: auxiliary prompts and calls whose
// last user message is all ignored blocks are not compared.
func conversational(r modelRequest) bool {
	if len(r.Tools) == 0 && len(r.Messages) == 1 {
		var texts []string
		for _, block := range userContent(r.Messages[0]["content"]) {
			if text, ok := block.(map[string]any)["text"].(string); ok {
				texts = append(texts, text)
			}
		}
		if auxiliaryText.MatchString(strings.Join(texts, "\n")) {
			return false
		}
	}
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if r.Messages[i]["role"] == "system" {
			continue
		}
		return r.Messages[i]["role"] != "user" || len(userContent(r.Messages[i]["content"])) > 0
	}
	return true
}

// comparable renders a request sequence with generated identities aliased.
func comparable(requests []modelRequest) string {
	type row struct {
		Model    string           `json:"model"`
		Messages []map[string]any `json:"messages"`
	}
	var rows []row
	for _, r := range requests {
		rows = append(rows, row{Model: r.Model, Messages: semanticMessages(r.Messages)})
	}
	var buf strings.Builder
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", " ")
	_ = encoder.Encode(rows)
	return aliasPattern.ReplaceAllString(buf.String(), "<id>")
}

// goldenRequests reads one frozen case's conversational model requests, by
// session.
func goldenRequests(t *testing.T, scenario string) map[string][]modelRequest {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "contracts", "golden", "release-v0.2.71", scenario+".json.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	reader, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var tape struct {
		Entries []struct {
			Source  string          `json:"source"`
			Host    int             `json:"host"`
			Request json.RawMessage `json:"request"`
		} `json:"entries"`
	}
	if err := json.NewDecoder(reader).Decode(&tape); err != nil {
		t.Fatal(err)
	}
	out := map[string][]modelRequest{}
	for _, entry := range tape.Entries {
		if entry.Source != "model" {
			continue
		}
		var r struct {
			modelRequest
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(entry.Request, &r); err != nil {
			t.Fatal(err)
		}
		if conversational(r.modelRequest) {
			key := r.SessionID
			out[key] = append(out[key], r.modelRequest)
		}
	}
	return out
}

// goRequests reads the conversational requests a Go host sent for one session.
func goRequests(t *testing.T, m *fakemessages.Model, sessionID string) []modelRequest {
	t.Helper()
	var out []modelRequest
	for _, call := range m.Calls() {
		if call.Session() != sessionID {
			continue
		}
		var r modelRequest
		if err := json.Unmarshal(call.Body, &r); err != nil {
			t.Fatal(err)
		}
		if conversational(r) {
			out = append(out, r)
		}
	}
	return out
}

// compareTo checks a Go session's requests against a frozen case's single
// conversational session.
func compareTo(t *testing.T, scenario string, got []modelRequest) {
	t.Helper()
	golden := goldenRequests(t, scenario)
	if len(golden) != 1 {
		t.Fatalf("%s: the golden trace has %d conversational sessions", scenario, len(golden))
	}
	var want []modelRequest
	for _, requests := range golden {
		want = requests
	}
	if g, w := comparable(got), comparable(want); g != w {
		t.Fatalf("%s: the Go host's model requests differ from the golden trace:\n--- Go\n%s\n--- golden\n%s", scenario, g, w)
	}
	// Tool names: golden records only names, so the Go set must be the JS one
	// (plan decision 5). Until P2.5 brings dsh's tools and the team tools, the
	// Go host offers a subset; every name it offers must be a JS name.
	for i := range got {
		goNames, jsNames := toolNames(got[i].Tools), toolNames(want[i].Tools)
		for _, name := range goNames {
			if !slices.Contains(jsNames, name) {
				t.Fatalf("%s request %d offers %s, which the JS host never offered", scenario, i+1, name)
			}
		}
		if missing := len(jsNames) - len(goNames); missing > 0 && i == 0 {
			reason := "pending P2.5: the Go host offers " + strings.Join(goNames, ", ") + " of the JS host's " +
				strings.Join(jsNames, ", ")
			if semspec.RunPending() {
				t.Error(reason)
			} else {
				t.Log(reason)
			}
		}
	}
}

// TestG2ModelRequestParity replays E0, CONVERSATION-TOOLS and BOT-RESTART-RESUME
// on the Go host and compares the model requests with the golden traces.
func TestG2ModelRequestParity(t *testing.T) {
	t.Run("E0", func(t *testing.T) {
		h := newG2Host(t)
		h.start()
		reply := "receipt-" + uuid.NewString()
		h.model.Respond(func(context.Context, fakemessages.Call) any { return reply })
		h.call("send", map[string]any{"sessionId": lead.id, "text": "E0-" + uuid.NewString()}, nil)
		h.answer(lead.id, reply)
		compareTo(t, "E0", goRequests(t, h.model, h.part(lead.id)))
	})
	t.Run("CONVERSATION-TOOLS", func(t *testing.T) {
		h := newG2Host(t)
		h.start()
		marker := "Toolbar reply " + uuid.NewString()
		var lines []string
		for i := 1; i <= 25; i++ {
			lines = append(lines, "Line "+strconv.Itoa(i)+": This reply fills the scroll area.")
		}
		answer := marker + "\n\n" + strings.Join(lines, "\n\n")
		h.model.Respond(func(context.Context, fakemessages.Call) any { return answer })
		h.call("send", map[string]any{"sessionId": lead.id, "text": "Check the last reply toolbar"}, nil)
		h.answer(lead.id, answer)
		compareTo(t, "CONVERSATION-TOOLS", goRequests(t, h.model, h.part(lead.id)))
	})
	t.Run("BOT-RESTART-RESUME", func(t *testing.T) {
		h, part := restartResume(t)
		compareTo(t, "BOT-RESTART-RESUME", goRequests(t, h.model, part))
	})
}
