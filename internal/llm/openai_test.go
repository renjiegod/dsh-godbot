package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// dataSSE renders bare `data:` frames, as the OpenAI wires send them.
func dataSSE(frames ...string) string {
	var out strings.Builder
	for _, frame := range frames {
		fmt.Fprintf(&out, "data: %s\n\n", frame)
	}
	return out.String()
}

func chatText(text string) string {
	return dataSSE(`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		fmt.Sprintf(`{"id":"c1","choices":[{"index":0,"delta":{"content":%q}}]}`, text),
		`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"id":"c1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`, "[DONE]")
}

func boolPtr(value bool) *bool { return &value }

func TestChatStreamAcceptsInitialByteOrderMark(t *testing.T) {
	stream := "\uFEFF" + dataSSE(
		`{"choices":[{"delta":{"content":"你"}}]}`,
		`{"choices":[{"delta":{"content":"\uFEFF好"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`, "[DONE]")
	server, _ := serve(t, 200, stream, nil)
	client := newTestClient(t, OpenAIChat, server.URL, Config{Provider: "p"})
	chunks, err := collect(t, client, Request{Model: "m", Messages: []Message{user("hello")}})
	if err != nil {
		t.Fatal(err)
	}
	var live, final string
	for _, c := range chunks {
		switch c.Type {
		case ChunkTextDelta:
			live += c.Text
		case ChunkBlockEnd:
			final = c.Block.Text
		}
	}
	if live != "你\uFEFF好" || final != live {
		t.Fatalf("streamed %q, final %q", live, final)
	}
}

func BenchmarkChatStreamTextDeltas(b *testing.B) {
	const pieces = 4096
	const text = "abcdefgh"
	frame := dataSSE(fmt.Sprintf(`{"choices":[{"index":0,"delta":{"content":%q}}]}`, text))
	wire := strings.Repeat(frame, pieces) + dataSSE(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]")
	b.ReportAllocs()
	for b.Loop() {
		body := io.NopCloser(strings.NewReader(wire))
		stream := chatStream{body: body, call: newCall(b.Context(), 0), sse: newSSEReader(body, nil)}
		size := 0
		for {
			chunk, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
			if chunk.Type == ChunkBlockEnd {
				size = len(chunk.Block.Text)
			}
		}
		if size != pieces*len(text) {
			b.Fatalf("received %d bytes", size)
		}
	}
}

func TestChatRequestShape(t *testing.T) {
	server, seen := serve(t, 200, chatText("ok"), nil)
	// An api.openai.com route: developer role, store, max_completion_tokens.
	c := newTestClient(t, OpenAIChat, server.URL+"/v1", Config{Provider: "openai", APIKey: "sk", Models: []ModelSpec{{ID: "gpt-x", Reasoning: boolPtr(true)}}})
	req := Request{Model: "gpt-x", SessionID: "s", System: "Base.", ReasoningEffort: "high", MaxTokens: 100,
		Tools: []ToolSchema{{Name: "read", Description: "Read.", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Messages: []Message{
			user("q"),
			{Role: RoleDeveloper, Content: []Block{Text("Dev note.")}},
			{Role: RoleAssistant, Content: []Block{Text("calling"), ToolCall("call_1", "read", `{"path":"a"}`), ToolCall("call_2", "read", `{}`)}},
			{Role: RoleTool, ToolCallID: "call_1", Content: []Block{Text("A")}},
			{Role: RoleSystem, Content: []Block{Text("Later </system-reminder> note.")}},
			user("next"),
		}}
	if _, err := collect(t, c, req); err != nil {
		t.Fatal(err)
	}
	if seen.path != "/v1/chat/completions" || seen.header.Get("authorization") != "Bearer sk" || seen.header.Get(SessionHeader) != "s" {
		t.Fatalf("path %s headers %v", seen.path, seen.header)
	}
	want := `{"max_completion_tokens":100,"messages":[` +
		`{"content":"Base.\n\nDev note.","role":"developer"},` +
		`{"content":"q","role":"user"},` +
		`{"content":"calling","role":"assistant","tool_calls":[{"function":{"arguments":"{\"path\":\"a\"}","name":"read"},"id":"call_1","type":"function"},{"function":{"arguments":"{}","name":"read"},"id":"call_2","type":"function"}]},` +
		`{"content":"A","role":"tool","tool_call_id":"call_1"},` +
		`{"content":"No result provided","role":"tool","tool_call_id":"call_2"},` +
		`{"content":"<system-reminder>\nLater <\\/system-reminder> note.\n</system-reminder>","role":"user"},` +
		`{"content":"next","role":"user"}],` +
		`"model":"gpt-x","reasoning_effort":"high","store":false,"stream":true,"stream_options":{"include_usage":true},` +
		`"tools":[{"function":{"description":"Read.","name":"read","parameters":{"type":"object"}},"type":"function"}]}`
	var normalized map[string]any
	if err := json.Unmarshal([]byte(want), &normalized); err != nil {
		t.Fatal(err)
	}
	if got := bodyJSON(t, seen.body); got != bodyJSON(t, normalized) {
		t.Fatalf("body\n got %s\nwant %s", got, bodyJSON(t, normalized))
	}
	// pi-ai sends prompt_cache_key to api.openai.com, or when a route enables it.
	server2, seen2 := serve(t, 200, chatText("ok"), nil)
	enabled := newTestClient(t, OpenAIChat, server2.URL, Config{Compat: &Compat{PromptCacheKeyMode: "enabled"}})
	if _, err := collect(t, enabled, Request{Model: "m", SessionID: "s", Messages: []Message{user("q")}}); err != nil || seen2.body["prompt_cache_key"] != "s" {
		t.Fatalf("prompt_cache_key %v %v", seen2.body["prompt_cache_key"], err)
	}
}

func TestChatDeepSeekCompatAndReasoningReplay(t *testing.T) {
	server, seen := serve(t, 200, chatText("ok"), nil)
	c := newTestClient(t, OpenAIChat, server.URL, Config{Provider: "ds", BaseURL: server.URL, Models: []ModelSpec{{ID: "deepseek-chat", Reasoning: boolPtr(true)}},
		Compat: &Compat{ThinkingFormat: "deepseek", MaxTokensField: "max_tokens", SupportsStore: boolPtr(false), RequiresReasoningContentOnAssistantMessages: boolPtr(true)}})
	replay := piReplay(piAPIChat, "ds", "deepseek-chat", "", "", "stop",
		[]piBlock{{kind: "thinking", thinkingSignature: "reasoning_content"}, {kind: "text"}})
	foreign := Message{Role: RoleAssistant, Content: []Block{{Type: BlockReasoning, Text: "hidden"}, Text("old")}, Source: modelSource("other", "m", nil)}
	same := Message{Role: RoleAssistant, Content: []Block{{Type: BlockReasoning, Text: "I think"}, Text("answer")}, Source: modelSource("ds", "deepseek-chat", replay)}
	_, err := collect(t, c, Request{Model: "deepseek-chat", MaxTokens: 50, Messages: []Message{user("a"), foreign, user("b"), same, user("c")}})
	if err != nil {
		t.Fatal(err)
	}
	messages := seen.body["messages"].([]any)
	if got := bodyJSON(t, messages[1].(map[string]any)); got != `{"content":"old","reasoning_content":"","role":"assistant"}` {
		t.Fatalf("foreign assistant %s", got)
	}
	if got := bodyJSON(t, messages[3].(map[string]any)); got != `{"content":"answer","reasoning_content":"I think","role":"assistant"}` {
		t.Fatalf("replayed assistant %s", got)
	}
	if seen.body["max_tokens"] != 50.0 || seen.body["store"] != nil || fmt.Sprint(seen.body["thinking"]) != "map[type:disabled]" || seen.body["reasoning_effort"] != nil {
		t.Fatalf("body %v", seen.body)
	}
}

func TestChatDetectsKnownGateways(t *testing.T) {
	deepseek := detectChatCompat("", "https://api.deepseek.com/v1")
	if deepseek.thinkingFormat != "deepseek" || deepseek.maxTokensField != "max_tokens" || deepseek.store || !deepseek.reasoningContentOnAssistant {
		t.Fatalf("deepseek %+v", deepseek)
	}
	openai := detectChatCompat("", "https://api.openai.com/v1")
	if !openai.developerRole || !openai.store || openai.maxTokensField != "max_completion_tokens" || !openai.openAIHost {
		t.Fatalf("openai %+v", openai)
	}
	if zai := detectChatCompat("zai", "https://x"); zai.thinkingFormat != "zai" || zai.reasoningEffort {
		t.Fatalf("zai %+v", zai)
	}
}

func TestChatStreamsReasoningAndToolCalls(t *testing.T) {
	body := dataSSE(
		`{"id":"c9","model":"gpt-x-2026","choices":[{"index":0,"delta":{"reasoning_content":"Let me "}}]}`,
		`{"id":"c9","choices":[{"index":0,"delta":{"reasoning_content":"look."}}]}`,
		`{"id":"c9","choices":[{"index":0,"delta":{"content":"Reading."}}]}`,
		`{"id":"c9","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read","arguments":""}}]}}]}`,
		`{"id":"c9","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\": "}}]}}]}`,
		`{"id":"c9","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}]}`,
		`{"id":"c9","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"c9","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":60},"completion_tokens_details":{"reasoning_tokens":7}}}`,
		"[DONE]")
	server, _ := serve(t, 200, body, nil)
	c := newTestClient(t, OpenAIChat, server.URL, Config{Provider: "p"})
	chunks, err := collect(t, c, Request{Model: "gpt-x", Messages: []Message{user("q")}})
	if err != nil {
		t.Fatal(err)
	}
	var ends []string
	var usage *Usage
	var finish Chunk
	for _, chunk := range chunks {
		switch chunk.Type {
		case ChunkBlockEnd:
			ends = append(ends, fmt.Sprintf("%d:%s:%s%s%s", chunk.Index, chunk.Block.Type, chunk.Block.Text, chunk.Block.ID, chunk.Block.Arguments))
		case ChunkUsage:
			usage = chunk.Usage
		case ChunkFinish:
			finish = chunk
		}
	}
	if strings.Join(ends, "|") != `0:reasoning:Let me look.|1:text:Reading.|2:tool-call:call_a{"path":"x"}` {
		t.Fatalf("blocks %v", ends)
	}
	if usage.InputTokens != 40 || *usage.CacheReadTokens != 60 || *usage.TotalTokens != 120 || *usage.ReasoningTokens != 7 {
		t.Fatalf("usage %+v", usage)
	}
	if finish.Finish.Kind != FinishToolCalls {
		t.Fatalf("finish %+v", finish.Finish)
	}
	want := `{"response":{"kind":"pi-ai","version":2,"api":"openai-completions","provider":"p","model":"gpt-x","responseModel":"gpt-x-2026","responseId":"c9","stopReason":"toolUse"},"blocks":[{"type":"reasoning","thinkingSignature":"reasoning_content"},{"type":"text"},{"type":"tool-call"}]}`
	if string(finish.ReplayState) != want {
		t.Fatalf("replay %s", finish.ReplayState)
	}
}

func TestChatStreamFailures(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		code string
	}{
		"no finish reason":   {dataSSE(`{"choices":[{"index":0,"delta":{"content":"x"}}]}`, "[DONE]"), CodeTransport},
		"content filter":     {dataSSE(`{"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":"content_filter"}]}`, "[DONE]"), CodePiAI},
		"empty stop":         {dataSSE(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]"), CodeEmptyResponse},
		"in-band rate limit": {dataSSE(`{"error":{"message":"Rate limit reached","type":"requests"}}`), CodeRateLimit},
		"bad tool json":      {dataSSE(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"read","arguments":"{\"pa"}}]},"finish_reason":"tool_calls"}]}`, "[DONE]"), CodeMalformedResponse},
		"invalid json":       {dataSSE(`{nope`), CodeMalformedResponse},
	} {
		server, _ := serve(t, 200, test.body, nil)
		c := newTestClient(t, OpenAIChat, server.URL, Config{})
		_, err := collect(t, c, Request{Model: "m", Messages: []Message{user("q")}})
		var failure *Failure
		if !errors.As(err, &failure) || failure.Code != test.code {
			t.Fatalf("%s: %v, want %s", name, err, test.code)
		}
	}
	// Truncated tool JSON at the output cap keeps the stream; the loop prunes it.
	server, _ := serve(t, 200, dataSSE(`{"choices":[{"index":0,"delta":{"content":"x","tool_calls":[{"index":0,"id":"c","function":{"name":"read","arguments":"{\"pa"}}]},"finish_reason":"length"}]}`, "[DONE]"), nil)
	chunks, err := collect(t, newTestClient(t, OpenAIChat, server.URL, Config{}), Request{Model: "m", Messages: []Message{user("q")}})
	if err != nil || chunks[len(chunks)-1].Finish.Kind != FinishMaxTokens {
		t.Fatalf("length: %v", err)
	}
}

func TestOpenAIHTTPFailures(t *testing.T) {
	for _, test := range []struct {
		status int
		body   string
		code   string
	}{
		{401, `{"error":{"message":"Incorrect API key","type":"invalid_request_error"}}`, CodeAuth},
		{429, `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota"}}`, CodeQuota},
		{429, `{"error":{"message":"slow down"}}`, CodeRateLimit},
		{400, `{"error":{"message":"This model's maximum context length is 8192 tokens"}}`, CodeContextWindowExceeded},
		{400, `{"error":{"message":"bad"}}`, CodeInvalidRequest},
		{413, `payload`, CodeInvalidRequest},
		{502, `<html>bad gateway</html>`, CodeServer},
		{404, `{"error":{"message":"model not found"}}`, CodePiAI},
	} {
		server, _ := serve(t, test.status, test.body, nil)
		for _, protocol := range []Protocol{OpenAIChat, OpenAIResponses} {
			_, err := collect(t, newTestClient(t, protocol, server.URL, Config{}), Request{Model: "m", Messages: []Message{user("q")}})
			var failure *Failure
			if !errors.As(err, &failure) || failure.Code != test.code || failure.Status != test.status {
				t.Fatalf("%s %d %s: %v, want %s", protocol, test.status, test.body, err, test.code)
			}
		}
	}
	_, err := collect(t, newTestClient(t, OpenAIChat, "http://127.0.0.1:1", Config{}), Request{Model: "m", Stop: []string{"x"}, Messages: []Message{user("q")}})
	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != CodeUnsupportedOption {
		t.Fatalf("stop sequences: %v", err)
	}
}

