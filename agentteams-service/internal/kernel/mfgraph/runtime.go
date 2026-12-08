package mfgraph

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/modulerun"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/supervisor"
)

// Runtime owns one supervised MFGraph module process. It resolves the active
// bundle's manifest at start/restart time, so an activation that switches the
// current symlink is picked up by the next restart (W3).
type Runtime struct {
	mgr *module.Manager
	cfg Config
	sup *supervisor.Supervisor
	log *slog.Logger
}

// NewRuntime builds the runtime around a module manager, the deployment
// config and the kernel supervisor. mgr may be constructed with only Root set
// (manifest reads do not need the recorder/trusted key).
func NewRuntime(mgr *module.Manager, cfg Config, sup *supervisor.Supervisor, log *slog.Logger) *Runtime {
	if log == nil {
		log = slog.Default()
	}
	return &Runtime{mgr: mgr, cfg: cfg, sup: sup, log: log}
}

// Config returns the deployment configuration (value copy).
func (r *Runtime) Config() Config { return r.cfg }

// Supervisor returns the kernel supervisor the runtime is bound to (the
// kernel mounts the internal proxy on it).
func (r *Runtime) Supervisor() *supervisor.Supervisor { return r.sup }

// Token returns the internal module token the proxy injects. It is never
// logged.
func (r *Runtime) Token() string { return r.cfg.InternalToken }

// Socket returns the absolute module UDS path.
func (r *Runtime) Socket() string { return r.cfg.Socket }

// Spec resolves the active bundle manifest and builds the supervisor spec for
// it. It returns module.ErrNotInstalled when no version has been activated.
func (r *Runtime) Spec() (supervisor.Spec, error) {
	if r == nil || r.mgr == nil {
		return supervisor.Spec{}, errors.New("mfgraph: module manager is not configured")
	}
	man, dir, err := r.mgr.CurrentManifest(ModuleID)
	if err != nil {
		return supervisor.Spec{}, err
	}
	return modulerun.BuildSpec(man, dir, r.cfg.Socket, r.cfg.ProcessEnv())
}

// Start starts the module process when an active bundle is installed. A
// missing bundle is not fatal: the service still serves, module routes return
// 503 until an activation installs a bundle (the health-to-process gate then
// starts the process). Returns an error only for a real start failure.
func (r *Runtime) Start(ctx context.Context) error {
	if r == nil || r.sup == nil {
		return errors.New("mfgraph: supervisor is not configured")
	}
	spec, err := r.Spec()
	if err != nil {
		if errors.Is(err, module.ErrNotInstalled) {
			r.log.Warn("mfgraph module enabled but no active bundle is installed; process not started")
			return nil
		}
		return fmt.Errorf("mfgraph: build process spec: %w", err)
	}
	if r.sup.Has(ModuleID) {
		// Already managed: a no-op while it is running, but a stopped/failed
		// process (e.g. an explicit Stop followed by Start in tests, or a
		// failed boot attempt) is restarted on the current spec.
		if err := r.sup.RestartWithSpec(ctx, spec); err != nil {
			return fmt.Errorf("mfgraph: restart module: %w", err)
		}
	} else if err := r.sup.Start(ctx, spec); err != nil {
		return fmt.Errorf("mfgraph: start module: %w", err)
	}
	st, _ := r.sup.Status(ModuleID)
	r.log.Info("mfgraph module started", "version", spec.Version, "socket", spec.SocketPath, "pid", st.PID)
	return nil
}

// Restart restarts the process onto the active bundle after an activation and
// waits for readiness. It is the W3 health-to-process probe body.
func (r *Runtime) Restart(ctx context.Context) (bool, string) {
	spec, err := r.Spec()
	if err != nil {
		if errors.Is(err, module.ErrNotInstalled) {
			return false, "no active mfgraph bundle: " + err.Error()
		}
		return false, "build process spec: " + err.Error()
	}
	if err := r.sup.RestartWithSpec(ctx, spec); err != nil {
		return false, "restart: " + err.Error()
	}
	st, ok := r.sup.Status(ModuleID)
	if !ok {
		return false, "process not found after restart"
	}
	if st.State != supervisor.StateHealthy {
		return false, "state=" + string(st.State) + " last_error=" + st.LastError
	}
	r.log.Info("mfgraph module restarted on active bundle", "version", spec.Version, "restarts", st.Restarts)
	return true, ""
}

// Status returns the supervisor status of the module process.
func (r *Runtime) Status() (supervisor.Status, bool) {
	if r == nil || r.sup == nil {
		return supervisor.Status{}, false
	}
	return r.sup.Status(ModuleID)
}

// Shutdown stops every process this runtime's supervisor manages (at boot
// failure and at service shutdown).
func (r *Runtime) Shutdown() {
	if r == nil || r.sup == nil {
		return
	}
	r.sup.Shutdown()
}

// Stop stops the module process and removes the socket (bounded by the
// manifest stop timeout, 8s for MFGraph).
func (r *Runtime) Stop() error {
	if r == nil || r.sup == nil {
		return nil
	}
	return r.sup.Stop(ModuleID)
}

// Healthy reports whether the module process is currently healthy.
func (r *Runtime) Healthy() bool {
	st, ok := r.Status()
	return ok && st.State == supervisor.StateHealthy
}

// ReadyWait polls /readyz over the module UDS until it answers or timeout
// expires. It is used by tests and by operators via the probe hook; the
// supervisor itself already gates Start on manifest readiness.
func (r *Runtime) ReadyWait(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = modulerun.DefaultReadyTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		if err := probeReady(ctx, r.cfg.Socket); err == nil {
			return nil
		} else if time.Now().After(deadline) {
			return fmt.Errorf("mfgraph: not ready within %s: %w", timeout, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
