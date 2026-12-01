package host

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/connectors"
	"github.com/renjiegod/godbot/internal/store"
	"github.com/renjiegod/godbot/internal/turns"
)

func hostOS() string { return runtime.GOOS }

// setting reads one settings document ({} when there is none).
func (r *Runtime) setting(name string) object {
	var raw []byte
	_ = r.home.Read(r.ctx, func(tx *store.ReadTx) error {
		data, err := tx.Settings(name)
		raw = data
		return err
	})
	var out object
	if len(raw) > 0 {
		_ = decode(raw, &out)
	}
	if out == nil {
		out = object{}
	}
	return out
}

// saveConnector merges patch into state.connectors[id].
func (h *connectorHub) saveConnector(ctx context.Context, id string, patch object) error {
	return h.r.change(ctx, func(st *teamState) error {
		all := st.objectField("connectors")
		current := obj(all[id])
		if current == nil {
			current = object{}
		}
		for key, value := range patch {
			if value == nil {
				delete(current, key)
			} else {
				current[key] = value
			}
		}
		all[id] = current
		st.touch("connectors")
		return nil
	})
}

func (h *connectorHub) writeSecret(ctx context.Context, name, value, purpose string) error {
	return h.r.setSecret(ctx, name, value, purpose)
}

// dropSecrets removes a connector's credentials (GitHub keeps a GITHUB_TOKEN the
// user saved for other uses only when it is not the connector's own).
func (h *connectorHub) dropSecrets(ctx context.Context, id string) {
	for _, name := range []string{connectors.TokenSecret(id), connectors.RefreshSecret(id), connectors.ClientSecret(id), connectors.KeySecret(id)} {
		if _, ok := h.r.secretValue(name); ok {
			_ = h.r.deleteSecret(ctx, name)
		}
	}
}