func responsesSSE(events ...string) string {
	var out strings.Builder
	for _, event := range events {
		var head struct{ Type string }
		_ = json.Unmarshal([]byte(event), &head)
		fmt.Fprintf(&out, "event: %s\ndata: %s\n\n", head.Type, event)
	}
	return out.String()
}

func TestResponsesRequestShape(t *testing.T) {
	server, seen := serve(t, 200, responsesSSE(`{"type":"response.completed","response":{"id":"r","status":"completed"}}`), nil)
	c := newTestClient(t, OpenAIResponses, server.URL+"/v1", Config{Provider: "openai", Models: []ModelSpec{{ID: "gpt-r", Reasoning: boolPtr(true),
		Efforts: []EffortLevel{{ID: "low"}, {ID: "max", Wire: "xhigh"}}}}})
	reasoningItem := `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"sum"}],"encrypted_content":"enc"}`
	replay := piReplay(piAPIResponses, "openai", "gpt-r", "", "resp_0", "toolUse", []piBlock{
		{kind: "thinking", thinkingSignature: reasoningItem}, {kind: "text", textSignature: `{"v":1,"id":"msg_9","phase":"commentary"}`}, {kind: "toolCall"}})
	assistant := Message{Role: RoleAssistant, Source: modelSource("openai", "gpt-r", replay),
		Content: []Block{{Type: BlockReasoning, Text: "sum"}, Text("working"), ToolCall("call_7|fc_7", "read", `{"a":1}`)}}
	req := Request{Model: "gpt-r", ReasoningEffort: "max", MaxTokens: 8, System: "Sys.",
		Tools:    []ToolSchema{{Name: "read", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Messages: []Message{user("q"), assistant, {Role: RoleTool, ToolCallID: "call_7|fc_7", Content: []Block{Text("out")}}}}
	chunks, err := collect(t, c, req)
	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != CodeEmptyResponse {
		t.Fatalf("an empty completed response: %v %v", chunks, err)
	}
	want := `{"include":["reasoning.encrypted_content"],"input":[` +
		`{"content":"Sys.","role":"developer"},` +
		`{"content":[{"text":"q","type":"input_text"}],"role":"user"},` +
		reasoningItem + `,` +
		`{"content":[{"annotations":[],"text":"working","type":"output_text"}],"id":"msg_9","phase":"commentary","role":"assistant","status":"completed","type":"message"},` +
		`{"arguments":"{\"a\":1}","call_id":"call_7","id":"fc_7","name":"read","type":"function_call"},` +
		`{"call_id":"call_7","output":"out","type":"function_call_output"}],` +
		`"max_output_tokens":16,"model":"gpt-r","reasoning":{"effort":"xhigh","summary":"auto"},"store":false,"stream":true,` +
		`"tools":[{"description":"","name":"read","parameters":{"type":"object"},"type":"function"}]}`
	var sorted map[string]any
	_ = json.Unmarshal([]byte(want), &sorted)
	if got := bodyJSON(t, seen.body); got != bodyJSON(t, sorted) {
		t.Fatalf("body\n got %s\nwant %s", got, bodyJSON(t, sorted))
	}
}

func TestResponsesStream(t *testing.T) {
	body := responsesSSE(
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"Plan"}`,
		`{"type":"response.reasoning_summary_part.done","output_index":0}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"Plan"}]}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","output_index":1,"delta":"Hel"}`,
		`{"type":"response.output_text.delta","output_index":1,"delta":"lo"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_1","phase":"final_answer","content":[{"type":"output_text","text":"Hello"}]}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"ENC"}],"usage":{"input_tokens":50,"output_tokens":9,"total_tokens":59,"input_tokens_details":{"cached_tokens":20},"output_tokens_details":{"reasoning_tokens":4}}}}`)
	server, _ := serve(t, 200, body, nil)
	chunks, err := collect(t, newTestClient(t, OpenAIResponses, server.URL, Config{Provider: "openai"}), Request{Model: "gpt-r", Messages: []Message{user("q")}})
	if err != nil {
		t.Fatal(err)
	}
	var text, reasoning string
	var usage *Usage
	var finish Chunk
	for _, chunk := range chunks {
		switch chunk.Type {
		case ChunkTextDelta:
			text += chunk.Text
		case ChunkReasoningDelta:
			reasoning += chunk.Text
		case ChunkUsage:
			usage = chunk.Usage
		case ChunkFinish:
			finish = chunk
		}
	}
	if text != "Hello" || reasoning != "Plan\n\n" || usage.InputTokens != 30 || *usage.CacheReadTokens != 20 || *usage.TotalTokens != 59 || finish.Finish.Kind != FinishStop {
		t.Fatalf("text %q reasoning %q usage %+v finish %+v", text, reasoning, usage, finish.Finish)
	}
	var state piReplayState
	_ = json.Unmarshal(finish.ReplayState, &state)
	if state.Response.ResponseID != "resp_1" || !strings.Contains(state.Blocks[0].ThinkingSignature, `"encrypted_content":"ENC"`) ||
		state.Blocks[1].TextSignature != `{"v":1,"id":"msg_1","phase":"final_answer"}` {
		t.Fatalf("replay %s", finish.ReplayState)
	}
}

