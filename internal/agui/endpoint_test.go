package agui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPrivateRemoteEndpointRedirectRemainsAtOrigin(t *testing.T) {
	var redirected atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Store(true)
	}))
	defer other.Close()
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer local-test-token" {
			t.Errorf("wrong execution request method or authorization")
		}
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer agent.Close()
	if _, err := ParseEndpoint(agent.URL, nil); err == nil {
		t.Fatal("accepted private endpoint without an explicit origin")
	}
	const metadata = "http://169.254.169.254"
	if _, err := ParseEndpoint(metadata, []string{metadata}); err == nil {
		t.Fatal("accepted link-local endpoint")
	}
	endpoint, err := ParseEndpoint(agent.URL, []string{agent.URL, other.URL})
	if err != nil {
		t.Fatal(err)
	}
	if stream, err := endpoint.Open(context.Background(), Input{ThreadID: "session", RunID: "run"}, "local-test-token"); err == nil {
		stream.Close()
		t.Fatal("accepted a redirect")
	}
	if redirected.Load() {
		t.Fatal("redirect resulted in a second request")
	}
}

func TestRemoteEventsBindIdentityAndKeepToolsAsObservations(t *testing.T) {
	wire := func(kind, id string, fields map[string]string) string {
		fields["type"] = kind
		data, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("id: %s\ndata: %s\n\n", id, data)
	}
	identity := func() map[string]string { return map[string]string{"threadId": "session", "runId": "run"} }
	start := wire("RUN_STARTED", "1", identity())
	body := start +
		wire("TOOL_CALL_START", "2", map[string]string{"toolCallId": "call", "toolCallName": "shell"}) +
		wire("TOOL_CALL_ARGS", "3", map[string]string{"toolCallId": "call", "delta": "ignored"}) +
		wire("TEXT_MESSAGE_CONTENT", "4", map[string]string{"delta": "answer"}) +
		wire("TEXT_MESSAGE_CONTENT", "4", map[string]string{"delta": "duplicate"}) +
		wire("RUN_FINISHED", "5", identity())
	events := newEvents(io.NopCloser(strings.NewReader(body)), "session", "run")
	defer events.Close()
	for _, want := range []Event{
		{Kind: "running"}, {Kind: "tool-start", Tool: "shell"},
		{Kind: "text", MessageID: "default", Text: "answer"}, {Kind: "finished"},
	} {
		if got, err := events.Next(); err != nil || got != want {
			t.Fatalf("next = %+v, %v, want %+v", got, err, want)
		}
	}
	if _, err := events.Next(); err != io.EOF {
		t.Fatalf("after completion = %v", err)
	}
	for _, trailer := range []string{"", wire("RUN_FINISHED", "2", map[string]string{"threadId": "other", "runId": "run"})} {
		events := newEvents(io.NopCloser(strings.NewReader(start+trailer)), "session", "run")
		if _, err := events.Next(); err != nil {
			t.Fatal(err)
		}
		if _, err := events.Next(); err == nil || err == io.EOF {
			t.Fatal("accepted an incomplete or mismatched run")
		}
		events.Close()
	}
}
