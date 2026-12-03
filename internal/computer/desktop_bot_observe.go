package computer

import (
	"context"
	"errors"
	"time"
)

// BotWindowObservationRequest identifies one already authorized host tool call.
// The calling host must cancel its context when the authorization is withdrawn.
type BotWindowObservationRequest struct {
	BotID, SessionID, CallID string
	Turn, Step               int64
}

// BotWindowObservationResult is one approved still image of the chosen window.
type BotWindowObservationResult struct {
	PNG           []byte
	Width, Height int
}

//lint:ignore ST1005 displayed directly in the desktop capability response
var ErrBotWindowObservationUnavailable = errors.New("The signed local window observation companion is unavailable")

// ErrBotWindowObservationBusy means a local operation holds the companion.
//
//lint:ignore ST1005 displayed directly in the desktop capability response
var ErrBotWindowObservationBusy = errors.New("The local window observation companion is busy")

// BotWindowObservationConfigured reports platform support and an explicit
// companion configuration. It does not inspect, start or grant a native provider.
func (s *WebService) BotWindowObservationConfigured() bool {
	return s != nil && s.permissions != nil && s.permissions.installed != nil && s.permissions.application != nil &&
		s.permissions.verify != nil && botWindowObservationSupported()
}

// CheckBotWindowObservation rechecks the installed companion and its signature
// before the host asks for approval. It neither starts the app nor checks or
// requests Screen Recording permission. ObserveBotWindow verifies the bundle
// again before starting the approved call.
func (s *WebService) CheckBotWindowObservation(ctx context.Context) error {
	if !s.BotWindowObservationConfigured() {
		return ErrBotWindowObservationUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.checkBotWindowObservation(ctx)
}

// ObserveBotWindow opens a fresh verified companion for an already authorized
// live call. The user must still explicitly choose and approve a window there.
func (s *WebService) ObserveBotWindow(ctx context.Context, req BotWindowObservationRequest) (BotWindowObservationResult, error) {
	if !s.BotWindowObservationConfigured() {
		return BotWindowObservationResult{}, ErrBotWindowObservationUnavailable
	}
	return s.observeBotWindow(ctx, req)
}
