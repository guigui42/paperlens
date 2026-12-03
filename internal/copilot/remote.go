package copilot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/guigui42/paperlens/internal/search"
	sdk "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/microsoft/copilot-sdk/go/v2/rpc"
)

// Remote addresses a shared `copilot-runtime --server`. The server owns the
// GitHub credential, its home and session storage; Paperlens only sends the
// connection token and trusts the server to keep sessions apart.
type Remote struct {
	Host  string
	Port  int
	Token string
}

// Bounds for remote mode. Variables so tests can shorten them.
var (
	remoteStepTimeout = 5 * time.Second
	recoverBackoffMin = time.Second
	recoverBackoffMax = 30 * time.Second
	reconcileRetry    = time.Minute
	remoteWarmWait    = 15 * time.Second
	drainPoll         = 100 * time.Millisecond
	// checkStaleAfter lets reconciliation remove sessions left by a killed
	// runtime-check without touching one that is still running.
	checkStaleAfter = 10 * time.Minute
	// listingLag covers the delay before the server lists a new session, so
	// an absent listing is only trusted when it stays absent that long.
	listingLag = 1500 * time.Millisecond
)

var (
	searchSessionID = regexp.MustCompile(`^paperlens-[0-9a-f]{24}$`)
	checkSessionID  = regexp.MustCompile(`^paperlens-check-[0-9a-f]{24}$`)
)

// sessionTrack records what Paperlens knows about a session it asked the
// shared server to create. An ID absent from the tracker was never sent.
type sessionTrack int

const (
	possiblyCreated sessionTrack = iota + 1
	confirmedCreated
)

// remoteRuntime is the part of the shared server used to remove sessions.
type remoteRuntime interface {
	DeleteSession(context.Context, string) error
	ListSessions(context.Context, *sdk.SessionListFilter) ([]sdk.SessionMetadata, error)
	GetSessionMetadata(context.Context, string) (*sdk.SessionMetadata, error)
	CloseSession(context.Context, string) error
}

type sdkRemote struct{ *sdk.Client }

// CloseSession aborts and disposes a session the server still holds active,
// whichever connection created it. It succeeds for unknown sessions.
func (c sdkRemote) CloseSession(ctx context.Context, id string) error {
	_, err := c.RPC.Sessions.Close(ctx, &rpc.SessionsCloseRequest{SessionID: id})
	return err
}

func (a *Agent) track(id string, state sessionTrack) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tracked == nil {
		a.tracked = map[string]sessionTrack{}
	}
	a.tracked[id] = state
}

func (a *Agent) untrack(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.tracked, id)
}

func (a *Agent) isTracked(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.tracked[id]
	return ok
}

func (a *Agent) trackedIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := make([]string, 0, len(a.tracked))
	for id := range a.tracked {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// bounded runs f on the wall clock as well as ctx, since a call that ignores
// its context must not hold teardown or recovery forever.
func bounded(ctx context.Context, f func() error) error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// step bounds one RPC by remoteStepTimeout within ctx.
func step(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, remoteStepTimeout)
	defer cancel()
	return bounded(ctx, func() error { return f(ctx) })
}

// notFound reports the server's own answer that a session does not exist.
// Transport and other failures never qualify.
func notFound(err error) bool {
	var rpcErr *sdk.RPCError
	return errors.As(err, &rpcErr) && strings.Contains(rpcErr.Message, "Session file not found")
}

// confirmGone deletes a session and reports whether the server confirmed it
// no longer exists: either the delete succeeded, or the server answered "not
// found", has no metadata for it, and two fresh listings listingLag apart do
// not contain it. Sessions are created with their ID as name, so a listing
// covers them; a session that is neither listed nor has metadata has no
// persisted events, which is where prompts and tool results are stored.
func confirmGone(ctx context.Context, rt remoteRuntime, id string) bool {
	err := step(ctx, func(ctx context.Context) error { return rt.DeleteSession(ctx, id) })
	if err == nil {
		return true
	}
	if !notFound(err) {
		return false
	}
	var meta *sdk.SessionMetadata
	if err = step(ctx, func(ctx context.Context) (e error) { meta, e = rt.GetSessionMetadata(ctx, id); return e }); err != nil || meta != nil {
		return false
	}
	for i := 0; i < 2; i++ {
		if i > 0 && !sleep(ctx, listingLag) {
			return false
		}
		var listed []sdk.SessionMetadata
		if err = step(ctx, func(ctx context.Context) (e error) { listed, e = rt.ListSessions(ctx, nil); return e }); err != nil {
			return false
		}
		if slices.ContainsFunc(listed, func(m sdk.SessionMetadata) bool { return m.SessionID == id }) {
			return false
		}
	}
	return true
}

