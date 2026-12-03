package copilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	os.Mkdir(filepath.Join(root, "search-orphan"), 0700)
	os.WriteFile(filepath.Join(root, "search-orphan", "events.jsonl"), []byte("synthetic"), 0600)
	os.Mkdir(filepath.Join(root, pkgCacheName), 0700)
	a := Agent{Path: "/example/copilot", Root: root}
	if err := a.Prepare(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	entries, _ := os.ReadDir(root)
	if len(entries) != 2 || entries[0].Name() != runtimeLockName || entries[1].Name() != pkgCacheName {
		t.Fatal("orphan transcript remains or package cache was dropped")
	}
	os.WriteFile(filepath.Join(root, "not-ours"), []byte("safe"), 0600)
	if err := a.Prepare(); err == nil {
		t.Fatal("non-dedicated storage accepted")
	}
}
func TestPinnedRuntimeLifecycle(t *testing.T) {
	path := os.Getenv("PAPERLENS_TEST_CLI")
	if path == "" {
		t.Skip("set PAPERLENS_TEST_CLI to the checksum-verified v1.0.109 release executable")
	}
	root := t.TempDir()
	a := Agent{Path: path, Root: root, Spawned: true}
	if err := a.Prepare(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	dir, err := os.MkdirTemp(root, "search-")
	if err != nil {
		t.Fatal(err)
	}
	client := a.spawnedClient(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err = client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer client.Stop()
	if _, err = client.Ping(ctx, "synthetic lifecycle check"); err != nil {
		t.Fatal(err)
	}
	session, err := client.CreateSession(ctx, sessionConfig(ctx, dir, "gpt-5.4", emptyTools{}))
	if err != nil {
		t.Fatal(err)
	}
	if err = verifyToolSurface(ctx, session); err != nil {
		t.Fatal(err)
	}
	if _, err = session.RPC.Tools.InitializeAndValidate(ctx); err != nil {
		t.Fatal(err)
	}
	metadata, err := session.RPC.Tools.GetCurrentMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(metadata.Tools) != 3 {
		t.Fatalf("unexpected runtime tools: %+v", metadata.Tools)
	}
	for _, tool := range metadata.Tools {
		switch tool.Name {
		case "lookup_metadata", "search_documents", "read_document_excerpts":
		default:
			t.Fatalf("unexpected tool %s", tool.Name)
		}
	}
	if err = session.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if err = client.DeleteSession(ctx, session.SessionID); err != nil {
		t.Fatal(err)
	}
	if err = client.Stop(); err != nil {
		t.Fatal(err)
	}
	if err = os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	for _, entry := range entries {
		if entry.Name() != runtimeLockName && entry.Name() != pkgCacheName {
			t.Fatal("runtime data survived cleanup", entry.Name())
		}
	}
	if err != nil {
		t.Fatal(err)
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
