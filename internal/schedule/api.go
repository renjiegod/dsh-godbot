// The automation API: owner-issued grants (bearer tokens with run, inspect and
// export scopes), HMAC-signed webhooks and GitHub event sources that start Bot
// task runs, idempotent run receipts, and the loopback HTTP listener a CI runner
// or the godbot CLI calls. Ported from Godbot 0.2.71 src/host/automation-api.js
// and src/host/automation-runs.js; the wire contract is
// contracts/automation-http.json. See THIRD_PARTY_NOTICES.

package schedule

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/renjiegod/godbot/internal/store"
)

const (
	maxRequestSize     = 256 * 1024
	grantCollection    = "automationGrants"
	hookCollection     = "automationHooks"
	requestCollection  = "automationRequests"
	settingsCollection = "automationSettings"
)

var scopes = []string{"run", "inspect", "export"}

// StatusError is an automation failure with its HTTP status.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string { return e.Message }

func statusErr(status int, message string) error { return &StatusError{status, message} }

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func newSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// API is the automation surface.
type API struct {
	s      *Scheduler
	github *GitHub

	// submit serializes run submissions so one request id makes one run.
	submit sync.Mutex

	mu          sync.Mutex
	server      *http.Server
	url         string
	listenError string
}

func newAPI(s *Scheduler) *API {
	a := &API{s: s}
	a.github = &GitHub{a: a, polls: map[string]chan struct{}{}}
	return a
}

// GitHub is the GitHub event sources.
func (a *API) GitHub() *GitHub { return a.github }

// --- records ----------------------------------------------------------------------

func (a *API) records(ctx context.Context, collection string) []map[string]any {
	rows, err := a.s.cfg.Home.ReadRecords(ctx, collection)
	out := []map[string]any{}
	if err != nil {
		return out
	}
	for _, row := range rows {
		var doc map[string]any
		if json.Unmarshal(row.Data, &doc) == nil && doc != nil {
			out = append(out, doc)
		}
	}
	return out
}

