package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ConfirmBoot records the worker that reached the managed HTTP health boundary.
func (c Config) ConfirmBoot(ctx context.Context, version string) error {
	for {
		lock, err := c.lockVersions()
		if err == nil {
			defer lock.Close()
			break
		}
		if !errors.Is(err, errUpdateBusy) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	state := c.ReadState()
	if state.Current != version {
		return fmt.Errorf("the healthy worker version does not match the installed version")
	}
	if !state.BootPending {
		return nil
	}
	state.BootPending, state.BootFailures = false, 0
	return c.writeState(state)
}

// FailedBoot records a failed start while the candidate is still unconfirmed.
// After two attempts it activates the saved previous executable and suppresses
// automatically offering that failed release again.
func (c Config) FailedBoot(ctx context.Context, version string) (state State, rolledBack bool, err error) {
	lock, err := c.lockVersions()
	if err != nil {
		return State{}, false, err
	}
	defer lock.Close()
	state = c.ReadState()
	if state.Current != version || !state.BootPending {
		return state, false, nil
	}
	state.BootFailures++
	if err := c.writeState(state); err != nil || state.BootFailures < 2 {
		return state, false, err
	}
	if state.Previous == "" || CleanVersion(state.Previous) != state.Previous {
		return state, false, fmt.Errorf("a previous version is not available for automatic rollback")
	}
	path := filepath.Join(c.versions(), state.Previous, "godbot")
	if err := checkVersion(ctx, path, state.Previous); err != nil {
		return state, false, err
	}
	binary, err := os.ReadFile(path)
	if err != nil {
		return state, false, err
	}
	state.Rejected = state.Current
	restored, err := c.activate(state, state.Previous, binary, false)
	return restored, err == nil, err
}
