//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// The fixed sample set (B8/F1 acceptance: five-tuple diff=0). Each case is
// a legacy project meta image; loopStatus/loopPause are the DB loop state
// the case needs (empty = no loop row).
type ftCase struct {
	name         string
	legacy       map[string]any
	loopStatus   string
	loopPauseSrc string
}

func ftTask(id, status string, extra map[string]any) map[string]any {
	t := map[string]any{"task_id": id, "title": "Task " + id, "status": status}
	for k, v := range extra {
		t[k] = v
	}
	return t
}

var ftCases = []ftCase{
	{
		name:   "empty project",
		legacy: map[string]any{"project_id": "p-empty", "title": "Empty Project", "status": "active", "mode": "standard"},
	},
	{
		name: "simple dag, first node ready",
		legacy: map[string]any{
			"project_id": "p-dag", "title": "DAG Project", "status": "active", "mode": "standard",
			"tasks": []any{
				ftTask("a", "pending", nil),
				ftTask("b", "pending", map[string]any{"depends_on": []any{"a"}}),
				ftTask("c", "delegated", map[string]any{"depends_on": []any{"b"}, "assigned_to": "w1"}),
			},
		},
	},
	{
		name: "completed gate opens the next stage",
		legacy: map[string]any{
			"project_id": "p-gate", "title": "Gate Project", "status": "active",
			"tasks": []any{
				ftTask("a", "completed", nil),
				ftTask("b", "pending", map[string]any{"depends_on": []any{"a"}}),
				ftTask("c", "in_progress", map[string]any{"depends_on": []any{"b"}}),
			},
		},
	},
	{
		name: "blocked and cancelled both interrupt with value blocked",
		legacy: map[string]any{
			"project_id": "p-int", "title": "Interrupt Project", "status": "active",
			"tasks": []any{
				ftTask("a", "blocked", nil),
				ftTask("b", "cancelled", nil),
				ftTask("c", "pending", nil),
			},
		},
	},
	{
		name: "paused project parks next and raises the project interrupt",
		legacy: map[string]any{
			"project_id": "p-paused", "title": "Paused Project", "status": "paused", "pause_reason": "budget freeze",
			"tasks": []any{
				ftTask("a", "pending", nil),
				ftTask("b", "delegated", nil),
			},
		},
	},
	{
		name: "parent task never enters next (C8)",
		legacy: map[string]any{
			"project_id": "p-parent", "title": "Parent Project", "status": "active",
			"tasks": []any{
				ftTask("a", "pending", nil),
				ftTask("b", "pending", map[string]any{"parent_task_id": "a"}),
				ftTask("c", "in_progress", nil),
			},
		},
	},
	{
		name: "raw pending/delegated are not next candidates, raw planned is",
		legacy: map[string]any{
			"project_id": "p-raw", "title": "Raw Status Project", "status": "active",
			"tasks": []any{
				ftTask("x", "pending", nil),
				ftTask("y", "delegated", nil),
				ftTask("z", "in_progress", nil),
				ftTask("w", "planned", nil),
			},
		},
	},
	{
		name: "loop waiting_user interrupts and parks next",
		legacy: map[string]any{
			"project_id": "p-loop-wu", "title": "Loop Project", "status": "active", "plan_type": "loop",
			"tasks": []any{ftTask("t0", "completed", nil)},
			"loop":  map[string]any{"tasks": []any{ftTask("l1", "pending", nil)}},
		},
		loopStatus: "waiting_user",
	},
	{
		name: "loop blocked interrupts and parks next",
		legacy: map[string]any{
			"project_id": "p-loop-blk", "title": "Loop Blocked", "status": "active", "plan_type": "loop",
			"loop": map[string]any{"tasks": []any{ftTask("l1", "pending", nil)}},
		},
		loopStatus: "blocked",
	},
	{
		name: "loop pause source vetoes next without an interrupt",
		legacy: map[string]any{
			"project_id": "p-loop-ps", "title": "Loop Paused", "status": "active", "plan_type": "loop",
			"loop": map[string]any{"tasks": []any{ftTask("l1", "pending", nil)}},
		},
		loopStatus:   "active",
		loopPauseSrc: `["user"]`,
	},
	{
		name: "active loop dispatches its ready loop tasks",
		legacy: map[string]any{
			"project_id": "p-loop-on", "title": "Loop On", "status": "active", "plan_type": "loop",
			"loop": map[string]any{"tasks": []any{
				ftTask("l1", "pending", nil),
				ftTask("l2", "pending", map[string]any{"depends_on": []any{"l1"}}),
			}},
		},
		loopStatus: "active",
	},
	{
		name: "completed project never dispatches",
		legacy: map[string]any{
			"project_id": "p-done", "title": "Done Project", "status": "completed",
			"tasks": []any{ftTask("a", "pending", nil)},
		},
	},
}

