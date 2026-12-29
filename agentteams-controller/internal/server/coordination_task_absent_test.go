package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// taskAbsentDelivery is a queued task-scoped delivery as it looks after the
// event was queued: the caller identity comes from the event's actor fields.
func taskAbsentDelivery() coordinationDelivery {
	return coordinationDelivery{
		Event: coordinationEvent{
			MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1",
			ActorName: "lead-cr", ActorRole: authpkg.RoleTeamLeader, Team: "alpha",
		},
		Transport: "matrix", Status: "queued",
	}
}

// A queued closure that references a task which no longer exists must reach a
// terminal state instead of retrying forever (Y-26 F2).
func TestCoordinationTaskAbsentBecomesTerminal(t *testing.T) {
	h, store := coordinationFixture(t)
	if err := store.DeleteObject(context.Background(), "teams/alpha/shared/tasks/t1/meta.json"); err != nil {
		t.Fatalf("delete task doc: %v", err)
	}
	d := taskAbsentDelivery()
	h.advance(context.Background(), &d, func() error { return nil })
	if d.Status != "ignored" || d.Error != "referenced task no longer exists" {
		t.Fatalf("task-absent delivery not terminal: %+v", d)
	}
	if d.Attempts != 0 {
		t.Fatalf("terminal delivery counted a retry attempt: %+v", d)
	}
}

// failingTaskReadStore makes the task document read fail with a transient
// error instead of a definitive not-found.
type failingTaskReadStore struct {
	*ossfake.Memory
}

func (s *failingTaskReadStore) GetObject(ctx context.Context, key string) ([]byte, error) {
	if strings.HasSuffix(key, "/tasks/t1/meta.json") {
		return nil, errors.New("storage unavailable")
	}
	return s.Memory.GetObject(ctx, key)
}

// A transient task read failure must keep retrying: only a definitive absence
// may stop a delivery, otherwise a storage hiccup would drop events.
func TestCoordinationTransientTaskReadKeepsRetrying(t *testing.T) {
	h, store := coordinationFixture(t)
	h.deps.OSS = &failingTaskReadStore{Memory: store}
	d := taskAbsentDelivery()
	h.advance(context.Background(), &d, func() error { return nil })
	if d.Status == "ignored" || d.Status == "failed" || d.Status == "completed" {
		t.Fatalf("transient read wrongly became terminal: %+v", d)
	}
	if d.Error != "canonical routing unavailable" {
		t.Fatalf("transient read error = %q", d.Error)
	}
}

func TestCoordinationDeliveredClosureTaskRead(t *testing.T) {
	for _, transient := range []bool{false, true} {
		h, store := coordinationFixture(t)
		if transient {
			h.deps.OSS = &failingTaskReadStore{Memory: store}
		} else if err := store.DeleteObject(t.Context(), "teams/alpha/shared/tasks/t1/meta.json"); err != nil {
			t.Fatal(err)
		}
		d := coordinationDelivery{
			Event:     coordinationEvent{Kind: "main_task_ready", Protocol: "task/v1", StorageTeam: "alpha", MainTaskID: "t1"},
			Transport: "matrix", Status: "running", NativeID: "matrix:$sent",
		}
		h.advance(t.Context(), &d, func() error { return nil })
		if transient {
			if d.Status != "running" || d.Error != "closure state unavailable" {
				t.Fatalf("transient closure read: %s %s", d.Status, d.Error)
			}
		} else if d.Status != "ignored" || d.Error != "referenced task no longer exists" {
			t.Fatalf("deleted closure task: %s %s", d.Status, d.Error)
		}
	}
}