// remoteTeardown releases one search on the shared server. It is idempotent:
// an untracked session was never sent, a confirmed deletion untracks it, and
// an unconfirmed one stays tracked for reconciliation while AI is disabled.
func (a *Agent) remoteTeardown(rt remoteRuntime, cancelled bool, id string, session cleanupSession) error {
	if !a.isTracked(id) {
		return nil
	}
	gone, rpcFailed := endRemoteSession(rt, cancelled, id, session)
	if !gone {
		slog.Error("copilot session deletion unconfirmed on the shared runtime")
		a.fail("teardown")
		return a.disabledErr()
	}
	a.untrack(id)
	if rpcFailed {
		return search.ErrAITeardown
	}
	return nil
}

// endRemoteSession aborts (when cancelled) and disconnects a session, then
// deletes it whatever those reported: the server's confirmation decides.
// It runs after the caller's context may have ended, so each step is bounded
// on its own rather than by that context.
func endRemoteSession(rt remoteRuntime, cancelled bool, id string, session cleanupSession) (gone, rpcFailed bool) {
	ctx := context.Background()
	if session != nil {
		if cancelled {
			if step(ctx, session.Abort) != nil {
				rpcFailed = true
				slog.Warn("copilot session teardown failed", "stage", "abort")
			}
		}
		if step(ctx, func(context.Context) error { return session.Disconnect() }) != nil {
			rpcFailed = true
			slog.Warn("copilot session teardown failed", "stage", "disconnect")
		}
	}
	return confirmGone(ctx, rt, id), rpcFailed
}

// ownedSessions lists Paperlens sessions on the shared server. Sessions of
// other clients (such as n8n-copilot) never match.
func ownedSessions(ctx context.Context, rt remoteRuntime, now time.Time) ([]string, error) {
	var listed []sdk.SessionMetadata
	if err := step(ctx, func(ctx context.Context) (e error) { listed, e = rt.ListSessions(ctx, nil); return e }); err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range listed {
		if searchSessionID.MatchString(m.SessionID) || (checkSessionID.MatchString(m.SessionID) && now.Sub(m.ModifiedTime) > checkStaleAfter) {
			ids = append(ids, m.SessionID)
		}
	}
	return ids, nil
}

// reconcile closes and deletes every Paperlens session left on the shared
// server (tracked by this process or listed from an earlier one) and then
// confirms none remain. It runs only while no search holds a session, and
// stops between and within steps once ctx ends so shutdown is not held up.
func (a *Agent) reconcile(ctx context.Context, rt remoteRuntime) (removed int, err error) {
	listed, err := ownedSessions(ctx, rt, time.Now())
	if err != nil {
		return 0, errors.New("cannot list sessions on the shared runtime")
	}
	targets := a.trackedIDs()
	for _, id := range listed {
		if !slices.Contains(targets, id) {
			targets = append(targets, id)
		}
	}
	for _, id := range targets {
		if ctx.Err() != nil {
			return removed, errors.New("reconciliation cancelled")
		}
		if step(ctx, func(ctx context.Context) error { return rt.CloseSession(ctx, id) }) != nil {
			slog.Warn("copilot leftover session close failed; deleting anyway")
		}
		if !confirmGone(ctx, rt, id) {
			return removed, errors.New("a leftover Paperlens session could not be removed")
		}
		a.untrack(id)
		removed++
	}
	// A session created just before the first listing may appear late.
	if !sleep(ctx, listingLag) {
		return removed, errors.New("reconciliation cancelled")
	}
	remaining, err := ownedSessions(ctx, rt, time.Now())
	if err != nil {
		return removed, errors.New("cannot confirm leftover sessions were removed")
	}
	if len(remaining) > 0 {
		return removed, fmt.Errorf("%d Paperlens sessions remain on the shared runtime", len(remaining))
	}
	return removed, nil
}

// enter admits a search while AI is enabled; leave ends that admission.
// Recovery reconciles only once every admitted search has left.
func (a *Agent) enter() bool {
	a.gateMu.Lock()
	defer a.gateMu.Unlock()
	if a.unhealthy.Load() {
		return false
	}
	a.active++
	return true
}

func (a *Agent) leave() {
	a.gateMu.Lock()
	defer a.gateMu.Unlock()
	a.active--
}

func (a *Agent) activeRuns() int {
	a.gateMu.Lock()
	defer a.gateMu.Unlock()
	return a.active
}

func (a *Agent) disabledErr() error {
	if a.Remote != nil {
		return search.ErrAIUnavailable
	}
	return search.ErrAIDisabled
}

// prepareRemote starts remote mode with AI off: it turns on only after the
// first reconciliation confirms no earlier Paperlens session remains.
func (a *Agent) prepareRemote() {
	a.gateMu.Lock()
	defer a.gateMu.Unlock()
	a.unhealthy.Store(true)
	a.recoverCtx, a.recoverCancel = context.WithCancel(context.Background())
}

// disable turns AI off after a remote runtime failure and starts recovery.
// Keyword search keeps serving; the process does not exit.
func (a *Agent) disable(reason string) {
	a.gateMu.Lock()
	was := a.unhealthy.Swap(true)
	a.failures++
	a.gateMu.Unlock()
	if !was {
		slog.Warn("copilot runtime unavailable; AI disabled, keyword search continues", "mode", "remote", "reason", reason)
	}
	a.startRecovery()
}