// endpoint serves the connector-* endpoints (core/connectors endpoints).
func (h *connectorHub) endpoint(ctx context.Context, endpoint string, body object) (any, error) {
	saved := h.saved()
	switch endpoint {
	case "connector-connect":
		entry, err := h.known(saved, str(body["id"]))
		if err != nil {
			return nil, err
		}
		switch entry.Auth.Kind {
		case "none":
			if err := h.saveConnector(ctx, entry.ID, object{"connectedAt": h.r.now()}); err != nil {
				return nil, err
			}
			h.sync(false)
			return h.view(), nil
		case "key":
			key := strings.TrimSpace(str(body["key"]))
			if key == "" {
				return nil, refused("Paste a key first")
			}
			if remote := entry.RemoteURL(); remote != "" && !strings.HasPrefix(strings.ToLower(remote), "https://") {
				return nil, refused("Connector addresses must start with https://")
			}
			if err := h.writeSecret(ctx, connectors.KeySecret(entry.ID), key, entry.Name+" connector"); err != nil {
				return nil, err
			}
			if err := h.saveConnector(ctx, entry.ID, object{"connectedAt": h.r.now()}); err != nil {
				return nil, err
			}
			h.sync(false)
			return h.view(), nil
		}
		if token := strings.TrimSpace(str(body["token"])); token != "" {
			if remote := entry.RemoteURL(); remote != "" && !strings.HasPrefix(strings.ToLower(remote), "https://") {
				return nil, refused("Connector addresses must start with https://")
			}
			patch := object{"connectedAt": h.r.now()}
			var account any
			if entry.ID == "github" {
				login, err := h.githubLogin(ctx, token)
				if err != nil {
					return nil, refused(err.Error())
				}
				account = login
				patch["login"] = login
			} else if entry.Whoami != nil {
				if name, ok := h.readAccount(ctx, entry, token); ok {
					account = name
				}
			}
			if account != nil {
				patch["account"] = account
			}
			if err := h.writeSecret(ctx, connectors.TokenSecret(entry.ID), token, entry.Name+" connector"); err != nil {
				return nil, err
			}
			if err := h.saveConnector(ctx, entry.ID, patch); err != nil {
				return nil, err
			}
			h.sync(false)
			return h.view(), nil
		}
		if entry.ID == "github" && (entry.Auth.Client == nil || entry.Auth.Client.ID == "") {
			return nil, refused("Paste a token first")
		}
		if err := h.beginSignIn(ctx, entry); err != nil {
			return nil, err
		}
		return h.view(), nil
	case "connector-disconnect":
		entry, err := h.known(saved, str(body["id"]))
		if err != nil {
			return nil, err
		}
		return h.disconnect(ctx, entry.ID)
	case "connector-retry":
		if _, err := h.known(saved, str(body["id"])); err != nil {
			return nil, err
		}
		h.setStatus(str(body["id"]), nil)
		h.sync(true)
		return h.view(), nil
	case "connector-cancel":
		entry, err := h.known(saved, str(body["id"]))
		if err != nil {
			return nil, err
		}
		state := "off"
		if h.hasCredential(saved, entry) {
			state = "ready"
		}
		h.endPending(entry.ID, &connectorStatus{state: state})
		return h.view(), nil
	case "connector-sign-in-code":
		entry, err := h.known(saved, str(body["id"]))
		if err != nil {
			return nil, err
		}
		return h.signInCode(ctx, entry, body)
	case "connector-client":
		entry, err := h.known(saved, str(body["id"]))
		if err != nil {
			return nil, err
		}
		clientID := strings.TrimSpace(str(body["clientId"]))
		if clientID == "" {
			return nil, refused("Enter the client ID")
		}
		if secret := strings.TrimSpace(str(body["clientSecret"])); secret != "" {
			if err := h.writeSecret(ctx, connectors.ClientSecret(entry.ID), secret, entry.Name+" connector"); err != nil {
				return nil, err
			}
		}
		if err := h.saveConnector(ctx, entry.ID, object{"client": object{"via": "manual", "clientId": clientID}}); err != nil {
			return nil, err
		}
		h.mu.Lock()
		pending := h.pendings[entry.ID]
		h.mu.Unlock()
		if pending != nil && pending.discovery != nil {
			if err := h.startBrowserFlow(ctx, entry, pending); err != nil {
				return nil, err
			}
		}
		return h.view(), nil
	case "connector-set":
		entry, err := h.known(saved, str(body["id"]))
		if err != nil {
			return nil, err
		}
		patch := object{}
		if value, ok := body["readOnly"]; ok {
			patch["readOnly"] = value == true
		}
		if list, ok := body["offFor"].([]any); ok {
			var ids []string
			h.r.read(func(st *teamState) {
				for _, item := range list {
					id, _ := item.(string)
					if st.bot(id) != nil && !slices.Contains(ids, id) {
						ids = append(ids, id)
					}
				}
			})
			patch["offFor"] = anyList(ids)
		}
		if err := h.saveConnector(ctx, entry.ID, patch); err != nil {
			return nil, err
		}
		h.r.liveChanged()
		return h.view(), nil
	case "connector-add":
		return h.add(ctx, body)
	case "connector-remove":
		entry, err := h.known(saved, str(body["id"]))
		if err != nil {
			return nil, err
		}
		if !entry.isCustom() {
			return nil, refused("Only added connectors can be removed")
		}
		return h.disconnect(ctx, entry.ID)
	case "connector-import-scan":
		return h.importScan(), nil
	case "connector-import":
		return h.importPick(ctx, body["items"])
	case "connector-request-cancel":
		return h.cancelRequest(ctx, str(body["requestId"]))
	}
	return nil, refused("Unknown connector endpoint")
}

func (h *connectorHub) disconnect(ctx context.Context, id string) (any, error) {
	h.endPending(id, nil)
	h.dropSecrets(ctx, id)
	if err := h.r.change(ctx, func(st *teamState) error {
		all := obj(st.fields["connectors"])
		if _, ok := all[id]; ok {
			delete(all, id)
			st.touch("connectors")
		}
		return nil
	}); err != nil {
		return nil, err
	}
	h.sync(false)
	return h.view(), nil
}

// add is connector-add: a connector the user added by address or command.
func (h *connectorHub) add(ctx context.Context, body object) (any, error) {
	name := strings.TrimSpace(str(body["name"]))
	if name == "" {
		return nil, refused("Name the connector")
	}
	address, hasURL := body["url"].(string)
	address = strings.TrimSpace(address)
	command, hasCommand := body["command"].(string)
	command = strings.TrimSpace(command)
	if hasURL && !strings.HasPrefix(strings.ToLower(address), "https://") && !loopbackAdd(address) {
		return nil, refused("Connector addresses must start with https://")
	}
	if !hasURL && !hasCommand {
		return nil, refused("Enter an address or a command")
	}
	var custom object
	if hasURL {
		headers := obj(body["headers"])
		if headers == nil {
			headers = object{}
		}
		custom = object{"name": name, "url": address, "headers": headers}
	} else {
		var args []string
		if list, ok := body["args"].([]any); ok {
			for _, arg := range list {
				args = append(args, fmt.Sprint(arg))
			}
		}
		env := obj(body["env"])
		if env == nil {
			env = object{}
		}
		custom = object{"name": name, "command": command, "args": anyList(args), "env": env}
	}
	var id string
	if err := h.r.change(ctx, func(st *teamState) error {
		all := st.objectField("connectors")
		taken := map[string]bool{}
		for existing := range all {
			taken[existing] = true
		}
		id = connectors.CustomID(name, taken, h.catalog())
		all[id] = object{"custom": custom, "connectedAt": h.r.now()}
		st.touch("connectors")
		return nil
	}); err != nil {
		return nil, err
	}
	h.sync(true)
	return h.view(), nil
}