func (a *API) record(ctx context.Context, collection, id string) map[string]any {
	raw, ok, err := a.s.cfg.Home.ReadRecord(ctx, collection, id)
	if err != nil || !ok {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	return doc
}

func (a *API) put(ctx context.Context, collection string, doc map[string]any) error {
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return a.s.cfg.Home.Write(ctx, func(w *store.WriteTx) error { return w.PutRecord(collection, str(doc["id"]), data) })
}

func publicGrant(row map[string]any) map[string]any {
	return pick(row, "id", "label", "teamId", "targetId", "scopes", "createdAt", "revoked")
}

func publicHook(row map[string]any) map[string]any {
	out := pick(row, "id", "teamId", "label", "ownerId", "title", "criteria", "paused")
	if row["checkOnly"] == true {
		out["checkOnly"] = true
	}
	if snapshot := obj(row["workflowSnapshot"]); snapshot != nil {
		out["workflowId"], out["workflowName"], out["workflowRevision"] = snapshot["id"], snapshot["name"], snapshot["revision"]
	}
	return out
}

func pick(row map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, key := range keys {
		if value, ok := row[key]; ok {
			out[key] = value
		}
	}
	return out
}

func (a *API) newRecord(fields map[string]any) map[string]any {
	row := map[string]any{"id": a.s.cfg.NewID(), "createdAt": isoNow(a.s)}
	for key, value := range fields {
		row[key] = value
	}
	return row
}

// --- owner actions ------------------------------------------------------------------

// Owner serves the automation.* owner actions of godbot/dispatch other than the
// setup and routine pages.
func (a *API) Owner(ctx context.Context, req map[string]any) (any, error) {
	action := str(req["action"])
	switch {
	case strings.HasPrefix(action, "automation.people."):
		if a.s.cfg.People == nil {
			return nil, refuse("Shared workspaces are not available on this Godbot host yet.")
		}
		return a.s.cfg.People.Owner(ctx, req)
	case strings.HasPrefix(action, "automation.github"):
		return a.github.Owner(ctx, req)
	case action == "automation.fullReview":
		full, ok := a.s.cfg.Runs.(FullTeam)
		if !ok {
			return nil, refuse("Full-team CI runs are not available on this Godbot host yet.")
		}
		return full.ReviewFull(ctx, req)
	}
	switch action {
	case "automation.list":
		a.mu.Lock()
		url, listenError := a.url, a.listenError
		a.mu.Unlock()
		grants, hooks := []any{}, []any{}
		for _, row := range a.records(ctx, grantCollection) {
			if str(row["teamId"]) == TeamID {
				grants = append(grants, publicGrant(row))
			}
		}
		for _, row := range a.records(ctx, hookCollection) {
			if str(row["teamId"]) == TeamID {
				hooks = append(hooks, publicHook(row))
			}
		}
		reviews := []any{}
		if full, ok := a.s.cfg.Runs.(FullTeam); ok {
			reviews = full.FullReviews(ctx)
		}
		out := map[string]any{"targets": a.s.cfg.Team.Targets(), "reviews": reviews, "sources": a.github.list(ctx),
			"grants": grants, "hooks": hooks}
		if url != "" {
			out["url"] = url
		}
		if listenError != "" {
			out["listenError"] = listenError
		}
		return out, nil
	case "automation.grant":
		var asked []string
		for _, scope := range listOf(req["scopes"]) {
			name, ok := scope.(string)
			if !ok || !slices.Contains(scopes, name) {
				return nil, statusErr(400, "Choose valid scopes")
			}
			if !slices.Contains(asked, name) {
				asked = append(asked, name)
			}
		}
		if len(asked) == 0 {
			return nil, statusErr(400, "Choose valid scopes")
		}
		label := strings.TrimSpace(str(req["label"]))
		if label == "" {
			return nil, refuse("Name is required")
		}
		url, err := a.Start(ctx)
		if err != nil {
			return nil, err
		}
		var targetID any
		if id := str(req["targetId"]); id != "" {
			if !slices.ContainsFunc(a.s.cfg.Team.Targets(), func(t map[string]any) bool { return str(t["id"]) == id }) {
				return nil, statusErr(404, "No accessible bound Bot or group for this target")
			}
			targetID = id
		}
		token := newSecret()
		row := a.newRecord(map[string]any{"label": label, "teamId": TeamID, "scopes": asked,
			"hash": sha256Hex([]byte(token)), "revoked": false})
		if targetID != nil {
			row["targetId"] = targetID
		}
		if err := a.put(ctx, grantCollection, row); err != nil {
			return nil, err
		}
		out := publicGrant(row)
		out["url"], out["token"] = url, str(row["id"])+"."+token
		return out, nil
	case "automation.revoke":
		row := a.record(ctx, grantCollection, str(req["id"]))
		if row == nil || str(row["teamId"]) != TeamID {
			return nil, statusErr(404, "Unknown grant")
		}
		row["revoked"] = true
		if err := a.put(ctx, grantCollection, row); err != nil {
			return nil, err
		}
		return publicGrant(row), nil
	case "automation.hook":
		fields, err := a.workFields(ctx, req, "Task template")
		if err != nil {
			return nil, err
		}
		label := strings.TrimSpace(str(req["label"]))
		if label == "" {
			return nil, refuse("Name is required")
		}
		url, err := a.Start(ctx)
		if err != nil {
			return nil, err
		}
		fields["label"], fields["teamId"], fields["key"], fields["paused"] = label, TeamID, newSecret(), false
		row := a.newRecord(fields)
		if err := a.put(ctx, hookCollection, row); err != nil {
			return nil, err
		}
		out := publicHook(row)
		out["url"], out["secret"] = url+"/hooks/"+str(row["id"]), row["key"]
		return out, nil
	case "automation.pauseHook":
		row := a.record(ctx, hookCollection, str(req["id"]))
		paused, ok := req["paused"].(bool)
		if row == nil || str(row["teamId"]) != TeamID || !ok {
			return nil, statusErr(400, "Unknown hook or pause state")
		}
		row["paused"] = paused
		if err := a.put(ctx, hookCollection, row); err != nil {
			return nil, err
		}
		return publicHook(row), nil
	}
	return nil, statusErr(400, "Unknown automation action")
}

// workFields reads what an event source starts: a pinned workflow revision, or
// a task for a Bot with its title and acceptance criteria.
func (a *API) workFields(ctx context.Context, req map[string]any, titleLabel string) (map[string]any, error) {
	fields := map[string]any{}
	var snapshot map[string]any
	if id := str(req["workflowId"]); id != "" {
		var err error
		if snapshot, err = a.s.Routines.PinWorkflow(ctx, id, req["workflowRevision"]); err != nil {
			return nil, err
		}
		fields["ownerId"], fields["workflowSnapshot"] = nil, snapshot
	} else {
		owner, ok := a.s.cfg.Team.Member(str(req["ownerId"]))
		if !ok {
			return nil, refuse("Member does not belong to this team")
		}
		fields["ownerId"] = owner
	}
	title := strings.TrimSpace(str(req["title"]))
	if title == "" {
		return nil, refuse(titleLabel + " is required")
	}
	fields["title"] = title
	criteria := strings.TrimSpace(str(req["criteria"]))
	if snapshot == nil && criteria == "" {
		return nil, refuse("Acceptance criteria is required")
	}
	fields["criteria"] = criteria
	if req["checkOnly"] == true {
		fields["checkOnly"] = true
	}
	return fields, nil
}

// --- runs ---------------------------------------------------------------------------

// Principal starts runs: a grant, a webhook, a GitHub source or a routine.
type Principal struct {
	ID               string
	CheckOnly        bool
	WorkflowSnapshot map[string]any
}

func principalOf(row map[string]any) Principal {
	return Principal{ID: str(row["id"]), CheckOnly: row["checkOnly"] == true, WorkflowSnapshot: obj(row["workflowSnapshot"])}
}

// SubmitRun starts one run per (principal, request id): a repeated request
// with the same input answers the first run, different input is refused
// (automation-runs.js submitRun).
func (a *API) SubmitRun(ctx context.Context, p Principal, requestID string, input map[string]any, eventHash, kind string) (map[string]any, error) {
	if a.s.stopping() {
		return nil, statusErr(503, "Host is stopping")
	}
	if strings.TrimSpace(requestID) == "" || len(requestID) > 256 {
		return nil, statusErr(400, "A request ID of 1 to 256 characters is required")
	}
	pinned := map[string]any(nil)
	if eventHash != "" {
		pinned = p.WorkflowSnapshot
	}
	_, hasWorkflow := input["workflowId"]
	_, hasRevision := input["revision"]
	workflow := pinned != nil || hasWorkflow || hasRevision
	if workflow && pinned == nil {
		revision, ok := wholeNumber(input["revision"])
		extra := false
		for key := range input {
			extra = extra || !slices.Contains([]string{"workflowId", "revision", "requestId"}, key)
		}
		if extra || !ok || revision < 1 || strings.TrimSpace(str(input["workflowId"])) == "" {
			return nil, statusErr(400, "A workflow run takes only workflowId, a positive integer revision and requestId")
		}
	}
	title := strings.TrimSpace(str(input["title"]))
	criteria := strings.TrimSpace(str(input["criteria"]))
	if !workflow {
		if title == "" {
			return nil, statusErr(400, "Task title is required")
		}
		if criteria == "" {
			return nil, statusErr(400, "Acceptance criteria is required")
		}
	}
	if owner, ok := input["ownerId"]; ok && owner != nil {
		if _, ok := owner.(string); !ok {
			return nil, statusErr(400, "Invalid member")
		}
	}
	workflowID, workflowRevision := str(input["workflowId"]), any(input["revision"])
	if pinned != nil {
		workflowID, workflowRevision = str(pinned["id"]), pinned["revision"]
	}
	var printed string
	if workflow {
		parts := []any{"workflow", workflowID, workflowRevision}
		if pinned != nil {
			parts = append(parts, "event", eventHash)
		}
		printed = jsJSON(parts)
	} else {
		var owner, event any
		if v, ok := input["ownerId"]; ok {
			owner = v
		}
		if eventHash != "" {
			event = eventHash
		}
		printed = jsJSON([]any{owner, title, criteria, event})
	}
	fingerprint := sha256Hex([]byte(printed))
	receiptID := jsJSON([]any{p.ID, requestID})
	answer := func(runID string) map[string]any {
		out := map[string]any{"runId": runID, "teamId": TeamID}
		if workflow {
			out["workflowId"], out["workflowRevision"] = workflowID, workflowRevision
		}
		return out
	}

	a.submit.Lock()
	defer a.submit.Unlock()
	if previous := a.record(ctx, requestCollection, receiptID); previous != nil {
		if str(previous["fingerprint"]) != fingerprint {
			return nil, statusErr(409, "Request ID already used for different input")
		}
		return answer(str(previous["runId"])), nil
	}
	receipt := func(w *store.WriteTx, runID string) error {
		data, err := json.Marshal(map[string]any{"id": receiptID, "fingerprint": fingerprint, "runId": runID})
		if err != nil {
			return err
		}
		if err := w.PutRecord(requestCollection, receiptID, data); err != nil {
			return err
		}
		a.crashAt("before", requestID)
		return nil
	}
	origin := RunOrigin(kind, p.ID, p.CheckOnly)
	var result RunResult
	var err error
	if workflow {
		snapshot := pinned
		if snapshot == nil {
			saved := a.record(ctx, "workflows", workflowID)
			if saved == nil || str(saved["teamId"]) != TeamID {
				return nil, statusErr(404, "Unknown workflow")
			}
			want, _ := wholeNumber(input["revision"])
			if have, _ := wholeNumber(saved["revision"]); have != want {
				return nil, statusErr(409, "Workflow revision changed. Reload before running it.")
			}
			snapshot = saved
		}
		var event any
		if pinned != nil {
			event = input["event"]
		}
		result, err = a.s.cfg.Runs.StartWorkflow(ctx, WorkflowStart{Snapshot: snapshot, PrincipalID: p.ID,
			Event: event, Origin: origin, Receipt: receipt})
	} else {
		owner := str(input["ownerId"])
		if owner == "" {
			owner = a.s.cfg.Team.Lead()
		}
		var event any
		if eventHash != "" {
			event = input["event"]
		}
		result, err = a.s.cfg.Runs.Assign(ctx, Assignment{PrincipalID: p.ID, OwnerID: owner, Title: title, Criteria: criteria,
			Event: event, Origin: origin, Receipt: receipt})
	}
	if errors.Is(err, ErrRunsUnavailable) {
		return nil, statusErr(503, err.Error())
	}
	if err != nil {
		return nil, err
	}
	a.crashAt("after", requestID)
	return answer(result.RunID), nil
}

// crashAt is the e2e commit gate: the host dies at phase of the request the gate
// file names, the way receipt-crash.mjs stops a Node host at its COMMIT.
func (a *API) crashAt(phase, requestID string) {
	path := a.s.cfg.CommitGate
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var gate struct {
		Phase     string `json:"phase"`
		RequestID string `json:"requestId"`
	}
	if json.Unmarshal(raw, &gate) != nil || gate.Phase != phase || gate.RequestID != requestID {
		return
	}
	_ = os.Remove(path)
	_ = os.WriteFile(path+".observed", []byte(phase), 0o600)
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	select {}
}

// --- the HTTP listener --------------------------------------------------------------

// Start binds the automation listener once: the configured address, else the
// port it used before, else any free loopback port. It answers the base URL.
func (a *API) Start(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.url != "" {
		return a.url, nil
	}
	if a.s.stopping() {
		return "", ErrClosed
	}
	address := a.s.cfg.AutomationListen
	if address == "" {
		port := int64(0)
		if saved := a.record(ctx, settingsCollection, "listener"); saved != nil {
			port, _ = wholeNumber(saved["port"])
		}
		address = "127.0.0.1:" + strconv.FormatInt(port, 10)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		a.listenError = err.Error()
		return "", fmt.Errorf("automation listener: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	a.server = &http.Server{Handler: a, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
	go func() { _ = a.server.Serve(listener) }()
	a.url = "http://" + listener.Addr().String()
	a.listenError = ""
	if err := a.put(ctx, settingsCollection, map[string]any{"id": "listener", "port": port}); err != nil {
		a.s.warn("automation listener port not saved: %s", err)
	}
	return a.url, nil
}

// URL is the listener's base URL, "" before it starts.
func (a *API) URL() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.url
}

// ShareURL is the share site's loopback base URL.
func (a *API) ShareURL() string {
	if address := a.s.cfg.ShareListener; address != "" {
		return "http://" + address
	}
	return a.URL()
}

func isSharePath(path string) bool {
	return path == "/share" || strings.HasPrefix(path, "/share/")
}

// ShareHandler exposes the shared site alone on its dedicated listener.
func (a *API) ShareHandler() http.Handler {
	people := a.s.cfg.People
	if people == nil || a.s.cfg.ShareListener == "" {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isSharePath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		people.ServeHTTP(w, r)
	})
}

// restore starts the listener at host start when one was configured or used.
func (a *API) restore(ctx context.Context) error {
	if a.s.cfg.AutomationListen == "" && a.record(ctx, settingsCollection, "listener") == nil {
		return nil
	}
	_, err := a.Start(ctx)
	return err
}

func (a *API) close() {
	a.mu.Lock()
	server := a.server
	a.mu.Unlock()
	a.github.close()
	if server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}
}

