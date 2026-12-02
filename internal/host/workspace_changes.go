package host

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/agent"
	"github.com/renjiegod/godbot/internal/session"
	"github.com/renjiegod/godbot/internal/team"
	"github.com/renjiegod/godbot/internal/turns"
	"github.com/renjiegod/godbot/internal/workspacechanges"
)

const workspaceChangeEvent = "workspace/changes"
const retainedWorkspaceReviews = 12

type reviewKey struct {
	id  string
	seq int64
}

type workspaceBaseline struct {
	turn   int64
	base   *workspacechanges.Baseline
	worked bool
	ready  chan struct{}
}

type changeReviews struct {
	mu      sync.Mutex
	gitOnce sync.Once
	git     string
	pending map[string]workspaceBaseline
	reviews map[reviewKey]*workspacechanges.Review
	order   []reviewKey
	latest  map[string]reviewKey
	closed  bool
}

func newChangeReviews() *changeReviews {
	return &changeReviews{pending: make(map[string]workspaceBaseline), reviews: make(map[reviewKey]*workspacechanges.Review), latest: make(map[string]reviewKey)}
}

func (c *changeReviews) resolveGit(ctx context.Context) string {
	c.gitOnce.Do(func() {
		for _, path := range []string{"/usr/bin/git", "/opt/homebrew/bin/git", "/usr/local/bin/git"} {
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
				continue
			}
			if runtime.GOOS == "darwin" && path == "/usr/bin/git" {
				probe := exec.CommandContext(ctx, "/usr/bin/xcode-select", "-p")
				if probe.Run() != nil {
					continue
				}
			}
			c.git = path
			return
		}
	})
	return c.git
}

// A model reply with no workspace-writing tool never runs Git. Native CLIs,
// whose tool calls arrive after dispatch, take their baseline at step entry.
func (r *Runtime) beforeWorkspaceTool(ctx context.Context, call agent.ToolCall) {
	switch call.Name {
	case "write", "edit", "bash", "subagent", "subagent_fork":
		r.beginWorkspaceReview(ctx, call.SessionID, call.Turn)
	}
}

func (r *Runtime) beginWorkspaceReview(ctx context.Context, id string, turn int64) {
	owner := (teamView{r}).Owner(id)
	if (owner.Kind == turns.PrivateChat || owner.Kind == turns.GroupMember) && !r.sandboxConversation(id) {
		r.changes.begin(ctx, id, turn, r.cwdFor(id))
	}
}