// loopbackAdd is connector-add's address check: http://localhost or 127.x.
func loopbackAdd(address string) bool {
	lower := strings.ToLower(address)
	return strings.HasPrefix(lower, "http://localhost") || strings.HasPrefix(lower, "http://127.")
}

// --- accounts ---------------------------------------------------------------------

// githubLogin asks GitHub who a token belongs to; any token GitHub accepts passes.
func (h *connectorHub) githubLogin(ctx context.Context, token string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, connectorCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(h.githubAPI, "/")+"/user", nil)
	if err != nil {
		return "", connectors.Message("Could not reach GitHub")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "godbot")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := h.http.Do(req)
	if err != nil {
		return "", connectors.Message("Could not reach GitHub")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", errors.New("GitHub did not accept this token")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	var user struct {
		Login *string `json:"login"`
	}
	if json.NewDecoder(resp.Body).Decode(&user) != nil || user.Login == nil {
		return "", errors.New("GitHub did not say who this token belongs to")
	}
	return *user.Login, nil
}

// readAccount reads the account name after sign-in (the catalog's whoami).
func (h *connectorHub) readAccount(ctx context.Context, entry connectorEntry, token string) (string, bool) {
	if entry.Whoami == nil {
		return "", false
	}
	if entry.ID == "github" {
		login, err := h.githubLogin(ctx, token)
		return login, err == nil
	}
	ctx, cancel := context.WithTimeout(ctx, connectorCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, entry.Whoami.URL, nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.http.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", false
	}
	var body map[string]any
	if json.NewDecoder(resp.Body).Decode(&body) != nil {
		return "", false
	}
	name, ok := body[entry.Whoami.Field].(string)
	return name, ok
}

// --- OAuth sign-in --------------------------------------------------------------------

// pendingSignIn is a sign-in waiting for the user.
type pendingSignIn struct {
	kind      string // browser or device
	discovery *connectors.Discovery
	listener  net.Listener
	server    *http.Server
	fixed     bool
	redirect  string
	verifier  string
	state     string
	client    connectors.ClientInfo
	device    connectors.Device
	interval  time.Duration
	row       object
	timer     *time.Timer
	cancel    context.CancelFunc
	endOnce   sync.Once
}

func (p *pendingSignIn) end() {
	p.endOnce.Do(func() {
		if p.timer != nil {
			p.timer.Stop()
		}
		if p.cancel != nil {
			p.cancel()
		}
		if p.server != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = p.server.Shutdown(ctx)
			cancel()
		}
	})
}

// endPending ends a sign-in; status (nil clears it) is what the row shows next.
func (h *connectorHub) endPending(id string, status *connectorStatus) {
	h.mu.Lock()
	pending := h.pendings[id]
	delete(h.pendings, id)
	h.mu.Unlock()
	if pending != nil {
		pending.end()
	}
	h.setStatus(id, status)
}

func randomState() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

// beginSignIn starts an OAuth sign-in: GitHub's device flow when its client is
// known, else the MCP browser flow from the server's own metadata.
func (h *connectorHub) beginSignIn(ctx context.Context, entry connectorEntry) error {
	if entry.Auth.Kind != "oauth" {
		return refused("This connector does not sign in")
	}
	h.endPending(entry.ID, &connectorStatus{state: "connecting"})
	fail := func(err error) error {
		h.endPending(entry.ID, &connectorStatus{state: "error", err: h.reason(err)})
		return nil
	}
	if entry.Auth.Client != nil && entry.Auth.Client.DeviceFlow {
		if err := h.startDeviceFlow(ctx, entry); err != nil {
			return fail(err)
		}
		return nil
	}
	remote := entry.RemoteURL()
	if remote == "" {
		return fail(connectors.Message("This connector has no server address"))
	}
	discovery, err := h.oauth.Discover(ctx, remote)
	if err != nil {
		return fail(err)
	}
	if discovery.Metadata == nil {
		return fail(connectors.Message("This service does not publish OAuth sign-in metadata"))
	}
	if err := h.saveConnector(ctx, entry.ID, object{"oauth": object{"authorizationServerUrl": discovery.AuthorizationServerURL,
		"resource": discovery.Resource, "scope": nilIfEmpty(discovery.Scope)}}); err != nil {
		return fail(err)
	}
	if err := h.startBrowserFlow(ctx, entry, &pendingSignIn{discovery: &discovery}); err != nil {
		return fail(err)
	}
	return nil
}

