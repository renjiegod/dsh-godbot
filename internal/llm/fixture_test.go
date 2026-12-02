package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/testutil/fakemodel"
	"github.com/renjiegod/godbot/internal/testutil/fakeopenai"
)

type result struct {
	text   string
	calls  []llm.Block
	finish llm.FinishKind
	usage  *llm.Usage
	replay json.RawMessage
}

// source is the durable source the turn engine stores with an assistant message:
// the route, the model and the finish chunk's replay state.
func (r result) source(provider, model string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"kind": "model", "provider": provider, "model": model, "replayState": r.replay})
	return raw
}

func run(t *testing.T, client llm.Client, req llm.Request) (result, error) {
	t.Helper()
	stream, err := client.Stream(context.Background(), req)
	if err != nil {
		return result{}, err
	}
	defer stream.Close()
	var out result
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		switch chunk.Type {
		case llm.ChunkTextDelta:
			out.text += chunk.Text
		case llm.ChunkBlockEnd:
			if chunk.Block.Type == llm.BlockToolCall {
				out.calls = append(out.calls, *chunk.Block)
			}
		case llm.ChunkUsage:
			out.usage = chunk.Usage
		case llm.ChunkFinish:
			out.finish = chunk.Finish.Kind
			out.replay = chunk.ReplayState
		}
	}
}

// fixture is what a conformance case drives: the frozen Messages fixture
// (test/e2e/model.mjs via fakemodel) or the Go OpenAI fake (fakeopenai).
type fixture interface {
	Reply(t testing.TB, reply any)
	Fail(t testing.TB, status int, message string, retryAfter int)
	Calls() []fakemodel.Call
	WaitCalls(t testing.TB, n int) []fakemodel.Call
}

// protocolFixture binds a protocol to the fixture it runs against and to the
// wire spellings the cases look for.
type protocolFixture struct {
	fixture
	url          string
	conversation string   // the body field holding the conversation
	toolResult   []string // fragments of a tool result for call toolu_1
}