var (
	runPath  = regexp.MustCompile(`^/runs/([a-f0-9-]{36})(/export)?$`)
	hookPath = regexp.MustCompile(`^/hooks/([a-f0-9-]{36})$`)
	bearer   = regexp.MustCompile(`^Bearer ([a-f0-9-]{36})\.([a-f0-9]{64})$`)
	hexSig   = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// ServeHTTP answers the CI runner, the CLI and webhooks.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isSharePath(r.URL.Path) {
		if a.s.cfg.People == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Shared workspaces are not available on this Godbot host yet."})
			return
		}
		if a.s.cfg.ShareListener != "" {
			http.NotFound(w, r)
			return
		}
		a.s.cfg.People.ServeHTTP(w, r)
		return
	}
	status, data, err := a.handle(r)
	if err != nil {
		var se *StatusError
		status = http.StatusBadRequest
		if errors.As(err, &se) {
			status = se.Status
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, status, data)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, jsJSON(value))
}

func readBody(r *http.Request) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxRequestSize+1))
	if err != nil {
		return nil, statusErr(400, "Could not read the request body")
	}
	if len(data) > maxRequestSize {
		return nil, statusErr(413, "Request body too large")
	}
	return data, nil
}

func objectBody(raw []byte) (map[string]any, error) {
	var data any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, statusErr(400, "Invalid JSON")
	}
	doc, ok := data.(map[string]any)
	if !ok || doc == nil {
		return nil, statusErr(400, "Expected a JSON object")
	}
	return doc, nil
}