func nilIfEmpty(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// loopback starts the sign-in's callback server: the fixed port first (a
// client-metadata document names it), else a random one.
func (h *connectorHub) loopback(id string) (net.Listener, *http.Server, bool, string, error) {
	fixed := true
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", connectors.FixedCallbackPort))
	if err != nil {
		fixed = false
		if listener, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return nil, nil, false, "", err
		}
	}
	port := listener.Addr().(*net.TCPAddr).Port
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/callback" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><title>Signed in</title><p style="font-family:sans-serif;margin:3em;text-align:center">Signed in — you can close this tab and go back to Godbot.</p>`))
		query := req.URL.Query()
		go h.completeBrowser(id, callbackResult{code: query.Get("code"), state: query.Get("state"), hasState: query.Has("state"),
			iss: query.Get("iss"), err: query.Get("error"), description: query.Get("error_description")})
	})}
	go func() { _ = server.Serve(listener) }()
	return listener, server, fixed, fmt.Sprintf("http://127.0.0.1:%d/callback", port), nil
}

type callbackResult struct {
	code, state, iss, err, description string
	hasState                           bool
}

// startBrowserFlow resolves the client and makes the authorization address.
func (h *connectorHub) startBrowserFlow(ctx context.Context, entry connectorEntry, pending *pendingSignIn) error {
	if pending.listener == nil {
		listener, server, fixed, redirect, err := h.loopback(entry.ID)
		if err != nil {
			return err
		}
		pending.listener, pending.server, pending.fixed, pending.redirect = listener, server, fixed, redirect
	}
	h.mu.Lock()
	h.pendings[entry.ID] = pending
	h.mu.Unlock()
	saved := obj(h.saved()[entry.ID])
	var stored *connectors.StoredClient
	if client := obj(saved["client"]); client != nil {
		stored = &connectors.StoredClient{}
		_ = json.Unmarshal(mustJSON(client), stored)
		stored.ClientSecret, _ = h.r.secretValue(connectors.ClientSecret(entry.ID))
	}
	catalogClient := ""
	if entry.Auth.Client != nil {
		catalogClient = entry.Auth.Client.ID
	}
	persist := func(client connectors.StoredClient) error {
		if client.ClientSecret != "" {
			if err := h.writeSecret(ctx, connectors.ClientSecret(entry.ID), client.ClientSecret, entry.Name+" connector"); err != nil {
				return err
			}
		}
		var row object
		_ = decode(mustJSON(client), &row)
		return h.saveConnector(ctx, entry.ID, object{"client": row})
	}
	client, via, ok, err := h.oauth.ResolveClient(ctx, catalogClient, *pending.discovery, pending.redirect, pending.fixed, stored, persist)
	if err != nil {
		h.endPending(entry.ID, &connectorStatus{state: "error", err: h.reason(err)})
		return err
	}
	if !ok {
		h.setStatus(entry.ID, &connectorStatus{state: "needs-client"})
		return nil
	}
	if via != "dcr" {
		if err := h.saveConnector(ctx, entry.ID, object{"client": object{"via": via, "clientId": client.ID}}); err != nil {
			return err
		}
	}
	state := randomState()
	address, verifier, err := connectors.BeginBrowser(*pending.discovery, client, pending.redirect, state)
	if err != nil {
		h.endPending(entry.ID, &connectorStatus{state: "error", err: h.reason(err)})
		return err
	}
	h.mu.Lock()
	pending.kind, pending.verifier, pending.state, pending.client = "browser", verifier, state, client
	pending.row = object{"kind": "browser", "url": address}
	if pending.timer != nil {
		pending.timer.Stop()
	}
	id := entry.ID
	pending.timer = time.AfterFunc(connectorSignInTimeout, func() { h.expire(id, pending) })
	h.mu.Unlock()
	h.setStatus(entry.ID, &connectorStatus{state: "connecting"})
	return nil
}

func (h *connectorHub) expire(id string, pending *pendingSignIn) {
	h.mu.Lock()
	current := h.pendings[id] == pending
	h.mu.Unlock()
	if current {
		h.endPending(id, &connectorStatus{state: "off", err: "Sign-in timed out"})
	}
}

