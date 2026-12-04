package host

import (
	"testing"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/llm"
	"github.com/renjiegod/godbot/internal/store"
)

func TestReplyWaitFollowsProgressAndRetry(t *testing.T) {
	r := &Runtime{}
	t.Cleanup(r.feed.stop)
	frame := agent.Frame{SessionID: "session", Turn: 1, AttemptID: "one", Type: "start"}
	send := func(kind string, chunk *llm.Chunk) {
		frame.Type, frame.Chunk = kind, chunk
		r.trackReplyWait(frame)
	}
	want := func(want string) {
		t.Helper()
		if got := r.replyWaitStatus(frame.SessionID, frame.Turn); got != want {
			t.Fatalf("reply status = %q, want %q", got, want)
		}
	}
	send("start", nil)
	want("")
	r.feed.mu.Lock()
	reply := r.feed.replies[frame.SessionID]
	reply.progress = time.Now().Add(-replyWarningDelay)
	reply.timer.Stop()
	r.feed.mu.Unlock()
	r.warnReplyWait(frame.SessionID, reply)
	want("waiting")
	send("chunk", &llm.Chunk{Type: llm.ChunkUsage})
	want("waiting")

	send("retry", nil)
	want("retrying")
	send("end", nil)
	r.replyRetrying(frame.SessionID, frame.Turn)
	frame.AttemptID = "two"
	send("start", nil)
	want("retrying")
	r.warnReplyWait(frame.SessionID, reply)
	want("retrying")
	send("chunk", &llm.Chunk{Type: llm.ChunkTextDelta, Text: "It's back."})
	want("")

	send("retry", nil)
	r.clearReplyWait(frame.SessionID, frame.Turn)
	want("")
	send("retry", nil)
	want("")
}

func TestHostLoadsConfiguredRetryPolicies(t *testing.T) {
	r, _ := openConnectorRuntime(t)
	ctx := t.Context()
	retry := object{"mode": "normal", "maxRetries": 1}
	if err := r.home.Write(ctx, func(tx *store.WriteTx) error {
		if err := tx.PutModelConfig("llm-deepseek", mustJSON(object{"retryPolicy": retry})); err != nil {
			return err
		}
		return tx.PutModelConfig("llm-pi-ai", mustJSON(object{"providers": object{
			"fixture-chat":      object{"baseURL": "http://127.0.0.1:1", "retryPolicy": retry},
			"fixture-responses": object{"baseURL": "http://127.0.0.1:1", "api": "openai-responses", "retryPolicy": retry},
			"fixture-messages":  object{"baseURL": "http://127.0.0.1:1", "api": "anthropic-messages", "retryPolicy": retry},
			"fixture-unset":     object{"baseURL": "http://127.0.0.1:1"},
		}}))
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.reloadModels(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{DeepSeekProvider, "fixture-chat", "fixture-responses", "fixture-messages"} {
		provider, ok := r.currentCatalog().Provider(id)
		if !ok || provider.Retry.Mode != llm.RetryNormal || provider.Retry.MaxRetries != 1 {
			t.Fatalf("%s: retry policy = %+v", id, provider.Retry)
		}
	}
	if provider, ok := r.currentCatalog().Provider("fixture-unset"); !ok || provider.Retry.Mode != "" {
		t.Fatalf("unconfigured retry policy = %+v", provider.Retry)
	}
}
