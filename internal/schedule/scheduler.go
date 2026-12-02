// Package schedule is Godbot's one scheduler (plan step P4.4). The JS host had
// two: dsh's schedule service delivered conversation reminders, and Godbot's own
// routines dispatched Bot tasks and workflow runs on a separate timer, with
// GitHub event polls on timers of their own. Here one timer drives all three,
// and management writes and deliveries share one FIFO. Each kind keeps its data
// where the JS host kept it: conversation tasks in the dsh schedule unit
// (dsh_storages "schedule"), routines, automation grants, webhooks and GitHub
// sources in the records collections of godbot.sqlite3. After downtime each due
// task or routine fires once for its latest missed occurrence, never once per
// missed tick.
package schedule

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/renjiegod/godbot/internal/store"
)

// maxWake bounds the timer so a host clock change or a sleep that the
// monotonic clock did not see is noticed within a minute (native-routines.js
// maxWakeDelay).
const maxWake = time.Minute

// Timer is a scheduled callback.
type Timer interface{ Stop() bool }

// Config wires a Scheduler.
type Config struct {
	Home    *store.Home
	Deliver Deliverer
	// Runs starts Bot tasks and workflow runs for routines, webhooks, GitHub events
	// and the automation API; nil answers that tasks are not available.
	Runs Runs
	// Team answers who may own work.
	Team Team
	Now  func() time.Time
	// NewID makes ids (uuid.NewString by default).
	NewID func() string
	// AfterFunc schedules the timer; time.AfterFunc by default.
	AfterFunc func(d time.Duration, f func()) Timer
	// Warn reports a failure the scheduler retries later.
	Warn func(format string, args ...any)
	// Changed is told after a schedule changed (feed invalidation).
	Changed func()
	// GitHubAPI is the GitHub REST root (https://api.github.com); tests point it
	// at a loopback fake.
	GitHubAPI string
	// HTTPClient polls GitHub; nil uses a client with a 15 s timeout.
	HTTPClient *http.Client
	// AutomationListen is a fixed loopback address for the automation API; empty
	// uses the saved port, else any free port.
	AutomationListen string
	// ShareListener is the already-bound address of the dedicated share site.
	// When empty, the site uses the automation listener.
	ShareListener string
	// CommitGate is the e2e crash probe's gate file (GODBOT_E2E_COMMIT_GATE, only
	// with GODBOT_TEST=1): when it names a run request, the host kills itself just
	// before or just after the commit that stores the request's receipt, before
	// the caller hears back (test/e2e/receipt-probe.mjs).
	CommitGate string
	// People is the shared workspace (automation.people.* and the /share/
	// routes); nil answers that sharing is not available.
	People People
}

// People is the shared workspace the automation API serves: the owner's actions
// and the shared site.
type People interface {
	Owner(ctx context.Context, req map[string]any) (any, error)
	http.Handler
}

// Scheduler is the one timer over conversation tasks, routines and GitHub polls.
type Scheduler struct {
	cfg Config

	Tasks    *Tasks
	Routines *Routines
	API      *API

	fifo chan struct{} // the management and delivery FIFO, a one-slot semaphore

	mu             sync.Mutex
	timer          Timer
	running        bool
	requested      bool
	closed         bool
	updateDraining bool
	started        bool
	watchers       sync.WaitGroup
	notices        chan notice
	noticesWG      sync.WaitGroup
	ctx            context.Context
	cancel         context.CancelFunc
}

type notice struct {
	session, text string
}

// New builds a scheduler; Start loads the stored tasks and arms the timer.
func New(cfg Config) *Scheduler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.AfterFunc == nil {
		cfg.AfterFunc = func(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }
	}
	if cfg.Warn == nil {
		cfg.Warn = func(string, ...any) {}
	}
	if cfg.Changed == nil {
		cfg.Changed = func() {}
	}
	if cfg.Runs == nil {
		cfg.Runs = noRuns{}
	}
	if cfg.GitHubAPI == "" {
		cfg.GitHubAPI = "https://api.github.com"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	s := &Scheduler{cfg: cfg, fifo: make(chan struct{}, 1), notices: make(chan notice, 256)}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.Tasks = newTasks(s)
	s.Routines = &Routines{s: s}
	s.API = newAPI(s)
	return s
}

