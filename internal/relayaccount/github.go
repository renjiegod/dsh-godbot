package relayaccount

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/google/uuid"
)

var githubLoginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,38}$`)

type GitHubStart struct {
	FlowToken        string `json:"flowToken"`
	AuthorizationURL string `json:"authorizationURL"`
	ExpiresInMS      int64  `json:"expiresInMs"`
	PollAfterMS      int64  `json:"pollAfterMs"`
}

type gitHubFlow struct {
	localID    string
	relayToken string
	server     string
	expires    time.Time
	nextPoll   time.Time
	pollAfter  time.Duration
	links      map[string]Credentials
}

func GitHubAvailable(ctx context.Context, server string) bool {
	server, err := ServerURL(server)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var providers struct {
		GitHub bool `json:"github"`
	}
	return request(ctx, server, "", http.MethodGet, "providers", nil, &providers) == nil && providers.GitHub
}

func validAuthorizationURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil ||
		u.EscapedPath() != "/login/oauth/authorize" || u.Fragment != "" {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || query.Has("scope") || query.Get("code_challenge_method") != "S256" {
		return false
	}
	for _, key := range []string{"state", "client_id", "code_challenge", "code_challenge_method"} {
		if len(query[key]) != 1 || query.Get(key) == "" {
			return false
		}
	}
	return true
}

// BeginGitHub sends this device's transport public keys before the browser
// consent. The originating host owns the private keys and the relay poll token.
func (m *Manager) BeginGitHub(ctx context.Context, server, name string) (GitHubStart, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session.Token != "" {
		return GitHubStart{}, errors.New("sign out this device before changing accounts")
	}
	server, err := ServerURL(server)
	if err != nil {
		return GitHubStart{}, errors.New("enter a secure wss:// Godbot relay address")
	}
	links, identities, err := prepareLinks()
	if err != nil {
		return GitHubStart{}, err
	}
	var started GitHubStart
	err = request(ctx, server, "", http.MethodPost, "github/start", map[string]any{"name": name, "links": links}, &started)
	if err != nil {
		if errors.Is(err, httpError(http.StatusNotFound)) {
			return GitHubStart{}, errors.New("this relay has not enabled GitHub login")
		}
		return GitHubStart{}, err
	}
	if len(started.FlowToken) < 32 || len(started.FlowToken) > 256 || !validAuthorizationURL(started.AuthorizationURL) ||
		started.ExpiresInMS <= 0 || started.ExpiresInMS > 15*60*1000 || started.PollAfterMS < 500 || started.PollAfterMS > 30000 {
		return GitHubStart{}, errors.New("the relay returned an invalid GitHub sign-in request")
	}
	flow := &gitHubFlow{
		localID: uuid.NewString(), relayToken: started.FlowToken, server: server, links: identities,
		expires:   time.Now().Add(time.Duration(started.ExpiresInMS) * time.Millisecond),
		pollAfter: time.Duration(started.PollAfterMS) * time.Millisecond,
	}
	m.github = flow
	started.FlowToken = flow.localID
	return started, nil
}

func (m *Manager) CompleteGitHub(ctx context.Context, localID string) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	flow := m.github
	if flow == nil || flow.localID != localID || m.session.Token != "" {
		return Session{}, errors.New("start a new GitHub sign-in")
	}
	now := time.Now()
	if !now.Before(flow.expires) {
		m.github = nil
		return Session{}, errors.New("the GitHub sign-in has expired")
	}
	if now.Before(flow.nextPoll) {
		return Session{}, nil
	}
	flow.nextPoll = now.Add(flow.pollAfter)
	var result struct {
		Status  string  `json:"status"`
		Session Session `json:"session"`
	}
	err := request(ctx, flow.server, "", http.MethodPost, "github/complete", map[string]string{"flowToken": flow.relayToken}, &result)
	if err != nil {
		switch {
		case errors.Is(err, httpError(http.StatusForbidden)):
			m.github = nil
			return Session{}, errors.New("the GitHub authorization was denied")
		case errors.Is(err, httpError(http.StatusNotFound)):
			m.github = nil
			return Session{}, errors.New("the GitHub sign-in has expired")
		case errors.Is(err, httpError(http.StatusBadGateway)):
			m.github = nil
			return Session{}, errors.New("GitHub could not finish signing in")
		default:
			return Session{}, err
		}
	}
	if result.Status == "pending" {
		return Session{}, nil
	}
	session := result.Session
	session.Server, session.Links = flow.server, flow.links
	if result.Status != "complete" || session.Provider != "github" || !session.valid() {
		return Session{}, errors.New("the relay returned an invalid GitHub account")
	}
	if err := save(m.dir, fileName, session); err != nil {
		return Session{}, errors.New("could not save the relay account on this device")
	}
	m.github, m.session = nil, session
	return session, nil
}

func (m *Manager) CancelGitHub(ctx context.Context, localID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	flow := m.github
	if flow == nil || flow.localID != localID {
		return nil
	}
	m.github = nil
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err := request(ctx, flow.server, flow.relayToken, http.MethodDelete, "github/flow", nil, nil)
	if errors.Is(err, httpError(http.StatusNotFound)) {
		return nil
	}
	return err
}
