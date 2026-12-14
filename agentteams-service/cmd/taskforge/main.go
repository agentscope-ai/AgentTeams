// Command taskforge serves the task module behind a UDS-only HTTP listener
// (kernel module protocol, / task/v1 design): the kernel supervisor starts
// this binary, injects the per-boot internal token and the verified identity
// headers, and reverse-proxies /internal/v1/* to it.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/moduleproto"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/opsqual"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/policy"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func main() {
	os.Exit(run())
}

func run() int {
	level := envOr("TASKFORGE_LOG_LEVEL", "info")
	lg, err := klog.New(level, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "taskforge: logger:", err)
		return 1
	}
	socket := os.Getenv("MODULE_SOCKET")
	token := os.Getenv("MODULE_INTERNAL_TOKEN")
	workDSN := os.Getenv("TASKFORGE_WORK_DSN")
	opsDSN := os.Getenv("TASKFORGE_OPS_DSN")
	if socket == "" || token == "" || workDSN == "" {
		fmt.Fprintln(os.Stderr, "taskforge: MODULE_SOCKET, MODULE_INTERNAL_TOKEN and TASKFORGE_WORK_DSN are required")
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	work, err := db.Open(ctx, workDSN)
	if err != nil {
		lg.Error("open work db", "err", err)
		return 1
	}
	defer work.Close()
	// U5-2 self-check: the kernel migrates work at boot before it starts the
	// supervised module, but a standalone start (dev, acceptance) has no such
	// guarantee — refuse a work schema that is behind this binary's embedded
	// migration set instead of serving it.
	state, err := checkWorkSchema(ctx, work)
	if err != nil {
		lg.Error("work schema self-check failed; refusing to start", "err", err)
		return 1
	}
	lg.Info("work schema self-check ok", "applied", state.Applied, "want", state.Want, "latest", state.Latest)
	store := task.NewStore(work)
	if resDSN := os.Getenv("TASKFORGE_RES_DSN"); resDSN != "" {
		resDB, err := db.Open(ctx, resDSN)
		if err != nil {
			lg.Error("open res db", "err", err)
			return 1
		}
		defer resDB.Close()
		schema, err := db.SchemaOf(resDSN)
		if err != nil {
			lg.Error("parse res schema", "err", err)
			return 2
		}
		store.Res, store.ResSchema = resDB, schema
	}
	if cfgDSN := os.Getenv("TASKFORGE_CFG_DSN"); cfgDSN != "" {
		cfgDB, err := db.Open(ctx, cfgDSN)
		if err != nil {
			lg.Error("open cfg db", "err", err)
			return 1
		}
		defer cfgDB.Close()
		store.Policies = &policy.Quota{DB: cfgDB}
		store.ApprovalPolicies = &policy.Approval{DB: cfgDB}
		store.Allowlists = &policy.Allowlist{DB: cfgDB}
	}
	if opsDSN != "" {
		// The scanner's ops.idempotency_keys insert is schema-qualified with
		// the schema named by TASKFORGE_OPS_DSN (opsqual).
		opsSchema, err := db.SchemaOf(opsDSN)
		if err != nil {
			fmt.Fprintln(os.Stderr, "taskforge: parse ops schema:", err)
			return 2
		}
		opsqual.Set(opsSchema)
		ops, err := db.Open(ctx, opsDSN)
		if err != nil {
			lg.Error("open ops db", "err", err)
			return 1
		}
		defer ops.Close()
		store.Ops = ops
	}
	h := &task.Handler{Store: store, Log: lg, ACL: task.NewACLEvaluator(store), ProtocolEnforce: os.Getenv("TASKFORGE_PROTOCOL_ENFORCE") == "true"}
	inner := http.NewServeMux()
	h.RegisterAt(inner, "/internal/v1")
	health, ready := moduleproto.Health(func(r *http.Request) error {
		c, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		return work.PingContext(c)
	})
	outer := http.NewServeMux()
	outer.HandleFunc("/healthz", health)
	outer.HandleFunc("/readyz", ready)
	outer.Handle("/", moduleproto.RequireInternalToken(token, inner))
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		lg.Error("socket dir", "err", err)
		return 1
	}
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		lg.Error("listen unix", "err", err)
		return 1
	}
	_ = os.Chmod(socket, 0o600)
	srv := &http.Server{Handler: outer, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			lg.Warn("shutdown", "err", err)
		}
	}()
	lg.Info("taskforge module listening on UDS", "socket", socket)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		lg.Error("serve", "err", err)
		return 1
	}
	return 0
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
