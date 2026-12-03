package update

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	IdleDelay         = 2 * time.Minute
	checkInterval     = time.Minute
	restartReplyGrace = 500 * time.Millisecond
)

// Waiting describes work that prevents activation.
type Waiting struct {
	Kind  string `json:"kind"`
	Count int    `json:"count,omitempty"`
}

// RestartStatus is the Browser owner's explicit restart request.
type RestartStatus struct {
	Boot  string    `json:"boot"`
	Work  []Waiting `json:"work"`
	Phase string    `json:"phase,omitempty"`
	ID    string    `json:"id,omitempty"`
	Error string    `json:"error,omitempty"`
}

type scheduledRestart struct {
	id    string
	after time.Time
}

// IdleGate samples work and, when an action is supplied, runs it only after
// the idle interval. The host serializes the final decision with work admission.
type IdleGate func(delay time.Duration, action func() error) ([]Waiting, bool, error)

// Controller keeps a release staged while this process still serves the old
// binary. Only the host's explicit activation gate may replace its executable.
type Controller struct {
	cfg      Config
	enabled  bool
	managed  bool
	delay    time.Duration
	gate     IdleGate
	saveMode func(context.Context, string) error
	ctx      context.Context
	cancel   context.CancelFunc
	wake     chan struct{}
	done     chan struct{}

	mu           sync.Mutex
	mode         string
	phase        string
	note         string
	checkedAt    time.Time
	candidate    *Candidate
	staged       stagedRelease
	checking     bool
	failed       bool
	fresh        bool
	requested    bool
	installed    string
	blocked      bool
	waiting      []Waiting
	restart      *scheduledRestart
	restartError string
}

// NewController loads the persisted mode. A build without a trusted key can
// still save a setting, while network checks and installation stay disabled.
func NewController(ctx context.Context, cfg Config, enabled, managed bool, mode string, delay time.Duration, gate IdleGate, saveMode func(context.Context, string) error) *Controller {
	if !ValidMode(mode) {
		mode = "auto"
	}
	if delay <= 0 {
		delay = IdleDelay
	}
	ctx, cancel := context.WithCancel(ctx)
	c := &Controller{ctx: ctx, cancel: cancel, cfg: cfg, enabled: enabled && len(cfg.Keys) > 0, managed: managed,
		delay: delay, gate: gate, mode: mode, saveMode: saveMode, phase: "idle", wake: make(chan struct{}, 1), done: make(chan struct{})}
	if state := cfg.ReadState(); state.Current == cfg.Current && state.Previous != "" {
		c.phase = "updated"
	}
	go c.run()
	return c
}

func ValidMode(mode string) bool { return mode == "auto" || mode == "notify" || mode == "off" }

func (c *Controller) Close() {
	c.cancel()
	<-c.done
}

func (c *Controller) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Check serves cached metadata immediately. An explicit check wakes the network
// worker, even in off mode, without blocking an HTTP request on the feed.
func (c *Controller) Check(fresh bool) map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fresh && c.enabled && !c.checking && c.installed == "" {
		c.fresh = true
		c.signal()
	}
	return c.viewLocked()
}

