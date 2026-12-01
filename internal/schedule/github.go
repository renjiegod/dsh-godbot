// GitHub event sources: the public events feed of a repository, polled on the
// one scheduler, each new event starting one Bot task run (the event rides
// along as data). ETags, the feed's poll interval and rate limits are honored.
// Ported from Godbot 0.2.71 src/host/github-events.js. See THIRD_PARTY_NOTICES.

package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	sourceCollection    = "githubSources"
	rateLimitCollection = "githubRateLimits"
	minPollInterval     = int64(60_000)
)

var (
	repositoryPattern = regexp.MustCompile(`(?i)^[a-z\d][a-z\d-]{0,38}/[a-z\d._-]{1,100}$`)
	eventTypePattern  = regexp.MustCompile(`^[A-Za-z]{2,60}Event$`)
)

// GitHub polls the GitHub event sources.
type GitHub struct {
	a *API

	mu    sync.Mutex
	polls map[string]chan struct{} // the poll in progress per source, closed when done
	wg    sync.WaitGroup
}

func publicSource(row map[string]any) map[string]any {
	out := pick(row, "id", "teamId", "label", "ownerId", "checkOnly", "repo", "eventType", "paused", "lastId", "lastRunId",
		"lastChecked", "issue", "nextCheck")
	if snapshot := obj(row["workflowSnapshot"]); snapshot != nil {
		out["workflowId"], out["workflowName"], out["workflowRevision"] = snapshot["id"], snapshot["name"], snapshot["revision"]
	}
	return out
}

func (g *GitHub) list(ctx context.Context) []any {
	out := []any{}
	for _, row := range g.a.records(ctx, sourceCollection) {
		if str(row["teamId"]) == TeamID {
			out = append(out, publicSource(row))
		}
	}
	return out
}

// Owner serves githubCreate, githubPoll and githubPause.
func (g *GitHub) Owner(ctx context.Context, req map[string]any) (any, error) {
	switch str(req["action"]) {
	case "automation.githubCreate":
		repo := strings.TrimSpace(str(req["repo"]))
		if repo == "" {
			return nil, refuse("Repository is required")
		}
		name := repo[strings.Index(repo, "/")+1:]
		if !repositoryPattern.MatchString(repo) || name == "." || name == ".." {
			return nil, refuse("Use owner/repository")
		}
		var eventType any
		if t := strings.TrimSpace(str(req["eventType"])); t != "" {
			if !eventTypePattern.MatchString(t) {
				return nil, refuse("Use a GitHub event type such as IssuesEvent")
			}
			eventType = t
		}
		fields, err := g.a.workFields(ctx, req, "Title")
		if err != nil {
			return nil, err
		}
		label := strings.TrimSpace(str(req["label"]))
		if label == "" {
			return nil, refuse("Name is required")
		}
		fields["teamId"], fields["repo"], fields["label"], fields["eventType"] = TeamID, repo, label, eventType
		fields["includeLatest"], fields["paused"] = req["includeLatest"] == true, false
		row := g.a.newRecord(fields)
		if err := g.a.put(ctx, sourceCollection, row); err != nil {
			return nil, err
		}
		// The subscription exists even during a provider outage: answer its
		// identity and next retry so reopening the panel cannot make a second one.
		_ = g.poll(ctx, str(row["id"]))
		return publicSource(g.a.record(ctx, sourceCollection, str(row["id"]))), nil
	}
	row := g.a.record(ctx, sourceCollection, str(req["id"]))
	if row == nil || str(row["teamId"]) != TeamID {
		return nil, refuse("Unknown event subscription")
	}
	switch str(req["action"]) {
	case "automation.githubPoll":
		if err := g.poll(ctx, str(row["id"])); err != nil {
			return nil, err
		}
	case "automation.githubPause":
		paused, ok := req["paused"].(bool)
		if !ok {
			return nil, refuse("Unknown event subscription action")
		}
		row["paused"] = paused
		if err := g.a.put(ctx, sourceCollection, row); err != nil {
			return nil, err
		}
		g.a.s.requestDrive()
	default:
		return nil, refuse("Unknown event subscription action")
	}
	return publicSource(g.a.record(ctx, sourceCollection, str(row["id"]))), nil
}

// due starts the polls whose time came, outside the FIFO, and reports the
// earliest next check.
func (g *GitHub) due(ctx context.Context) (int64, bool) {
	now := g.a.s.now()
	next, found := int64(0), false
	for _, row := range g.a.records(ctx, sourceCollection) {
		if row["paused"] == true {
			continue
		}
		id := str(row["id"])
		g.mu.Lock()
		_, polling := g.polls[id]
		g.mu.Unlock()
		if polling {
			continue
		}
		at, _ := wholeNumber(row["nextCheck"])
		if at > now {
			if !found || at < next {
				next, found = at, true
			}
			continue
		}
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			_ = g.poll(g.a.s.ctx, id)
		}()
	}
	return next, found
}

// poll runs one poll of a source, or joins the one in progress.
func (g *GitHub) poll(ctx context.Context, id string) error {
	g.mu.Lock()
	if running, ok := g.polls[id]; ok {
		g.mu.Unlock()
		select {
		case <-running:
		case <-ctx.Done():
		}
		return nil
	}
	done := make(chan struct{})
	g.polls[id] = done
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.polls, id)
		g.mu.Unlock()
		close(done)
		g.a.s.requestDrive()
	}()
	row := g.a.record(ctx, sourceCollection, id)
	if row == nil {
		return refuse("Unknown event subscription")
	}
	return g.collect(ctx, row)
}

