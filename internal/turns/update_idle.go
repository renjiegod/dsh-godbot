package turns

import "time"

// UpdateActivity is the engine work that fences executable activation.
type UpdateActivity struct {
	Turns        int
	Background   int
	LastActivity time.Time
}

// WithUpdateActivity keeps admissions serialized while the host samples other
// activity sources and activates a candidate. The callback must not call back
// into the engine or perform network requests. Its true result stops further
// admissions until a new process opens the engine.
func (e *Engine) WithUpdateActivity(fn func(UpdateActivity) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	activity := UpdateActivity{LastActivity: e.updateActivityAt}
	for id, a := range e.agents {
		if a.running {
			activity.Turns++
		}
		if e.hooks.LocalAgentBackground(id) {
			activity.Background++
		}
	}
	for _, children := range e.subs.byParent {
		activity.Background += len(children)
	}
	if activity.Turns+activity.Background != 0 {
		e.updateActivityAt = e.cfg.Now()
		activity.LastActivity = e.updateActivityAt
	}
	if fn(activity) {
		e.updateDraining = true
	}
}