// Start loads the stored conversation tasks, starts the notice queue and the
// automation listener when one was configured or used before, and drives once.
func (s *Scheduler) Start(ctx context.Context) error {
	if err := s.Tasks.load(ctx); err != nil {
		return fmt.Errorf("load the conversation schedules: %w", err)
	}
	s.mu.Lock()
	s.started = true
	s.mu.Unlock()
	s.noticesWG.Add(1)
	go s.deliverNotices()
	if err := s.API.restore(ctx); err != nil {
		s.warn("automation listener did not start: %s", err)
	}
	s.requestDrive()
	return nil
}

// Close stops the timer, waits for a drive in progress, stops the automation
// listener and drains the notices.
func (s *Scheduler) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
	}
	started := s.started
	s.mu.Unlock()
	s.cancel()
	// A drive or management call in progress finishes first.
	s.fifo <- struct{}{}
	s.API.close()
	if started {
		close(s.notices)
		s.noticesWG.Wait()
	}
	s.watchers.Wait()
}

func (s *Scheduler) now() int64 { return s.cfg.Now().UnixMilli() }

func (s *Scheduler) warn(format string, args ...any) { s.cfg.Warn(format, args...) }

func (s *Scheduler) changed() { s.cfg.Changed() }

func (s *Scheduler) stopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed || s.updateDraining
}

// ErrClosed refuses work after Close.
var ErrClosed = errors.New("schedule: the scheduler is stopping")

// serialize runs f in the FIFO that management and delivery share.
func (s *Scheduler) serialize(ctx context.Context, f func(ctx context.Context) error) error {
	select {
	case s.fifo <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return ErrClosed
	}
	defer func() { <-s.fifo }()
	if s.stopping() {
		return ErrClosed
	}
	return f(ctx)
}

// watch runs a waiter that Close waits for.
func (s *Scheduler) watch(f func()) {
	s.watchers.Add(1)
	go func() {
		defer s.watchers.Done()
		f()
	}()
}

// notify queues a change notice to every involved session except the actor's.
func (s *Scheduler) notify(task Task, actor, change string) {
	text := changeText(task, change)
	for _, session := range task.Involved {
		if session == actor {
			continue
		}
		select {
		case s.notices <- notice{session, text}:
		default:
			s.warn("schedule: the change notice for session %q was dropped", session)
		}
	}
}

func (s *Scheduler) deliverNotices() {
	defer s.noticesWG.Done()
	for n := range s.notices {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		s.cfg.Deliver.Notify(ctx, n.session, n.text)
		cancel()
	}
}

// requestDrive recomputes the nearest obligation after a start or a change.
func (s *Scheduler) requestDrive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.updateDraining || !s.started {
		return
	}
	s.requested = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.running {
		return
	}
	s.running = true
	go s.driveLoop()
}

func (s *Scheduler) driveLoop() {
	for {
		s.mu.Lock()
		if !s.requested || s.closed || s.updateDraining {
			s.running = false
			s.mu.Unlock()
			return
		}
		s.requested = false
		s.mu.Unlock()
		next, ok := int64(0), false
		err := s.serialize(s.ctx, func(ctx context.Context) error {
			next, ok = s.drive(ctx)
			return nil
		})
		if err != nil {
			s.mu.Lock()
			s.running = false
			s.mu.Unlock()
			return
		}
		s.arm(next, ok)
	}
}

// drive runs everything due and reports the earliest next obligation.
func (s *Scheduler) drive(ctx context.Context) (int64, bool) {
	var next int64
	found := false
	consider := func(at int64, ok bool) {
		if ok && (!found || at < next) {
			next, found = at, true
		}
	}
	consider(s.Tasks.due(ctx))
	consider(s.Routines.due(ctx))
	consider(s.API.github.due(ctx))
	return next, found
}

func (s *Scheduler) arm(next int64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.updateDraining || s.requested {
		return
	}
	delay := maxWake
	if ok {
		delay = min(maxWake, max(0, time.Duration(next-s.now())*time.Millisecond))
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = s.cfg.AfterFunc(delay, s.requestDrive)
}