// completeBrowser takes the authorization answer (the callback or a pasted
// address) and trades it for tokens.
func (h *connectorHub) completeBrowser(id string, result callbackResult) {
	h.mu.Lock()
	pending := h.pendings[id]
	h.mu.Unlock()
	if pending == nil || pending.kind != "browser" {
		return
	}
	fail := func(err error) { h.endPending(id, &connectorStatus{state: "error", err: h.reason(err)}) }
	if result.err != "" {
		if result.description != "" {
			fail(errors.New(result.description))
		} else {
			fail(errors.New(result.err))
		}
		return
	}
	if result.state != pending.state {
		fail(connectors.Message("The sign-in answer did not match this attempt (state mismatch). Try again."))
		return
	}
	entry, ok := h.entryFor(h.saved(), id)
	if !ok {
		fail(connectors.Message("No such connector"))
		return
	}
	ctx := h.r.ctx
	tokens, err := h.oauth.Exchange(ctx, *pending.discovery, pending.client, result.code, pending.verifier, pending.redirect, result.iss)
	if err != nil {
		fail(err)
		return
	}
	h.endPending(id, nil)
	if err := h.finishTokens(ctx, entry, tokens); err != nil {
		h.setStatus(id, &connectorStatus{state: "error", err: h.reason(err)})
		return
	}
	h.sync(true)
}

// finishTokens keeps the tokens and the account.
func (h *connectorHub) finishTokens(ctx context.Context, entry connectorEntry, tokens connectors.Tokens) error {
	if err := h.writeSecret(ctx, connectors.TokenSecret(entry.ID), tokens.AccessToken, entry.Name+" connector"); err != nil {
		return err
	}
	if tokens.RefreshToken != "" {
		_ = h.writeSecret(ctx, connectors.RefreshSecret(entry.ID), tokens.RefreshToken, entry.Name+" connector")
	}
	patch := object{"connectedAt": h.r.now(), "tokenExpiresAt": nil, "account": nil}
	if name, ok := h.readAccount(ctx, entry, tokens.AccessToken); ok {
		patch["account"] = name
	}
	if tokens.ExpiresIn != nil {
		patch["tokenExpiresAt"] = h.r.now() + int64(*tokens.ExpiresIn*1000)
	}
	return h.saveConnector(ctx, entry.ID, patch)
}

// signInCode is connector-sign-in-code: the code or the whole address the
// browser ended on, pasted when the callback never came back.
func (h *connectorHub) signInCode(_ context.Context, entry connectorEntry, body object) (any, error) {
	h.mu.Lock()
	pending := h.pendings[entry.ID]
	h.mu.Unlock()
	if pending == nil || pending.kind != "browser" {
		return nil, refused("No sign-in is waiting")
	}
	input := strings.TrimSpace(firstString(body["input"], body["code"]))
	if input == "" {
		return nil, refused("Paste the address or the code")
	}
	code, iss := input, ""
	lower := strings.ToLower(input)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		parsed, err := url.Parse(input)
		if err != nil {
			return nil, refused("Paste the address or the code")
		}
		query := parsed.Query()
		code, iss = query.Get("code"), query.Get("iss")
		if query.Get("state") != pending.state {
			return nil, refused("This address is not from this sign-in attempt (state mismatch). Copy the whole address again.")
		}
	}
	if code == "" {
		return nil, refused("The address has no code")
	}
	h.completeBrowser(entry.ID, callbackResult{code: code, state: pending.state, iss: iss})
	return h.view(), nil
}

// startDeviceFlow is GitHub's device sign-in.
func (h *connectorHub) startDeviceFlow(ctx context.Context, entry connectorEntry) error {
	clientID := ""
	if entry.Auth.Client != nil {
		clientID = entry.Auth.Client.ID
	}
	if clientID == "" {
		return connectors.Message("Set GODBOT_GITHUB_OAUTH_CLIENT_ID to enable device sign-in, or paste a GitHub token.")
	}
	device, err := h.oauth.DeviceBegin(ctx, clientID, strings.Join(entry.Auth.Scopes, " "), h.device)
	if err != nil {
		return err
	}
	pollCtx, cancel := context.WithCancel(h.r.ctx)
	pending := &pendingSignIn{kind: "device", device: device, interval: time.Duration(device.Interval) * time.Second, cancel: cancel,
		row: object{"kind": "device", "userCode": device.UserCode, "verificationUri": device.VerificationURI, "expiresAt": device.ExpiresAt.UnixMilli()}}
	h.mu.Lock()
	h.pendings[entry.ID] = pending
	h.mu.Unlock()
	go h.pollDevice(pollCtx, entry, clientID, pending)
	return nil
}

