package server

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// TestConcurrentIdenticalHandoffAdmissionsConverge (#1820 fix 1): N concurrent
// task-create admissions carrying the same handoff event must all be accepted.
// Exactly one admission wins the pending queue object; every other admission
// converges to a reused result instead of failing, and storage keeps exactly
// one queue object and one main-task record.
func TestConcurrentIdenticalHandoffAdmissionsConverge(t *testing.T) {
	h, s := coordinationFixture(t)
	event := concurrentConvergenceFixtureEvent()
	caller := concurrentConvergenceFixtureCaller()

	const n = 8
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = h.enqueue(context.Background(), event, caller)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("admission %d failed under concurrent identical events: %v", i, err)
		}
	}
	entries, _, err := s.ListObjectsRecursive(context.Background(), coordinationPending, "", 100)
	if err != nil {
		t.Fatalf("listing pending queue: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("pending queue objects = %d, want exactly 1 (converged admissions)", len(entries))
	}
	if _, err := s.GetObject(context.Background(), "teams/alpha/shared/tasks/mt-conv/meta.json"); err != nil {
		t.Fatalf("main-task record missing after converged admissions: %v", err)
	}
}

// concurrentConvergenceFixtureEvent is the shared handoff event used by the
// convergence tests: one main task bound to the registered team leader.
func concurrentConvergenceFixtureEvent() coordinationEvent {
	return coordinationEvent{
		Kind:          "handoff",
		Text:          "Build the report.",
		OriginEventID: "$event-conv",
		Recipient:     "lead-cr",
		SourceRoute:   map[string]any{"channel": "matrix", "target_session": "!source:test", "target_user": "@human:test"},
		Tasks:         []mainTaskRequest{{TaskID: "mt-conv", Title: "Build the report", Spec: "Build the report."}},
	}
}

func concurrentConvergenceFixtureCaller() *authpkg.CallerIdentity {
	return &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "default", Team: "alpha"}
}

// raceInjectedOSS wraps an ossfake.Memory and plants a concurrent winner's
// pending object at the queue key immediately before PutObjectIfAbsent runs,
// reproducing the create-race window that the enqueue convergence path must
// absorb (an object that appeared after the admission's own existence check).
type raceInjectedOSS struct {
	*ossfake.Memory
	ghostKey string
	ghost    []byte
}

func (r *raceInjectedOSS) PutObjectIfAbsent(ctx context.Context, key string, data []byte) error {
	if key == r.ghostKey {
		_ = r.Memory.PutObject(ctx, key, r.ghost) // concurrent winner lands first
	}
	return r.Memory.PutObjectIfAbsent(ctx, key, data)
}

// TestConvergencePathReplaysIdenticalConcurrentWinner drives the
// precondition-failed branch directly: the pending object exists only after
// the admission's own check, with an identical payload. The admission must
// converge to an accepted reused result.
func TestConvergencePathReplaysIdenticalConcurrentWinner(t *testing.T) {
	h, s := coordinationFixture(t)
	event := concurrentConvergenceFixtureEvent()
	caller := concurrentConvergenceFixtureCaller()
	resolved, err := h.resolve(context.Background(), event, caller)
	if err != nil {
		t.Fatalf("resolving fixture event: %v", err)
	}
	delivery := coordinationDelivery{Event: resolved, Status: "queued"}
	data, _ := json.Marshal(delivery)
	store := &raceInjectedOSS{Memory: s, ghostKey: coordinationPending + resolved.ID + ".json", ghost: data}
	h.deps.OSS = store
	admission, err := h.enqueue(context.Background(), event, caller)
	if err != nil {
		t.Fatalf("identical concurrent winner must converge, got error: %v", err)
	}
	if !admission.Accepted || !admission.Reused {
		t.Fatalf("converged admission = %+v, want accepted and reused", admission)
	}
}

// TestConvergencePathConflictsOnDifferentConcurrentWinner covers the same
// window with a different payload: the admission must fail closed with a
// 409-shaped error, never silently overwrite the winner's queue object.
func TestConvergencePathConflictsOnDifferentConcurrentWinner(t *testing.T) {
	h, s := coordinationFixture(t)
	event := concurrentConvergenceFixtureEvent()
	caller := concurrentConvergenceFixtureCaller()
	resolved, err := h.resolve(context.Background(), event, caller)
	if err != nil {
		t.Fatalf("resolving fixture event: %v", err)
	}
	resolved.Text = "A different requirement."
	delivery := coordinationDelivery{Event: resolved, Status: "queued"}
	data, _ := json.Marshal(delivery)
	store := &raceInjectedOSS{Memory: s, ghostKey: coordinationPending + resolved.ID + ".json", ghost: data}
	h.deps.OSS = store
	if _, err := h.enqueue(context.Background(), event, caller); err == nil {
		t.Fatal("different concurrent winner must conflict, got success")
	}
	// The winner's object must be untouched.
	if got, err := store.GetObject(context.Background(), coordinationPending + resolved.ID + ".json"); err != nil {
		t.Fatalf("winner's queue object missing: %v", err)
	} else if !bytesContains(got, "A different requirement.") {
		t.Fatalf("winner's queue object was modified by the conflicted admission")
	}
}

func bytesContains(haystack []byte, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if string(haystack[i:i+len(needle)]) == needle {
			return true
		}
	}
	return false
}
