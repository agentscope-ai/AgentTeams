package service

import (
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestWorkerWakeSkipsIneligibleSnapshots(t *testing.T) {
	sleeping, stopped, edge, managed := "Sleeping", "Stopped", v1.DeployModeEdge, false
	deleting := metav1.Now()
	for _, tc := range []struct {
		name     string
		spec     v1.WorkerSpec
		deleting *metav1.Time
		phase    string
		wait     bool
	}{
		{name: "running"},
		{name: "starting", phase: "Sleeping", wait: true},
		{name: "stopped", spec: v1.WorkerSpec{State: &stopped}},
		{name: "edge", spec: v1.WorkerSpec{State: &sleeping, DeployMode: &edge}},
		{name: "external", spec: v1.WorkerSpec{State: &sleeping, ContainerManaged: &managed}},
		{name: "deleting", spec: v1.WorkerSpec{State: &sleeping}, deleting: &deleting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &v1.Worker{Spec: tc.spec}
			w.DeletionTimestamp, w.Status.Phase = tc.deleting, tc.phase
			// No Kubernetes client is needed on either fast path.
			if err := wakeWorker(t.Context(), nil, w, messageWake, time.Now()); err != nil {
				t.Fatal(err)
			}
			if wait, err := WakeForTask(t.Context(), nil, w, time.Now()); err != nil || wait != tc.wait {
				t.Fatalf("wait=%v, err=%v", wait, err)
			}
		})
	}
}

func TestWorkerWakeRespectsConcurrentStop(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	sleeping, stopped := "Sleeping", "Stopped"
	w := &v1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"}}
	w.Spec.State = &sleeping
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(w).WithObjects(w).Build()
	if err := c.Get(ctx, client.ObjectKeyFromObject(w), w); err != nil {
		t.Fatal(err)
	}
	snapshot := w.DeepCopy()
	w.Spec.State = &stopped
	if err := c.Update(ctx, w); err != nil {
		t.Fatal(err)
	}
	for _, source := range []wakeSource{messageWake, taskWake} {
		if err := wakeWorker(ctx, c, snapshot, source, time.Now()); !apierrors.IsConflict(err) {
			t.Fatalf("source %d expected conflict, got %v", source, err)
		}
	}
	if snapshot.Spec.DesiredState() != sleeping || snapshot.Status.LastActiveAt != "" || snapshot.Status.LastWakeAt != "" {
		t.Fatal("wake mutated the validated snapshot")
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(w), w); err != nil || w.Spec.DesiredState() != stopped {
		t.Fatalf("concurrent stop lost, state=%s err=%v", w.Spec.DesiredState(), err)
	}
}
