package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// sse renders Messages events as a text/event-stream body.
func sse(events ...string) string {
	var out strings.Builder
	for _, event := range events {
		var head struct{ Type string }
		_ = json.Unmarshal([]byte(event), &head)
		fmt.Fprintf(&out, "event: %s\ndata: %s\n\n", head.Type, event)
	}
	return out.String()
}

const (
	start    = `{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":12,"output_tokens":0}}}`
	stopTurn = `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}`
	stopTool = `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":5}}`
	stopMax  = `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":5}}`
	end      = `{"type":"message_stop"}`
)

func textBlock(index int, text string) []string {
	return []string{
		fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, index),
		fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":%q}}`, index, text),
		fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, index),
	}
}

type captured struct {
	path   string
	header http.Header
	body   map[string]any
}

// serve answers every request with body (or status+body when status is not 200)
// and records what the client sent.
func serve(t *testing.T, status int, body string, header http.Header) (*httptest.Server, *captured) {
	t.Helper()
	seen := &captured{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.path = r.URL.Path
		seen.header = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &seen.body)
		for name, values := range header {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server, seen
}

func client(t *testing.T, baseURL string, config Config) Client {
	t.Helper()
	config.BaseURL = baseURL
	c, err := New(AnthropicMessages, config)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// collect drains a stream; err is the terminal error other than io.EOF.
func collect(t *testing.T, c Client, req Request) (chunks []Chunk, err error) {
	t.Helper()
	stream, err := c.Stream(context.Background(), req)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return chunks, nil
		}
		if err != nil {
			return chunks, err
		}
		chunks = append(chunks, chunk)
	}
}

func types(chunks []Chunk) []ChunkType {
	out := make([]ChunkType, len(chunks))
	for i, chunk := range chunks {
		out[i] = chunk.Type
	}
	return out
}

func TestMessagesStreamsText(t *testing.T) {
	body := sse(append(append([]string{start, `{"type":"ping"}`}, textBlock(0, "Hello")...), stopTurn, end)...)
	server, seen := serve(t, http.StatusOK, body, nil)
	c := client(t, server.URL, Config{APIKey: "fixture-key", UserAgent: "godbot/test"})
	chunks, err := collect(t, c, Request{Model: "deepseek-flash", SessionID: "part-1", System: "Be brief.",
		Messages: []Message{{Role: RoleUser, Content: []Block{Text("hi")}}}})
	if err != nil {
		t.Fatal(err)
	}
	want := []ChunkType{ChunkBlockStart, ChunkTextDelta, ChunkBlockEnd, ChunkUsage, ChunkFinish}
	if got := types(chunks); !reflect.DeepEqual(got, want) {
		t.Fatalf("chunks %v, want %v", got, want)
	}
	if chunks[2].Block.Text != "Hello" || chunks[4].Finish.Kind != FinishStop {
		t.Fatalf("settled block %+v finish %+v", chunks[2].Block, chunks[4].Finish)
	}
	usage := chunks[3].Usage
	if usage.InputTokens != 12 || usage.OutputTokens != 5 || usage.TotalTokens == nil || *usage.TotalTokens != 17 {
		t.Fatalf("usage %+v", usage)
	}
	if got := string(chunks[4].ReplayState); got != `{"response":{"kind":"anthropic-messages","version":1,"model":"deepseek-flash"},"blocks":[{"type":"text"}]}` {
		t.Fatalf("replay state %s", got)
	}
	if seen.path != "/v1/messages" {
		t.Fatalf("path %s", seen.path)
	}
	for name, want := range map[string]string{"anthropic-version": "2023-06-01", "accept": "text/event-stream",
		"content-type": "application/json", "x-api-key": "fixture-key", SessionHeader: "part-1", "user-agent": "godbot/test"} {
		if got := seen.header.Get(name); got != want {
			t.Errorf("header %s = %q, want %q", name, got, want)
		}
	}
	if seen.header.Get(LegacySessionHeader) != "" || seen.header.Get("authorization") != "" {
		t.Errorf("unexpected headers %v", seen.header)
	}
	if seen.body["stream"] != true || seen.body["max_tokens"] != float64(DefaultMaxTokens) || seen.body["model"] != "deepseek-flash" {
		t.Errorf("body %v", seen.body)
	}
	if system, _ := json.Marshal(seen.body["system"]); string(system) != `[{"text":"Be brief.","type":"text"}]` {
		t.Errorf("system %s", system)
	}
}

