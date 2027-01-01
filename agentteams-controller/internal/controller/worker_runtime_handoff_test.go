package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/test/testutil/mocks"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRuntimeHandoffReconcileRecoversInterruptedPreflightBeforeReplacement(t *testing.T) {
	store := &service.WorkerRuntimeStore{Storage: ossfake.NewMemory()}
	source := service.WorkerStart{InstanceID: "docker/source-boot", ProcessID: "source-process", Runtime: "hermes"}
	legacy := service.WorkerRuntimeState{SchemaVersion: 1, Kind: "WorkerRuntimeState", MemberPrefix: "agents/stable", ActiveStart: &source,
		Handoff: &service.WorkerHandoff{ID: "op", Phase: "draining", Source: source, TargetRuntime: "codex", TargetImage: "codex:fixture", LegacyCheckpointRefs: json.RawMessage(`[{"requires_verification":true}]`)}}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Storage.PutObject(t.Context(), "agents/stable/runtime/state.json", data); err != nil {
		t.Fatal(err)
	}
	w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "default", Annotations: map[string]string{service.WorkerRuntimeHandoffAnnotation: "true"}}, Spec: v1beta1.WorkerSpec{WorkerName: "stable", Runtime: "codex"}}
	b := &runtimeHandoffBackend{MockWorkerBackend: mocks.NewMockWorkerBackend()}
	b.NameOverride = "docker"
	r := &WorkerReconciler{RuntimeStore: store, Backend: backend.NewRegistry([]backend.WorkerBackend{b}),
		HandoffMatrix: service.WorkerHandoffMatrix{CheckPlaintextRooms: func(context.Context, string) error { return nil }}}
	result, err := r.reconcileNormal(t.Context(), w, &MemberState{})
	if err != nil || result.RequeueAfter <= 0 || b.stops != 1 {
		t.Fatalf("legacy drain did not start stopping without checkpoint: %v %v stops=%d", result, err, b.stops)
	}
	state, _, err := store.Load(t.Context(), "stable")
	if err != nil || state.Handoff.Phase != "stopping" || state.Handoff.Source != source {
		t.Fatalf("lost stop request %v %v", state, err)
	}
}

type runtimeHandoffBackend struct {
	*mocks.MockWorkerBackend
	stopped, removed bool
	stops, removes   int
}

func (b *runtimeHandoffBackend) HandoffTargetImage(runtime string) string {
	return runtime + ":fixture"
}
func (b *runtimeHandoffBackend) StopRuntimeInstance(_ context.Context, name, instance string) (bool, error) {
	b.stops++
	if name != "worker" || instance != "source-boot" {
		return false, errors.New("wrong source")
	}
	return b.stopped, nil
}
func (b *runtimeHandoffBackend) RemoveStoppedRuntime(_ context.Context, name, instance string) (bool, error) {
	b.removes++
	if !b.stopped || name != "worker" || instance != "source-boot" {
		return false, errors.New("premature source removal")
	}
	return b.removed, nil
}

