package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestClient(t *testing.T, protocol Protocol, baseURL string, config Config) Client {
	t.Helper()
	config.BaseURL = baseURL
	c, err := New(protocol, config)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func textReply(text string) string {
	return sse(append(append([]string{start}, textBlock(0, text)...), stopTurn, end)...)
}

func user(text string) Message { return Message{Role: RoleUser, Content: []Block{Text(text)}} }

func modelSource(provider, model string, replay json.RawMessage) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"kind": "model", "provider": provider, "model": model, "replayState": replay})
	return raw
}

func bodyJSON(t *testing.T, body map[string]any) string {
	t.Helper()
	raw, _ := json.Marshal(body)
	return string(raw)
}

func TestDeepSeekRequestShape(t *testing.T) {
	server, seen := serve(t, 200, textReply("ok"), nil)
	c := newTestClient(t, DeepSeek, server.URL, Config{APIKey: "k", UserID: "user-1"})
	signature := "sig-1"
	replay := json.RawMessage(`{"response":{"kind":"deepseek-messages","version":1,"model":"deepseek-flash"},"blocks":[{"type":"reasoning","signature":"sig-1"},{"type":"tool-call"}]}`)
	req := Request{Model: "deepseek-flash", SessionID: "s1", Purpose: PurposeCompaction, System: "Base prompt.",
		Tools: []ToolSchema{{Name: "read", Description: "Read.", Parameters: json.RawMessage(`{"type":"object"}`)},
			{Name: "later", Description: "Deferred.", Parameters: json.RawMessage(`{"type":"object"}`), DeferLoading: true}},
		Messages: []Message{
			{Role: RoleSystem, Content: []Block{Text("Leading system.")}},
			user("Read it"),
			{Role: RoleDeveloper, Content: []Block{Text("Now you may use later."), {Type: BlockToolAddition, ToolName: "later"}}},
			{Role: RoleAssistant, Content: []Block{{Type: BlockReasoning, Text: "thinking"}, ToolCall("t1", "read", "not json")},
				Source: modelSource("deepseek-official", "deepseek-flash", replay)},
			{Role: RoleTool, ToolCallID: "t1", Content: []Block{Text("file body")}},
			{Role: RoleSystem, Content: []Block{Text("Updated system prompt.")}},
			user("and then?"),
		}}
	if _, err := collect(t, c, req); err != nil {
		t.Fatal(err)
	}
	h := seen.header
	if seen.path != "/v1/messages" || h.Get("x-api-key") != "k" || h.Get("anthropic-version") != "2023-06-01" ||
		h.Get("anthropic-beta") != ToolChangesBeta || h.Get(DeepSeekUserIDHeader) != "user-1" || h.Get(DeepSeekCompactHeader) != "1" ||
		h.Get(SessionHeader) != "s1" || h.Get(LegacySessionHeader) != "" {
		t.Fatalf("path %s headers %v", seen.path, h)
	}
	_ = signature
	want := `{"max_tokens":256000,"messages":[` +
		`{"content":[{"text":"Read it","type":"text"}],"role":"user"},` +
		`{"content":[{"text":"Now you may use later.","type":"text"},{"tool":{"name":"later","type":"tool_reference"},"type":"tool_addition"}],"role":"system"},` +
		`{"content":[{"signature":"sig-1","thinking":"thinking","type":"thinking"},{"id":"t1","input":{},"name":"read","type":"tool_use"}],"role":"assistant"},` +
		`{"content":[{"content":[{"text":"file body","type":"text"}],"is_error":false,"tool_use_id":"t1","type":"tool_result"},{"text":"and then?","type":"text"}],"role":"user"},` +
		`{"content":[{"text":"Updated system prompt.","type":"text"}],"role":"system"}],` +
		`"model":"deepseek-flash","output_config":{"effort":"high"},"stream":true,"system":"Base prompt.\n\nLeading system.","thinking":{"type":"enabled"},` +
		`"tools":[{"description":"Read.","input_schema":{"type":"object"},"name":"read"},{"defer_loading":true,"description":"Deferred.","input_schema":{"type":"object"},"name":"later"}]}`
	if got := bodyJSON(t, seen.body); got != want {
		t.Fatalf("body\n got %s\nwant %s", got, want)
	}
}

func TestDeepSeekSystemPromptOnALeadingOnlyModel(t *testing.T) {
	server, seen := serve(t, 200, textReply("ok"), nil)
	c := newTestClient(t, DeepSeek, server.URL, Config{OmitSessionHeader: true})
	_, err := collect(t, c, Request{Model: "deepseek-v4-pro", SessionID: "s", Messages: []Message{user("a"),
		{Role: RoleSystem, Content: []Block{Text("Replaced prompt.")}}, user("b")}})
	if err != nil {
		t.Fatal(err)
	}
	if seen.body["system"] != "Replaced prompt." || len(seen.body["messages"].([]any)) != 1 || seen.header.Get(SessionHeader) != "" ||
		seen.header.Get("anthropic-beta") != "" || seen.header.Get(DeepSeekCompactHeader) != "" || seen.header.Get(DeepSeekUserIDHeader) != "" {
		t.Fatalf("body %v headers %v", seen.body, seen.header)
	}
}

