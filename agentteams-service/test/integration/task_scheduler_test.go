//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func openOpsForScheduler(t *testing.T) *sql.DB {
	t.Helper()
	opsDSN := os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if opsDSN == "" {
		t.Skip("integration: OPS DSN not set")
	}
	ctx := context.Background()
	lg, err := klog.New("error", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, os.Getenv("AGENTTEAMS_TEST_RES_DSN"), opsDSN, "it-sched", lg); err != nil {
		t.Fatalf("migrate ops: %v", err)
	}
	ops, err := db.Open(ctx, opsDSN)
	if err != nil {
		t.Fatalf("open ops: %v", err)
	}
	t.Cleanup(func() { ops.Close() })
	if _, err := ops.ExecContext(ctx, "DELETE FROM runtime_leases WHERE scope = ?", lease.ScopeTaskForgeWrite); err != nil {
		t.Fatalf("clean runtime leases: %v", err)
	}
	return ops
}

func TestSchedulerIntervalOccurrences(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	now := base
	s.Now = func() time.Time { return now }
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const team = "01ARZ3NDEKTSV4RRFFQ69G5FAA"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "sched", Name: "Sched", OwnerScope: "team", OwnerTeamID: team}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	l, err := s.CreateLoop(ctx, &task.Loop{TeamUID: team, ProjectUID: project, Name: "loop-int", Trigger: json.RawMessage(`{"kind":"interval","seconds":60}`), MaxIterations: 3, MinIntervalSec: 60}, task.Actor{Type: "human", ID: "h1"})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	ops := openOpsForScheduler(t)
	ls := &lease.Store{DB: ops, Now: func() time.Time { return now }}
	sched := task.NewScheduler(s, ls)
	sched.Clock = func() time.Time { return now }
	sched.Holder = "s1"
	sched.Grace = 10 * time.Minute
	sched.LeaseTTL = time.Hour
	if stats, err := sched.Tick(ctx); err != nil || stats.Created != 0 {
		t.Fatalf("first tick = %+v %v", stats, err)
	}
	now = base.Add(61 * time.Second)
	stats, err := sched.Tick(ctx)
	if err != nil || stats.Created != 1 || stats.Dispatched != 1 {
		t.Fatalf("second tick = %+v %v", stats, err)
	}
	occs, err := s.ListOccurrences(ctx, l.ID, "", 10)
	// A3 (13/30 section 5): the outbox write success moves the occurrence to
	// accepted (acceptance is never completion).
	if err != nil || len(occs) != 1 || occs[0].Status != "accepted" {
		t.Fatalf("occurrences = %+v %v", occs, err)
	}
	its, err := s.ListIterations(ctx, l.ID, 10)
	if err != nil || len(its) != 1 || its[0].N != 1 {
		t.Fatalf("iterations = %+v %v", its, err)
	}
	if stats, err := sched.Tick(ctx); err != nil || stats.Created != 0 {
		t.Fatalf("idempotent tick = %+v %v", stats, err)
	}
	if _, err := s.LoopAction(ctx, l.ID, "pause", "user", task.Actor{Type: "system", ID: "test"}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	now = now.Add(60 * time.Second)
	if stats, err := sched.Tick(ctx); err != nil || stats.Created != 0 {
		t.Fatalf("paused tick = %+v %v", stats, err)
	}
	if _, err := s.LoopAction(ctx, l.ID, "resume", "user", task.Actor{Type: "system", ID: "test"}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if stats, err := sched.Tick(ctx); err != nil || stats.Created != 1 {
		t.Fatalf("resume tick = %+v %v", stats, err)
	}
	// max_iterations=3: the 4th window is created but skipped at dispatch
	now = now.Add(60 * time.Second)
	stats, err = sched.Tick(ctx)
	if err != nil {
		t.Fatalf("max tick: %v", err)
	}
	if stats.Dispatched != 1 {
		t.Fatalf("max tick stats = %+v", stats)
	}
	now = now.Add(60 * time.Second)
	if _, err := sched.Tick(ctx); err != nil {
		t.Fatalf("over max tick: %v", err)
	}
	var kicks int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_outbox WHERE event_kind = 'loop.kick' AND project_uid = ?", project).Scan(&kicks); err != nil {
		t.Fatalf("count kicks: %v", err)
	}
	if kicks != 3 {
		t.Fatalf("kicks = %d, want 3", kicks)
	}
	sched2 := task.NewScheduler(s, ls)
	sched2.Clock = func() time.Time { return now }
	sched2.Holder = "s2"
	if stats, err := sched2.Tick(ctx); err != nil || stats.LeaseAcquired {
		t.Fatalf("second writer = %+v %v", stats, err)
	}
}

func TestSchedulerCronAndHTTPTrigger(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const team = "01ARZ3NDEKTSV4RRFFQ69G5FAA"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "sched", Name: "Sched", OwnerScope: "team", OwnerTeamID: team}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	// Loop writes are frozen in the Persist era (410 Gone); seed the cron plan
	// through the Store so the scheduler's drain path stays covered.
	l, err := s.CreateLoop(ctx, &task.Loop{TeamUID: team, ProjectUID: project, Name: "loop-cron", Trigger: json.RawMessage(`{"kind":"cron","expr":"*/5 * * * *"}`), MaxIterations: 5}, task.Actor{Type: "human", ID: "h1"})
	if err != nil {
		t.Fatalf("create loop: %v", err)
	}
	loopID := l.ID
	ops := openOpsForScheduler(t)
	ls := &lease.Store{DB: ops, Now: func() time.Time { return now }}
	sched := task.NewScheduler(s, ls)
	sched.Clock = func() time.Time { return now }
	sched.Holder = "cron-holder"
	now = time.Date(2026, 11, 14, 10, 7, 0, 0, time.UTC)
	if stats, err := sched.Tick(ctx); err != nil || stats.Created != 1 || stats.Dispatched != 1 {
		t.Fatalf("cron tick = %+v %v", stats, err)
	}
	code, body := httpJSON(t, http.MethodGet, ts.URL+"/api/v1/loops/"+loopID+"/occurrences", "", nil)
	if code != http.StatusOK {
		t.Fatalf("occurrences = %d", code)
	}
	if list, _ := body["occurrences"].([]any); len(list) != 1 {
		t.Fatalf("occurrences body = %v, want 1", body)
	}
	// Manual trigger is frozen (410 Gone) and creates no occurrence, so the
	// next scheduler tick has nothing new to dispatch.
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/loops/"+loopID+"/trigger", `{}`, nil)
	if code != http.StatusGone || body["code"] != "loops_frozen" {
		t.Fatalf("trigger = %d %v, want 410 loops_frozen", code, body)
	}
	if stats, err := sched.Tick(ctx); err != nil || stats.Created != 0 || stats.Dispatched != 0 {
		t.Fatalf("tick after frozen trigger = %+v %v", stats, err)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/loops/"+loopID+"/iterations", "", nil)
	if code != http.StatusOK {
		t.Fatalf("iterations = %d", code)
	}
	_ = body
}
