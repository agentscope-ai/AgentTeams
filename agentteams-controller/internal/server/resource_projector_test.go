package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

const okProjectionResponse = `{"humans":{"created":1,"updated":0,"unchanged":0,"errors":[]},"teams":{"created":1,"updated":0,"unchanged":0,"errors":[]}}`

func newProjectionTestClient(t *testing.T) client.Client {
	t.Helper()
	human := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Alice", PermissionLevel: 2},
	}
	manager := &v1beta1.Manager{
		ObjectMeta: metav1.ObjectMeta{Name: "manager", Namespace: "default"},
		Spec:       v1beta1.ManagerSpec{Model: "model-m"},
	}
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "model-a", Runtime: "qwenpaw"},
	}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
		Spec:       v1beta1.TeamSpec{TeamName: "Team A"},
	}
	return fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithObjects(human, manager, worker, team).Build()
}

func TestResourceProjectorSyncOnce(t *testing.T) {
	k8s := newProjectionTestClient(t)

	var gotBody []byte
	var gotHeaders http.Header
	var gotPath, gotMethod string
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		gotBody, _ = io.ReadAll(r.Body)
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okProjectionResponse))
	}))
	defer svc.Close()

	fixed := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	p := NewResourceProjector(k8s, "default", svc.URL, "internal-token")
	p.Now = func() time.Time { return fixed }
	if err := p.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != resourceProjectionImportPath {
		t.Fatalf("request = %s %s, want POST %s", gotMethod, gotPath, resourceProjectionImportPath)
	}
	if got := gotHeaders.Get("Authorization"); got != "Bearer internal-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := gotHeaders.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := gotHeaders.Get(internalTimestampHeader); got != fixed.Format(time.RFC3339) {
		t.Fatalf("timestamp = %q, want %q", got, fixed.Format(time.RFC3339))
	}
	if gotHeaders.Get(internalRequestIDHeader) == "" {
		t.Fatalf("request id missing")
	}
	var batch resourceProjectionBatch
	if err := json.Unmarshal(gotBody, &batch); err != nil {
		t.Fatalf("decode batch: %v", err)
	}
	if len(batch.Humans) != 1 || len(batch.Managers) != 1 || len(batch.Workers) != 1 || len(batch.Teams) != 1 {
		t.Fatalf("batch = %d humans, %d managers, %d workers, %d teams; want 1/1/1/1", len(batch.Humans), len(batch.Managers), len(batch.Workers), len(batch.Teams))
	}
	var human struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(batch.Humans[0], &human); err != nil {
		t.Fatalf("decode human: %v", err)
	}
	if human.Metadata.Name != "alice" {
		t.Fatalf("human metadata.name = %q, want alice", human.Metadata.Name)
	}
	var team struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(batch.Teams[0], &team); err != nil {
		t.Fatalf("decode team: %v", err)
	}
	if team.Metadata.Name != "team-a" {
		t.Fatalf("team metadata.name = %q, want team-a", team.Metadata.Name)
	}
	var manager struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			Model string `json:"model"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(batch.Managers[0], &manager); err != nil {
		t.Fatalf("decode manager: %v", err)
	}
	if manager.Metadata.Name != "manager" || manager.Spec.Model != "model-m" {
		t.Fatalf("manager metadata/model = %q/%q", manager.Metadata.Name, manager.Spec.Model)
	}
	var worker struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			Model string `json:"model"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(batch.Workers[0], &worker); err != nil {
		t.Fatalf("decode worker: %v", err)
	}
	if worker.Metadata.Name != "worker-a" || worker.Spec.Model != "model-a" {
		t.Fatalf("worker metadata/model = %q/%q", worker.Metadata.Name, worker.Spec.Model)
	}
}

func TestResourceProjectorSkipsUnchangedSetThenPushesChange(t *testing.T) {
	k8s := newProjectionTestClient(t)
	var calls int32
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(okProjectionResponse))
	}))
	defer svc.Close()

	p := NewResourceProjector(k8s, "default", svc.URL, "tok")
	ctx := context.Background()
	if err := p.SyncOnce(ctx); err != nil {
		t.Fatalf("first SyncOnce: %v", err)
	}
	if err := p.SyncOnce(ctx); err != nil {
		t.Fatalf("unchanged SyncOnce: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("calls after unchanged set = %d, want 1", got)
	}

	var human v1beta1.Human
	key := types.NamespacedName{Name: "alice", Namespace: "default"}
	if err := k8s.Get(ctx, key, &human); err != nil {
		t.Fatalf("get human: %v", err)
	}
	human.Spec.DisplayName = "Alice Updated"
	if err := k8s.Update(ctx, &human); err != nil {
		t.Fatalf("update human: %v", err)
	}
	if err := p.SyncOnce(ctx); err != nil {
		t.Fatalf("changed SyncOnce: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("calls after change = %d, want 2", got)
	}
}

func TestResourceProjectorRetriesServiceFailureThenSkips(t *testing.T) {
	k8s := newProjectionTestClient(t)
	var calls int32
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(okProjectionResponse))
	}))
	defer svc.Close()

	p := NewResourceProjector(k8s, "default", svc.URL, "tok")
	ctx := context.Background()
	if err := p.SyncOnce(ctx); err == nil {
		t.Fatal("500 response did not surface an error")
	}
	if err := p.SyncOnce(ctx); err != nil {
		t.Fatalf("retry SyncOnce: %v", err)
	}
	if err := p.SyncOnce(ctx); err != nil {
		t.Fatalf("post-success SyncOnce: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("calls = %d, want 2 (failed attempt + retry, then hash skip)", got)
	}
}

