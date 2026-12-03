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
	id        string
	after     time.Time
	immediate bool
	interrupt bool
}

// ActivationGate serializes activation with work admission. A confirmed
// interruption may activate while work is still running.
type ActivationGate func(delay time.Duration, interrupt bool, action func() error) ([]Waiting, bool, error)

// Controller keeps a release staged while this process still serves the old
// binary. Only the host's explicit activation gate may replace its executable.
type Controller struct {
	cfg      Config
	enabled  bool
	managed  bool
	delay    time.Duration
	gate     ActivationGate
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
	cancelCheck  context.CancelFunc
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
func NewController(ctx context.Context, cfg Config, enabled, managed bool, mode string, delay time.Duration, gate ActivationGate, saveMode func(context.Context, string) error) *Controller {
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
	if fresh && c.enabled && !c.checking && c.installed == "" && !c.restartingLocked() {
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
		if c.mode == "auto" && c.installed == "" && !c.restartingLocked() {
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

// RestartStatus reads the browser restart capability and state together.
func (c *Controller) RestartStatus() (bool, RestartStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.canRestartLocked(), c.restartStatusLocked()
}

func (c *Controller) canRestartLocked() bool {
	return c.enabled && c.managed && c.gate != nil &&
		c.phase == "ready" && c.candidate != nil && !c.blocked && c.installed == ""
}

func (c *Controller) restartingLocked() bool {
	return c.restart != nil && (c.restart.immediate || c.installed != "")
}

func (c *Controller) restartStatusLocked() RestartStatus {
	view := RestartStatus{Work: append([]Waiting{}, c.waiting...), Error: c.restartError}
	if c.restart != nil {
		view.ID = c.restart.id
		view.Phase = "waiting"
		if c.restartingLocked() {
			view.Phase = "restarting"
		}
	}
	return view
}

// RequestRestart queues activation of a verified staged release. An immediate
// request can advance a pending schedule and skips the idle interval.
func (c *Controller) RequestRestart(immediate, interrupt bool) (RestartStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restart != nil && (!immediate || c.restartingLocked()) {
		return c.restartStatusLocked(), nil
	}
	if !c.canRestartLocked() {
		return RestartStatus{}, errors.New("no verified update is ready to restart")
	}
	if !immediate && c.mode == "auto" {
		return RestartStatus{}, errors.New("automatic updates already restart when work finishes")
	}
	if c.restart == nil {
		c.restart = &scheduledRestart{id: uuid.NewString()}
	}
	c.restart.after = time.Now().Add(restartReplyGrace)
	c.restart.immediate = immediate
	c.restart.interrupt = immediate && interrupt
	if immediate {
		if c.cancelCheck != nil {
			c.cancelCheck()
		}
		c.fresh = false
	} else {
		c.requested = false
	}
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
	if c.restartingLocked() {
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
	if c.installed == "" && !c.restartingLocked() && (c.fresh || c.mode != "off" && time.Since(c.checkedAt) >= checkInterval) {
		ctx, cancel := context.WithCancel(c.ctx)
		c.cancelCheck = cancel
		c.fresh = false
		c.checking = true
		c.mu.Unlock()
		c.fetch(ctx)
		cancel()
		c.mu.Lock()
		c.cancelCheck = nil
	}
	defer c.mu.Unlock()
	if c.phase != "ready" || c.candidate == nil || c.gate == nil || c.ctx.Err() != nil {
		return
	}
	if c.mode != "auto" && !c.requested && c.restart == nil {
		c.waiting = nil
		return
	}
	delay, interrupt := c.delay, false
	if c.restart != nil {
		if time.Now().Before(c.restart.after) {
			return
		}
		if c.restart.immediate {
			delay, interrupt = 0, c.restart.interrupt
		}
	}
	var receipt State
	waiting, ran, err := c.gate(delay, interrupt, func() (err error) {
		receipt, err = c.cfg.activateStaged(c.staged, true)
		return err
	})
	c.waiting = waiting
	if !ran && c.restartingLocked() && !interrupt && len(waiting) > 0 && waiting[0].Kind != "requests" {
		c.restart, c.restartError = nil, "Work is in progress. Confirm the interruption to restart now."
	}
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

func (c *Controller) fetch(ctx context.Context) {
	candidate, err := c.cfg.Find(ctx, "")
	c.mu.Lock()
	if ctx.Err() != nil {
		c.checking = false
		c.mu.Unlock()
		return
	}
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
	staged, err := c.cfg.stage(ctx, *candidate)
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