func TestMessagesStreamsToolUse(t *testing.T) {
	body := sse(start,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call-1","name":"read","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"a.txt\"}"}}`,
		`{"type":"content_block_stop","index":0}`, stopTool, end)
	server, _ := serve(t, http.StatusOK, body, nil)
	chunks, err := collect(t, client(t, server.URL, Config{}), Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: []Block{Text("go")}}}})
	if err != nil {
		t.Fatal(err)
	}
	want := []ChunkType{ChunkBlockStart, ChunkToolCallDelta, ChunkToolCallDelta, ChunkToolCallDelta, ChunkBlockEnd, ChunkUsage, ChunkFinish}
	if got := types(chunks); !reflect.DeepEqual(got, want) {
		t.Fatalf("chunks %v, want %v", got, want)
	}
	if first := chunks[1]; first.Name != "read" || first.ID != "call-1" || first.ArgumentsDelta != "" {
		t.Fatalf("first tool delta %+v", first)
	}
	if block := chunks[4].Block; block.Type != BlockToolCall || block.Arguments != `{"path":"a.txt"}` {
		t.Fatalf("tool block %+v", block)
	}
	if chunks[6].Finish.Kind != FinishToolCalls {
		t.Fatalf("finish %+v", chunks[6].Finish)
	}
}

func TestMessagesKeepsThinkingSignatures(t *testing.T) {
	body := sse(start,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Plan."}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"1"}}`,
		`{"type":"content_block_stop","index":0}`)
	body += sse(append(textBlock(1, "Done"), stopTurn, end)...)
	server, _ := serve(t, http.StatusOK, body, nil)
	chunks, err := collect(t, client(t, server.URL, Config{}), Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: []Block{Text("go")}}}})
	if err != nil {
		t.Fatal(err)
	}
	finish := chunks[len(chunks)-1]
	if got := string(finish.ReplayState); got != `{"response":{"kind":"anthropic-messages","version":1,"model":"m"},"blocks":[{"type":"reasoning","signature":"sig-1"},{"type":"text"}]}` {
		t.Fatalf("replay state %s", got)
	}
}

