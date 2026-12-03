package copilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/guigui42/paperlens/internal/copilotbundle"
	"github.com/guigui42/paperlens/internal/paperless"
	"github.com/guigui42/paperlens/internal/search"
	sdk "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/microsoft/copilot-sdk/go/v2/rpc"
)

type emptyTools struct{}

func (emptyTools) Seed() search.Seed { return search.Seed{} }
func (emptyTools) Limits() search.Limits {
	return search.Limits{Searches: 6, Candidates: 40, Excerpts: 6, Characters: 2500}
}
func (emptyTools) Lookup() paperless.Vocabulary                               { return paperless.Vocabulary{} }
func (emptyTools) Search(context.Context, string) ([]search.Candidate, error) { return nil, nil }
func (emptyTools) Excerpt(context.Context, int) (search.Evidence, error) {
	return search.Evidence{}, nil
}

func TestPolicyDefaults(t *testing.T) {
	c := sessionConfig(context.Background(), t.TempDir(), "gpt-5.4", emptyTools{})
	if len(c.Tools.AvailableTools) != 3 || *c.EnableConfigDiscovery || *c.Skills.Enabled || *c.Hooks.EnableRepositoryHooks || *c.Hooks.EnableHostHooks ||
		*c.State.EnableCrossSessionStore || *c.State.InfiniteSessions.Enabled || *c.GitHub.TelemetryEnabled || c.Interaction.OnUserInputRequest != nil ||
		c.Permissions.Mode != rpc.PermissionModeManual {
		t.Fatal("unsafe session options")
	}
	for _, name := range []string{"shell", "view", "web_fetch", "task", "mcp:github", "memory", "ask_user"} {
		out, err := c.Hooks.Handlers.OnPreToolUse(sdk.PreToolUseHookInput{ToolName: name}, sdk.HookInvocation{})
		if err != nil || out.PermissionDecision != "deny" {
			t.Fatal("tool escaped allowlist", name)
		}
	}
	for _, name := range []string{"lookup_metadata", "search_documents", "read_document_excerpts"} {
		out, err := c.Hooks.Handlers.OnPreToolUse(sdk.PreToolUseHookInput{ToolName: name}, sdk.HookInvocation{})
		if err != nil || out.PermissionDecision != "allow" {
			t.Fatal(name)
		}
	}
	decision, err := c.Permissions.OnRequest(nil, sdk.PermissionInvocation{})
	if err != nil || string(decision.Kind()) != "denied-by-rules" {
		t.Fatal(decision, err)
	}
}
func TestPrepareOnlyDedicatedStorage(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, homeName)
	for _, dir := range []string{filepath.Join(root, "search-orphan"), filepath.Join(root, pkgCacheName),
		filepath.Join(home, "cache", "copilot-sdk"), filepath.Join(home, ".cache", "copilot")} {
		os.MkdirAll(dir, 0700)
	}
	os.WriteFile(filepath.Join(root, "search-orphan", "events.jsonl"), []byte("synthetic"), 0600)
	os.WriteFile(filepath.Join(home, ".cache", "copilot", "copilot-user-cache.json"), []byte("synthetic"), 0600)
	os.WriteFile(filepath.Join(home, "config.json"), []byte("{}"), 0600)
	a := Agent{Path: "/example/copilot", Root: root}
	if err := a.Prepare(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	entries, _ := os.ReadDir(root)
	if len(entries) != 2 || entries[0].Name() != runtimeLockName || entries[1].Name() != homeName {
		t.Fatal("orphan transcript or v0.5.0 package cache remains", entries)
	}
	kept, _ := os.ReadDir(home)
	if len(kept) != 1 || kept[0].Name() != "cache" {
		t.Fatal("runtime HOME state survived restart or the extracted bundle was dropped", kept)
	}
	os.WriteFile(filepath.Join(root, "not-ours"), []byte("safe"), 0600)
	if err := a.Prepare(); err == nil {
		t.Fatal("non-dedicated storage accepted")
	}
}

// runtimeParent holds one extracted runtime for the whole test process: the
// SDK caches the extracted path per process, as production extracts once.
var runtimeParent string

func TestMain(m *testing.M) {
	var err error
	if runtimeParent, err = os.MkdirTemp("", "paperlens-runtime-"); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(runtimeParent)
	os.Exit(code)
}

// sharedCache is the extraction home every runtime test reuses.
func sharedCache() string { return filepath.Join(runtimeParent, homeName) }

// runtimeTest skips unless a bundled runtime (Docker build stage) or a
// COPILOT_CLI_PATH runtime package is available.
func runtimeTest(t *testing.T) {
	t.Helper()
	if os.Getenv("PAPERLENS_TEST_RUNTIME") == "" {
		t.Skip("set PAPERLENS_TEST_RUNTIME=1 where the Copilot runtime is bundled or COPILOT_CLI_PATH is set")
	}
	restoreRuntimeEnv(t)
}

// restoreRuntimeEnv undoes processEnv's process-wide changes after a test.
func restoreRuntimeEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HOME", "TMPDIR", "COPILOT_HOME", "COPILOT_CLI_PATH", "COPILOT_TELEMETRY_DISABLED",
		"COPILOT_GITHUB_TELEMETRY_DISABLED", "COPILOT_RUNTIME_PROCESS_FILE_LOGGING"} {
		if v, ok := os.LookupEnv(k); ok {
			t.Setenv(k, v)
		} else {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
}

func TestSharedRuntimeLifecycle(t *testing.T) {
	runtimeTest(t)
	t.Setenv("PAPERLENS_RUNTIME_DIR", runtimeParent)
	tmp := os.Getenv("TMPDIR")
	version, err := Smoke(context.Background(), os.Getenv("COPILOT_CLI_PATH"))
	if err != nil || version == "" {
		t.Fatal("runtime-check failed", err)
	}
	// runtime-check is a one-shot process; its TMPDIR is gone afterwards.
	os.Setenv("TMPDIR", tmp)
	if entries, _ := os.ReadDir(runtimeParent); len(entries) != 1 || entries[0].Name() != homeName {
		t.Fatal("runtime-check left state behind", entries)
	}
	root := t.TempDir()
	a := &Agent{Path: os.Getenv("COPILOT_CLI_PATH"), Root: root, CacheHome: sharedCache()}
	if err = a.Prepare(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := a.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		dir, err := os.MkdirTemp(root, "search-")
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
		if err = verifyToolSurface(ctx, session); err != nil {
			t.Fatal(err)
		}
		if err = a.cleanupSession(false, dir, filepath.Join(dir, "session-state", id), session, teardownTimeout); err != nil {
			t.Fatal(err)
		}
		if _, err = client.Ping(ctx, "synthetic lifecycle check"); err != nil {
			t.Fatal("shared runtime stopped answering after a search", err)
		}
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(root)
	for _, entry := range entries {
		if entry.Name() != runtimeLockName && entry.Name() != homeName {
			t.Fatal("search data survived cleanup", entry.Name())
		}
	}
}

func TestAcronymsAreAllCapsShortTokens(t *testing.T) {
	for q, want := range map[string]string{
		"certificat VIA, avis TF 2015 T2 VIA": "VIA,TF,T2",
		"CNI-Guillaume dossier AB1234":        "CNI",
		"AVIS DE TAXE TF MRH CNI":             "DE,TF,MRH",
	} {
		if got := strings.Join(acronyms(q), ","); got != want {
			t.Errorf("%q: got %q, want %q", q, got, want)
		}
	}
	if acronyms("facture électricité 2025") != nil {
		t.Fatal("lowercase words and numbers are not acronyms")
	}
}
