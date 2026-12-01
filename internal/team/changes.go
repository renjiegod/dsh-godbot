package team

import "context"

// WorkspaceChanges is supplied by a running workspace. JS 0.2.71 kept these
// summaries in memory and removed them when the owning Session was disposed.
type WorkspaceChanges interface {
	Summary(ctx context.Context, sessionID string, seq int64) (map[string]any, bool)
	Diff(ctx context.Context, sessionID string, seq, index int64) (map[string]any, bool)
}

func (s *Service) changes(v *readView, endpoint string, body object) Reply {
	sessionID := str(body["sessionId"])
	seq, valid := coercedInteger(body["seq"])
	var summary map[string]any
	available := false
	reader := s.config.Changes
	if reader != nil && valid && body["seq"] != nil && (v.workspace().ownerOf(sessionID) != "" || v.workspace().roomOf(sessionID) != nil) {
		event := first(v.jsonRows("SELECT line FROM session_events WHERE session_id=? AND seq=? AND type='workspace/changes'", sessionID, seq))
		if event != nil {
			summary, available = reader.Summary(v.ctx, sessionID, seq)
			available = available && summary != nil && number(summary["turn"]) == number(obj(event["data"])["turn"])
		}
	}
	if endpoint == "changes-check" {
		return Success(available)
	}
	if !available {
		return Failure("bot/refused", "These changes are no longer available")
	}
	if endpoint == "changes-summary" {
		return Success(summary)
	}
	index, ok := integer(body["index"])
	if !ok || index < 0 || index >= int64(len(objects(summary["files"]))) {
		return Failure("bot/refused", "No such file")
	}
	diff, ok := reader.Diff(v.ctx, sessionID, seq, index)
	if !ok {
		return Failure("bot/refused", "These changes are no longer available")
	}
	return Success(diff)
}