func TestRuntimeHandoffWaitingTargetPreservesDiagnostics(t *testing.T) {
	op := &service.WorkerHandoff{ID: "op", Phase: "creating", TargetRuntime: "codex",
		Source: service.WorkerStart{InstanceID: "mock/old", ProcessID: "old", Runtime: "hermes"}}
	b := &runtimeHandoffBackend{MockWorkerBackend: mocks.NewMockWorkerBackend()}
	r := &WorkerReconciler{RuntimeStore: &service.WorkerRuntimeStore{Storage: ossfake.NewMemory()},
		Backend: backend.NewRegistry([]backend.WorkerBackend{b})}
	w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}
	for _, tc := range []struct {
		status                  backend.WorkerStatus
		instance, message, want string
	}{
		{backend.StatusFailed, "", "ImagePullBackOff", "ImagePullBackOff"},
		{backend.StatusFailed, "new", "Container ran out of memory (OOMKilled).", "Container ran out of memory (OOMKilled)."},
		{backend.StatusStopped, "new", "", "Worker runtime handoff target is stopped"},
		{backend.StatusStarting, "", "Waiting for Pod scheduling", "Waiting for Pod scheduling"},
		{backend.StatusStarting, "", "", "Waiting for the handoff target instance ID"},
		{backend.StatusStarting, "new", "ContainersNotReady", "ContainersNotReady"},
		{backend.StatusRunning, "new", "", "Waiting for the handoff target to register its current start"},
	} {
		b.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
			return &backend.WorkerResult{Status: tc.status, InstanceID: tc.instance, Runtime: op.TargetRuntime,
				HandoffLabel: op.TargetLabel(), Message: tc.message}, nil
		}
		state := &MemberState{}
		result, err := r.reconcileHandoffTarget(t.Context(), w, MemberDeps{}, MemberContext{}, state, op, "")
		if err != nil || result.RequeueAfter != handoffPoll || state.ContainerState != "" || state.statusMessage() != tc.want {
			t.Errorf("%s/%q: wanted %q while waiting, got %+v, %+v, %v", tc.status, tc.instance, tc.want, result, state, err)
		}
	}
}

