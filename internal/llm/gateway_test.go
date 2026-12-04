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
	"sync/atomic"
	"testing"
	"time"
)

func intPtr(value int) *int { return &value }

func TestRetryPolicyResolution(t *testing.T) {
	policy, err := ResolveRetryPolicy(nil, "providers.x.retryPolicy")
	if err != nil || policy.Mode != RetryNormal || policy.MaxRetries != 5 || policy.InitialDelay != 500*time.Millisecond ||
		policy.MaxDelay != 10*time.Second || policy.JitterRatio != 0.1 || !reflect.DeepEqual(policy.RetryableCodes, DefaultRetryableCodes) {
		t.Fatalf("default %+v %v", policy, err)
	}
	if policy.Key() != `["normal",5,["EMPTY_RESPONSE","RATE_LIMIT","SERVER","TIMEOUT","TRANSPORT"],500,10000,0.1]` {
		t.Fatalf("key %s", policy.Key())
	}
	var config RetryPolicyConfig
	_ = json.Unmarshal([]byte(`{"mode":"always","backoff":{"initialDelayMs":100,"maxDelayMs":1000,"jitterRatio":0}}`), &config)
	always, err := ResolveRetryPolicy(&config, "p")
	if err != nil || always.Mode != RetryAlways || always.Key() != `["always",100,1000,0]` {
		t.Fatalf("always %+v %v", always, err)
	}
	for _, bad := range []string{
		`{"mode":"sometimes"}`,
		`{"mode":"normal","maxRetries":-1}`,
		`{"mode":"normal","retryableCodes":[]}`,
		`{"mode":"normal","retryableCodes":["A","A"]}`,
		`{"mode":"normal","backoff":{"initialDelayMs":2000,"maxDelayMs":1000}}`,
		`{"mode":"normal","backoff":{"jitterRatio":2}}`,
	} {
		var config RetryPolicyConfig
		_ = json.Unmarshal([]byte(bad), &config)
		if _, err := ResolveRetryPolicy(&config, "p"); err == nil {
			t.Fatalf("%s was accepted", bad)
		}
	}
}

func TestRetryDecisions(t *testing.T) {
	policy := DefaultRetryPolicy()
	half := func() float64 { return 0.5 }
	if got := policy.Backoff(1, 0.5); got != 500*time.Millisecond {
		t.Fatalf("backoff 1 = %v", got)
	}
	if got := policy.Backoff(3, 0); got != 1800*time.Millisecond {
		t.Fatalf("backoff 3 with low jitter = %v", got)
	}
	if got := policy.Backoff(20, 1); got != 10*time.Second {
		t.Fatalf("backoff is capped: %v", got)
	}
	for name, test := range map[string]struct {
		failure  *Failure
		previous int
		want     RetryDecision
	}{
		"server":             {&Failure{Code: CodeServer}, 0, RetryDecision{true, 1, 500 * time.Millisecond}},
		"retry-after":        {&Failure{Code: CodeRateLimit, RetryAfter: 3 * time.Second}, 2, RetryDecision{true, 3, 3 * time.Second}},
		"retry-after beyond": {&Failure{Code: CodeRateLimit, RetryAfter: time.Minute}, 0, RetryDecision{}},
		"exhausted":          {&Failure{Code: CodeServer}, 5, RetryDecision{}},
		"not retryable":      {&Failure{Code: CodeAuth}, 0, RetryDecision{}},
		"quota not default":  {&Failure{Code: CodeQuota}, 0, RetryDecision{}},
	} {
		if got := policy.Decide(test.failure, test.previous, half); got != test.want {
			t.Fatalf("%s: %+v, want %+v", name, got, test.want)
		}
	}
	always := RetryPolicy{Mode: RetryAlways, InitialDelay: time.Second, MaxDelay: 2 * time.Second}
	if got := always.Decide(&Failure{Code: CodeAuth, RetryAfter: time.Hour}, 99, half); !got.Retry || got.Attempt != 100 || got.Delay != 2*time.Second {
		t.Fatalf("always: %+v", got)
	}
	if always.Decide(&Failure{Code: CodeAborted}, 0, half).Retry {
		t.Fatal("an abort was retried")
	}
}

type scriptedClient struct {
	failures []error
	calls    atomic.Int32
}

func (c *scriptedClient) Protocol() Protocol { return OpenAIChat }

func (c *scriptedClient) Stream(context.Context, Request) (Stream, error) {
	n := int(c.calls.Add(1)) - 1
	if n < len(c.failures) {
		return nil, c.failures[n]
	}
	return &scriptedStream{chunks: []Chunk{{Type: ChunkUsage, Usage: &Usage{InputTokens: 7, OutputTokens: 2}}, {Type: ChunkFinish, Finish: &Finish{Kind: FinishStop}}}}, nil
}

