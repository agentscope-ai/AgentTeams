package controller

import (
	"context"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAutoSleepPolicyPrecedence(t *testing.T) {
	for _, tc := range []struct {
		manager, worker, want string
	}{
		{"", "", "Sleeping"},
		{"1h", "", "Running"},
		{"0", "", "Running"},
		{"1h", "15m", "Sleeping"},
		{"15m", "0", "Running"},
	} {
		m := &v1beta1.Manager{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}}
		m.Spec.Config.WorkerIdleTimeout = tc.manager
		w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "dev", Namespace: "default"}}
		w.Spec.IdleTimeout = tc.worker
		w.Status.AgentStatus, w.Status.RunningTaskCount = "idle", new(int)
		w.Status.LastActiveAt = "2026-05-12T10:00:00Z"
		c := AutoSleepController{
			Client:    fake.NewClientBuilder().WithScheme(newControllerTestScheme(t)).WithObjects(w, m).Build(),
			Namespace: "default",
			Now:       func() time.Time { return mustParseTime(t, "2026-05-12T10:31:00Z") },
		}
		c.reconcile(t.Context())
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(w), w); err != nil || w.Spec.DesiredState() != tc.want {
			t.Fatalf("policy %+v got %s, err=%v", tc, w.Spec.DesiredState(), err)
		}
	}
}

func TestAutoSleepControllerSleepsIdleStandaloneWorker(t *testing.T) {
	scheme := newControllerTestScheme(t)
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha-dev", Namespace: "default"},
		Spec: v1beta1.WorkerSpec{
			IdleTimeout: "15m",
		},
		Status: v1beta1.WorkerStatus{
			LastActiveAt: "2026-05-12T10:00:00Z", AgentStatus: "idle", RunningTaskCount: new(int),
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker).Build()
	controller := &AutoSleepController{
		Client:    k8sClient,
		Namespace: "default",
		Now:       func() time.Time { return mustParseTime(t, "2026-05-12T10:16:00Z") },
	}

	controller.reconcile(context.Background())

	var updated v1beta1.Worker
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: "alpha-dev", Namespace: "default"}, &updated); err != nil {
		t.Fatalf("get worker: %v", err)
	}
	if updated.Spec.DesiredState() != "Sleeping" {
		t.Fatalf("state=%q, want Sleeping", updated.Spec.DesiredState())
	}
}

func TestAutoSleepControllerSleepsIdleTeamWorker(t *testing.T) {
	scheme := newControllerTestScheme(t)
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "dev", Namespace: "default"},
		Spec: v1beta1.WorkerSpec{
			IdleTimeout: "15m",
		},
		Status: v1beta1.WorkerStatus{
			LastActiveAt: "2026-05-12T10:00:00Z", AgentStatus: "idle", RunningTaskCount: new(int),
		},
	}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "dev", Role: RoleTeamWorker.String()}},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker, team).Build()
	controller := &AutoSleepController{
		Client:    k8sClient,
		Namespace: "default",
		Now:       func() time.Time { return mustParseTime(t, "2026-05-12T10:16:00Z") },
	}

	controller.reconcile(context.Background())

	var updated v1beta1.Worker
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: "dev", Namespace: "default"}, &updated); err != nil {
		t.Fatalf("get worker: %v", err)
	}
	if updated.Spec.DesiredState() != "Sleeping" {
		t.Fatalf("state=%q, want Sleeping", updated.Spec.DesiredState())
	}
}

func TestAutoSleepSkipsBusyOrUnmanagedWorkers(t *testing.T) {
	scheme := newControllerTestScheme(t)
	one, managed, edge := 1, false, v1beta1.DeployModeEdge
	for name, change := range map[string]func(*v1beta1.Worker){
		"pending-switch": func(w *v1beta1.Worker) { w.Status.Phase = "Pending" },
		"manual-wake":    func(w *v1beta1.Worker) { w.Status.LastWakeAt = "2026-05-12T10:15:00Z" },
		"unknown-status": func(w *v1beta1.Worker) { w.Status.AgentStatus = "" },
		"unknown-count":  func(w *v1beta1.Worker) { w.Status.RunningTaskCount = nil },
		"running":        func(w *v1beta1.Worker) { w.Status.AgentStatus = "running" },
		"active-task":    func(w *v1beta1.Worker) { w.Status.RunningTaskCount = &one },
		"external":       func(w *v1beta1.Worker) { w.Spec.ContainerManaged = &managed },
		"edge":           func(w *v1beta1.Worker) { w.Spec.DeployMode = &edge },
		"no-policy":      func(w *v1beta1.Worker) { w.Spec.IdleTimeout = "" },
		"recent":         func(w *v1beta1.Worker) { w.Status.LastActiveAt = "2026-05-12T10:15:00Z" },
	} {
		t.Run(name, func(t *testing.T) {
			w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
			w.Spec.IdleTimeout = "15m"
			w.Status.LastActiveAt = "2026-05-12T10:00:00Z"
			w.Status.AgentStatus, w.Status.RunningTaskCount = "idle", new(int)
			change(w)
			c := AutoSleepController{
				Client:    fake.NewClientBuilder().WithScheme(scheme).WithObjects(w).Build(),
				Namespace: "default",
				Now:       func() time.Time { return mustParseTime(t, "2026-05-12T10:16:00Z") },
			}
			// A stale list can select this worker before its latest heartbeat.
			if err := c.setWorkerState(t.Context(), name, "Sleeping"); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(w), w); err != nil {
				t.Fatal(err)
			}
			if w.Spec.DesiredState() != "Running" {
				t.Fatalf("unexpected state %s", w.Spec.DesiredState())
			}
		})
	}
}

func newControllerTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	return scheme
}

func mustParseTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("parse time: %v", err)
	}
	return parsed
}