func TestMessagesEncodesHistory(t *testing.T) {
	server, seen := serve(t, http.StatusOK, sse(append(append([]string{start}, textBlock(0, "ok")...), stopTurn, end)...), nil)
	replay := func(model string) json.RawMessage {
		return json.RawMessage(`{"kind":"model","provider":"p","model":"` + model + `","replayState":{"response":{"kind":"anthropic-messages","version":1,"model":"` + model + `"},"blocks":[{"type":"reasoning","signature":"s"},{"type":"tool-call"}]}}`)
	}
	history := func(model string) []Message {
		return []Message{
			{Role: RoleSystem, Content: []Block{Text("System prompt.")}},
			{Role: RoleUser, Content: []Block{Text("Read it.")}},
			{Role: RoleAssistant, Source: replay(model), Content: []Block{{Type: BlockReasoning, Text: "Reading."}, ToolCall("c1", "read", `{"path":"a"}`)}},
			{Role: RoleTool, ToolCallID: "c1", IsError: true, Content: []Block{Text("missing")}},
			{Role: RoleUser, Content: []Block{Text("Try again.")}},
		}
	}
	tools := []ToolSchema{{Name: "read", Description: "Read a file.", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}}
	for _, test := range []struct {
		name, model, want string
	}{
		{"same model keeps signed thinking", "m", `[{"content":[{"text":"Read it.","type":"text"}],"role":"user"},{"content":[{"signature":"s","thinking":"Reading.","type":"thinking"},{"id":"c1","input":{"path":"a"},"name":"read","type":"tool_use"}],"role":"assistant"},{"content":[{"content":[{"text":"missing","type":"text"}],"is_error":true,"tool_use_id":"c1","type":"tool_result"},{"text":"Try again.","type":"text"}],"role":"user"}]`},
		{"other model drops unverifiable thinking", "other", `[{"content":[{"text":"Read it.","type":"text"}],"role":"user"},{"content":[{"id":"c1","input":{"path":"a"},"name":"read","type":"tool_use"}],"role":"assistant"},{"content":[{"content":[{"text":"missing","type":"text"}],"is_error":true,"tool_use_id":"c1","type":"tool_result"},{"text":"Try again.","type":"text"}],"role":"user"}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			messages := history("m")
			if _, err := collect(t, client(t, server.URL, Config{}), Request{Model: test.model, Messages: messages, Tools: tools}); err != nil {
				t.Fatal(err)
			}
			got, _ := json.Marshal(seen.body["messages"])
			if string(got) != test.want {
				t.Fatalf("messages\n got %s\nwant %s", got, test.want)
			}
			if wire, _ := json.Marshal(seen.body["tools"]); string(wire) != `[{"description":"Read a file.","input_schema":{"properties":{"path":{"type":"string"}},"type":"object"},"name":"read"}]` {
				t.Fatalf("tools %s", wire)
			}
		})
	}
}

func TestMessagesRejectsContentRequestAssemblyOwns(t *testing.T) {
	c := client(t, "http://127.0.0.1:9", Config{})
	for name, req := range map[string]Request{
		"file block":         {Model: "m", Messages: []Message{{Role: RoleUser, Content: []Block{{Type: BlockFile}}}}},
		"offloaded image":    {Model: "m", Messages: []Message{{Role: RoleUser, Content: []Block{{Type: BlockImage, Offloaded: true}}}}},
		"image, no resolver": {Model: "m", Messages: []Message{{Role: RoleUser, Content: []Block{{Type: BlockImage}}}}},
		"reasoning effort":   {Model: "m", ReasoningEffort: "high"},
		"bad tool arguments": {Model: "m", Messages: []Message{{Role: RoleAssistant, Content: []Block{ToolCall("c", "x", "[1]")}}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.Stream(context.Background(), req)
			var failure *Failure
			if !errors.As(err, &failure) || !strings.Contains("UNSUPPORTED_CONTENT UNSUPPORTED_OPTION INVALID_REQUEST", failure.Code) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestMessagesImageInput(t *testing.T) {
	server, seen := serve(t, http.StatusOK, sse(append(append([]string{start}, textBlock(0, "a cat")...), stopTurn, end)...), nil)
	req := Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: []Block{{Type: BlockImage, Attachment: json.RawMessage(`{"attachmentId":"a1"}`)}, Text("What is it?")}}},
		ResolveImage: func(_ context.Context, ref json.RawMessage) (Image, error) {
			if string(ref) != `{"attachmentId":"a1"}` {
				return Image{}, errors.New("unknown attachment")
			}
			return Image{MediaType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}, nil
		}}
	if _, err := collect(t, client(t, server.URL, Config{}), req); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(seen.body["messages"])
	if want := `[{"content":[{"source":{"data":"iVBORw==","media_type":"image/png","type":"base64"},"type":"image"},{"text":"What is it?","type":"text"}],"role":"user"}]`; string(got) != want {
		t.Fatalf("messages %s", got)
	}
}

func TestMessagesHTTPFailures(t *testing.T) {
	envelope := func(errType, message string) string {
		return fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q}}`, errType, message)
	}
	for _, test := range []struct {
		name       string
		status     int
		body       string
		header     http.Header
		code       string
		retryAfter time.Duration
		requestID  string
	}{
		{"401", 401, envelope("authentication_error", "invalid x-api-key"), nil, CodeAuth, 0, ""},
		{"403", 403, envelope("permission_error", "denied"), nil, CodeAuth, 0, ""},
		{"402 balance", 402, envelope("invalid_request_error", "Insufficient Balance"), nil, CodeQuota, 0, ""},
		{"quota text at 400", 400, envelope("invalid_request_error", "insufficient_quota for this key"), nil, CodeQuota, 0, ""},
		{"429 retry-after", 429, envelope("rate_limit_error", "slow down"), http.Header{"Retry-After": {"2"}, "Request-Id": {"req-9"}}, CodeRateLimit, 2 * time.Second, "req-9"},
		{"context window", 400, envelope("invalid_request_error", "prompt is too long for the model context window"), nil, CodeContextWindowExceeded, 0, ""},
		{"400", 400, envelope("invalid_request_error", "bad field"), nil, CodeInvalidRequest, 0, ""},
		{"413", 413, `request too large`, nil, CodeInvalidRequest, 0, ""},
		{"500", 500, envelope("api_error", "boom"), http.Header{"X-Request-Id": {"x-7"}}, CodeServer, 0, "x-7"},
		{"529 overloaded", 529, envelope("overloaded_error", "busy"), nil, CodeServer, 0, ""},
		{"502 not JSON", 502, `<html>bad gateway</html>`, nil, CodeServer, 0, ""},
		{"404", 404, `not found`, nil, "HTTP_404", 0, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, _ := serve(t, test.status, test.body, test.header)
			_, err := collect(t, client(t, server.URL, Config{}), Request{Model: "m"})
			var failure *Failure
			if !errors.As(err, &failure) {
				t.Fatalf("err %v", err)
			}
			if failure.Code != test.code || failure.Status != test.status || failure.RetryAfter != test.retryAfter || failure.RequestID != test.requestID {
				t.Fatalf("failure %+v", failure)
			}
		})
	}
}

