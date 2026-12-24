package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/app"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/config"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/promptsigner"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

const shutdownTimeout = 10 * time.Second

// version is the controller version string reported by GET
// /api/v1/version. It is stamped at build time with
// -ldflags "-X main.version=<value>" (see agentteams-controller/Dockerfile
// and agentteams-controller/Makefile); unversioned builds remain "dev".
var version = "dev"

func main() {
	ctrl.SetLogger(zap.New())

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if len(os.Args) == 5 && os.Args[1] == "prompt-origin-signer" {
		if err := promptsigner.Serve(ctx, os.Args[2], os.Args[3], os.Args[4]); err != nil {
			fmt.Fprintf(os.Stderr, "prompt origin signer: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "prompt-origin-signer-ready" {
		if promptsigner.Ready(os.Args[2]) != nil {
			os.Exit(1)
		}
		return
	}

	if len(os.Args) == 2 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Println(version)
		return
	}

	cfg := config.LoadConfig()
	if filepath.Base(os.Args[0]) == "agentteams-local-admin-password" {
		if err := printLocalAdminPassword(ctx, cfg); err != nil {
			fmt.Fprintln(os.Stderr, "no completed local administrator password change is available")
			os.Exit(1)
		}
		return
	}
	cfg.Version = version

	application, err := app.New(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("agentteams-controller is running. Press Ctrl+C to stop.")

	startErr := application.Start(ctx)

	// Start returns once ctx is cancelled (signal) or the manager fails.
	// Stop is called with a fresh deadlined context so the HTTP server and
	// background goroutines get a bounded grace window even after SIGTERM
	// has already cancelled the parent ctx.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer stopCancel()
	if err := application.Stop(stopCtx); err != nil {
		fmt.Fprintf(os.Stderr, "graceful shutdown error: %v\n", err)
	}

	if startErr != nil {
		fmt.Fprintf(os.Stderr, "controller exited with error: %v\n", startErr)
		os.Exit(1)
	}
}