func TestRuntimeHandoffReconcileStopsSourceThenAdoptsOnlyRegisteredTarget(t *testing.T) {
	storage := ossfake.NewMemory()
	store := &service.WorkerRuntimeStore{Storage: storage}
	source := service.WorkerStart{InstanceID: "mock/source-boot", ProcessID: "source-process", Runtime: "hermes"}
	_, _, err := store.Preflight(t.Context(), "stable", "op", "codex", "codex:fixture", source, "")
	if err != nil {
		t.Fatal(err)
	}
	b := &runtimeHandoffBackend{MockWorkerBackend: mocks.NewMockWorkerBackend()}
	reg := backend.NewRegistry([]backend.WorkerBackend{b})
	w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "default"}, Spec: v1beta1.WorkerSpec{WorkerName: "stable", Runtime: "hermes", Image: "old-custom:image"}}
	member := &MemberState{ProvResult: &service.WorkerProvisionResult{MatrixToken: "token"}}
	r := &WorkerReconciler{RuntimeStore: store, Backend: reg, HandoffMatrix: service.WorkerHandoffMatrix{CheckPlaintextRooms: func(context.Context, string) error { return nil }}}
	phase := func(want string) (*service.WorkerHandoff, string) {
		t.Helper()
		record, etag, err := store.Load(t.Context(), "stable")
		if err != nil || record.Handoff.Phase != want {
			t.Fatalf("expected %s, record: %+v %v", want, record, err)
		}
		return record.Handoff, etag
	}
	tick := func(from, to string) {
		t.Helper()
		op, etag := phase(from)
		if _, err := r.reconcileHandoffSource(t.Context(), w, op, etag, member); err != nil {
			t.Fatal(err)
		}
		phase(to)
	}
	r.HandoffMatrix.E2EEEnabled = true
	op, etag := phase("stopping")
	if _, err := r.reconcileHandoffSource(t.Context(), w, op, etag, member); !errors.Is(err, service.ErrWorkerStateConflict) || b.stops != 0 {
		t.Fatalf("late E2EE config edit did not preserve source: %v", err)
	}
	phase("stopping")
	r.HandoffMatrix.E2EEEnabled = false
	tick("stopping", "stopping")
	if b.removes != 0 {
		t.Fatal("removed source before exit proof")
	}
	b.stopped = true
	tick("stopping", "stopped")
	tick("stopped", "stopped")
	b.removed = true
	tick("stopped", "creating")
	op, etag = phase("creating")
	if op.TargetImage != "codex:fixture" {
		t.Fatal("source image reused by target")
	}
	mctx := MemberContext{Name: "worker", RuntimeName: "stable", AppliedSpecHash: "targethash", Spec: v1beta1.WorkerSpec{Runtime: "codex", Image: op.TargetImage}}
	deps := MemberDeps{Backend: reg, Provisioner: mocks.NewMockProvisioner(), EnvBuilder: mocks.NewMockEnvBuilder()}
	status := backend.WorkerResult{Status: backend.StatusNotFound}
	b.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) { return &status, nil }
	_, err = r.reconcileHandoffTarget(t.Context(), w, deps, mctx, member, op, etag)
	if err != nil {
		t.Fatal(err)
	}
	req, ok := b.LastCreateReq()
	if !ok || req.Name != "worker" || req.Image != "codex:fixture" || req.Runtime != "codex" || req.Labels[backend.RuntimeHandoffLabel] != op.TargetLabel() || req.Labels[backend.RuntimeHandoffSpecLabel] != "targethash" {
		t.Fatalf("target create %+v", req)
	}
	status = backend.WorkerResult{Status: backend.StatusRunning, InstanceID: "new-boot", Runtime: "codex", HandoffLabel: "foreign"}
	if _, err = r.reconcileHandoffTarget(t.Context(), w, deps, mctx, member, op, etag); err == nil {
		t.Fatal("adopted foreign container")
	}
	status.HandoffLabel = op.TargetLabel()
	status.HandoffSpecHash = "targethash"
	if _, err = r.reconcileHandoffTarget(t.Context(), w, deps, mctx, member, op, etag); err != nil {
		t.Fatal(err)
	}
	phase("creating")
	if w.Status.LastWakeAt != "" {
		t.Fatal("unregistered target must not reset the idle timer")
	}
	target := service.WorkerStart{InstanceID: "mock/new-boot", ProcessID: "target-process", Runtime: "codex"}
	ms := service.WorkerMatrixStore{Storage: storage}
	if _, _, err = ms.Start(t.Context(), "stable", target, ""); err != nil {
		t.Fatal(err)
	}
	// Simulate a new controller after Create succeeded but its response was lost.
	r = &WorkerReconciler{RuntimeStore: store, Backend: reg}
	if _, err = r.reconcileHandoffTarget(t.Context(), w, deps, mctx, member, op, etag); err != nil {
		t.Fatal(err)
	}
	phase("creating")
	if w.Status.SpecHash != "targethash" {
		t.Fatal("target became active before its creation hash was durable")
	}
	if _, err = r.reconcileHandoffTarget(t.Context(), w, deps, mctx, member, op, etag); err != nil {
		t.Fatal(err)
	}
	op, _ = phase("recovering")
	// Registration starts a fresh idle window, even for a previously idle source.
	registered, err := time.Parse(time.RFC3339, w.Status.LastWakeAt)
	if err != nil || time.Since(registered) > time.Minute {
		t.Fatalf("expected a fresh wake on target adoption, got %q", w.Status.LastWakeAt)
	}
	w.Status.Phase, w.Status.AgentStatus = "Running", "idle"
	w.Status.RunningTaskCount = new(int)
	w.Status.LastActiveAt = registered.Add(-time.Hour).Format(time.RFC3339)
	now := registered.Add(time.Minute)
	sleep := AutoSleepController{Now: func() time.Time { return now }}
	if sleep.canSleep(w, "30m") {
		t.Fatal("target inherited the source's expired idle window")
	}
	now = registered.Add(31 * time.Minute)
	if !sleep.canSleep(w, "30m") {
		t.Fatal("target did not resume normal idle policy")
	}
	if op.Target == nil || *op.Target != target || len(b.Calls.Create) != 1 {
		t.Fatalf("target generation or creation count lost: %+v calls=%v", op, b.Calls.Create)
	}
}