// grant checks a bearer token and its scope.
func (a *API) grant(ctx context.Context, r *http.Request, scope string) (map[string]any, error) {
	m := bearer.FindStringSubmatch(r.Header.Get("Authorization"))
	var row map[string]any
	if m != nil {
		row = a.record(ctx, grantCollection, m[1])
	}
	if row == nil || row["revoked"] == true ||
		subtle.ConstantTimeCompare([]byte(str(row["hash"])), []byte(sha256Hex([]byte(m[2])))) != 1 {
		return nil, statusErr(401, "Invalid or revoked grant")
	}
	if !slices.ContainsFunc(listOf(row["scopes"]), func(v any) bool { return v == scope }) {
		return nil, statusErr(403, "Grant does not allow "+scope)
	}
	return row, nil
}

func (a *API) handle(r *http.Request) (int, any, error) {
	ctx := r.Context()
	if r.Header.Get("Origin") != "" {
		return 0, nil, statusErr(403, "Browser requests use the DSH owner interface")
	}
	path := r.URL.Path
	if r.Method == http.MethodPost && path == "/runs" {
		raw, err := readBody(r)
		if err != nil {
			return 0, nil, err
		}
		body, err := objectBody(raw)
		if err != nil {
			return 0, nil, err
		}
		grant, err := a.grant(ctx, r, "run")
		if err != nil {
			return 0, nil, err
		}
		if str(grant["targetId"]) != "" {
			_, hasWorkflow := body["workflowId"]
			_, hasRevision := body["revision"]
			if hasWorkflow || hasRevision {
				return 0, nil, statusErr(403, "This grant only runs its bound full-team target")
			}
			full, ok := a.s.cfg.Runs.(FullTeam)
			if !ok {
				return 0, nil, errFullUnavailable
			}
			result, err := full.SubmitFull(ctx, grant, str(body["requestId"]), body)
			return http.StatusAccepted, result, err
		}
		result, err := a.SubmitRun(ctx, principalOf(grant), str(body["requestId"]), body, "", "ci")
		return http.StatusAccepted, result, err
	}
	if m := runPath.FindStringSubmatch(path); m != nil && r.Method == http.MethodGet {
		export := m[2] != ""
		scope := "inspect"
		if export {
			scope = "export"
		}
		grant, err := a.grant(ctx, r, scope)
		if err != nil {
			return 0, nil, err
		}
		if str(grant["targetId"]) != "" {
			full, ok := a.s.cfg.Runs.(FullTeam)
			if !ok {
				return 0, nil, statusErr(404, "Unknown run")
			}
			view, err := full.InspectFull(ctx, grant, m[1], export)
			return http.StatusOK, view, err
		}
		view, err := a.s.cfg.Runs.Inspect(ctx, "", m[1], export)
		if errors.Is(err, ErrRunsUnavailable) {
			return 0, nil, statusErr(404, "Unknown run")
		}
		return http.StatusOK, view, err
	}
	if m := hookPath.FindStringSubmatch(path); m != nil && r.Method == http.MethodPost {
		raw, err := readBody(r)
		if err != nil {
			return 0, nil, err
		}
		hook := a.record(ctx, hookCollection, m[1])
		if hook == nil || hook["paused"] == true {
			return 0, nil, statusErr(404, "Webhook unavailable")
		}
		id := r.Header.Get("X-Godbot-Delivery")
		signature := r.Header.Get("X-Godbot-Signature")
		if strings.TrimSpace(id) == "" || len(id) > 256 || !hexSig.MatchString(signature) {
			return 0, nil, statusErr(401, "Invalid webhook signature or delivery ID")
		}
		mac := hmac.New(sha256.New, []byte(str(hook["key"])))
		mac.Write([]byte(id))
		mac.Write([]byte("\n"))
		mac.Write(raw)
		given, _ := hex.DecodeString(signature)
		if !hmac.Equal(mac.Sum(nil), given) {
			return 0, nil, statusErr(401, "Invalid webhook signature")
		}
		event, err := objectBody(raw)
		if err != nil {
			return 0, nil, err
		}
		input := map[string]any{"ownerId": hook["ownerId"], "title": hook["title"], "criteria": hook["criteria"], "event": event}
		result, err := a.SubmitRun(ctx, principalOf(hook), id, input, sha256Hex(raw), "webhook")
		return http.StatusAccepted, result, err
	}
	return 0, nil, statusErr(404, "Unknown endpoint")
}
