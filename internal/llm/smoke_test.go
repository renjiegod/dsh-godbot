package llm_test

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/llm"
)

// Gate G2 asks for one smoke run against each class of real provider. They need
// the owner's keys, read from the environment only and never logged:
//
//	GODBOT_SMOKE_<NAME>_KEY    API key (required to run)
//	GODBOT_SMOKE_<NAME>_URL    base URL (defaults below)
//	GODBOT_SMOKE_<NAME>_MODEL  model id (defaults below)
//
// NAME is DEEPSEEK, ANTHROPIC or OPENAI. Each run sends one short prompt and needs a
// text reply that finishes normally.
func TestRealProviderSmoke(t *testing.T) {
	for _, provider := range []struct {
		name     string
		protocol llm.Protocol
		url      string
		model    string
		auth     llm.AuthScheme
	}{
		{"DEEPSEEK", llm.DeepSeek, "https://api.deepseek.com/anthropic", "deepseek-chat", llm.AuthXAPIKey},
		{"ANTHROPIC", llm.AnthropicMessages, "https://api.anthropic.com", "claude-haiku-5-5", llm.AuthXAPIKey},
		{"OPENAI", llm.OpenAIChat, "https://api.openai.com/v1", "gpt-5-mini", llm.AuthBearer},
	} {
		t.Run(strings.ToLower(provider.name), func(t *testing.T) {
			env := func(field, fallback string) string {
				if value := os.Getenv("GODBOT_SMOKE_" + provider.name + "_" + field); value != "" {
					return value
				}
				return fallback
			}
			key := env("KEY", "")
			if key == "" {
				t.Skipf("set GODBOT_SMOKE_%s_KEY (and optionally _URL, _MODEL) to run this real-provider smoke", provider.name)
			}
			client, err := llm.New(provider.protocol, llm.Config{BaseURL: env("URL", provider.url), APIKey: key, AuthScheme: provider.auth, OmitSessionHeader: true})
			if err != nil {
				t.Fatal("invalid provider configuration")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			stream, err := client.Stream(ctx, llm.Request{Model: env("MODEL", provider.model), MaxTokens: 64,
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.Block{llm.Text("Reply with the single word: ready")}}}})
			if err != nil {
				requireProviderSmokeError(t, err)
			}
			defer stream.Close()
			var gotText, finished bool
			for {
				chunk, err := stream.Recv()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					requireProviderSmokeError(t, err)
				}
				if chunk.Type == llm.ChunkTextDelta && strings.TrimSpace(chunk.Text) != "" {
					gotText = true
				}
				if chunk.Type == llm.ChunkFinish {
					if chunk.Finish.Kind != llm.FinishStop {
						t.Fatalf("finished with %s", chunk.Finish.Kind)
					}
					finished = true
				}
			}
			if !gotText {
				t.Fatal("the provider returned no text")
			}
			if !finished {
				t.Fatal("the provider closed the stream before a normal finish")
			}
		})
	}
}

func requireProviderSmokeError(t *testing.T, err error) {
	t.Helper()
	var failure *llm.Failure
	if errors.As(err, &failure) {
		t.Fatalf("%s (status %d)", failure.Code, failure.Status)
	}
	// A transport error can carry a configured URL containing a secret.
	t.Fatalf("provider request failed (%T)", err)
}
