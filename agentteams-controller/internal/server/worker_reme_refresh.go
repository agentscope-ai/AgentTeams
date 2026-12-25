package server

// ReMe wiring refresh for EXISTING workers (design 1412-02 §5 + doc 10 §5.3
// follow-up). EnsureWiring runs only on the CreateWorker / UpdateWorker API
// paths. A worker recreated by the reconciler outside those paths (a raw CR
// patch, an image rollout), or left running across a controller ReMe service
// URL cutover, therefore keeps the endpoint baked into its durable
// profile-patch object at the last API write. This refresher converges every
// existing deepseek-harness worker onto the controller's current
// ReMeServiceURL at controller start:
//
//   - durable object agents/<worker>/runtime/dsh/profile-patch.yml: only the
//     controller-owned endpoint/authToken fields are merged, so operator-set
//     reme-memory config (autoMemoryEnabled, language, ...) survives;
//   - running container's cordis.patch.yml: because the entrypoint hydrates
//     it once at container start, a durable-only refresh would not reach the
//     next per-turn DSH process. The embedded docker backend can exec the
//     same read-modify-write the DSH plugin config PUT uses.
//
// It deliberately does NOT provision or activate service-side agents: a
// controller start must not wake every reclaimed ReMe process, and the proxy
// already activates one lazily on its first authenticated request. Pi
// workers are skipped here: their wiring lives in the Worker spec's
// mcp.servers and is refreshed by the UpdateWorker path (a CR write would
// restart the worker, which a best-effort startup sweep must not trigger).

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
)

// ReMeWiringRefresher converges existing DSH workers onto the controller's
// live ReMe endpoint. Register it as a manager.Runnable; it runs on the
// elected leader replica.
type ReMeWiringRefresher struct {
	Reader    client.Reader
	Namespace string
	Replayer  *ReMeReplayer

	// Exec resolves the running worker's exec backend. Nil when container exec
	// is unavailable (incluster mode): the durable OSS object is still
	// refreshed and the next container start hydrates it.
	Exec func(ctx context.Context, workerName string) (dshPluginExecer, error)

	// Interval <= 0 runs the sweep once at startup (an env change requires a
	// controller restart anyway). A positive Interval repeats it, which is
	// useful when service-side ReMe rows are provisioned after startup.
	Interval time.Duration
	Logf     func(format string, args ...any)
}

// NewReMeWiringRefresher builds the startup refresher. reg is the detected
// worker backend registry; it is consulted only in embedded mode.
func NewReMeWiringRefresher(reader client.Reader, namespace string, replayer *ReMeReplayer, reg *backend.Registry, kubeMode string) *ReMeWiringRefresher {
	r := &ReMeWiringRefresher{Reader: reader, Namespace: namespace, Replayer: replayer}
	if kubeMode == "embedded" {
		r.Exec = func(ctx context.Context, _ string) (dshPluginExecer, error) {
			if reg == nil {
				return nil, fmt.Errorf("no worker backend available")
			}
			b := reg.DetectWorkerBackend(ctx)
			if b == nil {
				return nil, fmt.Errorf("no worker backend available")
			}
			eb, ok := b.(dshPluginExecer)
			if !ok {
				return nil, fmt.Errorf("worker backend %q does not support container exec", b.Name())
			}
			return eb, nil
		}
	}
	return r
}

// NeedLeaderElection keeps the sweep on the elected controller replica.
func (r *ReMeWiringRefresher) NeedLeaderElection() bool { return true }

// Start implements manager.Runnable.
func (r *ReMeWiringRefresher) Start(ctx context.Context) error {
	if r == nil || r.Reader == nil || r.Replayer == nil || !r.Replayer.enabled() {
		return nil
	}
	log := logf.FromContext(ctx).WithName("reme-wiring-refresh")
	for {
		repaired, err := r.RefreshOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		switch {
		case err != nil:
			log.Error(err, "reme wiring refresh incomplete", "rewritten", repaired)
		case repaired > 0:
			log.Info("reme wiring refreshed", "workers", repaired)
		}
		if r.Interval <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(r.Interval):
		}
	}
}

// RefreshOnce lists the namespace's workers and converges every
// deepseek-harness worker's reme-memory wiring. It returns the number of
// workers whose durable object or container patch was rewritten. A per-worker
// failure does not stop the sweep; the first error is returned for logging.
func (r *ReMeWiringRefresher) RefreshOnce(ctx context.Context) (int, error) {
	if r == nil || r.Reader == nil || r.Replayer == nil || !r.Replayer.enabled() {
		return 0, nil
	}
	var workers v1beta1.WorkerList
	if err := r.Reader.List(ctx, &workers, client.InNamespace(r.Namespace)); err != nil {
		return 0, fmt.Errorf("list workers: %w", err)
	}
	repaired := 0
	var firstErr error
	for i := range workers.Items {
		w := &workers.Items[i]
		if w.Spec.Runtime != backend.RuntimeDeepSeekHarness {
			continue
		}
		changed, err := r.refreshWorker(ctx, w.Name)
		if changed {
			repaired++
		}
		if err != nil {
			r.logf("reme wiring refresh %s: %v", w.Name, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
	}
	return repaired, firstErr
}

// refreshWorker refreshes one DSH worker's durable object and, when the
// embedded backend can exec it, its running container patch.
func (r *ReMeWiringRefresher) refreshWorker(ctx context.Context, workerName string) (bool, error) {
	wiring, objectChanged, err := r.Replayer.RefreshWiring(ctx, workerName)
	if err != nil || wiring == nil {
		return objectChanged, err
	}
	if r.Exec == nil {
		return objectChanged, nil
	}
	eb, err := r.Exec(ctx, workerName)
	if err != nil {
		// The durable object is already refreshed; the container hydrates it
		// on its next start, so a non-exec backend is not a failure.
		r.logf("reme wiring refresh %s: container patch skipped (durable object updated): %v", workerName, err)
		return objectChanged, nil
	}
	entries, err := dshPatchReadEntries(ctx, eb, workerName)
	if err != nil {
		return objectChanged, fmt.Errorf("read container patch: %w", err)
	}
	fields := map[string]any{"endpoint": wiring.Endpoint, "authToken": wiring.AuthToken}
	containerChanged := false
	found := false
	for i := range entries {
		if entries[i]["id"] != "reme-memory" {
			continue
		}
		found = true
		cfg, ok := entries[i]["config"].(map[string]any)
		if !ok || cfg == nil {
			cfg = map[string]any{}
		}
		for k, v := range fields {
			if !reflect.DeepEqual(cfg[k], v) {
				cfg[k] = v
				containerChanged = true
			}
		}
		entries[i]["config"] = cfg
		break
	}
	if !found {
		entries = append(entries, map[string]any{"id": "reme-memory", "config": fields})
		containerChanged = true
	}
	if !containerChanged {
		return objectChanged, nil
	}
	if _, err := dshPatchWriteEntries(ctx, eb, workerName, entries); err != nil {
		return objectChanged, fmt.Errorf("write container patch: %w", err)
	}
	return true, nil
}

func (r *ReMeWiringRefresher) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
		return
	}
	logf.Log.WithName("reme-wiring-refresh").Info(fmt.Sprintf(format, args...))
}