const (
	ftTeamA = "01J5P5F6H7K8M9N0P1Q2R3S4TA" // 26-char ULID-shaped team uids
	ftTeamB = "01J5P5F6H7K8M9N0P1Q2R3S4TB"
)

func TestWorkflowFiveTupleSampleSet(t *testing.T) {
	ctx := context.Background()
	for i, tc := range ftCases {
		t.Run(tc.name, func(t *testing.T) {
			s, work := newTaskStore(t)
			uid := "01J5P5F6H7K8M9N0P1Q2R3S4" + string(rune('A'+i/26)) + string(rune('A'+i%26))
			legacy := map[string]any{}
			for k, v := range tc.legacy {
				legacy[k] = v
			}
			legacy["project_id"] = "ft-" + tc.name[:min(12, len(tc.name))] // distinct keys per case
			rep, err := s.ImportProjectWorkflow(ctx, uid, legacy, task.Actor{Type: "system", ID: "ft"})
			if err != nil {
				t.Fatalf("import: %v", err)
			}
			if tc.loopStatus != "" {
				now := time.Now().UTC().Truncate(time.Microsecond)
				pauseSrc := "NULL"
				if tc.loopPauseSrc != "" {
					pauseSrc = "'" + tc.loopPauseSrc + "'"
				}
				if _, err := work.ExecContext(ctx, "INSERT INTO loops (id, team_uid, project_uid, name, trigger_json, status, pause_sources_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, "+pauseSrc+", ?, ?)",
					"01J5P5F6H7K8M9N0P1Q2R3S4L1", ftTeamA, rep.ProjectUID, "ft-loop", "{}", tc.loopStatus, now, now); err != nil {
					t.Fatalf("insert loop row: %v", err)
				}
			}

			view, err := s.GetProjectWorkflow(ctx, rep.ProjectUID)
			if err != nil {
				t.Fatalf("GetProjectWorkflow: %v", err)
			}
			loopPaused := tc.loopPauseSrc != ""
			wantNodes, wantEdges, wantNext, wantInterrupts, wantValues := referenceFiveTuple(legacy, tc.loopStatus, loopPaused)
			mustEqualJSON(t, "nodes", wantNodes, view.WfNodes)
			gotEdgesJSON := mustJSON(t, "edges", view.WfEdges)
			var gotEdges []refEdge
			if err := json.Unmarshal(gotEdgesJSON, &gotEdges); err != nil {
				t.Fatalf("unmarshal got edges: %v", err)
			}
			mustEqualJSON(t, "edges (set)", sortRefEdges(wantEdges), sortRefEdges(gotEdges))
			mustEqualJSON(t, "next", wantNext, view.Next)
			mustEqualJSON(t, "interrupts", wantInterrupts, view.Interrupts)
			mustEqualJSON(t, "values", wantValues, view.Values)

			// The instance status mirrors the project status (legacy sync).
			if want := refStr(tc.legacy, "status"); want != "" && view.Status != want {
				t.Fatalf("instance status = %q, want %q", view.Status, want)
			}
		})
	}
}

