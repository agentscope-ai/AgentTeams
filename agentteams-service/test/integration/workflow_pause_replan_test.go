//go:build integration

// 16 section 10 L579/L580 integration on a real (throwaway) seekdb: a
// project pause cascades onto its workflow instances (project +
// per-team workstream); resume releases only its own source, so the
// instances un-pause only when the last source leaves; replan bumps the
// project instance version without a lifecycle change; stale version
// writes conflict; the project instance timeline stays traceable.
package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestProjectLifecycleCascade(t *testing.T) {
	s, db := newTaskStore(t)
	ctx := context.Background()
	actor := task.Actor{Type: "user", ID: "lr-owner"}

	legacy := jsonRoundTrip(t, map[string]any{
		"project_id": "lr-proj",
		"title":      "Lifecycle gates",
		"team_id":    "lr-team",
		"tasks": []map[string]any{
			{"task_id": "lr-t1", "title": "Task one", "status": "planned"},
		},
	})
	rep, err := s.ImportProjectWorkflow(ctx, "lr-proj", legacy, actor)
	if err != nil {
		t.Fatalf("import project: %v", err)
	}
	proj := rep.ProjectUID

	instStatus := func(scope, team string) (string, int64) {
		t.Helper()
		var status string
		var version int64
		err := db.QueryRowContext(ctx, "SELECT status, version FROM workflow_instances WHERE project_uid = ? AND scope = ? AND COALESCE(team_uid, '') = ?", proj, scope, team).Scan(&status, &version)
		if err != nil {
			t.Fatalf("instance %s/%s: %v", scope, team, err)
		}
		return status, version
	}
	if st, _ := instStatus("project", ""); st != "active" {
		t.Fatalf("project instance baseline = %q, want active", st)
	}
	if st, _ := instStatus("workstream", "lr-team"); st != "active" {
		t.Fatalf("workstream instance baseline = %q, want active", st)
	}

	// 1. pause (source user) cascades onto both instances (L579).
	p, err := s.ProjectAction(ctx, proj, "pause", "user", 0, actor)
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if p.Status != "paused" {
		t.Fatalf("project = %q, want paused", p.Status)
	}
	if st, ver := instStatus("project", ""); st != "paused" || ver != 2 {
		t.Fatalf("project instance = (%q, %d), want (paused, 2)", st, ver)
	}
	if st, _ := instStatus("workstream", "lr-team"); st != "paused" {
		t.Fatalf("workstream instance = %q, want paused", st)
	}

	// 2. a team source joins the pause; already-paused instances are not
	// re-bumped (the cascade only moves active instances).
	if _, err := s.ProjectAction(ctx, proj, "pause", "team-lr-team", 0, actor); err != nil {
		t.Fatalf("team pause: %v", err)
	}
	if _, ver := instStatus("project", ""); ver != 2 {
		t.Fatalf("project instance version = %d, want 2 (no re-cascade)", ver)
	}

	// 3. resuming the team source alone keeps the project (and the
	// instances) paused: resume releases only its own source (L579).
	p, err = s.ProjectAction(ctx, proj, "resume", "team-lr-team", 0, actor)
	if err != nil {
		t.Fatalf("resume team source: %v", err)
	}
	if p.Status != "paused" || len(p.PauseSources) != 1 || p.PauseSources[0] != "user" {
		t.Fatalf("project = (%q, %v), want (paused, [user])", p.Status, p.PauseSources)
	}
	if st, _ := instStatus("project", ""); st != "paused" {
		t.Fatalf("project instance after partial resume = %q, want paused", st)
	}

	// 4. a stale version write conflicts (L580: old version -> 409).
	if _, err := s.ProjectAction(ctx, proj, "resume", "user", 1, actor); !errors.Is(err, task.ErrVersionConflict) {
		t.Fatalf("stale resume err = %v, want ErrVersionConflict", err)
	}

	// 5. resuming the last source un-pauses the instances (L579).
	p, err = s.ProjectAction(ctx, proj, "resume", "user", 0, actor)
	if err != nil {
		t.Fatalf("resume last source: %v", err)
	}
	if p.Status != "active" || len(p.PauseSources) != 0 {
		t.Fatalf("project = (%q, %v), want (active, [])", p.Status, p.PauseSources)
	}
	if st, _ := instStatus("project", ""); st != "active" {
		t.Fatalf("project instance = %q, want active", st)
	}
	if st, _ := instStatus("workstream", "lr-team"); st != "active" {
		t.Fatalf("workstream instance = %q, want active", st)
	}

	// 6. replan bumps the project instance version only (L580); the
	// workstream instance is not re-planned.
	_, verBefore := instStatus("project", "")
	_, wsVerBefore := instStatus("workstream", "lr-team")
	p, err = s.ProjectAction(ctx, proj, "replan", "user", 0, actor)
	if err != nil {
		t.Fatalf("replan: %v", err)
	}
	if p.Status != "active" {
		t.Fatalf("replan changed project status to %q", p.Status)
	}
	if st, ver := instStatus("project", ""); st != "active" || ver != verBefore+1 {
		t.Fatalf("project instance = (%q, %d), want (active, %d)", st, ver, verBefore+1)
	}
	if st, ver := instStatus("workstream", "lr-team"); st != "active" || ver != wsVerBefore {
		t.Fatalf("workstream instance = (%q, %d), want (active, %d)", st, ver, wsVerBefore)
	}

	// 7. the project instance timeline carries the lifecycle events
	// (L580: events are traceable).
	var instID string
	if err := db.QueryRowContext(ctx, "SELECT instance_id FROM workflow_instances WHERE project_uid = ? AND scope = 'project'", proj).Scan(&instID); err != nil {
		t.Fatalf("project instance id: %v", err)
	}
	for _, want := range []string{"project_paused", "project_resumed", "project_replanned"} {
		var cnt int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_events WHERE instance_id = ? AND event_type = ?", instID, want).Scan(&cnt); err != nil {
			t.Fatalf("timeline count %s: %v", want, err)
		}
		if cnt == 0 {
			t.Fatalf("project instance timeline missing %q", want)
		}
	}

	// 8. complete settles the instances from a non-terminal state, so a
	// later complete cannot be shadowed by a stale pause.
	if _, err := s.ProjectAction(ctx, proj, "complete", "user", 0, actor); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if st, _ := instStatus("project", ""); st != "completed" {
		t.Fatalf("project instance = %q, want completed", st)
	}
	if st, _ := instStatus("workstream", "lr-team"); st != "completed" {
		t.Fatalf("workstream instance = %q, want completed", st)
	}
}