func TestResponsesStreamFailures(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		code string
		kind FinishKind
	}{
		"no terminal event": {responsesSSE(`{"type":"response.created","response":{"id":"r"}}`), CodeTransport, ""},
		"failed":            {responsesSSE(`{"type":"response.failed","response":{"error":{"code":"server_error","message":"boom"}}}`), CodePiAI, ""},
		"rate limited":      {responsesSSE(`{"type":"error","code":"rate_limit_exceeded","message":"Rate limit reached"}`), CodeRateLimit, ""},
		"incomplete filter": {responsesSSE(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"m"}}`, `{"type":"response.output_text.delta","output_index":0,"delta":"x"}`, `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}}`), CodePiAI, ""},
		"output cap":        {responsesSSE(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"m"}}`, `{"type":"response.output_text.delta","output_index":0,"delta":"x"}`, `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`), "", FinishMaxTokens},
	} {
		server, _ := serve(t, 200, test.body, nil)
		chunks, err := collect(t, newTestClient(t, OpenAIResponses, server.URL, Config{}), Request{Model: "m", Messages: []Message{user("q")}})
		if test.code == "" {
			if err != nil || chunks[len(chunks)-1].Finish.Kind != test.kind {
				t.Fatalf("%s: %v", name, err)
			}
			continue
		}
		var failure *Failure
		if !errors.As(err, &failure) || failure.Code != test.code {
			t.Fatalf("%s: %v, want %s", name, err, test.code)
		}
	}
}

func TestPiAIShortHashMatchesJS(t *testing.T) {
	// Values from pi-ai 1.6.0 utils/hash.js shortHash in Node.
	for input, want := range map[string]string{"": "k4n83c7h0j2b", "call_1|fc_1": "krjojfuocgbu", "ünï🙂": "10j09q36fulbj"} {
		if got := shortHash(input); got != want {
			t.Fatalf("shortHash(%q) = %s, want %s", input, got, want)
		}
	}
}
