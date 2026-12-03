package copilot

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	sdk "github.com/microsoft/copilot-sdk/go/v2"
)

// Bounds for the shared runtime. Variables so tests can shorten them.
var (
	teardownTimeout  = 10 * time.Second
	stopTimeout      = 10 * time.Second
	livenessEvery    = 30 * time.Second
	livenessTimeout  = 5 * time.Second
	livenessFailures = 3
)

// sessionIdleSeconds lets the runtime reap a session whose create never
// returned to Paperlens, so it was never disconnected.
const sessionIdleSeconds = 300

// scrubbedEnv never reaches the in-process runtime, which copies the whole
// process environment: credentials are passed explicitly and only Paperlens
// decides where the runtime writes.
var scrubbedEnv = []string{
	"GH_TOKEN", "GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN_FILE",
	"PAPERLESS_TOKEN", "PAPERLESS_TOKEN_FILE", "COPILOT_SDK_DEFAULT_CONNECTION",
	"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
}

// home is the shared runtime's COPILOT_HOME and HOME. Session files never go
// here: each session's ConfigDirectory is its own search directory.
func (a *Agent) home() string { return filepath.Join(a.Root, homeName) }

func (a *Agent) cacheHome() string {
	if a.CacheHome != "" {
		return a.CacheHome
	}
	return a.home()
}

// processEnv prepares the process environment the runtime inherits. It runs
// after configuration is loaded, so removing credentials loses nothing.
// HOME is process-wide because the native runtime reads it live, not from the
// SDK's snapshot; Paperlens itself never uses it. TMPDIR is left alone, so the
// runtime's few temporary files and Paperlens's large upload parts both stay
// on the noexec /tmp.
func (a *Agent) processEnv() error {
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "OTEL_") {
			if err := os.Unsetenv(key); err != nil {
				return err
			}
		}
	}
	for _, key := range scrubbedEnv {
		if err := os.Unsetenv(key); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(a.home(), 0700); err != nil {
		return err
	}
	// The bundle is extracted under COPILOT_HOME when Start runs.
	for k, v := range map[string]string{
		"HOME": a.home(), "COPILOT_HOME": a.cacheHome(), "COPILOT_GITHUB_TELEMETRY_DISABLED": "true", "COPILOT_TELEMETRY_DISABLED": "true",
		"COPILOT_RUNTIME_PROCESS_FILE_LOGGING": "0",
	} {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	if a.Path != "" {
		return os.Setenv("COPILOT_CLI_PATH", a.Path)
	}
	return os.Unsetenv("COPILOT_CLI_PATH")
}

// lock serialises runtime start and stop. A search waiting behind a slow
// start gives up when its own context ends.
func (a *Agent) lock(ctx context.Context) error {
	a.lockOnce.Do(func() { a.sharedLock = make(chan struct{}, 1) })
	select {
	case a.sharedLock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *Agent) unlock() { <-a.sharedLock }

// Failed reports whether the in-process runtime was declared untrustworthy.
// A remote runtime failure only disables AI until recovery, so it never
// fails the process.
func (a *Agent) Failed() bool { return a.Remote == nil && a.unhealthy.Load() }

// Start loads the shared in-process runtime once. Warm calls it at boot; a
// search calls it again only if that failed. A start is bounded by the
// caller's context: the SDK returns when it ends and disposes the runtime.
// In remote mode it connects to the shared server, reconnecting if needed.
func (a *Agent) Start(ctx context.Context) (*sdk.Client, error) {
	if a.Remote != nil {
		return a.startRemote(ctx)
	}
	if err := a.lock(ctx); err != nil {
		return nil, err
	}
	defer a.unlock()
	if a.shared != nil {
		return a.shared, nil
	}
	if a.owner == nil {
		return nil, errors.New("runtime root must be prepared before start")
	}
	if err := a.processEnv(); err != nil {
		return nil, err
	}
	client := sdk.NewClient(&sdk.ClientOptions{
		Runtime: sdk.InProcessConnection{BaseDirectory: a.home(), SessionIdleTimeoutSeconds: sessionIdleSeconds},
		Mode:    sdk.ModeEmpty,
		GitHub:  sdk.ClientGitHubOptions{Token: a.Token, UseLoggedInUser: sdk.Bool(false)},
		// No Telemetry config: the runtime exports nothing.
		Observability: sdk.ClientObservabilityOptions{LogLevel: "none"},
	})
	if err := client.Start(ctx); err != nil {
		return nil, err
	}
	a.shared = client
	a.stopWatch, a.watchDone = make(chan struct{}), make(chan struct{})
	go a.watch(client, a.stopWatch, a.watchDone)
	return client, nil
}

// Stop unloads the shared runtime at shutdown, or disconnects from the
// remote one, bounded on the wall clock.
func (a *Agent) Stop() error {
	// Recovery takes the start lock, so it must end before Stop takes it.
	a.stopRecovery()
	if err := a.lock(context.Background()); err != nil {
		return err
	}
	defer a.unlock()
	if a.shared == nil {
		return nil
	}
	client := a.shared
	a.shared = nil
	if a.stopWatch != nil {
		close(a.stopWatch)
		<-a.watchDone
		a.stopWatch, a.watchDone = nil, nil
	}
	done := make(chan error, 1)
	go func() { done <- client.Stop() }()
	select {
	case err := <-done:
		return err
	case <-time.After(stopTimeout):
		return errors.New("copilot runtime did not stop in time")
	}
}

// watch pings the runtime; a hung or failing runtime cannot be restarted
// in-process, so repeated failures end the process. In remote mode one
// failure disables AI and starts recovery, and watching pauses meanwhile.
func (a *Agent) watch(client pinger, stop, done chan struct{}) {
	defer close(done)
	tick := time.NewTicker(livenessEvery)
	defer tick.Stop()
	failures := 0
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		if a.Remote != nil && a.unhealthy.Load() {
			failures = 0
			continue
		}
		if alive(client) {
			failures = 0
			continue
		}
		failures++
		slog.Warn("copilot runtime liveness check failed", "consecutive", failures)
		if a.Remote != nil {
			a.fail("liveness")
			failures = 0
			continue
		}
		if failures >= livenessFailures {
			a.fail("liveness")
			return
		}
	}
}

type pinger interface {
	Ping(context.Context, string) (*sdk.PingResponse, error)
}

// alive bounds a ping on the wall clock too, since a native call may ignore
// its context.
func alive(client pinger) bool {
	ctx, cancel := context.WithTimeout(context.Background(), livenessTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.Ping(ctx, "paperlens liveness")
		done <- err
	}()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(livenessTimeout + time.Second):
		return false
	}
}

// fail disables AI and asks the process to exit, once. In remote mode it
// disables AI until recovery reconciles the shared server instead.
func (a *Agent) fail(reason string) {
	if a.Remote != nil {
		a.disable(reason)
		return
	}
	a.unhealthy.Store(true)
	a.fatalOnce.Do(func() {
		slog.Error("copilot runtime can no longer be trusted; exiting so the container restarts", "reason", reason)
		if a.Fatal != nil {
			go a.Fatal(reason)
		}
	})
}
