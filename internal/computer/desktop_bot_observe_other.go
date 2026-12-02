//go:build !darwin || !cgo || !godbot_mac_capture_native

package computer

import "context"

func botWindowObservationSupported() bool { return false }

func (*WebService) checkBotWindowObservation(context.Context) error {
	return ErrBotWindowObservationUnavailable
}

func (*WebService) observeBotWindow(context.Context, BotWindowObservationRequest) (BotWindowObservationResult, error) {
	return BotWindowObservationResult{}, ErrBotWindowObservationUnavailable
}
