package host

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"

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

func (c *changeReviews) begin(ctx context.Context, id string, turn int64, cwd string) {
	c.mu.Lock()
	if c.closed || len(c.pending) >= 3 {
		c.mu.Unlock()
		return
	}
	c.pending[id] = workspaceBaseline{turn: turn}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	baseline := workspacechanges.Open(ctx, cwd, c.resolveGit(ctx))
	c.mu.Lock()
	defer c.mu.Unlock()
	row, keep := c.pending[id]
	if !keep || c.closed || row.turn != turn || baseline == nil {
		if row.turn == turn {
			delete(c.pending, id)
		}
		if baseline != nil {
			baseline.Close()
		}
		return
	}
	row.base = baseline
	c.pending[id] = row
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

func (r *Runtime) finishWorkspaceReview(ctx context.Context, id string, turn int64) {
	row := r.changes.take(id, turn)
	if row.base == nil {
		return
	}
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
	r.changes.keep(reviewKey{id, events[0].Seq}, review)
}

func (c *changeReviews) keep(key reviewKey, review *workspacechanges.Review) {
	c.mu.Lock()
	if c.closed {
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
	summary := review.Summary()
	if summary["turn"] != turn {
		return nil
	}
	files := objects(summary["files"])
	files = files[:min(len(files), 8)]
	visible := make([]any, 0, len(files))
	for _, file := range files {
		path := file["display"]
		delete(file, "display")
		file["path"] = path
		visible = append(visible, file)
	}
	return object{"sessionId": id, "seq": key.seq, "turn": turn, "files": visible,
		"total": summary["total"], "added": summary["added"], "deleted": summary["deleted"]}
}

// Changes connects the live-only workspace recorder to the read endpoint.
func (r *Runtime) Changes() team.WorkspaceChanges { return r.changes }

func (x routedExecutor) TurnStopping(ctx context.Context, id string, number int64) error {
	x.r.finishWorkspaceReview(ctx, id, number)
	return nil
}

var _ turns.TurnStopper = routedExecutor{}
