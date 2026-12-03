package copilot

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guigui42/paperlens/internal/search"
	sdk "github.com/microsoft/copilot-sdk/go/v2"
)

// fakeServer is a shared runtime's session store as seen over the API.
type fakeServer struct {
	mu        sync.Mutex
	sessions  map[string]time.Time
	deleteErr error // returned instead of deleting
	listErr   error
	keep      bool // answer "not found" but keep listing the session
	block     bool // hold every deletion until its context ends
	closed    []string
}

var errNotFound = &sdk.RPCError{Code: -32603, Message: "Request session.delete failed with message: Session file not found for x"}

func newFakeServer(ids ...string) *fakeServer {
	f := &fakeServer{sessions: map[string]time.Time{}}
	for _, id := range ids {
		f.sessions[id] = time.Now()
	}
	return f
}

func (f *fakeServer) DeleteSession(ctx context.Context, id string) error {
	if f.block {
		<-ctx.Done()
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.sessions[id]; !ok || f.keep {
		return errNotFound
	}
	delete(f.sessions, id)
	return nil
}

func (f *fakeServer) ListSessions(context.Context, *sdk.SessionListFilter) ([]sdk.SessionMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []sdk.SessionMetadata
	for id, modified := range f.sessions {
		out = append(out, sdk.SessionMetadata{SessionID: id, ModifiedTime: modified})
	}
	return out, nil
}

func (f *fakeServer) GetSessionMetadata(_ context.Context, id string) (*sdk.SessionMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	if modified, ok := f.sessions[id]; ok {
		return &sdk.SessionMetadata{SessionID: id, ModifiedTime: modified}, nil
	}
	return nil, nil
}

func (f *fakeServer) CloseSession(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, id)
	return nil
}

func (f *fakeServer) has(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.sessions[id]
	return ok
}

// remoteAgent is a remote-mode agent whose recovery never starts, so tests
// observe the disabled state directly.
func remoteAgent(t *testing.T) (*Agent, *atomic.Int32) {
	lag := listingLag
	listingLag = time.Millisecond
	t.Cleanup(func() { listingLag = lag })
	a := &Agent{Remote: &Remote{Host: "127.0.0.1", Port: 1, Token: "synthetic"}}
	return a, fatalCounter(a)
}

func TestRemoteTeardownNeedsServerConfirmation(t *testing.T) {
	transport := errors.New("synthetic transport failure")
	for _, tc := range []struct {
		name    string
		server  func(id string) *fakeServer
		tracked bool
		want    error
	}{
		{"never created", func(string) *fakeServer { return newFakeServer() }, false, nil},
		{"deleted", func(id string) *fakeServer { return newFakeServer(id) }, true, nil},
		{"not found and not listed", func(string) *fakeServer { return newFakeServer() }, true, nil},
		{"not found but still listed", func(id string) *fakeServer { f := newFakeServer(id); f.keep = true; return f }, true, search.ErrAIUnavailable},
		{"not found but listing fails", func(string) *fakeServer { f := newFakeServer(); f.listErr = transport; return f }, true, search.ErrAIUnavailable},
		// A transport error never counts as deletion, even when a later
		// listing (which only sees persisted sessions) is empty.
		{"transport error", func(string) *fakeServer { f := newFakeServer(); f.deleteErr = transport; return f }, true, search.ErrAIUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, fatal := remoteAgent(t)
			id := sessionID()
			if tc.tracked {
				a.track(id, possiblyCreated)
			}
			server := tc.server(id)
			err := a.remoteTeardown(server, false, id, teardownSession{})
			if !errors.Is(err, tc.want) || (tc.want == nil) != !a.unhealthy.Load() || a.isTracked(id) != (tc.want != nil) {
				t.Fatal(err, a.unhealthy.Load(), a.isTracked(id))
			}
			if fatal.Load() != 0 || a.Failed() {
				t.Fatal("a remote runtime failure must not end the process")
			}
			if tc.want == nil && server.has(id) {
				t.Fatal("session left on the server")
			}
		})
	}
}

func TestRemoteTeardownDisconnectFailureStillDeletes(t *testing.T) {
	a, _ := remoteAgent(t)
	id := sessionID()
	a.track(id, confirmedCreated)
	server := newFakeServer(id)
	err := a.remoteTeardown(server, true, id, teardownSession{abortErr: errors.New("synthetic"), detachErr: errors.New("synthetic")})
	if !errors.Is(err, search.ErrAITeardown) || a.unhealthy.Load() || server.has(id) {
		t.Fatal(err)
	}
	// Idempotent: a second release of the same search does nothing.
	if err = a.remoteTeardown(server, false, id, nil); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileRemovesOnlyPaperlensSessions(t *testing.T) {
	owned, tracked, other := sessionID(), sessionID(), "n8n-copilot-3f1c"
	fresh, stale := checkID(), checkID()
	server := newFakeServer(owned, other, fresh, stale, "paperlens-unrelated-name")
	server.sessions[stale] = time.Now().Add(-2 * checkStaleAfter)
	a, _ := remoteAgent(t)
	a.track(tracked, possiblyCreated)
	removed, err := a.reconcile(context.Background(), server)
	if err != nil || removed != 3 {
		t.Fatal(removed, err)
	}
	for _, id := range []string{owned, stale} {
		if server.has(id) || !slices.Contains(server.closed, id) {
			t.Fatal("leftover session not closed and deleted", id)
		}
	}
	for _, id := range []string{other, fresh, "paperlens-unrelated-name"} {
		if !server.has(id) {
			t.Fatal("reconciliation touched a session Paperlens does not own", id)
		}
	}
	if len(a.trackedIDs()) != 0 {
		t.Fatal("tracked session not cleared")
	}
	stuck := newFakeServer(sessionID())
	stuck.keep = true
	if _, err = a.reconcile(context.Background(), stuck); err == nil {
		t.Fatal("reconciliation succeeded while a Paperlens session remained")
	}
	broken := newFakeServer()
	broken.listErr = errors.New("synthetic")
	if _, err = a.reconcile(context.Background(), broken); err == nil {
		t.Fatal("reconciliation succeeded without listing")
	}
}

func TestReconcileStopsWhenCancelled(t *testing.T) {
	a, _ := remoteAgent(t)
	server := newFakeServer()
	server.block = true
	for range 20 {
		id := sessionID()
		server.sessions[id] = time.Now()
		a.track(id, possiblyCreated)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	removed, err := a.reconcile(ctx, server)
	// Uncancellable, each blocked deletion would hold for remoteStepTimeout.
	if err == nil || removed != 0 || time.Since(start) > remoteStepTimeout/2 {
		t.Fatal(removed, err, time.Since(start))
	}
	if len(a.trackedIDs()) != 20 {
		t.Fatal("a cancelled reconciliation untracked sessions it did not remove")
	}
}

func TestRemoteModeAdmitsSearchesOnlyAfterReconciliation(t *testing.T) {
	a, fatal := remoteAgent(t)
	if err := a.Prepare(); err != nil {
		t.Fatal(err)
	}
	defer a.stopRecovery()
	if _, err := a.Begin(context.Background()); !errors.Is(err, search.ErrAIUnavailable) {
		t.Fatal("search admitted before startup reconciliation", err)
	}
	if a.AIState() != "disabled (remote runtime reconnecting or reconciling)" || a.Failed() || fatal.Load() != 0 {
		t.Fatal(a.AIState())
	}
	a.reconcileFailed.Store(true)
	if a.AIState() != "disabled (Paperlens sessions may remain on the remote runtime; restart copilot-runtime)" {
		t.Fatal(a.AIState())
	}
}
