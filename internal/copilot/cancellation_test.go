package copilot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/guigui42/paperlens/internal/search"
)

func TestSharedRuntimeCancellationCleanup(t *testing.T) {
	runtimeTest(t)
	a := &Agent{Path: os.Getenv("COPILOT_CLI_PATH"), Root: t.TempDir(), CacheHome: sharedCache()}
	if err := a.Prepare(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := a.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(a.Root, "search-cancel-")
	if err != nil {
		t.Fatal(err)
	}
	id := sessionID()
	config := sessionConfig(ctx, dir, "gpt-5.4", emptyTools{})
	config.SessionID = id
	session, err := client.CreateSession(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	err = a.cleanupSession(true, dir, filepath.Join(dir, "session-state", id), session, teardownTimeout)
	if err != nil && !errors.Is(err, search.ErrAITeardown) {
		t.Fatal(err)
	}
	if a.unhealthy.Load() {
		t.Fatal("normal session cancellation disabled AI")
	}
	if _, err = os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancelled session state remains")
	}
}
