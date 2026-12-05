package relayaccount

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/renjiegod/godbot/pkg/linkproto"
)

const githubAuthorize = "https://github.com/login/oauth/authorize?client_id=fixture&state=fixture&code_challenge=fixture&code_challenge_method=S256"

func TestGitHubPersistsTheOriginatingDevice(t *testing.T) {
	token, err := linkproto.RandomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	session := Session{
		AccountID: "10000000-0000-4000-8000-000000000000", DeviceID: "20000000-0000-4000-8000-000000000000",
		Username: "Fixture-User_octo", Provider: "github", Token: token, AccountKey: wireEncoding.EncodeToString(make([]byte, 32)),
	}
	relayFlow, err := linkproto.RandomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	approved := make(chan struct{})
	proposedIDs := make(chan []string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/account/providers":
			_ = json.NewEncoder(w).Encode(map[string]bool{"github": true})
		case "POST /v1/account/github/start":
			var body struct {
				Links []binding `json:"links"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Links) != 4 {
				t.Errorf("missing predeclared link identities: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			ids := make([]string, 0, len(body.Links))
			for _, link := range body.Links {
				if link.Signature != "" || link.AccessToken == "" {
					t.Error("GitHub request did not contain unsigned device bindings")
				}
				ids = append(ids, link.DeviceID)
			}
			proposedIDs <- ids
			_ = json.NewEncoder(w).Encode(GitHubStart{FlowToken: relayFlow, AuthorizationURL: githubAuthorize, ExpiresInMS: 600000, PollAfterMS: 1000})
		case "POST /v1/account/github/complete":
			var request struct {
				Token string `json:"flowToken"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Token != relayFlow {
				t.Error("the local UI handle leaked to the relay in place of the relay credential")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			select {
			case <-approved:
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "complete", "session": session})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "pending"})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	relay := "ws" + strings.TrimPrefix(server.URL, "http")
	path := t.TempDir()
	manager, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if !GitHubAvailable(t.Context(), relay) {
		t.Fatal("the enabled provider was not discovered")
	}
	flow, err := manager.BeginGitHub(t.Context(), relay, "Fixture workbench")
	if err != nil {
		t.Fatal(err)
	}
	if flow.FlowToken == "" || flow.FlowToken == relayFlow {
		t.Fatal("the owner UI received the relay credential")
	}
	if pending, err := manager.CompleteGitHub(t.Context(), flow.FlowToken); err != nil || pending.Token != "" {
		t.Fatalf("approval-pending sign-in completed early: %v", err)
	}
	close(approved)
	manager.github.nextPoll = time.Time{}
	completed, err := manager.CompleteGitHub(t.Context(), flow.FlowToken)
	if err != nil || completed.DeviceID != session.DeviceID {
		t.Fatalf("approved sign-in failed: %v", err)
	}
	reloaded, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	got := reloaded.Session()
	if got.Provider != "github" || got.Username != session.Username || got.Token != session.Token {
		t.Fatal("GitHub sign-in did not survive reloading the private session")
	}
	local := make(map[string]bool, len(got.Links))
	for _, link := range got.Links {
		local[link.DeviceID] = link.PrivateKey != ""
	}
	for _, id := range <-proposedIDs {
		if !local[id] {
			t.Fatal("an enrolled device lost its locally generated key")
		}
	}
}

func TestGitHubBrowserURLIsConstrained(t *testing.T) {
	if !validAuthorizationURL(githubAuthorize) {
		t.Fatal("valid GitHub authorization URL rejected")
	}
	for _, candidate := range []string{
		strings.Replace(githubAuthorize, "github.com", "example.test", 1),
		githubAuthorize + "&scope=&scope=repo",
		githubAuthorize + "&state=second",
		strings.Replace(githubAuthorize, "S256", "plain", 1),
	} {
		if validAuthorizationURL(candidate) {
			t.Error("unexpected GitHub authorization URL was accepted")
		}
	}
}