func TestRuntimeHandoffDeclarativeWorkerUpdatePersistsStopBeforeRecreate(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "ns", Generation: 3}, Spec: v1beta1.WorkerSpec{Runtime: "codex", WorkerName: "stable"}, Status: v1beta1.WorkerStatus{SpecHash: "previous", BackendRuntime: "mock"}}
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w).Build()
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(w), w); err != nil {
		t.Fatal(err)
	}
	store := &service.WorkerRuntimeStore{Storage: ossfake.NewMemory()}
	ms := service.WorkerMatrixStore{Storage: store.Storage}
	start := service.WorkerStart{InstanceID: "mock/source-boot", ProcessID: "source-process", Runtime: "hermes"}
	b := &runtimeHandoffBackend{MockWorkerBackend: mocks.NewMockWorkerBackend()}
	b.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return &backend.WorkerResult{InstanceID: "source-boot", Status: backend.StatusRunning, Runtime: "hermes"}, nil
	}
	r := WorkerReconciler{Client: k8s, RuntimeStore: store, Backend: backend.NewRegistry([]backend.WorkerBackend{b})}
	mctx := MemberContext{StatusBackendRuntime: "mock", Spec: w.Spec, AppliedSpecHash: "desired"}
	r.HandoffMatrix.E2EEEnabled = true
	if _, err := r.beginDesiredRuntimeHandoff(ctx, w, mctx); !errors.Is(err, service.ErrWorkerStateConflict) || len(w.Annotations) != 0 || b.stops != 0 {
		t.Fatalf("declarative switch enrolled an incompatible target: %v", err)
	}
	r.HandoffMatrix = service.WorkerHandoffMatrix{CheckPlaintextRooms: func(context.Context, string) error { return nil }}
	if handled, err := r.beginDesiredRuntimeHandoff(ctx, w, mctx); err != nil || handled {
		t.Fatalf("unregistered legacy lifecycle changed %v %v", handled, err)
	}
	if _, _, err := ms.Start(ctx, "stable", start, ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		res, err := r.reconcileNormal(ctx, w, &MemberState{})
		if err != nil || res.RequeueAfter <= 0 {
			t.Fatalf("missing automatic handoff %v %v", res, err)
		}
	}
	op, _, err := store.Load(ctx, "stable")
	if err != nil || op.Handoff == nil || op.Handoff.Phase != "stopping" || op.Handoff.Source != start || op.Handoff.TargetRuntime != "codex" || len(b.Calls.Delete) != 0 || len(b.Calls.Create) != 0 || b.stops != 1 {
		t.Fatalf("source was not protected before common reconciliation %+v %v", op, err)
	}
}

func TestRuntimeHandoffWaitsForTeamRuntimeConfigBeforeCreatingTarget(t *testing.T) {
	ctx := t.Context()
	storage := ossfake.NewMemory()
	store := &service.WorkerRuntimeStore{Storage: storage}
	b := &runtimeHandoffBackend{MockWorkerBackend: mocks.NewMockWorkerBackend()}
	b.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return &backend.WorkerResult{Status: backend.StatusNotFound}, nil
	}
	reg := backend.NewRegistry([]backend.WorkerBackend{b})
	r := &WorkerReconciler{RuntimeStore: store, Backend: reg}
	w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "worker"}, Spec: v1beta1.WorkerSpec{WorkerName: "stable", Runtime: "qwenpaw"}}
	op := &service.WorkerHandoff{ID: "op", Phase: "creating", Source: service.WorkerStart{InstanceID: "mock/source", Runtime: "codex"}, TargetRuntime: "qwenpaw", TargetImage: "qwenpaw:fixture"}
	member := MemberContext{Name: "worker", RuntimeName: "stable", TeamName: "dev-team", Spec: w.Spec}
	state := &MemberState{ProvResult: &service.WorkerProvisionResult{MatrixToken: "token"}}
	deps := MemberDeps{Backend: reg, Provisioner: mocks.NewMockProvisioner(), EnvBuilder: mocks.NewMockEnvBuilder()}
	writeConfig := func(runtime string) {
		t.Helper()
		data := fmt.Appendf(nil, `{"apiVersion":"agentteams.io/v1beta1","kind":"MemberRuntimeConfig","metadata":{"generation":1},"member":{"runtimeName":"stable","runtime":%q},"storage":{"memberPrefix":"agents/stable"}}`, runtime)
		if err := storage.PutObject(ctx, "agents/stable/runtime/runtime.yaml", data); err != nil {
			t.Fatal(err)
		}
	}

	writeConfig("codex")
	res, err := r.reconcileHandoffTarget(ctx, w, deps, member, state, op, "")
	if err != nil || res.RequeueAfter <= 0 || len(b.Calls.Create) != 0 {
		t.Fatalf("created target with stale team config: result=%v error=%v creates=%d", res, err, len(b.Calls.Create))
	}

	writeConfig("qwenpaw")
	if _, err := r.reconcileHandoffTarget(ctx, w, deps, member, state, op, ""); err != nil {
		t.Fatal(err)
	}
	if req, ok := b.LastCreateReq(); !ok || req.Runtime != "qwenpaw" {
		t.Fatalf("target did not start after team config arrived: %+v", req)
	}
}

