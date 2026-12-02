package computer

import (
	"errors"
	"time"
)

var errComputerBusy = errors.New("a remote terminal is active or awaiting approval")

// serviceStop is only available on the private Unix control socket. Closing
// admission and checking active sessions use the same lock as session.open.
func (h *Host) stopPending(now time.Time) bool {
	return h.stopping != "" && now.Before(h.stopUntil)
}

func (h *Host) serviceStop(method, token string) error {
	if !requestID.MatchString(token) {
		return errors.New("invalid local service operation")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("the computer host is stopping")
	}
	if method == "cancel-stop" {
		if h.stopping == token {
			h.stopping = ""
		}
		return nil
	}
	now := time.Now()
	if h.stopPending(now) && h.stopping != token {
		return errors.New("another caller is disabling remote access")
	}
	h.collect(now)
	if h.terminalsBusy(now) {
		return errComputerBusy
	}
	h.stopping, h.stopUntil = token, now.Add(45*time.Second)
	return nil
}

func (h *Host) terminalsBusy(now time.Time) bool {
	for _, s := range h.sessions {
		if s.live() && now.Before(s.expires) || stillClosing(s) {
			return true
		}
	}
	return false
}

func stillClosing(s *session) bool {
	if s.closed == nil {
		return false
	}
	select {
	case <-s.closed:
		return false
	default:
		return true
	}
}
