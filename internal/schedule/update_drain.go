package schedule

// WithUpdateDrain fences the scheduler's delivery and management FIFO while a
// managed activation commits. It closes admission on success; Close still owns
// cancellation, listener shutdown and durable task state.
func (s *Scheduler) WithUpdateDrain(activate func() bool) bool {
	select {
	case s.fifo <- struct{}{}:
	default:
		return false
	}
	defer func() { <-s.fifo }()
	if s.stopping() {
		return false
	}
	s.Tasks.mu.Lock()
	busy := len(s.Tasks.executing) > 0
	s.Tasks.mu.Unlock()
	if busy {
		return false
	}
	if activate() {
		s.mu.Lock()
		s.updateDraining = true
		if s.timer != nil {
			s.timer.Stop()
			s.timer = nil
		}
		s.mu.Unlock()
	}
	return true
}
