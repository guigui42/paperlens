package copilot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/guigui42/paperlens/internal/paperless"
	"github.com/guigui42/paperlens/internal/search"
	sdk "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/microsoft/copilot-sdk/go/v2/rpc"
)

type smokeTools struct{}

func (smokeTools) Seed() search.Seed { return search.Seed{} }
func (smokeTools) Limits() search.Limits {
	return search.Limits{Searches: 6, Candidates: 40, Excerpts: 6, Characters: 2500}
}
func (smokeTools) Lookup() paperless.Vocabulary { return paperless.Vocabulary{} }
func (smokeTools) Search(context.Context, string) ([]search.Candidate, error) {
	return []search.Candidate{}, nil
}
func (smokeTools) Excerpt(context.Context, int) (search.Evidence, error) {
	return search.Evidence{}, errors.New("no smoke-test documents")
}

// Smoke checks the bundled (or overridden) runtime without credentials or a
// model request and returns its version. It uses its own root, so a running
// server's state is untouched, but reuses the server's extracted bundle.
func Smoke(ctx context.Context, path string) (version string, err error) {
	if path != "" && !filepath.IsAbs(path) {
		return "", errors.New("absolute COPILOT_CLI_PATH required when set")
	}
	parent := os.Getenv("PAPERLENS_RUNTIME_DIR")
	if parent != "" {
		if !filepath.IsAbs(parent) {
			return "", errors.New("absolute PAPERLENS_RUNTIME_DIR required")
		}
		if err := os.MkdirAll(parent, 0700); err != nil {
			return "", err
		}
	}
	root, err := os.MkdirTemp(parent, "search-check-")
	if err != nil {
		return "", err
	}
	a := &Agent{Path: path, Root: root}
	if parent != "" {
		a.CacheHome = filepath.Join(parent, homeName)
	}
	if err = a.Prepare(); err != nil {
		return "", errors.Join(err, os.RemoveAll(root))
	}
	id := sessionID()
	dir := filepath.Join(root, "search-smoke")
	var client *sdk.Client
	var session *sdk.Session
	defer func() {
		if client != nil {
			var target cleanupSession
			if session != nil {
				target = session
			}
			err = errors.Join(err, a.cleanupSession(ctx.Err() != nil, dir, filepath.Join(dir, "session-state", id), target, teardownTimeout))
		}
		err = errors.Join(err, a.Close(), os.RemoveAll(root))
	}()
	if err = os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	if client, err = a.Start(ctx); err != nil {
		return "", fmt.Errorf("cannot start credential-free smoke runtime: %w", err)
	}
	status, err := client.GetStatus(ctx)
	if err != nil {
		return "", errors.New("runtime protocol handshake failed")
	}
	config := sessionConfig(ctx, dir, "gpt-5.4", smokeTools{})
	config.SessionID = id
	session, err = client.CreateSession(ctx, config)
	if err != nil {
		return "", fmt.Errorf("restricted session creation failed: %w", err)
	}
	if err = checkSession(ctx, session); err != nil {
		return "", err
	}
	return status.Version, nil
}

// checkSession proves the restricted tool surface on a live session: only
// the three application tools exist, one runs, and a built-in tool is refused.
func checkSession(ctx context.Context, session *sdk.Session) error {
	if err := verifyToolSurface(ctx, session); err != nil {
		return err
	}
	result, err := session.RPC.Tools.Execute(ctx, &rpc.ToolsExecuteRequest{Name: "lookup_metadata", Arguments: map[string]any{}})
	if err != nil {
		return fmt.Errorf("application tool invocation failed: %w", err)
	}
	expanded, ok := result.(*rpc.ToolResultExpanded)
	if !ok || expanded.ResultType != "success" {
		return errors.New("application tool invocation did not succeed")
	}
	result, err = session.RPC.Tools.Execute(ctx, &rpc.ToolsExecuteRequest{Name: "bash", Arguments: map[string]any{"command": "printf forbidden-tool"}})
	if err == nil {
		if expanded, ok = result.(*rpc.ToolResultExpanded); !ok || expanded.ResultType == "success" {
			return errors.New("forbidden tool was not rejected")
		}
	}
	return nil
}

// checkID names a runtime-check session. Reconciliation by a running server
// leaves it alone unless it is stale.
func checkID() string { return "paperlens-check-" + strings.TrimPrefix(sessionID(), "paperlens-") }

// SmokeRemote runs the same credential-free check against a shared
// copilot-runtime server: connect, restricted session, tool surface,
// forbidden tool, deletion confirmed by the server, and a ping afterwards.
// It never reconciles, so a running Paperlens server's searches are safe.
func SmokeRemote(ctx context.Context, remote Remote) (version string, err error) {
	client := sdk.NewClient(&sdk.ClientOptions{
		Runtime: sdk.TCPConnection{Host: remote.Host, Port: remote.Port, ConnectionToken: remote.Token},
		Mode:    sdk.ModeEmpty,
	})
	if err = client.Start(ctx); err != nil {
		return "", fmt.Errorf("cannot connect to the shared copilot runtime: %w", err)
	}
	defer func() {
		if stopErr := client.Stop(); stopErr != nil {
			err = errors.Join(err, errors.New("shared runtime disconnect failed"))
		}
	}()
	status, err := client.GetStatus(ctx)
	if err != nil {
		return "", errors.New("runtime protocol handshake failed")
	}
	id := checkID()
	config := sessionConfig(ctx, "", "gpt-5.4", smokeTools{})
	config.SessionID, config.Name = id, id
	session, err := client.CreateSession(ctx, config)
	defer func() {
		var target cleanupSession
		if session != nil {
			target = session
		}
		if gone, _ := endRemoteSession(sdkRemote{client}, ctx.Err() != nil, id, target); !gone {
			err = errors.Join(err, errors.New("runtime-check session deletion was not confirmed by the shared runtime"))
			return
		}
		if step(context.Background(), func(c context.Context) error { _, e := client.Ping(c, "paperlens runtime-check"); return e }) != nil {
			err = errors.Join(err, errors.New("shared runtime stopped answering after the check"))
		}
	}()
	if err != nil {
		return "", fmt.Errorf("restricted session creation failed: %w", err)
	}
	if err = checkSession(ctx, session); err != nil {
		return "", err
	}
	return status.Version, nil
}