type ghEvent struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	CreatedAt any    `json:"created_at"`
	Actor     *struct {
		Login any `json:"login"`
	} `json:"actor"`
	Payload json.RawMessage `json:"payload"`
}

func (g *GitHub) collect(ctx context.Context, source map[string]any) error {
	if source["paused"] == true || g.a.s.stopping() {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(g.a.s.ctx, cancel)
	defer stop()
	interval := minPollInterval
	updates := map[string]any{}
	var incoming []ghEvent
	err := func() error {
		now := g.a.s.now()
		if throttle := g.a.record(ctx, rateLimitCollection, "public"); throttle != nil {
			if until, _ := wholeNumber(throttle["until"]); until > now {
				interval = until - now
				return refuse("GitHub rate limit. Retry after " + FormatInstant(until))
			}
		}
		lastID := str(source["lastId"])
		initialized := source["initialized"] == true
		found := false
		var events []ghEvent
		for page := 1; page <= 3 && !found; page++ {
			url := strings.TrimRight(g.a.s.cfg.GitHubAPI, "/") + "/repos/" + str(source["repo"]) + "/events?per_page=100&page=" + strconv.Itoa(page)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				return err
			}
			req.Header.Set("Accept", "application/vnd.github+json")
			req.Header.Set("User-Agent", "dsh-godbot")
			if etag := str(source["etag"]); page == 1 && etag != "" {
				req.Header.Set("If-None-Match", etag)
			}
			client := *g.a.s.cfg.HTTPClient
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("github redirected the events request") }
			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			rows, status, err := func() ([]ghEvent, int, error) {
				defer resp.Body.Close()
				if seconds, err := strconv.ParseInt(resp.Header.Get("X-Poll-Interval"), 10, 64); err == nil {
					interval = max(interval, seconds*1000)
				}
				if resp.StatusCode == http.StatusNotModified {
					return nil, resp.StatusCode, nil
				}
				if resp.StatusCode < 200 || resp.StatusCode > 299 {
					limited := resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden &&
						(resp.Header.Get("X-Ratelimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""))
					if limited {
						retry, _ := strconv.ParseInt(resp.Header.Get("Retry-After"), 10, 64)
						reset, _ := strconv.ParseInt(resp.Header.Get("X-Ratelimit-Reset"), 10, 64)
						interval = max(interval, retry*1000, reset*1000-g.a.s.now())
						until := g.a.s.now() + interval
						_ = g.a.put(ctx, rateLimitCollection, map[string]any{"id": "public", "until": until})
						return nil, 0, refuse("GitHub rate limit. Retry after " + FormatInstant(until))
					}
					return nil, 0, refuse("GitHub Events returned HTTP " + strconv.Itoa(resp.StatusCode))
				}
				var rows []ghEvent
				if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
					return nil, 0, refuse("Invalid GitHub event list")
				}
				for _, row := range rows {
					if row.ID == "" || row.Type == "" {
						return nil, 0, refuse("Invalid GitHub event list")
					}
				}
				if page == 1 {
					if etag := resp.Header.Get("ETag"); etag != "" {
						updates["etag"] = etag
					} else {
						updates["etag"] = nil
					}
				}
				return rows, resp.StatusCode, nil
			}()
			if err != nil {
				return err
			}
			if status == http.StatusNotModified {
				break
			}
			if page == 1 {
				updates["lastId"] = source["lastId"]
				if len(rows) > 0 {
					updates["lastId"] = rows[0].ID
				}
			}
			for _, row := range rows {
				if lastID != "" && row.ID == lastID {
					found = true
					break
				}
				if t := str(source["eventType"]); t == "" || row.Type == t {
					events = append(events, row)
				}
			}
			if !initialized || lastID == "" || found {
				break
			}
			if len(rows) < 100 || page == 3 {
				return refuse("Previous event has left the public feed. Pause and recreate the subscription to set a new starting point.")
			}
		}
		current := g.a.record(ctx, sourceCollection, str(source["id"]))
		if g.a.s.stopping() || current == nil || current["paused"] == true {
			return errStopped
		}
		switch {
		case initialized:
			slices.Reverse(events)
			incoming = events
		case source["includeLatest"] == true && len(events) > 0:
			incoming = events[:1]
		}
		for _, row := range incoming {
			event := map[string]any{"id": row.ID, "type": row.Type, "repository": source["repo"], "createdAt": row.CreatedAt}
			if row.Actor != nil {
				event["actor"] = row.Actor.Login
			}
			var payload any
			_ = json.Unmarshal(row.Payload, &payload)
			event["payload"] = payload
			input := map[string]any{"ownerId": source["ownerId"], "title": source["title"], "criteria": source["criteria"], "event": event}
			result, err := g.a.SubmitRun(ctx, principalOf(source), row.ID, input, sha256Hex([]byte(jsJSON(event))), "github")
			if err != nil {
				return err
			}
			updates["lastRunId"] = result["runId"]
		}
		return nil
	}()
	if errors.Is(err, errStopped) {
		return nil
	}
	latest := g.a.record(context.WithoutCancel(ctx), sourceCollection, str(source["id"]))
	if latest == nil {
		return err
	}
	now := g.a.s.now()
	if err == nil {
		for key, value := range updates {
			latest[key] = value
		}
		latest["initialized"], latest["issue"] = true, nil
	} else {
		if g.a.s.stopping() {
			return nil
		}
		latest["issue"] = err.Error()
	}
	latest["lastChecked"], latest["nextCheck"] = now, now+interval
	if perr := g.a.put(context.WithoutCancel(ctx), sourceCollection, latest); perr != nil && err == nil {
		err = perr
	}
	return err
}

var errStopped = errors.New("stopped")

func (g *GitHub) close() { g.wg.Wait() }