// The gateway's conformance cases, run for every protocol: Anthropic Messages and
// DeepSeek against the frozen e2e fixture model, OpenAI Chat Completions and
// Responses against the Go fake that mirrors it (the frozen fixture speaks
// Messages only and test/ stays unchanged).
func TestProtocolConformanceWithFixtureModel(t *testing.T) {
	messages := fakemodel.Start(t)
	chat := fakeopenai.Start(t, fakeopenai.Chat)
	responses := fakeopenai.Start(t, fakeopenai.Responses)
	fixtures := map[llm.Protocol]protocolFixture{
		llm.AnthropicMessages: {messages, messages.URL, "messages", []string{`"tool_result"`, `"tool_use_id":"toolu_1"`}},
		llm.DeepSeek:          {messages, messages.URL, "messages", []string{`"tool_result"`, `"tool_use_id":"toolu_1"`}},
		llm.OpenAIChat:        {chat, chat.URL, "messages", []string{`"role":"tool"`, `"tool_call_id":"toolu_1"`}},
		llm.OpenAIResponses:   {responses, responses.URL, "input", []string{`"type":"function_call_output"`, `"call_id":"toolu_1"`}},
	}
	cases := []struct {
		name  string
		check func(t *testing.T, fixture protocolFixture, client llm.Client)
	}{
		{"text reply carries the session header", func(t *testing.T, fixture protocolFixture, client llm.Client) {
			before := len(fixture.Calls())
			fixture.Reply(t, "Fixture says hello.")
			got, err := run(t, client, llm.Request{Model: "deepseek-flash", SessionID: "part-g2-1",
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("Hello")}}}})
			if err != nil {
				t.Fatal(err)
			}
			if got.text != "Fixture says hello." || got.finish != llm.FinishStop || got.usage == nil || got.usage.InputTokens == 0 {
				t.Fatalf("result %+v", got)
			}
			call := fixture.WaitCalls(t, before+1)[before]
			if call.SessionID == nil || *call.SessionID != "part-g2-1" {
				t.Fatalf("the fixture read session %v, want part-g2-1", call.SessionID)
			}
			var body map[string]json.RawMessage
			var model string
			var stream bool
			var conversation []json.RawMessage
			if err := json.Unmarshal(call.Body, &body); err != nil || json.Unmarshal(body["model"], &model) != nil ||
				json.Unmarshal(body["stream"], &stream) != nil || json.Unmarshal(body[fixture.conversation], &conversation) != nil ||
				model != "deepseek-flash" || !stream || len(conversation) != 1 {
				t.Fatalf("the fixture received %s", call.Body)
			}
		}},
		{"default reply without a session", func(t *testing.T, fixture protocolFixture, client llm.Client) {
			before := len(fixture.Calls())
			got, err := run(t, client, llm.Request{Model: "deepseek-flash", Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("ping")}}}})
			if err != nil || got.text != "Fixture model acknowledged the request." {
				t.Fatalf("result %+v, %v", got, err)
			}
			if call := fixture.WaitCalls(t, before+1)[before]; call.SessionID != nil {
				t.Fatalf("the fixture read session %q from a request without one", *call.SessionID)
			}
		}},
		{"tool call and its result", func(t *testing.T, fixture protocolFixture, client llm.Client) {
			// The fixture reports a call after it answered it: count from before the
			// first request, not between the two (a busy machine read the second
			// call's index as the first one's).
			before := len(fixture.Calls())
			fixture.Reply(t, []map[string]any{{"type": "tool_use", "id": "toolu_1", "name": "read", "input": map[string]any{"path": "notes.md"}}})
			tools := []llm.ToolSchema{{Name: "read", Description: "Read a file.", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)}}
			history := []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("Read my notes")}}}
			got, err := run(t, client, llm.Request{Provider: "fixture", Model: "deepseek-flash", SessionID: "part-g2-2", Messages: history, Tools: tools})
			if err != nil {
				t.Fatal(err)
			}
			// The Responses wire pairs a call id with its output item id, as pi-ai does.
			callID, _, _ := strings.Cut(got.calls[0].ID, "|")
			if got.finish != llm.FinishToolCalls || len(got.calls) != 1 || got.calls[0].Name != "read" || callID != "toolu_1" || got.calls[0].Arguments != `{"path":"notes.md"}` {
				t.Fatalf("result %+v", got)
			}
			fixture.Reply(t, "The notes say hi.")
			history = append(history,
				llm.Message{Role: llm.RoleAssistant, Content: got.calls, Source: got.source("fixture", "deepseek-flash")},
				llm.Message{Role: llm.RoleTool, ToolCallID: got.calls[0].ID, Content: []llm.Block{llm.Text("hi")}})
			got, err = run(t, client, llm.Request{Provider: "fixture", Model: "deepseek-flash", SessionID: "part-g2-2", Messages: history, Tools: tools})
			if err != nil || got.text != "The notes say hi." {
				t.Fatalf("result %+v, %v", got, err)
			}
			call := fixture.WaitCalls(t, before+2)[before+1]
			for _, fragment := range fixture.toolResult {
				if !strings.Contains(string(call.Body), fragment) {
					t.Fatalf("the fixture received %s, want %s", call.Body, fragment)
				}
			}
		}},
		{"rate limit with retry-after", func(t *testing.T, fixture protocolFixture, client llm.Client) {
			fixture.Fail(t, 429, "Too many requests", 3)
			before := len(fixture.Calls())
			_, err := run(t, client, llm.Request{Model: "deepseek-flash", Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("x")}}}})
			var failure *llm.Failure
			if !errors.As(err, &failure) || failure.Code != llm.CodeRateLimit || failure.Status != 429 || failure.RetryAfter.Seconds() != 3 {
				t.Fatalf("err %v", err)
			}
			// Its call is counted before the next case counts from it.
			fixture.WaitCalls(t, before+1)
		}},
		{"server error", func(t *testing.T, fixture protocolFixture, client llm.Client) {
			fixture.Fail(t, 503, "Service unavailable", 0)
			before := len(fixture.Calls())
			_, err := run(t, client, llm.Request{Model: "deepseek-flash", Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("x")}}}})
			var failure *llm.Failure
			if !errors.As(err, &failure) || failure.Code != llm.CodeServer || failure.Message != "Service unavailable" {
				t.Fatalf("err %v", err)
			}
			// Its call is counted before the next case counts from it.
			fixture.WaitCalls(t, before+1)
		}},
	}
	for _, protocol := range llm.Protocols {
		t.Run(string(protocol), func(t *testing.T) {
			fixture := fixtures[protocol]
			client, err := llm.New(protocol, llm.Config{BaseURL: fixture.url, APIKey: "fixture-key"})
			if err != nil {
				t.Fatal(err)
			}
			for _, test := range cases {
				t.Run(test.name, func(t *testing.T) { test.check(t, fixture, client) })
			}
		})
	}
}
