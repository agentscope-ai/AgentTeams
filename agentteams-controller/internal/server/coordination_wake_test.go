package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

type coordinationScanStore struct {
	*ossfake.Memory
	scanned chan struct{}
}

func TestCoordinationAssignmentWakePreservesLeaseAndErrorBackoff(t *testing.T) {
	for _, guard := range []string{"lease", "delivery error"} {
		t.Run(guard, func(t *testing.T) {
			h, store := coordinationFixture(t)
			event, err := h.resolve(context.Background(), coordinationEvent{Kind: "task_assigned", ProjectID: "p1", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
			if err != nil {
				t.Fatal(err)
			}
			delivery := coordinationDelivery{Event: event, Transport: "matrix", Status: "queued", NextAttempt: time.Now().Add(time.Minute)}
			if guard == "lease" {
				delivery.LeaseUntil = time.Now().Add(time.Minute)
			} else {
				delivery.Error = "Matrix coordination notification unavailable"
			}
			data, _ := json.Marshal(delivery)
			key := coordinationPending + event.ID + ".json"
			_ = store.PutObject(context.Background(), key, data)
			h.step(context.Background(), key)
			got, _ := store.GetObject(context.Background(), key)
			if !bytes.Equal(got, data) {
				t.Fatal("wake bypassed an active lease or error backoff")
			}
		})
	}
}

func (s *coordinationScanStore) ListObjectsRecursive(ctx context.Context, prefix, cursor string, limit int) ([]oss.ObjectInfo, string, error) {
	entries, next, err := s.Memory.ListObjectsRecursive(ctx, prefix, cursor, limit)
	if prefix == coordinationPending {
		select {
		case s.scanned <- struct{}{}:
		default:
		}
	}
	return entries, next, err
}

func TestCoordinationAdmissionWakesIdleRunnerWithoutPollingDelay(t *testing.T) {
	t.Setenv("AGENTTEAMS_COORDINATION_TRANSPORT", "matrix")
	h, memory := coordinationFixture(t)
	projectKey := "teams/alpha/shared/projects/p1/meta.json"
	data, _ := memory.GetObject(context.Background(), projectKey)
	var project map[string]any
	_ = json.Unmarshal(data, &project)
	project["status"] = "completed"
	putProject(memory, projectKey, project)
	_ = memory.PutObject(context.Background(), "teams/alpha/shared/projects/p1/result.md", []byte("Accepted final report"))
	store := &coordinationScanStore{Memory: memory, scanned: make(chan struct{}, 1)}
	h.deps.OSS = store
	var calls atomic.Int32
	sent := make(chan struct{}, 2)
	h.projectEvent = func(_ context.Context, _ coordinationEvent, _, _, _, _, _ string) (string, error) {
		calls.Add(1)
		sent <- struct{}{}
		return "$final", nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-store.scanned: // The initial empty scan cannot see the later admission.
	case <-time.After(time.Second):
		t.Fatal("runner did not start")
	}
	event := coordinationEvent{Kind: "project_completed", ProjectID: "p1"}
	body, _ := json.Marshal(event)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	for range 2 { // An admission retry must still project just one final report.
		req := withCaller(httptest.NewRequest("POST", "/api/v1/coordination/events", bytes.NewReader(body)), caller)
		response := httptest.NewRecorder()
		h.PostEvent(response, req)
		if response.Code != 202 {
			t.Fatalf("admission: %d %s", response.Code, response.Body.String())
		}
	}
	select {
	case <-sent:
	case <-time.After(1500 * time.Millisecond): // Recovery polling is two seconds.
		t.Fatal("durable admission waited for the recovery poll")
	}
	if calls.Load() != 1 {
		t.Fatalf("duplicate projection: %d", calls.Load())
	}
}