type scriptedStream struct {
	chunks []Chunk
	closed bool
}

func (s *scriptedStream) Recv() (Chunk, error) {
	if len(s.chunks) == 0 {
		return Chunk{}, io.EOF
	}
	chunk := s.chunks[0]
	s.chunks = s.chunks[1:]
	return chunk, nil
}

func (s *scriptedStream) Close() error { s.closed = true; return nil }

func TestStreamWithRetry(t *testing.T) {
	client := &scriptedClient{failures: []error{&Failure{Code: CodeServer}, &Failure{Code: CodeRateLimit, RetryAfter: time.Millisecond}}}
	policy := RetryPolicy{Mode: RetryNormal, MaxRetries: 3, RetryableCodes: DefaultRetryableCodes, InitialDelay: time.Millisecond, MaxDelay: 10 * time.Millisecond}
	var events []RetryEvent
	stream, err := StreamWithRetry(context.Background(), client, Request{}, policy, func(event RetryEvent) { events = append(events, event) })
	if err != nil || stream == nil || client.calls.Load() != 3 || len(events) != 2 || events[1].Attempt != 2 || events[1].Delay != time.Millisecond {
		t.Fatalf("stream %v err %v calls %d events %+v", stream, err, client.calls.Load(), events)
	}
	auth := &scriptedClient{failures: []error{&Failure{Code: CodeAuth}}}
	if _, err := StreamWithRetry(context.Background(), auth, Request{}, policy, nil); err == nil || auth.calls.Load() != 1 {
		t.Fatalf("auth retried: %v", err)
	}
}

func TestMeter(t *testing.T) {
	meter := &Meter{}
	client := Metered(&scriptedClient{}, meter, "route")
	for i := 0; i < 2; i++ {
		stream, err := client.Stream(context.Background(), Request{Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		for {
			if _, err := stream.Recv(); err != nil {
				break
			}
		}
		stream.Close()
	}
	total := 30
	meter.Add(Route{Provider: "other", Model: "x"}, Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: &total, CacheReadTokens: intPtr(15), ReasoningTokens: intPtr(3)})
	usage, calls := meter.Usage()
	if calls != 3 || usage.UncachedInputTokens != 24 || usage.OutputTokens != 9 || usage.TotalTokens != 48 || *usage.CacheReadTokens != 15 ||
		usage.CacheWriteTokens != nil || *usage.ReasoningTokens != 3 || !reflect.DeepEqual(usage.Routes, []Route{{"route", "m"}, {"other", "x"}}) {
		t.Fatalf("usage %+v calls %d", usage, calls)
	}
}

func TestEstimates(t *testing.T) {
	// estimate.ts: ceil(chars / 4) + 4 per block, UTF-16 lengths, + 4 per message.
	message := Message{Role: RoleUser, Content: []Block{Text("12345"), ToolCall("id", "read", `{"a":1}`), Text("🙂🙂")}}
	if got := EstimateContent(message.Content); got != (2+4)+(1+2+4)+(1+4) {
		t.Fatalf("EstimateContent = %d", got)
	}
	if got := EstimateMessage(message); got != 18+RoleOverhead {
		t.Fatalf("EstimateMessage = %d", got)
	}
	if got := EstimateMessage(Message{Role: RoleSystem, Content: []Block{Text("abcdefgh")}}); got != 2+RoleOverhead {
		t.Fatalf("system = %d", got)
	}
	image := Block{Type: BlockImage, Attachment: json.RawMessage(`{"attachmentId":"a"}`), Offloaded: true}
	if got := EstimateContent([]Block{image}); got != 4+ceilTokens(len(`{"type":"image","attachment":{"attachmentId":"a"}}`)) {
		t.Fatalf("image = %d", got)
	}
	if EstimateTools(nil) != 0 || EstimateTools([]ToolSchema{{Name: "x"}}) == 0 {
		t.Fatal("tools")
	}
}

func TestIdleWatchdog(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, sse(start))
		w.(http.Flusher).Flush()
		heartbeat := time.NewTicker(10 * time.Millisecond)
		defer heartbeat.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-heartbeat.C:
				_, _ = io.WriteString(w, ": heartbeat\n\n")
				if strings.HasSuffix(r.URL.Path, "/messages") {
					_, _ = io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
				}
				w.(http.Flusher).Flush()
			}
		}
	}))
	defer server.Close()
	for _, protocol := range []Protocol{AnthropicMessages, DeepSeek, OpenAIChat, OpenAIResponses} {
		c := newTestClient(t, protocol, server.URL, Config{IdleTimeout: 100 * time.Millisecond})
		began := time.Now()
		_, err := collect(t, c, Request{Model: "m", Messages: []Message{user("q")}})
		var failure *Failure
		if !errors.As(err, &failure) || failure.Code != CodeTimeout || time.Since(began) > 3*time.Second {
			t.Fatalf("%s: %v after %v", protocol, err, time.Since(began))
		}
	}
}