func (h *connectorHub) pollDevice(ctx context.Context, entry connectorEntry, clientID string, pending *pendingSignIn) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pending.interval):
		}
		h.mu.Lock()
		current := h.pendings[entry.ID] == pending
		h.mu.Unlock()
		if !current {
			return
		}
		if time.Now().After(pending.device.ExpiresAt) {
			h.expire(entry.ID, pending)
			return
		}
		state, token, err := h.oauth.DevicePoll(ctx, clientID, pending.device, h.device)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			h.endPending(entry.ID, &connectorStatus{state: "error", err: h.reason(err)})
			return
		case state == "done":
			h.endPending(entry.ID, nil)
			if err := h.writeSecret(h.r.ctx, connectors.TokenSecret(entry.ID), token, entry.Name+" connector"); err != nil {
				h.setStatus(entry.ID, &connectorStatus{state: "error", err: h.reason(err)})
				return
			}
			patch := object{"connectedAt": h.r.now()}
			if name, ok := h.readAccount(h.r.ctx, entry, token); ok {
				patch["account"] = name
			}
			_ = h.saveConnector(h.r.ctx, entry.ID, patch)
			h.sync(true)
			return
		case state == "slow_down":
			pending.interval += 5 * time.Second
		}
	}
}

// --- token refresh ----------------------------------------------------------------------

type refreshJob struct {
	done chan struct{}
	ok   bool
}

// refresh trades the refresh token after a 401, one at a time per connector.
func (h *connectorHub) refresh(ctx context.Context, id string) bool {
	h.mu.Lock()
	if job := h.refreshes[id]; job != nil {
		h.mu.Unlock()
		select {
		case <-job.done:
			return job.ok
		case <-ctx.Done():
			return false
		}
	}
	job := &refreshJob{done: make(chan struct{})}
	h.refreshes[id] = job
	h.mu.Unlock()
	job.ok = h.runRefresh(context.WithoutCancel(ctx), id)
	h.mu.Lock()
	delete(h.refreshes, id)
	h.mu.Unlock()
	close(job.done)
	return job.ok
}

func (h *connectorHub) runRefresh(ctx context.Context, id string) bool {
	saved := obj(h.saved()[id])
	client := obj(saved["client"])
	path := firstString(client["via"])
	if path == "" {
		path = "inferred"
	}
	refreshToken, hasRefresh := h.r.secretValue(connectors.RefreshSecret(id))
	stored := obj(saved["oauth"])
	if !hasRefresh || stored == nil {
		h.setStatus(id, &connectorStatus{state: "needs-sign-in"})
		h.r.warn("godbot: connector %s token refresh failed (client: %s; missing refresh token or OAuth metadata)", id, path)
		return false
	}
	discovery := h.oauth.Rediscover(ctx, connectors.Discovery{AuthorizationServerURL: str(stored["authorizationServerUrl"]),
		Resource: str(stored["resource"]), Scope: str(stored["scope"])})
	via := str(client["via"])
	clientID := str(client["clientId"])
	if clientID == "" {
		entry, _ := h.entryFor(h.saved(), id)
		switch {
		case via == "catalog" && entry.Auth.Client != nil:
			clientID = entry.Auth.Client.ID
		case via != "catalog" && discovery.Metadata != nil && discovery.Metadata.ClientIDMetadataDocument:
			clientID = h.oauth.CIMDClientID
		}
	}
	clientVia := via
	if clientVia == "" {
		clientVia = "cimd"
		if str(client["clientId"]) != "" {
			clientVia = "manual"
		}
		if clientID != "" {
			path = "inferred/" + clientVia
		}
	}
	if clientID == "" {
		h.setStatus(id, &connectorStatus{state: "needs-sign-in"})
		h.r.warn("godbot: connector %s token refresh failed (client: %s; no OAuth client)", id, path)
		return false
	}
	info := connectors.ClientInfo{ID: clientID}
	if secret, ok := h.r.secretValue(connectors.ClientSecret(id)); ok && clientVia != "cimd" {
		info.Secret = secret
	}
	tokens, err := h.oauth.Refresh(ctx, discovery, info, refreshToken)
	if err != nil {
		if connectors.InvalidGrant(err) {
			h.setStatus(id, &connectorStatus{state: "needs-sign-in", err: "Sign in again"})
			h.r.warn("godbot: connector %s token refresh failed (client: %s; invalid_grant)", id, path)
		} else {
			h.setStatus(id, &connectorStatus{state: "error", err: h.reason(err)})
			h.r.warn("godbot: connector %s token refresh failed (client: %s; refresh error)", id, path)
		}
		return false
	}
	entry, _ := h.entryFor(h.saved(), id)
	purpose := firstString(entry.Name, id) + " connector"
	if err := h.writeSecret(ctx, connectors.TokenSecret(id), tokens.AccessToken, purpose); err != nil {
		h.setStatus(id, &connectorStatus{state: "error", err: h.reason(err)})
		return false
	}
	if tokens.RefreshToken != "" && tokens.RefreshToken != refreshToken {
		// Rotation: the old refresh token stays if this write fails.
		_ = h.writeSecret(ctx, connectors.RefreshSecret(id), tokens.RefreshToken, purpose)
	}
	nextClient := cloneObject(client)
	if nextClient == nil {
		nextClient = object{}
	}
	nextClient["via"], nextClient["clientId"] = clientVia, clientID
	patch := object{"client": nextClient, "tokenExpiresAt": nil}
	if tokens.ExpiresIn != nil {
		patch["tokenExpiresAt"] = h.r.now() + int64(*tokens.ExpiresIn*1000)
	}
	_ = h.saveConnector(ctx, id, patch)
	h.setStatus(id, nil)
	h.r.warn("godbot: connector %s token refresh succeeded (client: %s)", id, path)
	return true
}

