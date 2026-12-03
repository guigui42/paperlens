package copilot

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/guigui42/paperlens/internal/search"
)

type cleanupSession interface {
	Abort(context.Context) error
	Disconnect() error
}

// cleanupSession releases one search on the shared runtime. There is no
// process to stop, so safety rests on bounded calls and on verifying that the
// session's state and the search directory no longer exist. A session may be
// nil when creation failed or never happened. An unverified teardown, including
// a failed disconnect, ends the process through Fatal; a failed abort followed
// by a confirmed disconnect only fails this search.
func (a *Agent) cleanupSession(cancelled bool, dir, state string, session cleanupSession, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	rpcFailed, stuck, detached := false, false, true
	// Disconnect takes no context; bound it on the wall clock.
	bounded := func(stage string, f func() error) {
		if stuck {
			return
		}
		done := make(chan error, 1)
		go func() { done <- f() }()
		select {
		case err := <-done:
			if err != nil {
				rpcFailed = true
				slog.Warn("copilot session teardown failed", "stage", stage)
				// Without a confirmed disconnect the shared runtime may still
				// hold the session and write its state.
				if stage == "disconnect" {
					detached = false
				}
			}
		case <-ctx.Done():
			stuck = true
			slog.Warn("copilot session teardown timed out", "stage", stage)
		}
	}
	if session != nil {
		if cancelled {
			bounded("abort", func() error { return session.Abort(ctx) })
		}
		bounded("disconnect", session.Disconnect)
	}
	// Session files live in the per-search ConfigDirectory, where session.delete
	// cannot find them (it looks in the shared home). Disconnect releases the
	// runtime's in-memory session; removing the directory below deletes the
	// transcript, and the idle timeout reaps a session whose create never
	// returned.
	stateErr := os.RemoveAll(state)
	_, stateStat := os.Lstat(state)
	removeErr := os.RemoveAll(dir)
	_, statErr := os.Lstat(dir)
	unsafe := stuck || !detached || stateErr != nil || !errors.Is(stateStat, os.ErrNotExist) || removeErr != nil || !errors.Is(statErr, os.ErrNotExist)
	if unsafe {
		slog.Error("copilot session teardown unverified", "teardown_stuck", stuck, "disconnect_unconfirmed", !detached,
			"session_state_remains", !errors.Is(stateStat, os.ErrNotExist), "state_absence_unconfirmed", !errors.Is(statErr, os.ErrNotExist))
		a.fail("teardown")
		return search.ErrAIDisabled
	}
	if rpcFailed {
		return search.ErrAITeardown
	}
	return nil
}