func TestMessagesStreamFailures(t *testing.T) {
	text := textBlock(0, "partial")
	for _, test := range []struct {
		name   string
		events []string
		raw    string
		code   string
		before []ChunkType
	}{
		{name: "in-band overloaded", events: []string{start, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`}, code: CodeServer},
		{name: "in-band rate limit", events: []string{start, `{"type":"error","error":{"type":"rate_limit_error","message":"slow"}}`}, code: CodeRateLimit},
		{name: "event before message_start", events: text, code: CodeMalformedResponse},
		{name: "duplicate message_start", events: []string{start, start}, code: CodeMalformedResponse},
		{name: "closed before message_stop", events: append([]string{start}, text...), code: CodeStreamClosed, before: []ChunkType{ChunkBlockStart, ChunkTextDelta, ChunkBlockEnd}},
		{name: "no stop reason", events: append(append([]string{start}, text...), end), code: CodeMalformedResponse, before: []ChunkType{ChunkBlockStart, ChunkTextDelta, ChunkBlockEnd}},
		{name: "open block at stop", events: []string{start, text[0], stopTurn, end}, code: CodeMalformedResponse, before: []ChunkType{ChunkBlockStart}},
		{name: "empty response", events: []string{start, stopTurn, end}, code: CodeEmptyResponse},
		{name: "refusal reports usage first", events: append(append([]string{start}, text...), `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"explanation":"policy"}}}`, end), code: CodeContentRefused, before: []ChunkType{ChunkBlockStart, ChunkTextDelta, ChunkBlockEnd, ChunkUsage}},
		{name: "invalid tool JSON", events: []string{start, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"c","name":"n","input":{}}}`, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`, `{"type":"content_block_stop","index":0}`, stopTool, end}, code: CodeMalformedResponse, before: []ChunkType{ChunkBlockStart, ChunkToolCallDelta, ChunkToolCallDelta, ChunkBlockEnd}},
		{name: "unsupported block", events: []string{start, `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"s"}}`}, code: CodeUnsupportedContent},
		{name: "unsupported stop reason", events: []string{start, `{"type":"message_delta","delta":{"stop_reason":"pause_turn"}}`}, code: CodeMalformedResponse},
		{name: "event name mismatch", raw: "event: message_stop\ndata: " + start + "\n\n", code: CodeMalformedResponse},
		{name: "invalid JSON", raw: "event: message_start\ndata: {nope\n\n", code: CodeMalformedResponse},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := test.raw
			if body == "" {
				body = sse(test.events...)
			}
			server, _ := serve(t, http.StatusOK, body, nil)
			chunks, err := collect(t, client(t, server.URL, Config{}), Request{Model: "m"})
			var failure *Failure
			if !errors.As(err, &failure) || failure.Code != test.code {
				t.Fatalf("err %v, want %s", err, test.code)
			}
			if got := types(chunks); !reflect.DeepEqual(got, test.before) && (len(got) != 0 || len(test.before) != 0) {
				t.Fatalf("chunks before the failure %v, want %v", got, test.before)
			}
		})
	}
}

func TestMessagesKeepsTruncatedToolJSONAtMaxTokens(t *testing.T) {
	body := sse(start, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"c","name":"n","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
		`{"type":"content_block_stop","index":0}`, stopMax, end)
	server, _ := serve(t, http.StatusOK, body, nil)
	chunks, err := collect(t, client(t, server.URL, Config{}), Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if last := chunks[len(chunks)-1]; last.Finish.Kind != FinishMaxTokens || chunks[len(chunks)-3].Block.Arguments != `{"a":` {
		t.Fatalf("chunks %+v", chunks)
	}
}

func TestMessagesAbortsWithTheContext(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, sse(start))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := client(t, server.URL, Config{}).Stream(ctx, Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	errs := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		errs <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-errs:
		var failure *Failure
		if !errors.As(err, &failure) || failure.Code != CodeAborted {
			t.Fatalf("err %v, want ABORTED", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Recv did not return after the context was canceled")
	}
}

func TestMessagesRefusesRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the redirect was followed with key %q", r.Header.Get("x-api-key"))
	}))
	defer target.Close()
	server := httptest.NewServer(http.RedirectHandler(target.URL+"/v1/messages", http.StatusTemporaryRedirect))
	defer server.Close()
	_, err := collect(t, client(t, server.URL, Config{APIKey: "secret"}), Request{Model: "m"})
	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != CodeTransport {
		t.Fatalf("err %v", err)
	}
}

func TestMessagesAuthSchemesAndHeaders(t *testing.T) {
	server, seen := serve(t, http.StatusOK, sse(append(append([]string{start}, textBlock(0, "ok")...), stopTurn, end)...), nil)
	c := client(t, server.URL+"/v1/", Config{APIKey: "k", AuthScheme: AuthBearer, OmitSessionHeader: true, Headers: map[string]string{"x-gateway": "on"}})
	if _, err := collect(t, c, Request{Model: "m", SessionID: "s"}); err != nil {
		t.Fatal(err)
	}
	if seen.path != "/v1/messages" || seen.header.Get("authorization") != "Bearer k" || seen.header.Get("x-api-key") != "" ||
		seen.header.Get(SessionHeader) != "" || seen.header.Get("x-gateway") != "on" {
		t.Fatalf("path %s headers %v", seen.path, seen.header)
	}
}

func TestMessagesRoot(t *testing.T) {
	for base, want := range map[string]string{
		"https://api.anthropic.com":          "https://api.anthropic.com/v1",
		"https://api.anthropic.com/":         "https://api.anthropic.com/v1",
		"http://127.0.0.1:4000/v1":           "http://127.0.0.1:4000/v1",
		"https://api.deepseek.com/anthropic": "https://api.deepseek.com/anthropic/v1",
	} {
		if got, err := messagesRoot(base); err != nil || got != want {
			t.Errorf("messagesRoot(%q) = %q, %v; want %q", base, got, err, want)
		}
	}
	for _, bad := range []string{"", "api.anthropic.com", "ftp://x/"} {
		if _, err := New(AnthropicMessages, Config{BaseURL: bad}); err == nil {
			t.Errorf("New accepted base URL %q", bad)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"": 0, "3": 3 * time.Second, "1.5": 1500 * time.Millisecond, "-1": 0, "soon": 0,
		now.Add(10 * time.Second).Format(http.TimeFormat): 10 * time.Second,
		now.Add(-time.Minute).Format(http.TimeFormat):     0,
	} {
		if got := retryAfter(value, now); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", value, got, want)
		}
	}
}