func TestListModels(t *testing.T) {
	deepseek := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("x-api-key") != "k" {
			w.WriteHeader(404)
			return
		}
		_, _ = io.WriteString(w, `{"data":[
			{"id":"deepseek-flash","name":"Flash","input_modalities":["text","image"],"context_window":1048576,"max_output_tokens":256000,
			 "api_capabilities":{"anthropic_messages":{"system_prompt_update":"in-history","tool_update":"addition-only"}}},
			{"id":"chat-only","api_capabilities":{"openai_chat":{}}},
			{"id":"deepseek-flash"}]}`)
	}))
	defer deepseek.Close()
	listed, err := ListModels(context.Background(), DeepSeek, Config{BaseURL: deepseek.URL + "/anthropic", APIKey: "k"})
	if err != nil || len(listed) != 2 {
		t.Fatalf("listed %+v %v", listed, err)
	}
	flash := listed[0]
	if !flash.Usable || flash.Name != "Flash" || !flash.AcceptsImages() || flash.ContextWindow != 1048576 || flash.MaxTokens != 256000 ||
		flash.SystemPromptUpdate != "in-history" || flash.ToolUpdate != "addition-only" || listed[1].Usable || listed[1].Reason == "" {
		t.Fatalf("listed %+v", listed)
	}
	openai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("authorization") != "Bearer k" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":{"message":"no"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"models":{"gpt-a":{"name":"GPT A","context_length":128000,"max_completion_tokens":4096},"ignored":"x"}}`)
	}))
	defer openai.Close()
	listed, err = ListModels(context.Background(), OpenAIChat, Config{BaseURL: openai.URL + "/v1", APIKey: "k"})
	if err != nil || len(listed) != 1 || listed[0].ID != "gpt-a" || listed[0].Name != "GPT A" || listed[0].ContextWindow != 128000 || listed[0].MaxTokens != 4096 {
		t.Fatalf("map listing %+v %v", listed, err)
	}
	var failure *Failure
	if _, err := ListModels(context.Background(), OpenAIResponses, Config{BaseURL: openai.URL + "/v1"}); !errors.As(err, &failure) || failure.Code != CodeAuth {
		t.Fatalf("unauthorized listing: %v", err)
	}
}

func TestAnthropicListingKeepsFieldPrecedence(t *testing.T) {
	listed, err := parseListing(AnthropicMessages, []byte(`{"data":[
		{"id":"legacy","display_name":"Legacy display","name":"Other name","displayName":"Camel display",
		 "max_input_tokens":64000,"context_window":65000,"contextWindow":66000,
		 "max_tokens":1024,"max_output_tokens":2048,"maxTokens":4096,
		 "inputModalities":["text","audio","image"]},
		{"id":"camel","displayName":"Camel display","contextWindow":32000,"maxOutputTokens":256}
	]}`))
	if err != nil || len(listed) != 2 {
		t.Fatalf("listed %+v: %v", listed, err)
	}
	legacy, camel := listed[0], listed[1]
	if legacy.Name != "Legacy display" || legacy.ContextWindow != 64000 || legacy.MaxTokens != 1024 ||
		!reflect.DeepEqual(legacy.InputModalities, []string{"text", "image"}) {
		t.Fatalf("legacy fields %+v", legacy)
	}
	if camel.Name != "Camel display" || camel.ContextWindow != 32000 || camel.MaxTokens != 256 || camel.InputModalities != nil {
		t.Fatalf("fallback aliases %+v", camel)
	}
}