func TestResourceProjectorRetriesPerDocumentErrors(t *testing.T) {
	k8s := newProjectionTestClient(t)
	var calls int32
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			_, _ = w.Write([]byte(`{"humans":{"created":0,"updated":0,"unchanged":0,"errors":["item 0: bad CR"]},"teams":{"created":0,"updated":0,"unchanged":0,"errors":[]}}`))
			return
		}
		_, _ = w.Write([]byte(okProjectionResponse))
	}))
	defer svc.Close()

	p := NewResourceProjector(k8s, "default", svc.URL, "tok")
	ctx := context.Background()
	if err := p.SyncOnce(ctx); err == nil {
		t.Fatal("per-document error did not surface as an error")
	}
	if err := p.SyncOnce(ctx); err != nil {
		t.Fatalf("retry SyncOnce: %v", err)
	}
	if err := p.SyncOnce(ctx); err != nil {
		t.Fatalf("post-success SyncOnce: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
}

func TestResourceProjectorStartStopsWithContext(t *testing.T) {
	k8s := newProjectionTestClient(t)
	first := make(chan struct{}, 1)
	var calls int32
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			select {
			case first <- struct{}{}:
			default:
			}
		}
		_, _ = w.Write([]byte(okProjectionResponse))
	}))
	defer svc.Close()

	p := NewResourceProjector(k8s, "default", svc.URL, "tok")
	p.Interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Start(ctx) }()
	select {
	case <-first:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("projector did not push before timeout")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("projector did not stop after context cancellation")
	}
}

func TestResourceProjectorStartDisabledWithoutEndpoint(t *testing.T) {
	k8s := newProjectionTestClient(t)
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("disabled projector made a request")
	}))
	defer svc.Close()

	for _, p := range []*ResourceProjector{
		NewResourceProjector(nil, "default", svc.URL, "tok"),
		NewResourceProjector(k8s, "default", "", "tok"),
		NewResourceProjector(k8s, "default", svc.URL, ""),
	} {
		if err := p.Start(context.Background()); err != nil {
			t.Fatalf("disabled Start: %v", err)
		}
	}
}

func TestResourceProjectorSendsDeletionsForRemovedCRs(t *testing.T) {
	k8s := newProjectionTestClient(t)
	var bodies [][]byte
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, raw)
		_, _ = w.Write([]byte(okProjectionResponse))
	}))
	defer svc.Close()

	p := NewResourceProjector(k8s, "default", svc.URL, "tok")
	ctx := context.Background()
	if err := p.SyncOnce(ctx); err != nil {
		t.Fatalf("initial SyncOnce: %v", err)
	}
	var human v1beta1.Human
	if err := k8s.Get(ctx, types.NamespacedName{Name: "alice", Namespace: "default"}, &human); err != nil {
		t.Fatalf("get human: %v", err)
	}
	if err := k8s.Delete(ctx, &human); err != nil {
		t.Fatalf("delete human: %v", err)
	}
	var manager v1beta1.Manager
	if err := k8s.Get(ctx, types.NamespacedName{Name: "manager", Namespace: "default"}, &manager); err != nil {
		t.Fatalf("get manager: %v", err)
	}
	if err := k8s.Delete(ctx, &manager); err != nil {
		t.Fatalf("delete manager: %v", err)
	}
	var worker v1beta1.Worker
	if err := k8s.Get(ctx, types.NamespacedName{Name: "worker-a", Namespace: "default"}, &worker); err != nil {
		t.Fatalf("get worker: %v", err)
	}
	if err := k8s.Delete(ctx, &worker); err != nil {
		t.Fatalf("delete worker: %v", err)
	}
	var team v1beta1.Team
	if err := k8s.Get(ctx, types.NamespacedName{Name: "team-a", Namespace: "default"}, &team); err != nil {
		t.Fatalf("get team: %v", err)
	}
	if err := k8s.Delete(ctx, &team); err != nil {
		t.Fatalf("delete team: %v", err)
	}
	if err := p.SyncOnce(ctx); err != nil {
		t.Fatalf("deletion SyncOnce: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("requests = %d, want 2", len(bodies))
	}
	var batch resourceProjectionBatch
	if err := json.Unmarshal(bodies[1], &batch); err != nil {
		t.Fatalf("decode deletion batch: %v", err)
	}
	if len(batch.DeletedHumans) != 1 || batch.DeletedHumans[0] != "alice" {
		t.Fatalf("deleted humans = %v, want [alice]", batch.DeletedHumans)
	}
	if len(batch.DeletedManagers) != 1 || batch.DeletedManagers[0] != "manager" {
		t.Fatalf("deleted managers = %v, want [manager]", batch.DeletedManagers)
	}
	if len(batch.DeletedWorkers) != 1 || batch.DeletedWorkers[0] != "worker-a" {
		t.Fatalf("deleted workers = %v, want [worker-a]", batch.DeletedWorkers)
	}
	if len(batch.DeletedTeams) != 1 || batch.DeletedTeams[0] != "team-a" {
		t.Fatalf("deleted teams = %v, want [team-a]", batch.DeletedTeams)
	}
}
