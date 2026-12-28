package service

import (
	"context"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type wakeSource int

const (
	messageWake wakeSource = iota
	taskWake
)

func managedWorker(w *v1.Worker) bool {
	return w != nil && w.DeletionTimestamp.IsZero() && w.Spec.DesiredContainerMan() &&
		(w.Spec.DeployMode == nil || *w.Spec.DeployMode != v1.DeployModeEdge)
}

func sleepingWorker(w *v1.Worker) bool {
	return managedWorker(w) && w.Spec.DesiredState() == "Sleeping"
}

// WakeForTask returns true when dispatch must wait for a fresh snapshot.
// A Running request with a Sleeping phase is already being reconciled.
//
// The snapshot is supplied by the caller (service-first reads in
// coordination resolve / MessageWakeRouter.leader). The wake itself is an
// optimistic CR write (Status().Update + Update on the validated snapshot)
// and must stay on the CR client: it relies on ResourceVersion conflict
// detection against concurrent stop/replacement, which the service
// internal read face cannot provide (R3-2 P5).
func WakeForTask(ctx context.Context, c client.Client, w *v1.Worker, now time.Time) (bool, error) {
	if !managedWorker(w) {
		return false, nil
	}
	if w.Spec.DesiredState() != "Sleeping" {
		return w.Spec.DesiredState() == "Running" && w.Status.Phase == "Sleeping", nil
	}
	return true, wakeWorker(ctx, c, w, taskWake, now)
}

// wakeWorker writes only the validated snapshot. A concurrent stop, replacement
// or reassignment must conflict and be resolved again by the originating flow.
func wakeWorker(ctx context.Context, c client.Client, snapshot *v1.Worker, source wakeSource, now time.Time) error {
	if !sleepingWorker(snapshot) {
		return nil
	}
	w := snapshot.DeepCopy()
	stamp := now.UTC().Format(time.RFC3339)
	if source == taskWake {
		w.Status.LastWakeAt = stamp
	} else if IsLastActiveNewer(stamp, w.Status.LastActiveAt) {
		w.Status.LastActiveAt = stamp
	}
	if w.Status.LastWakeAt != snapshot.Status.LastWakeAt || w.Status.LastActiveAt != snapshot.Status.LastActiveAt {
		if err := c.Status().Update(ctx, w); err != nil {
			return err
		}
	}
	running := "Running"
	w.Spec.State = &running
	return c.Update(ctx, w)
}

func IsLastActiveNewer(next, current string) bool {
	if next == "" {
		return false
	}
	if current == "" {
		return true
	}
	nextTime, err := time.Parse(time.RFC3339, next)
	if err != nil {
		return false
	}
	currentTime, err := time.Parse(time.RFC3339, current)
	if err != nil {
		return true
	}
	return nextTime.After(currentTime)
}