func (c *Controller) SetMode(ctx context.Context, mode string) (map[string]any, error) {
	if !ValidMode(mode) {
		return nil, errors.New("choose an update mode")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if mode != c.mode {
		if c.saveMode != nil {
			if err := c.saveMode(ctx, mode); err != nil {
				return nil, err
			}
		}
		c.mode = mode
		if c.mode == "auto" && c.installed == "" {
			c.restart = nil
			c.restartError = ""
		}
		c.signal()
	}
	return c.viewLocked(), nil
}

func (c *Controller) Install() (map[string]any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.enabled || c.candidate == nil || c.blocked || c.installed != "" || c.restart != nil {
		return nil, false
	}
	c.requested = true
	c.signal()
	return c.viewLocked(), true
}

// RestartStatus reads the explicit scheduling capability and state together.
func (c *Controller) RestartStatus() (bool, RestartStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.canScheduleLocked(), c.restartStatusLocked()
}

func (c *Controller) canScheduleLocked() bool {
	return c.enabled && c.managed && c.gate != nil && c.mode != "auto" && !c.requested &&
		c.phase == "ready" && c.candidate != nil && !c.blocked && c.installed == ""
}

func (c *Controller) restartStatusLocked() RestartStatus {
	view := RestartStatus{Work: append([]Waiting{}, c.waiting...), Error: c.restartError}
	if c.restart != nil {
		view.ID = c.restart.id
		view.Phase = "waiting"
		if c.installed != "" {
			view.Phase = "restarting"
		}
	}
	return view
}

// ScheduleRestart queues activation of a verified staged release. A managed
// process uses the same serialized activation and restart as update-install.
func (c *Controller) ScheduleRestart() (RestartStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restart != nil {
		return c.restartStatusLocked(), nil
	}
	if !c.canScheduleLocked() {
		return RestartStatus{}, errors.New("no verified update is ready for a scheduled restart")
	}
	c.restart = &scheduledRestart{id: uuid.NewString(), after: time.Now().Add(restartReplyGrace)}
	c.restartError = ""
	c.signal()
	return c.restartStatusLocked(), nil
}

func (c *Controller) CancelRestart() (RestartStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.enabled || !c.managed {
		return RestartStatus{}, errors.New("this host does not support a scheduled restart")
	}
	if c.restart != nil && c.installed != "" {
		return RestartStatus{}, errors.New("the host is already restarting")
	}
	if c.restart != nil {
		c.waiting = nil
	}
	c.restart, c.restartError = nil, ""
	return c.restartStatusLocked(), nil
}

func (c *Controller) viewLocked() map[string]any {
	var installed, latest, errorText any
	if c.installed != "" {
		installed = c.installed
	}
	var notes string
	if c.candidate != nil {
		latest, notes = c.candidate.Version, c.candidate.Notes
	}
	if c.note != "" {
		errorText = c.note
	}
	view := map[string]any{"name": "godbot", "source": "archive", "phase": c.phase, "mode": c.mode,
		"current": c.cfg.Current, "installed": installed, "enabled": c.enabled, "latest": latest,
		"available": c.candidate != nil, "notes": notes, "notesUrl": "https://github.com/" + Repo + "/releases",
		"repoUrl": "https://github.com/" + Repo, "error": errorText,
		"checking": c.checking || (c.fresh && c.installed == ""), "checkFailed": c.failed, "checkedAt": int64(0),
		"waiting": append([]Waiting{}, c.waiting...)}
	if !c.checkedAt.IsZero() {
		view["checkedAt"] = c.checkedAt.UnixMilli()
	}
	if c.blocked {
		view["blocked"] = map[string]any{"reason": "integrity"}
	}
	return view
}

func (c *Controller) run() {
	defer close(c.done)
	if !c.enabled {
		<-c.ctx.Done()
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if c.ctx.Err() != nil {
			return
		}
		c.step()
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
		case <-c.wake:
		}
	}
}

func (c *Controller) step() {
	c.mu.Lock()
	check := c.installed == "" && (c.fresh || c.mode != "off" && time.Since(c.checkedAt) >= checkInterval)
	if check {
		c.fresh = false
		c.checking = true
	}
	c.mu.Unlock()
	if check {
		c.fetch()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.phase != "ready" || c.candidate == nil || c.gate == nil || c.ctx.Err() != nil {
		return
	}
	if c.mode != "auto" && !c.requested && c.restart == nil {
		c.waiting = nil
		return
	}
	if c.restart != nil && time.Now().Before(c.restart.after) {
		return
	}
	var receipt State
	waiting, ran, err := c.gate(c.delay, func() (err error) {
		receipt, err = c.cfg.activateStaged(c.staged, true)
		return err
	})
	c.waiting = waiting
	if !ran || errors.Is(err, errUpdateBusy) {
		return
	}
	if err != nil {
		c.phase, c.note, c.blocked = "failed", "Godbot could not activate the verified release.", true
		if c.restart != nil {
			c.restart, c.restartError = nil, c.note
		}
		return
	}
	c.phase, c.installed, c.waiting = "installed", receipt.Current, nil
}

func (c *Controller) fetch() {
	candidate, err := c.cfg.Find(c.ctx, "")
	c.mu.Lock()
	c.checkedAt, c.checking, c.failed = time.Now(), false, err != nil
	if err != nil {
		c.mu.Unlock()
		return
	}
	if candidate == nil || candidate.Version == c.cfg.ReadState().Rejected || !Newer(candidate.Version, c.cfg.Current) {
		if c.candidate != nil {
			c.candidate, c.phase, c.blocked, c.note, c.requested = nil, "idle", false, "", false
			c.clearChangedRestart()
		}
		c.mu.Unlock()
		return
	}
	if c.candidate != nil && c.candidate.sameAssets(*candidate) && c.phase == "ready" {
		c.candidate = candidate
		c.mu.Unlock()
		return
	}
	if c.candidate == nil || !c.candidate.sameAssets(*candidate) {
		c.requested = false
		c.clearChangedRestart()
	}
	c.candidate, c.phase, c.note, c.blocked = candidate, "downloading", "", false
	c.mu.Unlock()
	staged, err := c.cfg.stage(c.ctx, *candidate)
	c.mu.Lock()
	defer c.mu.Unlock()
	if errors.Is(err, errUpdateBusy) {
		c.phase, c.fresh = "idle", true
		return
	}
	if err != nil {
		c.phase, c.note, c.blocked = "failed", "Godbot could not verify the release archive.", true
		return
	}
	c.phase, c.staged = "ready", staged
}

func (c Candidate) sameAssets(other Candidate) bool {
	return c.Version == other.Version && c.archive == other.archive && c.sums == other.sums && c.sig == other.sig
}

func (c *Controller) clearChangedRestart() {
	if c.restart != nil {
		c.restart, c.restartError = nil, "The verified update changed. Choose when to restart again."
		c.waiting = nil
	}
}