// --- import from other apps ---------------------------------------------------------------

type importFile struct{ source, key, path string }

// importFiles are the MCP configurations of Claude Desktop, Cursor and VS Code.
func (h *connectorHub) importFiles() []importFile {
	home, err := h.userHome()
	if err != nil || home == "" {
		return nil
	}
	claude := filepath.Join(home, ".config", "Claude", "claude_desktop_config.json")
	vscode := filepath.Join(home, ".config", "Code", "User", "mcp.json")
	if h.goos == "darwin" {
		claude = filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json")
		vscode = filepath.Join(home, "Library", "Application Support", "Code", "User", "mcp.json")
	}
	return []importFile{{"claude", "mcpServers", claude}, {"cursor", "mcpServers", filepath.Join(home, ".cursor", "mcp.json")},
		{"vscode", "servers", vscode}}
}

// importServers reads each file's servers, in file order.
func (h *connectorHub) importServers(each func(file importFile, name string, spec object)) {
	for _, file := range h.importFiles() {
		raw, err := os.ReadFile(file.path)
		if err != nil {
			continue
		}
		var parsed object
		if decode(raw, &parsed) != nil {
			continue
		}
		servers := obj(parsed[file.key])
		if servers == nil {
			continue
		}
		names := make([]string, 0, len(servers))
		for name := range servers {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if spec := obj(servers[name]); spec != nil {
				each(file, name, spec)
			}
		}
	}
}

func specAddress(spec object) (string, bool) {
	if address, ok := spec["url"].(string); ok {
		return address, true
	}
	address, ok := spec["serverUrl"].(string)
	return address, ok
}