func TestDeepSeekDropsForeignSignatures(t *testing.T) {
	server, seen := serve(t, 200, textReply("ok"), nil)
	c := newTestClient(t, DeepSeek, server.URL, Config{})
	replay := json.RawMessage(`{"response":{"kind":"deepseek-messages","version":1,"model":"deepseek-flash"},"blocks":[{"type":"reasoning","signature":"s"},{"type":"text"}]}`)
	assistant := Message{Role: RoleAssistant, Content: []Block{{Type: BlockReasoning, Text: "r"}, Text("answer")}, Source: modelSource("p", "deepseek-flash", replay)}
	_, err := collect(t, c, Request{Model: "deepseek-v4-pro", Messages: []Message{user("q"), assistant, user("q2")}})
	if err != nil {
		t.Fatal(err)
	}
	// Another model's thinking is sent without its signature (serialize.ts keeps the text).
	if got := bodyJSON(t, seen.body["messages"].([]any)[1].(map[string]any)); got != `{"content":[{"thinking":"r","type":"thinking"},{"text":"answer","type":"text"}],"role":"assistant"}` {
		t.Fatalf("assistant %s", got)
	}
}

func TestDeepSeekReasoningEffort(t *testing.T) {
	for _, test := range []struct {
		config   Config
		effort   string
		thinking string
		output   any
		code     string
	}{
		{Config{}, "", "enabled", map[string]any{"effort": "high"}, ""},
		{Config{}, "max", "enabled", map[string]any{"effort": "max"}, ""},
		{Config{}, "low", "enabled", map[string]any{"effort": "low"}, ""},
		{Config{}, "off", "disabled", nil, ""},
		{Config{ReasoningEffort: "low"}, "", "enabled", map[string]any{"effort": "low"}, ""},
		{Config{Thinking: "disabled"}, "", "disabled", nil, ""},
		{Config{Thinking: "disabled"}, "high", "", nil, CodeUnsupportedReasoningEffort},
		{Config{}, "medium", "", nil, CodeUnsupportedReasoningEffort},
	} {
		server, seen := serve(t, 200, textReply("ok"), nil)
		c := newTestClient(t, DeepSeek, server.URL, test.config)
		_, err := collect(t, c, Request{Model: "deepseek-flash", ReasoningEffort: test.effort, Messages: []Message{user("q")}})
		var failure *Failure
		if test.code != "" {
			if !errors.As(err, &failure) || failure.Code != test.code {
				t.Fatalf("%+v effort %q: %v", test.config, test.effort, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		thinking := seen.body["thinking"].(map[string]any)["type"]
		if thinking != test.thinking || fmt.Sprint(seen.body["output_config"]) != fmt.Sprint(test.output) {
			t.Fatalf("%+v effort %q: thinking %v output %v", test.config, test.effort, thinking, seen.body["output_config"])
		}
	}
}

func TestDeepSeekValidatesToolPairing(t *testing.T) {
	server, _ := serve(t, 200, textReply("ok"), nil)
	c := newTestClient(t, DeepSeek, server.URL, Config{})
	for name, messages := range map[string][]Message{
		"unanswered call":               {user("q"), {Role: RoleAssistant, Content: []Block{ToolCall("a", "read", "{}")}}},
		"stray result":                  {user("q"), {Role: RoleTool, ToolCallID: "zz", Content: []Block{Text("x")}}},
		"tool change outside developer": {{Role: RoleUser, Content: []Block{{Type: BlockToolRemoval, ToolName: "x"}}}},
	} {
		_, err := collect(t, c, Request{Model: "deepseek-flash", Messages: messages})
		var failure *Failure
		if !errors.As(err, &failure) || (failure.Code != CodeInvalidRequest && failure.Code != CodeUnsupportedContent) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestDeepSeekFinishCarriesItsReplayKind(t *testing.T) {
	server, _ := serve(t, 200, textReply("hi"), nil)
	c := newTestClient(t, DeepSeek, server.URL, Config{})
	chunks, err := collect(t, c, Request{Model: "deepseek-flash", Messages: []Message{user("q")}})
	if err != nil {
		t.Fatal(err)
	}
	finish := chunks[len(chunks)-1]
	if finish.Type != ChunkFinish || !strings.Contains(string(finish.ReplayState), `"kind":"deepseek-messages"`) {
		t.Fatalf("finish %+v %s", finish, finish.ReplayState)
	}
}

func pngImage(handle string, size int) Image {
	return Image{MediaType: "image/png", Data: []byte(strings.Repeat("p", size)), Width: 4, Height: 4, Handle: handle}
}

func imageRequest(n int) Request {
	var blocks []Block
	for i := 0; i < n; i++ {
		blocks = append(blocks, Block{Type: BlockImage, Attachment: json.RawMessage(fmt.Sprintf(`{"attachmentId":"att-%d"}`, i))})
	}
	return Request{Model: "deepseek-flash", Messages: []Message{{Role: RoleUser, Content: append([]Block{Text("look")}, blocks...)}},
		ResolveImage: func(_ context.Context, raw json.RawMessage) (Image, error) {
			return pngImage("Image "+attachmentKey(raw)+"; request preview 4x4px.", 9), nil
		}}
}

func TestDeepSeekInlineImages(t *testing.T) {
	server, seen := serve(t, 200, textReply("ok"), nil)
	c := newTestClient(t, DeepSeek, server.URL, Config{})
	if _, err := collect(t, c, imageRequest(1)); err != nil {
		t.Fatal(err)
	}
	content := bodyJSON(t, seen.body["messages"].([]any)[0].(map[string]any))
	want := `{"content":[{"text":"look","type":"text"},{"text":"Image att-0; request preview 4x4px.","type":"text"},{"source":{"data":"cHBwcHBwcHBw","media_type":"image/png","type":"base64"},"type":"image"}],"role":"user"}`
	if content != want || seen.header.Get("anthropic-beta") != "" {
		t.Fatalf("content %s beta %q", content, seen.header.Get("anthropic-beta"))
	}
	// A text-only model refuses images instead of dropping them.
	req := imageRequest(1)
	req.Model = "deepseek-v4-pro"
	var failure *Failure
	if _, err := collect(t, c, req); !errors.As(err, &failure) || failure.Code != CodeUnsupportedContent {
		t.Fatalf("text-only model: %v", err)
	}
}

func TestOffloadedImagePrefix(t *testing.T) {
	for _, test := range []struct {
		lengths                     []int
		maxImages, maxBytes, cq, bq int
		want                        int
	}{
		{[]int{1, 1, 1}, 3, 100, 1, 1, 0},
		{[]int{1, 1, 1, 1, 1}, 3, 100, 1, 1, 2},
		{[]int{1, 1, 1, 1, 1}, 3, 100, 20, 1, 5},
		{[]int{40, 40, 40}, 10, 100, 1, 1, 1},
		{[]int{40, 40, 40}, 10, 100, 1, 64, 2},
	} {
		if got := OffloadedImagePrefix(test.lengths, test.maxImages, test.maxBytes, test.cq, test.bq); got != test.want {
			t.Fatalf("%+v: got %d", test, got)
		}
	}
	server, _ := serve(t, 200, textReply("ok"), nil)
	c := newTestClient(t, DeepSeek, server.URL, Config{})
	var failure *Failure
	if _, err := collect(t, c, imageRequest(601)); !errors.As(err, &failure) || failure.Code != CodeImageOffloadRequired || failure.OffloadImages != 20 {
		t.Fatalf("601 images: %+v", err)
	}
}

// filesServer is a DeepSeek endpoint with the Files API: uploads, deletions, and
// Messages answers scripted per request.
type filesServer struct {
	mu       sync.Mutex
	uploads  []string // filenames
	deleted  []string
	messages []map[string]any
	headers  []http.Header
	answer   func(n int) (int, string)
	upload   func(n int) (int, string)
}

func (f *filesServer) start(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/files":
			if r.Header.Get("anthropic-beta") != FilesBeta || r.Header.Get("x-api-key") != "k" {
				w.WriteHeader(400)
				return
			}
			_, params, _ := mime.ParseMediaType(r.Header.Get("content-type"))
			reader := multipart.NewReader(r.Body, params["boundary"])
			fields := map[string]string{}
			filename := ""
			for {
				part, err := reader.NextPart()
				if err != nil {
					break
				}
				data, _ := io.ReadAll(part)
				if part.FormName() == "file" {
					filename = part.FileName()
				} else {
					fields[part.FormName()] = string(data)
				}
			}
			if fields["expires_after[anchor]"] != "created_at" || fields["expires_after[seconds]"] != "604800" {
				w.WriteHeader(400)
				return
			}
			f.uploads = append(f.uploads, filename)
			if f.upload != nil {
				if status, body := f.upload(len(f.uploads)); status != 200 {
					w.WriteHeader(status)
					_, _ = io.WriteString(w, body)
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": fmt.Sprintf("file-%d", len(f.uploads)), "type": "file", "mime_type": "image/png",
				"size_bytes": 9, "created_at": time.Now().UTC().Format(time.RFC3339), "filename": filename})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/files/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/files/")
			f.deleted = append(f.deleted, id)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "type": "file_deleted"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
			var body map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			f.messages = append(f.messages, body)
			f.headers = append(f.headers, r.Header.Clone())
			status, reply := 200, textReply("seen")
			if f.answer != nil {
				status, reply = f.answer(len(f.messages))
			}
			if status != 200 {
				w.WriteHeader(status)
			}
			_, _ = io.WriteString(w, reply)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestDeepSeekFilesReuseAndStaleRecovery(t *testing.T) {
	fake := &filesServer{answer: func(n int) (int, string) {
		if n == 2 {
			return 400, `{"type":"error","error":{"type":"invalid_request_error","message":"file not found: file-1"}}`
		}
		return 200, textReply("seen")
	}}
	server := fake.start(t)
	store := &FileStore{}
	c := newTestClient(t, DeepSeek, server.URL, Config{APIKey: "k", Files: store})
	if _, err := collect(t, c, imageRequest(1)); err != nil {
		t.Fatal(err)
	}
	if len(fake.uploads) != 1 || fake.headers[0].Get("anthropic-beta") != FilesBeta {
		t.Fatalf("uploads %v beta %q", fake.uploads, fake.headers[0].Get("anthropic-beta"))
	}
	image := fake.messages[0]["messages"].([]any)[0].(map[string]any)["content"].([]any)[2]
	if bodyJSON(t, image.(map[string]any)) != `{"source":{"file_id":"file-1","type":"file"},"type":"image"}` {
		t.Fatalf("image %v", image)
	}
	// The second request reuses file-1; the provider says it is gone, so the
	// request is sent once more with a fresh upload.
	if _, err := collect(t, c, imageRequest(1)); err != nil {
		t.Fatal(err)
	}
	if len(fake.uploads) != 2 || len(fake.messages) != 3 {
		t.Fatalf("uploads %v messages %d", fake.uploads, len(fake.messages))
	}
	if got := bodyJSON(t, fake.messages[2]["messages"].([]any)[0].(map[string]any)["content"].([]any)[2].(map[string]any)); !strings.Contains(got, "file-2") {
		t.Fatalf("retry image %s", got)
	}
}

func TestDeepSeekFilesFallBackToInline(t *testing.T) {
	fake := &filesServer{upload: func(int) (int, string) { return 500, `{"error":{"message":"down"}}` }}
	server := fake.start(t)
	c := newTestClient(t, DeepSeek, server.URL, Config{APIKey: "k", Files: &FileStore{}})
	if _, err := collect(t, c, imageRequest(1)); err != nil {
		t.Fatal(err)
	}
	got := bodyJSON(t, fake.messages[0]["messages"].([]any)[0].(map[string]any))
	if !strings.Contains(got, `"type":"base64"`) || fake.headers[0].Get("anthropic-beta") != "" {
		t.Fatalf("fallback request %s", got)
	}
}

func TestDeepSeekFilesQuotaCleanup(t *testing.T) {
	fake := &filesServer{upload: func(n int) (int, string) {
		if n == 2 {
			return 400, `{"error":{"type":"invalid_request_error","message":"storage quota exceeded"}}`
		}
		return 200, ""
	}}
	server := fake.start(t)
	store := &FileStore{}
	c := newTestClient(t, DeepSeek, server.URL, Config{APIKey: "k", Files: store})
	if _, err := collect(t, c, imageRequest(1)); err != nil {
		t.Fatal(err)
	}
	other := imageRequest(1)
	other.ResolveImage = func(context.Context, json.RawMessage) (Image, error) { return pngImage("", 20), nil }
	if _, err := collect(t, c, other); err != nil {
		t.Fatal(err)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "file-1" || len(fake.uploads) != 3 {
		t.Fatalf("deleted %v uploads %v", fake.deleted, fake.uploads)
	}
}

func TestDeepSeekFileStorePersistsItsIndex(t *testing.T) {
	fake := &filesServer{}
	server := fake.start(t)
	path := t.TempDir() + "/files.json"
	c := newTestClient(t, DeepSeek, server.URL, Config{APIKey: "k", Files: &FileStore{Path: path}})
	if _, err := collect(t, c, imageRequest(1)); err != nil {
		t.Fatal(err)
	}
	restarted := newTestClient(t, DeepSeek, server.URL, Config{APIKey: "k", Files: &FileStore{Path: path}})
	if _, err := collect(t, restarted, imageRequest(1)); err != nil {
		t.Fatal(err)
	}
	if len(fake.uploads) != 1 {
		t.Fatalf("a restart uploaded again: %v", fake.uploads)
	}
}
