package copilot

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guigui42/paperlens/internal/search"
	sdk "github.com/microsoft/copilot-sdk/go/v2"
)

type teardownSession struct {
	abortErr, detachErr error
	blocked             <-chan struct{}
}

func (s teardownSession) Abort(context.Context) error { return s.abortErr }
func (s teardownSession) Disconnect() error {
	if s.blocked != nil {
		<-s.blocked
	}
	return s.detachErr
}

// searchDir creates a search directory holding synthetic session state.
func searchDir(t *testing.T) (dir, state string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "search-test")
	state = filepath.Join(dir, "session-state", "paperlens-synthetic")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "events.jsonl"), []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	return dir, state
}

func fatalCounter(a *Agent) *atomic.Int32 {
	var n atomic.Int32
	a.Fatal = func(string) { n.Add(1) }
	return &n
}

func TestFailedAbortWithConfirmedDisconnectIsRecoverable(t *testing.T) {
	sensitive := errors.New("PRIVATE_SYNTHETIC_DIAGNOSTIC")
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	dir, state := searchDir(t)
	a := &Agent{}
	fatal := fatalCounter(a)
	err := a.cleanupSession(true, dir, state, teardownSession{abortErr: sensitive}, time.Second)
	if !errors.Is(err, search.ErrAITeardown) || a.Failed() || fatal.Load() != 0 {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("state survived cleanup")
	}
	if strings.Contains(logs.String(), sensitive.Error()) || !strings.Contains(logs.String(), "abort") {
		t.Fatal("unsafe or missing teardown diagnostics")
	}
	dir, state = searchDir(t)
	if err = a.cleanupSession(false, dir, state, nil, time.Second); err != nil || a.Failed() {
		t.Fatal("subsequent cleanup did not recover", err)
	}
}

func TestFailedDisconnectExits(t *testing.T) {
	dir, state := searchDir(t)
	a := &Agent{}
	fatal := fatalCounter(a)
	err := a.cleanupSession(false, dir, state, teardownSession{detachErr: errors.New("synthetic")}, time.Second)
	if !errors.Is(err, search.ErrAIDisabled) || !a.Failed() {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return fatal.Load() == 1 })
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("transcript left behind after a failed disconnect")
	}
}

func TestStartWaitHonoursCallerContext(t *testing.T) {
	a := &Agent{}
	if err := a.lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer a.unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := a.Start(ctx)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("a search waiting behind a hung start ignored its own deadline")
	}
}

func TestUnverifiedStateRemovalExits(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-directory")
	if err := os.WriteFile(file, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	a := &Agent{}
	fatal := fatalCounter(a)
	dir := filepath.Join(file, "search-test")
	err := a.cleanupSession(false, dir, filepath.Join(dir, "session-state", "x"), nil, time.Second)
	if !errors.Is(err, search.ErrAIDisabled) || !a.unhealthy.Load() {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return fatal.Load() == 1 })
	if _, err = a.Rank(context.Background(), "synthetic", emptyTools{}); !errors.Is(err, search.ErrAIDisabled) {
		t.Fatal("latched state not surfaced", err)
	}
	a.fail("again")
	time.Sleep(10 * time.Millisecond)
	if fatal.Load() != 1 {
		t.Fatal("Fatal called more than once")
	}
}

func TestUnresponsiveDisconnectIsBoundedAndExits(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	a := &Agent{}
	fatal := fatalCounter(a)
	dir, state := searchDir(t)
	done := make(chan error, 1)
	go func() {
		done <- a.cleanupSession(true, dir, state, teardownSession{blocked: release}, 10*time.Millisecond)
	}()
	select {
	case err := <-done:
		if !errors.Is(err, search.ErrAIDisabled) || !a.unhealthy.Load() {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("unresponsive disconnect blocked indefinitely")
	}
	waitFor(t, func() bool { return fatal.Load() == 1 })
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("transcript left behind after a stuck disconnect")
	}
}

type fakePinger struct {
	err   error
	block chan struct{}
}

func (p fakePinger) Ping(context.Context, string) (*sdk.PingResponse, error) {
	if p.block != nil {
		<-p.block
	}
	return &sdk.PingResponse{}, p.err
}

func TestLivenessExitsAfterConsecutiveFailures(t *testing.T) {
	every, timeout := livenessEvery, livenessTimeout
	livenessEvery, livenessTimeout = time.Millisecond, 5*time.Millisecond
	defer func() { livenessEvery, livenessTimeout = every, timeout }()
	block := make(chan struct{})
	defer close(block)
	if alive(fakePinger{block: block}) {
		t.Fatal("hung ping counted as alive")
	}
	a := &Agent{}
	fatal := fatalCounter(a)
	stop, done := make(chan struct{}), make(chan struct{})
	go a.watch(fakePinger{err: errors.New("synthetic")}, stop, done)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("liveness did not give up")
	}
	waitFor(t, func() bool { return fatal.Load() == 1 })
	if !a.unhealthy.Load() {
		t.Fatal("AI still enabled after liveness failure")
	}
	healthy := &Agent{}
	fatal = fatalCounter(healthy)
	stop, done = make(chan struct{}), make(chan struct{})
	go healthy.watch(fakePinger{}, stop, done)
	time.Sleep(20 * time.Millisecond)
	close(stop)
	<-done
	if fatal.Load() != 0 || healthy.unhealthy.Load() {
		t.Fatal("healthy runtime reported as failed")
	}
}

func TestProcessEnvKeepsRuntimeInsideItsRoot(t *testing.T) {
	root := t.TempDir()
	for k, v := range map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://invalid.example", "GH_TOKEN": "synthetic",
		"PAPERLESS_TOKEN": "synthetic", "XDG_CACHE_HOME": "/elsewhere", "COPILOT_CLI_PATH": "/elsewhere/copilot", "HOME": "/elsewhere"} {
		t.Setenv(k, v)
	}
	restoreRuntimeEnv(t)
	t.Setenv("TMPDIR", "")
	os.Unsetenv("TMPDIR")
	a := &Agent{Root: root}
	if err := a.processEnv(); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "GH_TOKEN", "PAPERLESS_TOKEN", "XDG_CACHE_HOME", "COPILOT_CLI_PATH"} {
		if _, ok := os.LookupEnv(k); ok {
			t.Fatal("runtime would inherit", k)
		}
	}
	home := filepath.Join(root, homeName)
	if os.Getenv("HOME") != home || os.Getenv("COPILOT_HOME") != home || os.Getenv("COPILOT_TELEMETRY_DISABLED") != "true" {
		t.Fatal("runtime environment not confined to the runtime root")
	}
	// Large upload parts must keep using the noexec temporary mount.
	if os.TempDir() != "/tmp" {
		t.Fatal("Paperlens's temporary directory moved into the runtime root")
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}
