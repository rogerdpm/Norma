// Command norma is the unified Go agent harness server and developer CLI
// providing feature parity with rogerdpm/agent_harnesses:
//
//   - norma serve      Start the HTTP/SSE harness server (/health/*, /ping, /v1/runs*, /invocations, /api/ag-ui)
//   - norma ping       Probe /health/live, /health/ready, or /ping (--transport rest|agui)
//   - norma run        Start a run over REST or AG-UI SSE with interactive/scripted approval handling
//   - norma resume     Resume a parked AG-UI interrupt (--thread-id, --interrupt-id, --reject)
//   - norma runs       Inspect or cancel REST runs (runs show | runs cancel)
//   - norma version    Print build version metadata
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Autumn-27/norma/agui"
	"github.com/Autumn-27/norma/gitops"
	"github.com/Autumn-27/norma/mcp"
	"github.com/Autumn-27/norma/runtime"
	"github.com/Autumn-27/norma/server"
)

// Build metadata populated by GoReleaser ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	switch sub {
	case "git-credential-helper":
		// Hidden subcommand invoked by git via -c credential.helper=<norma> git-credential-helper.
		os.Exit(gitops.RunCredentialHelper(args, os.Stdin, os.Stdout))
	case "serve":
		os.Exit(runServe(args))
	case "ping":
		os.Exit(runPing(args))
	case "run":
		os.Exit(runExecute(args))
	case "resume":
		os.Exit(runResume(args))
	case "runs":
		os.Exit(runRuns(args))
	case "version", "--version", "-v":
		fmt.Printf("norma %s (commit=%s date=%s)\n", version, commit, date)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", sub)
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Fprint(os.Stderr, `norma — Go Agent Harness Server & CLI

Usage:
  norma serve  [flags]    Start HTTP/SSE harness server (REST + AG-UI + A2UI)
  norma ping   [flags]    Probe harness health (REST /health/ready or AG-UI /ping)
  norma run    [flags]    Execute a prompt over REST or AG-UI SSE
  norma resume [flags]    Answer a parked AG-UI approval interrupt
  norma runs   show|cancel [flags]  Inspect or cancel a REST run
  norma version           Show build version information
`)
}

func runServe(args []string) int {
	_ = runtime.HardenProcessDumpable()
	cfg := runtime.ConfigFromEnv()
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	host := fs.String("host", "0.0.0.0", "bind host")
	port := fs.Int("port", cfg.Port, "bind port (env HARNESS_PORT / PORT)")
	seedFixtures := fs.Bool("seed-fixtures", cfg.Environment == "test", "seed contract test tenant-a/tenant-b fixtures")
	_ = fs.Parse(args)
	cfg.Port = *port
	if version != "dev" && cfg.AppVersion == "0.1.0" {
		cfg.AppVersion = version
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var mcpMgr *mcp.Manager
	if cfg.MCPConfigPath != "" {
		mgr, err := mcp.NewManagerFromFile(cfg.MCPConfigPath)
		if err != nil {
			logger.Error("failed to load MCP config", "error", err.Error())
			return 1
		}
		if err := mgr.Start(ctx, true); err != nil {
			logger.Error("failed to start MCP servers", "error", err.Error())
			return 1
		}
		defer func() { _ = mgr.Close() }()
		mcpMgr = mgr
	}

	nh := runtime.NewNormaHarness(cfg, mcpMgr)
	srv, err := server.New(server.Options{
		Config:       cfg,
		Harness:      nh,
		AGUIConfig:   agui.DefaultConfig(),
		SeedFixtures: *seedFixtures,
	})
	if err != nil {
		logger.Error("failed to build server", "error", err.Error())
		return 1
	}

	hb := runtime.NewTopologyHeartbeat(runtime.TopologyOptions{
		ControlPlaneURL: cfg.ControlPlaneURL,
		Token:           cfg.TopologyToken(),
		Role:            "norma",
		Version:         cfg.AppVersion,
		Logger:          logger,
	})
	if hb != nil {
		hb.Start(ctx)
		defer hb.Stop(context.Background())
	}

	addr := fmt.Sprintf("%s:%d", *host, cfg.Port)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting norma harness server", "addr", addr, "provider", cfg.Provider, "ready", cfg.IsReady())
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return 0
	case err := <-errCh:
		if err != nil {
			logger.Error("server error", "error", err.Error())
			return 1
		}
		return 0
	}
}