type observedHandoffBackend struct {
	*runtimeHandoffBackend
	exit backend.RuntimeExitObservation
}

func (b *observedHandoffBackend) ObserveRuntimeExit(context.Context, string, string) (backend.RuntimeExitObservation, error) {
	return b.exit, nil
}

func (b *observedHandoffBackend) StopRuntimeInstance(context.Context, string, string) (bool, error) {
	return false, errors.New("source exited during stop")
}

func TestRuntimeHandoffSourceLostRequiresBackendExitOnly(t *testing.T) {
	ctx := t.Context()
	store := &service.WorkerRuntimeStore{Storage: ossfake.NewMemory()}
	start := service.WorkerStart{InstanceID: "mock/source-boot", ProcessID: "source-process", Runtime: "hermes"}
	op, etag, err := store.Preflight(ctx, "stable", "op", "hermes", "hermes:fixture", start, "")
	if err != nil {
		t.Fatal(err)
	}
	w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "test"}, Spec: v1beta1.WorkerSpec{WorkerName: "stable"}}
	b := &observedHandoffBackend{runtimeHandoffBackend: &runtimeHandoffBackend{MockWorkerBackend: mocks.NewMockWorkerBackend()}}
	r := WorkerReconciler{RuntimeStore: store, Backend: backend.NewRegistry([]backend.WorkerBackend{b})}
	b.exit.Unconfirmed = true
	if _, err = r.reconcileHandoffSource(ctx, w, op.Handoff, etag, &MemberState{}); err == nil {
		t.Fatal("unconfirmed source exit allowed a replacement")
	}
	b.exit = backend.RuntimeExitObservation{Exited: true}
	if _, err = r.reconcileHandoffSource(ctx, w, op.Handoff, etag, &MemberState{}); err != nil {
		t.Fatal(err)
	}
	state, _, err := store.Load(ctx, "stable")
	if err != nil || state.Handoff.Phase != "stopped" || state.Handoff.SourceStopObservedAt == "" {
		t.Fatalf("verified exit was not enough to stop: %+v %v", state, err)
	}
}

func TestHandoffRotatedAccountImage(t *testing.T) {
	op := &service.WorkerHandoff{TargetRuntime: backend.RuntimeChatGPT, TargetImage: "old-image"}
	if got := handoffCreateImage("k8s", "", op); got != "" {
		t.Fatalf("stale default sent to account backend: %q", got)
	}
	if got := handoffCreateImage("k8s", "old-image", op); got != "old-image" {
		t.Fatal("explicit image lost")
	}
	if got := handoffCreateImage("docker", "", op); got != "old-image" {
		t.Fatal("Docker image changed")
	}
	op.TargetRuntime = backend.RuntimeCodex
	if got := handoffCreateImage("k8s", "", op); got != "old-image" {
		t.Fatal("gateway image changed")
	}
}
