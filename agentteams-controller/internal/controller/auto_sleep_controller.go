package controller

import (
	"context"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const defaultAutoSleepInterval = time.Minute

type AutoSleepController struct {
	client.Client
	Namespace string
	Interval  time.Duration
	Now       func() time.Time
}

func (c *AutoSleepController) Start(ctx context.Context) error {
	interval := c.Interval
	if interval <= 0 {
		interval = defaultAutoSleepInterval
	}
	if c.Now == nil {
		c.Now = time.Now
	}

	c.reconcile(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.reconcile(ctx)
		}
	}
}

func (c *AutoSleepController) reconcile(ctx context.Context) {
	logger := log.FromContext(ctx).WithName("auto-sleep")

	var workers v1beta1.WorkerList
	if err := c.List(ctx, &workers, client.InNamespace(c.Namespace)); err != nil {
		logger.Error(err, "list workers")
		return
	}
	fallback, err := c.defaultTimeout(ctx)
	if err != nil {
		logger.Error(err, "read default Worker idle timeout")
		return
	}
	for _, worker := range workers.Items {
		if !c.canSleep(&worker, fallback) {
			continue
		}
		if err := c.setWorkerState(ctx, worker.Name, "Sleeping"); err != nil {
			logger.Error(err, "set worker sleeping", "worker", worker.Name)
		}
	}

	// Team members are Worker CRs referenced from spec.workerMembers, so the
	// Worker loop above covers both standalone and team-bound workers.
}

func (c *AutoSleepController) defaultTimeout(ctx context.Context) (string, error) {
	var manager v1beta1.Manager
	err := c.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: "default"}, &manager)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	if value := manager.Spec.Config.WorkerIdleTimeout; value != "" {
		return value, nil
	}
	return "30m", nil
}

func (c *AutoSleepController) canSleep(w *v1beta1.Worker, fallback string) bool {
	// The idle timestamp belongs to the previous process during a handoff.
	if w.Status.Phase == "Pending" {
		return false
	}
	if w.Annotations[v1beta1.WorkerAPIDomain] != "" {
		return false
	}
	if !w.DeletionTimestamp.IsZero() || !w.Spec.DesiredContainerMan() || isEdgeWorker(w) {
		return false
	}
	// A wake timestamp alone is not evidence that all sessions are idle.
	if w.Status.AgentStatus != "idle" || w.Status.RunningTaskCount == nil || *w.Status.RunningTaskCount != 0 {
		return false
	}
	now, state, timeout := c.Now(), w.Spec.DesiredState(), w.Spec.IdleTimeout
	if timeout == "" {
		timeout = fallback
	}
	return shouldSleep(now, state, timeout, w.Status.LastActiveAt) &&
		(w.Status.LastWakeAt == "" || shouldSleep(now, state, timeout, w.Status.LastWakeAt))
}

func shouldSleep(now time.Time, state, idleTimeout, lastActiveAt string) bool {
	if state != "Running" || idleTimeout == "" || lastActiveAt == "" {
		return false
	}
	timeout, err := time.ParseDuration(idleTimeout)
	if err != nil || timeout <= 0 {
		return false
	}
	lastActive, err := time.Parse(time.RFC3339, lastActiveAt)
	if err != nil {
		return false
	}
	return now.Sub(lastActive) > timeout
}

func (c *AutoSleepController) setWorkerState(ctx context.Context, name, state string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var worker v1beta1.Worker
		if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: c.Namespace}, &worker); err != nil {
			return client.IgnoreNotFound(err)
		}
		// Heartbeats and policy changes can race the scan or a conflict retry.
		fallback, err := c.defaultTimeout(ctx)
		if err != nil {
			return err
		}
		if !c.canSleep(&worker, fallback) {
			return nil
		}
		worker.Spec.State = &state
		return c.Update(ctx, &worker)
	})
}
