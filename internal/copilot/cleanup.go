package copilot

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/guigui42/paperlens/internal/search"
)

type cleanupSession interface {
	Abort(context.Context) error
	Disconnect() error
}
type cleanupClient interface {
	DeleteSession(context.Context, string) error
	Stop() error
	ForceStop()
}

func (a *Agent) cleanupRuntime(cancelled bool, dir, id string, session cleanupSession, client cleanupClient, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var forced atomic.Bool
	var forceOnce sync.Once
	forceDone := make(chan struct{})
	force := func() {
		forceOnce.Do(func() {
			forced.Store(true)
			client.ForceStop()
			close(forceDone)
		})
	}
	// Disconnect has no context in the pinned SDK. ForceStop unblocks its RPC
	// and Stop's I/O; forced or unconfirmed termination remains fail-closed.
	timer := time.AfterFunc(timeout, force)
	rpcFailed := false
	warn := func(stage string, err error) {
		if err != nil {
			rpcFailed = true
			slog.Warn("copilot session teardown failed", "stage", stage)
		}
	}
	if session != nil {
		if cancelled {
			warn("abort", session.Abort(ctx))
		}
		warn("disconnect", session.Disconnect())
		if !forced.Load() {
			warn("delete", client.DeleteSession(ctx, id))
		}
	}
	stopErr := client.Stop()
	if stopErr != nil {
		force()
	}
	if !timer.Stop() {
		<-forceDone
	}
	removeErr := os.RemoveAll(dir)
	_, statErr := os.Lstat(dir)
	unsafe := forced.Load() || stopErr != nil || removeErr != nil || !errors.Is(statErr, os.ErrNotExist)
	if unsafe {
		a.unhealthy.Store(true)
		slog.Error("copilot AI disabled until restart",
			"forced_shutdown", forced.Load(), "shutdown_unconfirmed", stopErr != nil,
			"state_removal_failed", removeErr != nil, "state_absence_unconfirmed", !errors.Is(statErr, os.ErrNotExist))
		return search.ErrAIDisabled
	}
	if rpcFailed {
		return search.ErrAITeardown
	}
	return nil
}

// cleanupSession releases one search on the shared runtime. There is no
// process to stop, so safety rests on bounded RPCs and on verifying that the
// session's state and the search directory no longer exist. A session may be
// nil when creation failed or never happened.
func (a *Agent) cleanupSession(cancelled bool, dir, state string, session cleanupSession, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	rpcFailed, stuck := false, false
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
	unsafe := stuck || stateErr != nil || !errors.Is(stateStat, os.ErrNotExist) || removeErr != nil || !errors.Is(statErr, os.ErrNotExist)
	if unsafe {
		a.unhealthy.Store(true)
		slog.Error("copilot AI disabled until restart", "teardown_stuck", stuck,
			"session_state_remains", !errors.Is(stateStat, os.ErrNotExist), "state_absence_unconfirmed", !errors.Is(statErr, os.ErrNotExist))
		return search.ErrAIDisabled
	}
	if rpcFailed {
		return search.ErrAITeardown
	}
	return nil
}
