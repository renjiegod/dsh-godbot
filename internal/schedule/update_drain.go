package schedule

// WithUpdateDrain fences the scheduler's delivery and management FIFO while a
// managed activation commits. It closes admission on success; Close still owns
// cancellation, listener shutdown and durable task state. A confirmed
// interruption can proceed after delivery commits while its turn is still active.
func (s *Scheduler) WithUpdateDrain(interrupt bool, activate func() bool) (bool, int) {
	select {
	case s.fifo <- struct{}{}:
	default:
		return false, 0
	}
	defer func() { <-s.fifo }()
	if s.stopping() {
		return false, 0
	}
	s.Tasks.mu.Lock()
	active := len(s.Tasks.executing)
	s.Tasks.mu.Unlock()
	if active > 0 && !interrupt {
		return false, active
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
	return true, 0
}