func (a *Agent) startRecovery() {
	a.gateMu.Lock()
	defer a.gateMu.Unlock()
	if a.recovering || a.recoverCtx == nil || a.recoverCtx.Err() != nil {
		return
	}
	a.recovering = true
	a.recoverDone = make(chan struct{})
	go a.recover(a.recoverCtx, a.recoverDone)
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// recover waits for admitted searches to finish their own teardown, then
// reconnects with bounded backoff and reconciles. AI is enabled only after a
// clean reconciliation that no new failure raced.
func (a *Agent) recover(ctx context.Context, done chan struct{}) {
	defer close(done)
	enabled := false
	// Only a cancelled recovery ends here. Enabling clears recovering under
	// the same lock, so a failure right after it starts a new recovery.
	defer func() {
		if !enabled {
			a.gateMu.Lock()
			a.recovering = false
			a.gateMu.Unlock()
		}
	}()
	for a.activeRuns() > 0 {
		if !sleep(ctx, drainPoll) {
			return
		}
	}
	backoff := recoverBackoffMin
	for ctx.Err() == nil {
		a.gateMu.Lock()
		episode := a.failures
		a.gateMu.Unlock()
		client, err := a.connect(ctx)
		if err != nil {
			slog.Warn("copilot runtime reconnect failed; retrying", "retry_in", backoff.String())
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min(2*backoff, recoverBackoffMax)
			continue
		}
		backoff = recoverBackoffMin
		removed, err := a.reconcile(ctx, sdkRemote{client})
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			a.gateMu.Lock()
			enabled = a.failures == episode
			if enabled {
				a.unhealthy.Store(false)
				a.reconcileFailed.Store(false)
				a.recovering = false
			}
			a.gateMu.Unlock()
			if enabled {
				slog.Info("copilot runtime reconciled; AI enabled", "mode", "remote", "removed_sessions", removed)
				return
			}
			continue
		}
		a.reconcileFailed.Store(true)
		slog.Error("Paperlens sessions may remain on the shared Copilot runtime; AI stays off. An operator must restart copilot-runtime; Paperlens retries reconciliation automatically",
			"reason", err.Error(), "retry_in", reconcileRetry.String())
		if !sleep(ctx, reconcileRetry) {
			return
		}
	}
}

// connect reaches the shared server, reconnecting the transport if needed.
func (a *Agent) connect(ctx context.Context) (*sdk.Client, error) {
	start, cancel := context.WithTimeout(ctx, remoteStepTimeout)
	defer cancel()
	client, err := a.Start(start)
	if err != nil {
		return nil, err
	}
	if err = bounded(start, func() error { _, e := client.Ping(start, "paperlens reconnect"); return e }); err != nil {
		return nil, err
	}
	return client, nil
}

// warmRemote runs the startup reconciliation and waits briefly for it, so
// AI is usually on before the first search without delaying keyword search
// when the shared runtime is down.
func (a *Agent) warmRemote(ctx context.Context) error {
	a.startRecovery()
	wait, cancel := context.WithTimeout(ctx, remoteWarmWait)
	defer cancel()
	for a.unhealthy.Load() {
		if !sleep(wait, drainPoll) {
			return errors.New("shared copilot runtime not reconciled yet; AI stays off until it is")
		}
	}
	return nil
}

// stopRecovery cancels recovery and waits for it to return.
func (a *Agent) stopRecovery() {
	a.gateMu.Lock()
	cancel, done := a.recoverCancel, a.recoverDone
	a.gateMu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	if done != nil {
		<-done
	}
}

func (a *Agent) startRemote(ctx context.Context) (*sdk.Client, error) {
	if err := a.lock(ctx); err != nil {
		return nil, err
	}
	defer a.unlock()
	if a.shared == nil {
		a.shared = sdk.NewClient(&sdk.ClientOptions{
			Runtime: sdk.TCPConnection{Host: a.Remote.Host, Port: a.Remote.Port, ConnectionToken: a.Remote.Token},
			// The server owns credentials, telemetry, logging and storage; the
			// SDK rejects those options on an attached client.
			Mode: sdk.ModeEmpty,
		})
	}
	if err := a.shared.Start(ctx); err != nil {
		return nil, err
	}
	if a.stopWatch == nil {
		a.stopWatch, a.watchDone = make(chan struct{}), make(chan struct{})
		go a.watch(a.shared, a.stopWatch, a.watchDone)
	}
	return a.shared, nil
}

// AIState describes whether AI is usable, for health output and logs.
func (a *Agent) AIState() string {
	switch {
	case a.Remote == nil && a.unhealthy.Load():
		return "disabled (in-process runtime failed; restarting)"
	case a.Remote == nil:
		return "enabled (in-process runtime)"
	case !a.unhealthy.Load():
		return "enabled (remote runtime)"
	case a.reconcileFailed.Load():
		return "disabled (Paperlens sessions may remain on the remote runtime; restart copilot-runtime)"
	default:
		return "disabled (remote runtime reconnecting or reconciling)"
	}
}
