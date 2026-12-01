package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/testutil/fakemodel"
)

// runPending makes pending cases run (and fail on ErrNotImplemented) instead of
// skipping: GODBOT_SEM_PENDING=1 go test ./internal/llm.
var runPending = os.Getenv("GODBOT_SEM_PENDING") == "1"

type result struct {
	text   string
	calls  []llm.Block
	finish llm.FinishKind
	usage  *llm.Usage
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
		}
	}
}

// The gateway's conformance cases, run against the frozen e2e fixture model for
// every protocol. Only Anthropic Messages exists today; the other protocols stay
// pending until P2 step 4. The fixture speaks Messages only, so the OpenAI
// protocols will get their own fixtures; the cases stay the same.
func TestProtocolConformanceWithFixtureModel(t *testing.T) {
	fixture := fakemodel.Start(t)
	cases := []struct {
		name  string
		check func(t *testing.T, client llm.Client)
	}{
		{"text reply carries the session header", func(t *testing.T, client llm.Client) {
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
			var body struct {
				Model    string            `json:"model"`
				Stream   bool              `json:"stream"`
				Messages []json.RawMessage `json:"messages"`
			}
			if err := json.Unmarshal(call.Body, &body); err != nil || body.Model != "deepseek-flash" || !body.Stream || len(body.Messages) != 1 {
				t.Fatalf("the fixture received %s", call.Body)
			}
		}},
		{"default reply without a session", func(t *testing.T, client llm.Client) {
			before := len(fixture.Calls())
			got, err := run(t, client, llm.Request{Model: "deepseek-flash", Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("ping")}}}})
			if err != nil || got.text != "Fixture model acknowledged the request." {
				t.Fatalf("result %+v, %v", got, err)
			}
			if call := fixture.WaitCalls(t, before+1)[before]; call.SessionID != nil {
				t.Fatalf("the fixture read session %q from a request without one", *call.SessionID)
			}
		}},
		{"tool call and its result", func(t *testing.T, client llm.Client) {
			fixture.Reply(t, []map[string]any{{"type": "tool_use", "id": "toolu_1", "name": "read", "input": map[string]any{"path": "notes.md"}}})
			tools := []llm.ToolSchema{{Name: "read", Description: "Read a file.", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)}}
			history := []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("Read my notes")}}}
			got, err := run(t, client, llm.Request{Model: "deepseek-flash", SessionID: "part-g2-2", Messages: history, Tools: tools})
			if err != nil {
				t.Fatal(err)
			}
			if got.finish != llm.FinishToolCalls || len(got.calls) != 1 || got.calls[0].Name != "read" || got.calls[0].ID != "toolu_1" || got.calls[0].Arguments != `{"path":"notes.md"}` {
				t.Fatalf("result %+v", got)
			}
			before := len(fixture.Calls())
			fixture.Reply(t, "The notes say hi.")
			history = append(history,
				llm.Message{Role: llm.RoleAssistant, Content: got.calls},
				llm.Message{Role: llm.RoleTool, ToolCallID: "toolu_1", Content: []llm.Block{llm.Text("hi")}})
			got, err = run(t, client, llm.Request{Model: "deepseek-flash", SessionID: "part-g2-2", Messages: history, Tools: tools})
			if err != nil || got.text != "The notes say hi." {
				t.Fatalf("result %+v, %v", got, err)
			}
			call := fixture.WaitCalls(t, before+1)[before]
			if !strings.Contains(string(call.Body), `"tool_result"`) || !strings.Contains(string(call.Body), `"tool_use_id":"toolu_1"`) {
				t.Fatalf("the fixture received %s", call.Body)
			}
		}},
		{"rate limit with retry-after", func(t *testing.T, client llm.Client) {
			fixture.Fail(t, 429, "Too many requests", 3)
			_, err := run(t, client, llm.Request{Model: "deepseek-flash", Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("x")}}}})
			var failure *llm.Failure
			if !errors.As(err, &failure) || failure.Code != llm.CodeRateLimit || failure.Status != 429 || failure.RetryAfter.Seconds() != 3 {
				t.Fatalf("err %v", err)
			}
		}},
		{"server error", func(t *testing.T, client llm.Client) {
			fixture.Fail(t, 503, "Service unavailable", 0)
			_, err := run(t, client, llm.Request{Model: "deepseek-flash", Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("x")}}}})
			var failure *llm.Failure
			if !errors.As(err, &failure) || failure.Code != llm.CodeServer || failure.Message != "Service unavailable" {
				t.Fatalf("err %v", err)
			}
		}},
	}
	for _, protocol := range llm.Protocols {
		t.Run(string(protocol), func(t *testing.T) {
			client, err := llm.New(protocol, llm.Config{BaseURL: fixture.URL, APIKey: "fixture-key"})
			if err != nil {
				t.Fatal(err)
			}
			for _, test := range cases {
				t.Run(test.name, func(t *testing.T) {
					if protocol != llm.AnthropicMessages && !runPending {
						_, err := client.Stream(context.Background(), llm.Request{Model: "m"})
						if !errors.Is(err, llm.ErrNotImplemented) {
							t.Fatalf("a pending protocol must fail clearly, got %v", err)
						}
						t.Skipf("pending P2 step 4: %v", err)
					}
					test.check(t, client)
				})
			}
		})
	}
}
