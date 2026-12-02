package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProviderModelDiscoveryUsesSelectedProtocol(t *testing.T) {
	const key = "fixture-preview-token"
	h := newG2Host(t)
	h.start()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/messages-route/v1/models":
			if r.URL.RawQuery != "limit=1000" || r.Header.Get("x-api-key") != key ||
				r.Header.Get("anthropic-version") != "2023-06-01" || r.Header.Get("Authorization") != "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"data":[
				{"id":"fixture-a","display_name":"Fixture A","max_input_tokens":64000,"max_output_tokens":8192},
				{"id":"deepseek-flash"},
				{"id":"fixture-b","name":"Fixture B","contextWindow":32000,"maxTokens":4096,"inputModalities":["text","image"]}
			]}`)
		case "/openai-route/v1/models":
			if r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer "+key ||
				r.Header.Get("x-api-key") != "" || r.Header.Get("anthropic-version") != "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"id":"fixture-openai","name":"Fixture OpenAI"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()
	const anthropicModels = `[
		{"id":"fixture-a","name":"Fixture A","contextWindow":64000,"maxTokens":8192},
		{"id":"deepseek-flash","name":"deepseek-flash","contextWindow":1000000,"inputModalities":["text","image"]},
		{"id":"fixture-b","name":"Fixture B","contextWindow":32000,"maxTokens":4096,"inputModalities":["text","image"]}
	]`
	for _, tt := range []struct{ api, path, want string }{
		{"anthropic-messages", "/messages-route", anthropicModels},
		{"anthropic-messages", "/messages-route/v1", anthropicModels},
		{"openai-completions", "/openai-route/v1", `[{"id":"fixture-openai","name":"Fixture OpenAI"}]`},
	} {
		var want, got []map[string]any
		if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
			t.Fatal(err)
		}
		h.call("provider-models", map[string]any{"baseURL": provider.URL + tt.path, "api": tt.api, "key": key}, &got)
		mustEqual(t, tt.api+tt.path+" discovery response", got, want)
	}
}