// Check for a directory or worktree marker without invoking Git in ordinary
// non-repository workspaces. Git still validates a discovered marker.
func hasRepository(cwd string) bool {
	dir, err := filepath.EvalSymlinks(cwd)
	if err != nil || !filepath.IsAbs(dir) {
		return false
	}
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

func (c *changeReviews) begin(ctx context.Context, id string, turn int64, cwd string) {
	c.mu.Lock()
	if existing, ok := c.pending[id]; ok {
		c.mu.Unlock()
		if existing.turn == turn {
			select {
			case <-existing.ready:
			case <-ctx.Done():
			}
		}
		return
	}
	if c.closed || len(c.pending) >= 3 {
		c.mu.Unlock()
		return
	}
	ready := make(chan struct{})
	c.pending[id] = workspaceBaseline{turn: turn, ready: ready}
	c.mu.Unlock()
	defer close(ready)

	var baseline *workspacechanges.Baseline
	if hasRepository(cwd) {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		baseline = workspacechanges.Open(ctx, cwd, c.resolveGit(ctx))
	}
	c.mu.Lock()
	row, keep := c.pending[id]
	if keep && !c.closed && row.ready == ready {
		row.base = baseline
		c.pending[id] = row
		baseline = nil
	}
	c.mu.Unlock()
	if baseline != nil {
		baseline.Close()
	}
}

func (c *changeReviews) onToolResult(id string, turn int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if row, ok := c.pending[id]; ok && row.turn == turn {
		row.worked = true
		c.pending[id] = row
	}
}

func (c *changeReviews) take(id string, turn int64) workspaceBaseline {
	c.mu.Lock()
	defer c.mu.Unlock()
	row := c.pending[id]
	if row.turn == turn {
		delete(c.pending, id)
		return row
	}
	return workspaceBaseline{}
}

// The pending token remains held while the snapshot settles. Disposing the
// session invalidates the token before a finishing snapshot can publish again.
func (c *changeReviews) startFinishing(id string, turn int64) workspaceBaseline {
	c.mu.Lock()
	defer c.mu.Unlock()
	row, ok := c.pending[id]
	if !ok || row.turn != turn || row.base == nil {
		return workspaceBaseline{}
	}
	active := row
	active.base = nil
	c.pending[id] = active
	return row
}

func (r *Runtime) finishWorkspaceReview(ctx context.Context, id string, turn int64) {
	row := r.changes.startFinishing(id, turn)
	if row.base == nil {
		return
	}
	defer r.changes.take(id, turn)
	if !row.worked || r.sandboxConversation(id) {
		row.base.Close()
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	review := row.base.Finish(ctx, turn)
	if review == nil {
		return
	}
	events, err := r.db.Append(ctx, id, session.Draft{Type: workspaceChangeEvent, Data: object{"turn": turn}})
	if err != nil || len(events) != 1 {
		review.Close()
		return
	}
	r.changes.keep(reviewKey{id, events[0].Seq}, row.ready, review)
}

func (c *changeReviews) keep(key reviewKey, ready chan struct{}, review *workspacechanges.Review) {
	c.mu.Lock()
	if c.closed || c.pending[key.id].ready != ready {
		c.mu.Unlock()
		review.Close()
		return
	}
	var evicted *workspacechanges.Review
	if len(c.order) >= retainedWorkspaceReviews {
		evicted = c.remove(c.order[0])
		c.order = c.order[1:]
	}
	c.order = append(c.order, key)
	c.reviews[key], c.latest[key.id] = review, key
	c.mu.Unlock()
	if evicted != nil {
		evicted.Close()
	}
}

func (c *changeReviews) remove(key reviewKey) *workspacechanges.Review {
	review := c.reviews[key]
	delete(c.reviews, key)
	if c.latest[key.id] == key {
		delete(c.latest, key.id)
	}
	return review
}

func (c *changeReviews) forget(id string) {
	c.mu.Lock()
	pending := c.pending[id]
	delete(c.pending, id)
	kept := c.order[:0]
	var dropped []*workspacechanges.Review
	for _, key := range c.order {
		if key.id == id {
			dropped = append(dropped, c.remove(key))
		} else {
			kept = append(kept, key)
		}
	}
	c.order = kept
	c.mu.Unlock()
	if pending.base != nil {
		pending.base.Close()
	}
	for _, review := range dropped {
		review.Close()
	}
}

func (c *changeReviews) close() {
	c.mu.Lock()
	c.closed = true
	pending, reviews := c.pending, c.reviews
	c.pending, c.reviews, c.latest, c.order = nil, nil, nil, nil
	c.mu.Unlock()
	for _, row := range pending {
		if row.base != nil {
			row.base.Close()
		}
	}
	for _, review := range reviews {
		review.Close()
	}
}

func (c *changeReviews) Summary(_ context.Context, id string, seq int64) (map[string]any, bool) {
	c.mu.Lock()
	review := c.reviews[reviewKey{id, seq}]
	c.mu.Unlock()
	if review == nil {
		return nil, false
	}
	return review.Summary(), true
}

func (c *changeReviews) Diff(ctx context.Context, id string, seq, index int64) (map[string]any, bool) {
	c.mu.Lock()
	review := c.reviews[reviewKey{id, seq}]
	c.mu.Unlock()
	if review == nil || index < 0 || index >= 500 {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return review.Diff(ctx, int(index))
}

func (c *changeReviews) groupLine(work object) object {
	id := str(work["sessionId"])
	turn, ok := integer(work["turn"])
	if id == "" || !ok {
		return nil
	}
	c.mu.Lock()
	key, found := c.latest[id]
	review := c.reviews[key]
	c.mu.Unlock()
	if !found || review == nil {
		return nil
	}
	return review.GroupLine(id, key.seq, turn)
}

// Changes connects the live-only workspace recorder to the read endpoint.
func (r *Runtime) Changes() team.WorkspaceChanges { return r.changes }

func (x routedExecutor) TurnStopping(ctx context.Context, id string, number int64) error {
	x.r.finishWorkspaceReview(ctx, id, number)
	return nil
}

var _ turns.TurnStopper = routedExecutor{}
