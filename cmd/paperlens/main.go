package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/guigui42/paperlens/internal/config"
	"github.com/guigui42/paperlens/internal/copilot"
	_ "github.com/guigui42/paperlens/internal/copilotbundle"
	"github.com/guigui42/paperlens/internal/demo"
	"github.com/guigui42/paperlens/internal/paperless"
	"github.com/guigui42/paperlens/internal/search"
	"github.com/guigui42/paperlens/internal/web"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "runtime-check" {
		if err := runtimeCheck(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "health" {
		if err := health(); err != nil {
			fmt.Fprintln(os.Stderr, "health check failed")
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("Paperlens stopped", "error", err.Error())
		os.Exit(1)
	}
}

// runtimeCheck runs the credential-free check against the runtime the server
// would use: the bundled in-process one, or the shared remote server.
func runtimeCheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	remote, err := config.Remote()
	if err != nil {
		return err
	}
	if remote != nil {
		version, err := copilot.SmokeRemote(ctx, copilot.Remote(*remote))
		if err != nil {
			return err
		}
		fmt.Printf("Copilot runtime %s at %s: restricted remote session, tool surface and server-confirmed deletion passed; no model inference\n",
			version, net.JoinHostPort(remote.Host, strconv.Itoa(remote.Port)))
		return nil
	}
	version, err := copilot.Smoke(ctx, os.Getenv("COPILOT_CLI_PATH"))
	if err != nil {
		return err
	}
	fmt.Printf("Copilot runtime %s: restricted SDK/runtime handshake and cleanup passed; no model inference\n", version)
	return nil
}

func run() (err error) {
	c, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A shared runtime that can't be trusted can't be restarted in-process;
	// the server drains and exits non-zero so the container restarts. A
	// remote runtime failure only disables AI until it is reconciled.
	fatal := make(chan string, 1)
	agent := &copilot.Agent{Path: c.CLIPath, Token: c.CopilotToken, Model: c.Model, Effort: c.ReasoningEffort, Root: c.RuntimeDir,
		Fatal: func(reason string) {
			select {
			case fatal <- reason:
			default:
			}
		}}
	if c.Runtime != nil {
		agent.Remote = &copilot.Remote{Host: c.Runtime.Host, Port: c.Runtime.Port, Token: c.Runtime.Token}
	}
	if err := agent.Prepare(); err != nil {
		return err
	}
	// Runs last, after searches have drained, so a runtime failure during the
	// drain or an unclean stop still yields a non-zero exit.
	defer func() {
		if closeErr := agent.Close(); closeErr != nil {
			slog.Error("runtime ownership release failed")
			err = errors.Join(err, errors.New("copilot runtime did not stop cleanly"))
		}
		if agent.Failed() && err == nil {
			err = errors.New("copilot runtime failure; exiting so the container restarts")
		}
	}()
	if c.AI && !c.Demo {
		warm, cancel := context.WithTimeout(ctx, 2*time.Minute)
		if err := agent.Warm(warm); err != nil {
			if agent.Remote != nil {
				slog.Warn("shared copilot runtime not reconciled at startup; AI stays off until it is", "ai", agent.AIState())
			} else {
				slog.Warn("copilot runtime did not load at startup; searches will retry")
			}
		}
		cancel()
	}
	var api paperless.API
	if c.Demo {
		d := demo.New()
		d.Delay = 300 * time.Millisecond
		api = d
	} else {
		client, err := paperless.New(c.PaperlessURL, c.PaperlessToken)
		if err != nil {
			return err
		}
		probe, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = client.Probe(probe)
		cancel()
		if err != nil {
			return err
		}
		api = client
	}
	engine := &search.Engine{API: api, ExcludedTags: c.ExcludedTags, Limits: search.Limits{Searches: c.MaxSearches, Candidates: c.MaxCandidates, Excerpts: c.MaxExcerpts, Characters: c.ExcerptChars}}
	if c.AI {
		vocab, err := api.Metadata(ctx)
		if err != nil {
			return err
		}
		if engine.ValidatePolicy(vocab) != nil {
			slog.Warn("AI unavailable at startup", "reason", "exclusion_policy_unresolved")
		}
		engine.Agent = agent
	}
	app, err := web.New(c, api, engine)
	if err != nil {
		return err
	}
	defer app.Close()
	srv := &http.Server{Addr: c.Listen, Handler: app.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 60 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	listener, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	runtime := "in-process"
	if c.Runtime != nil {
		runtime = "remote"
	}
	slog.Info("Paperlens listening", "demo", c.Demo, "ai", c.AI, "copilot_runtime", runtime)
	var exitErr error
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return errors.New("HTTP server failed")
		}
		return nil
	case <-ctx.Done():
	case reason := <-fatal:
		exitErr = fmt.Errorf("copilot runtime failure (%s); exiting so the container restarts", reason)
	}
	// Draining searches and stopping the runtime must not outlive the
	// container's stop grace period, whatever blocks.
	time.AfterFunc(shutdownDeadline, func() {
		slog.Error("shutdown exceeded its deadline")
		os.Exit(1)
	})
	app.BeginShutdown()
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		return errors.Join(exitErr, err, srv.Close())
	}
	return exitErr
}

// shutdownDeadline stays below the compose stop_grace_period of 45 s.
const shutdownDeadline = 40 * time.Second

func health() error {
	origin := os.Getenv("PAPERLENS_ORIGIN")
	if origin == "" {
		origin = "http://localhost:8080"
	}
	u, err := url.Parse(origin)
	if err != nil {
		return err
	}
	listen := os.Getenv("PAPERLENS_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:8080"
	}
	target, err := healthTarget(listen)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return err
	}
	req.Host = u.Host
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New("unhealthy")
	}
	// The body reports AI state, which never affects health or readiness.
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
	os.Stdout.Write(body)
	return nil
}

func healthTarget(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz", nil
}