func TestCatalog(t *testing.T) {
	var listings atomic.Int32
	catalog := NewCatalog(
		Provider{ID: "deepseek-official", Name: "DeepSeek", Protocol: DeepSeek, Config: Config{BaseURL: DeepSeekPublicBaseURL, ReasoningEffort: "max"}},
		Provider{ID: "gateway", Protocol: OpenAIChat, Config: Config{BaseURL: "https://gateway.example/v1", DefaultMaxTokens: 2048}},
		Provider{ID: "fixed", Protocol: OpenAIResponses, Config: Config{BaseURL: "https://fixed.example/v1",
			Models: []ModelSpec{{ID: "r1", Efforts: []EffortLevel{{ID: "low"}, {ID: "medium"}, {ID: "high"}}}}}},
	)
	catalog.List = func(_ context.Context, protocol Protocol, config Config) ([]ListedModel, error) {
		listings.Add(1)
		return []ListedModel{{ModelSpec: ModelSpec{ID: "g1"}, Usable: true}, {ModelSpec: ModelSpec{ID: "bad"}}}, nil
	}
	models, err := catalog.Models(context.Background(), "deepseek-official")
	if err != nil || len(models) != 2 || models[0].ID != "deepseek-flash" || models[0].DefaultEffort != "max" || len(models[0].Efforts) != 4 ||
		models[1].ContextWindow != 1048576 || models[1].DefaultMaxTokens != DeepSeekDefaultMaxTokens || listings.Load() != 0 {
		t.Fatalf("deepseek models %+v %v", models, err)
	}
	for i := 0; i < 2; i++ {
		models, err = catalog.Models(context.Background(), "gateway")
		if err != nil || len(models) != 1 || models[0].ID != "g1" || models[0].DefaultMaxTokens != 2048 {
			t.Fatalf("gateway models %+v %v", models, err)
		}
	}
	if listings.Load() != 1 {
		t.Fatalf("the listing was fetched %d times, want once (cached)", listings.Load())
	}
	info, err := catalog.Resolve(context.Background(), "fixed", "r1")
	if err != nil || info.DefaultEffort != "medium" || len(info.InputModalities) != 1 {
		t.Fatalf("fixed r1 %+v %v", info, err)
	}
	unlisted, _ := catalog.Resolve(context.Background(), "deepseek-official", "deepseek-next")
	if unlisted.Name != "deepseek-next" || unlisted.ContextWindow != DeepSeekDefaultContextWindow {
		t.Fatalf("unlisted %+v", unlisted)
	}
	client, err := catalog.Client("gateway")
	if err != nil || client.Protocol() != OpenAIChat {
		t.Fatalf("client %v %v", client, err)
	}
	var failure *Failure
	if _, err := catalog.Models(context.Background(), "nope"); !errors.As(err, &failure) || failure.Code != CodeNoAdapter {
		t.Fatalf("unknown provider: %v", err)
	}
	if !strings.Contains(catalog.Providers()[0].Name, "DeepSeek") {
		t.Fatal("providers")
	}
}

func TestMessagesReasoningEffort(t *testing.T) {
	temperature := 0.3
	for name, test := range map[string]struct {
		config  Config
		req     Request
		want    string
		maxWant float64
	}{
		"budget":        {Config{}, Request{Model: "claude", ReasoningEffort: "medium", MaxTokens: 4000, Temperature: &temperature}, `{"budget_tokens":8192,"display":"summarized","type":"enabled"}`, 12192},
		"budget capped": {Config{Models: []ModelSpec{{ID: "claude", MaxTokens: 6000}}}, Request{Model: "claude", ReasoningEffort: "high", MaxTokens: 4000}, `{"budget_tokens":4976,"display":"summarized","type":"enabled"}`, 6000},
		"adaptive": {Config{Models: []ModelSpec{{ID: "claude", Reasoning: boolPtr(true), Efforts: []EffortLevel{{ID: "max", Wire: "max"}}}}, Compat: &Compat{ForceAdaptiveThinking: boolPtr(true)}},
			Request{Model: "claude", ReasoningEffort: "max"}, `{"display":"summarized","type":"adaptive"}`, DefaultMaxTokens},
		"off on a reasoning model": {Config{Models: []ModelSpec{{ID: "claude", Reasoning: boolPtr(true)}}}, Request{Model: "claude", ReasoningEffort: "off"}, `{"type":"disabled"}`, DefaultMaxTokens},
		"no effort":                {Config{}, Request{Model: "claude"}, `null`, DefaultMaxTokens},
	} {
		server, seen := serve(t, 200, textReply("ok"), nil)
		test.req.Messages = []Message{user("q")}
		if _, err := collect(t, newTestClient(t, AnthropicMessages, server.URL, test.config), test.req); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(seen.body["thinking"])
		if string(raw) != test.want || seen.body["max_tokens"] != test.maxWant {
			t.Fatalf("%s: thinking %s max_tokens %v", name, raw, seen.body["max_tokens"])
		}
		if test.want != "null" && test.want != `{"type":"disabled"}` && seen.body["temperature"] != nil {
			t.Fatalf("%s: thinking kept the temperature", name)
		}
		if name == "adaptive" && fmt.Sprint(seen.body["output_config"]) != "map[effort:max]" {
			t.Fatalf("adaptive output_config %v", seen.body["output_config"])
		}
	}
}