func mustJSON(t *testing.T, label string, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s: %v", label, err)
	}
	return b
}

// Cross-team reads hide existence (16 section 6: team A cannot see team B).
func TestWorkflowTeamScoping(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	uid := "01J5P5F6H7K8M9N0P1Q2R3S4T9"
	legacy := map[string]any{
		"project_id": "p-team-scope", "title": "Team Scope", "status": "active", "team_id": ftTeamA,
		"tasks": []any{ftTask("a", "pending", nil)},
	}
	rep, err := s.ImportProjectWorkflow(ctx, uid, legacy, task.Actor{Type: "system", ID: "ft"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if _, err := s.GetProjectWorkflowForTeam(ctx, rep.ProjectUID, ftTeamB); err != task.ErrNotFound {
		t.Fatalf("cross-team read: err = %v, want ErrNotFound", err)
	}
	view, err := s.GetProjectWorkflowForTeam(ctx, rep.ProjectUID, ftTeamA)
	if err != nil {
		t.Fatalf("owning team read: %v", err)
	}
	if view.Values == nil || view.Values.TeamID != ftTeamA {
		t.Fatalf("values.team_id = %+v, want %s", view.Values, ftTeamA)
	}
	if _, err := s.GetProjectWorkflowForTeam(ctx, rep.ProjectUID, ""); err != nil {
		t.Fatalf("empty team read: %v", err)
	}
}

// Event timeline: the import lands a seq-1 event; keyset pagination by seq
// serves the next rows, and the team partition applies to the timeline too.
func TestWorkflowEventTimeline(t *testing.T) {
	ctx := context.Background()
	s, work := newTaskStore(t)
	uid := "01J5P5F6H7K8M9N0P1Q2R3S4E1"
	legacy := map[string]any{
		"project_id": "p-events", "title": "Events Project", "status": "active", "team_id": ftTeamA,
		"tasks": []any{ftTask("a", "pending", nil)},
	}
	rep, err := s.ImportProjectWorkflow(ctx, uid, legacy, task.Actor{Type: "system", ID: "ft"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	// A second event (a node transition the live path would have recorded).
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := work.ExecContext(ctx, "INSERT INTO workflow_events (event_id, project_uid, instance_id, seq, event_type, node_key, from_status, to_status, actor_type, actor_id, source, created_at) VALUES (?, ?, ?, 2, 'node_transition', 'a', 'planned', 'in_progress', 'worker', 'w1', 'live', ?)",
		"01J5P5F6H7K8M9N0P1Q2R3S4E2", rep.ProjectUID, rep.InstanceID, now); err != nil {
		t.Fatalf("insert event: %v", err)
	}

	page1, err := s.ListWorkflowEvents(ctx, rep.ProjectUID, "", 0, 1)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(page1) != 1 || page1[0].Seq != 1 || page1[0].EventType != "imported" {
		t.Fatalf("page 1 = %+v, want one imported event at seq 1", page1)
	}
	page2, err := s.ListWorkflowEvents(ctx, rep.ProjectUID, "", 1, 1)
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(page2) != 1 || page2[0].Seq != 2 || page2[0].ToStatus != "in_progress" {
		t.Fatalf("page 2 = %+v, want the transition at seq 2", page2)
	}
	if _, err := s.ListWorkflowEvents(ctx, rep.ProjectUID, ftTeamB, 0, 10); err != task.ErrNotFound {
		t.Fatalf("cross-team timeline: err = %v, want ErrNotFound", err)
	}
	all, err := s.ListWorkflowEvents(ctx, rep.ProjectUID, ftTeamA, 0, 50)
	if err != nil {
		t.Fatalf("owning team timeline: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("owning team timeline = %d rows, want 2", len(all))
	}
}