func keysOf(value any) []any {
	out := []any{}
	for key := range obj(value) {
		out = append(out, key)
	}
	slices.SortFunc(out, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
	return out
}

// importScan lists the servers other apps have, with the names (never the
// values) of their variables and headers.
func (h *connectorHub) importScan() []any {
	found := []any{}
	h.importServers(func(file importFile, name string, spec object) {
		address, hasURL := specAddress(spec)
		command, hasCommand := spec["command"].(string)
		if !hasURL && !hasCommand {
			return
		}
		row := object{"source": file.source, "name": name, "envNames": keysOf(spec["env"]), "headersNames": keysOf(spec["headers"])}
		if hasURL {
			row["url"] = address
		} else {
			args := []any{}
			for _, arg := range listOf(spec["args"]) {
				if text, ok := arg.(string); ok {
					args = append(args, text)
				}
			}
			row["command"], row["args"] = command, args
		}
		found = append(found, row)
	})
	return found
}

// importPick adds the servers picked: their header and variable values become
// secrets, referenced as $DSH_SECRET_<NAME>.
func (h *connectorHub) importPick(ctx context.Context, items any) (any, error) {
	wanted := map[string]bool{}
	for _, item := range listOf(items) {
		row := obj(item)
		wanted[str(row["source"])+":"+str(row["name"])] = true
	}
	created := []any{}
	var failure error
	h.importServers(func(file importFile, name string, spec object) {
		if failure != nil || !wanted[file.source+":"+name] {
			return
		}
		var id string
		_ = h.r.change(ctx, func(st *teamState) error {
			taken := map[string]bool{}
			for existing := range obj(st.fields["connectors"]) {
				taken[existing] = true
			}
			id = connectors.CustomID(name, taken, h.catalog())
			return nil
		})
		custom := object{"name": name}
		if address, ok := specAddress(spec); ok {
			custom["url"] = address
			headers := object{}
			for header, raw := range obj(spec["headers"]) {
				secret := connectors.EnvSecret(id, "HEAD_"+header)
				if err := h.writeSecret(ctx, secret, fmt.Sprint(raw), name+" connector"); err != nil {
					failure = err
					return
				}
				headers[header] = "$DSH_SECRET_" + secret
			}
			custom["headers"] = headers
		} else if command, ok := spec["command"].(string); ok {
			custom["command"] = command
			args := []any{}
			for _, arg := range listOf(spec["args"]) {
				args = append(args, fmt.Sprint(arg))
			}
			custom["args"] = args
			env := object{}
			for variable, raw := range obj(spec["env"]) {
				secret := connectors.EnvSecret(id, variable)
				if err := h.writeSecret(ctx, secret, fmt.Sprint(raw), name+" connector"); err != nil {
					failure = err
					return
				}
				env[variable] = "$DSH_SECRET_" + secret
			}
			custom["env"] = env
		} else {
			return
		}
		if err := h.saveConnector(ctx, id, object{"custom": custom, "connectedAt": h.r.now()}); err != nil {
			failure = err
			return
		}
		created = append(created, id)
	})
	if failure != nil {
		return nil, failure
	}
	h.sync(true)
	return object{"view": h.view(), "created": created}, nil
}

// --- request cards (request_connector) -----------------------------------------------------

// settleRequests answers the cards waiting for a connector that just connected.
func (h *connectorHub) settleRequests(id string) {
	entry, _ := h.entryFor(h.saved(), id)
	name := firstString(entry.Name, id)
	type note struct{ botID, text, askedIn string }
	var notes []note
	_ = h.r.change(h.r.ctx, func(st *teamState) error {
		changed := false
		for botID, list := range obj(st.fields["connectorRequests"]) {
			for _, request := range objects(list) {
				if str(request["status"]) != "pending" || str(request["connectorId"]) != id {
					continue
				}
				request["status"], request["settledAt"] = "connected", h.r.now()
				changed = true
				notes = append(notes, note{botID, "The user connected " + name + ". Its tools are available as mcp__" + id +
					"__* now. Carry on with what you needed it for.", str(request["sessionId"])})
			}
		}
		if changed {
			st.touch("connectorRequests")
		}
		return nil
	})
	for _, n := range notes {
		h.tell(n.botID, n.text, n.askedIn)
	}
}

// tell delivers a note to the conversation that showed the card, wherever it
// goes on now, else to the Bot's current chat.
func (h *connectorHub) tell(botID, text, askedIn string) {
	var sessionID string
	var exists bool
	h.r.read(func(st *teamState) {
		if bot := st.bot(botID); bot != nil {
			exists = true
			sessionID = liveConversationHead(bot, askedIn)
		}
	})
	if !exists || h.r.engine == nil {
		return
	}
	if _, err := h.r.engine.Deliver(h.r.ctx, turns.Delivery{To: botID, Text: text, Role: "connector", SessionID: sessionID}); err != nil {
		h.r.warn("godbot: connector note to %s failed: %s", botID, err)
	}
}

// cancelRequest is connector-request-cancel: the user dismissed a card.
func (h *connectorHub) cancelRequest(ctx context.Context, requestID string) (any, error) {
	var botID, connectorID, askedIn string
	err := h.r.change(ctx, func(st *teamState) error {
		for owner, list := range obj(st.fields["connectorRequests"]) {
			for _, request := range objects(list) {
				if str(request["id"]) != requestID {
					continue
				}
				if str(request["status"]) != "pending" {
					return refused("This request was already answered")
				}
				request["status"], request["settledAt"] = "canceled", h.r.now()
				botID, connectorID, askedIn = owner, str(request["connectorId"]), str(request["sessionId"])
				st.touch("connectorRequests")
				return nil
			}
		}
		return refused("This request is gone")
	})
	if err != nil {
		return nil, err
	}
	entry, _ := h.entryFor(h.saved(), connectorID)
	h.tell(botID, "The user dismissed your request to connect "+firstString(entry.Name, connectorID)+
		". Carry on without it, or tell the user what you cannot do without it.", askedIn)
	return true, nil
}
