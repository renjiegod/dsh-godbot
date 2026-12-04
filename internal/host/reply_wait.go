package host

import (
	"time"

	"github.com/renjiegod/godbot/internal/agent"
)

const replyWarningDelay = 2 * time.Minute

// replyWait is scoped to a turn and its active stream. A retry can span two
// streams while the agent backs off.
type replyWait struct {
	turn     int64
	attempt  string
	progress time.Time
	status   string
	timer    *time.Timer
}

func (r *Runtime) trackReplyWait(frame agent.Frame) {
	if frame.Type == "chunk" && (frame.Chunk == nil || !frame.Chunk.AdvancesReply()) {
		return
	}
	f := &r.feed
	f.mu.Lock()
	if f.stopped {
		f.mu.Unlock()
		return
	}
	reply := f.replies[frame.SessionID]
	changed := false
	if frame.Type == "start" {
		next := &replyWait{turn: frame.Turn, attempt: frame.AttemptID, progress: time.Now()}
		if reply != nil {
			if reply.timer != nil {
				reply.timer.Stop()
			}
			if reply.turn == next.turn && reply.status == "retrying" {
				next.status = reply.status
			}
			changed = reply.status != next.status
		}
		if f.replies == nil {
			f.replies = make(map[string]*replyWait)
		}
		f.replies[frame.SessionID] = next
		next.timer = time.AfterFunc(replyWarningDelay, func() { r.warnReplyWait(frame.SessionID, next) })
	} else if reply != nil && reply.attempt == frame.AttemptID {
		switch frame.Type {
		case "chunk":
			reply.progress = time.Now()
			changed = reply.status != ""
			reply.status = ""
			if reply.timer == nil {
				reply.timer = time.AfterFunc(replyWarningDelay, func() { r.warnReplyWait(frame.SessionID, reply) })
			}
		case "retry":
			changed = reply.status != "retrying"
			reply.status = "retrying"
		case "end":
			reply.attempt = ""
			if reply.timer != nil {
				reply.timer.Stop()
				reply.timer = nil
			}
			if reply.status != "retrying" {
				changed = reply.status != ""
				delete(f.replies, frame.SessionID)
			}
		}
	}
	f.mu.Unlock()
	if changed {
		r.liveChanged()
	}
}

func (r *Runtime) warnReplyWait(sessionID string, reply *replyWait) {
	f := &r.feed
	f.mu.Lock()
	if f.stopped || f.replies[sessionID] != reply || reply.timer == nil {
		f.mu.Unlock()
		return
	}
	if left := replyWarningDelay - time.Since(reply.progress); left > 0 {
		reply.timer.Reset(left)
		f.mu.Unlock()
		return
	}
	reply.timer = nil
	changed := reply.status == ""
	if changed {
		reply.status = "waiting"
	}
	f.mu.Unlock()
	if changed {
		r.liveChanged()
	}
}

func (r *Runtime) replyRetrying(sessionID string, turn int64) {
	f := &r.feed
	f.mu.Lock()
	if f.stopped {
		f.mu.Unlock()
		return
	}
	if f.replies == nil {
		f.replies = make(map[string]*replyWait)
	}
	prior := f.replies[sessionID]
	changed := prior == nil || prior.turn != turn || prior.status != "retrying"
	if prior != nil && prior.timer != nil {
		prior.timer.Stop()
	}
	f.replies[sessionID] = &replyWait{turn: turn, status: "retrying"}
	f.mu.Unlock()
	if changed {
		r.liveChanged()
	}
}

func (r *Runtime) clearReplyWait(sessionID string, turn int64) {
	f := &r.feed
	f.mu.Lock()
	reply := f.replies[sessionID]
	if reply == nil || reply.turn != turn {
		f.mu.Unlock()
		return
	}
	if reply.timer != nil {
		reply.timer.Stop()
	}
	changed := reply.status != ""
	delete(f.replies, sessionID)
	f.mu.Unlock()
	if changed {
		r.liveChanged()
	}
}

func (r *Runtime) replyWaitStatus(sessionID string, turn int64) string {
	r.feed.mu.Lock()
	defer r.feed.mu.Unlock()
	if reply := r.feed.replies[sessionID]; reply != nil && reply.turn == turn {
		return reply.status
	}
	return ""
}
