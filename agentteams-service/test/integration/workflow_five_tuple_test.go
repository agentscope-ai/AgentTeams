//go:build integration

// F1 fixed sample set: the DB five-tuple projection must be field-for-field
// equal to the file-mode reference (controller buildWorkflow) on these
// fixtures. The oracle below replicates the reference algorithm in-test
// (freshness fields excluded); the comparison is canonical-JSON.
package integration

import (
	"bytes"
	"encoding/json"
	"sort"
	"testing"
)

type refNode struct {
	ID           string `json:"id"`
	ParentTaskID string `json:"parent_task_id,omitempty"`
	Name         string `json:"name"`
	Status       string `json:"status"`
	Assignee     string `json:"assignee,omitempty"`
}

type refEdge struct {
	Source      string `json:"source"`
	Target      string `json:"target"`
	Conditional bool   `json:"conditional"`
}

type refActionRequest struct {
	Action string         `json:"action"`
	Args   map[string]any `json:"args,omitempty"`
}

type refInterruptConfig struct {
	AllowIgnore  bool `json:"allow_ignore"`
	AllowRespond bool `json:"allow_respond"`
	AllowEdit    bool `json:"allow_edit"`
	AllowAccept  bool `json:"allow_accept"`
}

type refInterrupt struct {
	ID            string              `json:"id"`
	Value         string              `json:"value"`
	ActionRequest *refActionRequest   `json:"action_request,omitempty"`
	Config        *refInterruptConfig `json:"config,omitempty"`
	Description   string              `json:"description,omitempty"`
}

type refValues struct {
	ProjectID string         `json:"project_id"`
	Title     string         `json:"title"`
	Status    string         `json:"status"`
	PlanType  string         `json:"plan_type"`
	TeamID    string         `json:"team_id"`
	Mode      string         `json:"mode"`
	TaskCount map[string]int `json:"task_count"`
}

// refNorm mirrors controller normalizeTaskStatus exactly.
func refNorm(raw string) string {
	switch raw {
	case "planned", "":
		return "pending"
	case "assigned":
		return "delegated"
	case "in_progress", "submitted":
		return "in-progress"
	case "completed":
		return "completed"
	case "revision":
		return "revision"
	case "blocked", "cancelled":
		return "blocked"
	default:
		return "pending"
	}
}

func refStr(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return v
}

// referenceFiveTuple replicates the file-mode renderer's five-tuple for one
// legacy meta image. loopStatus/loopPaused are the DB loop state (file mode
// reads them from meta loop status; the test supplies the same value).
func referenceFiveTuple(legacy map[string]any, loopStatus string, loopPaused bool) (nodes []refNode, edges []refEdge, next []string, interrupts []refInterrupt, values refValues) {
	planType := refStr(legacy, "plan_type")
	status := refStr(legacy, "status")
	pauseReason := refStr(legacy, "pause_reason")

	// Graph selection (C8): loop plans render loop.tasks, else project tasks.
	var graph []map[string]any
	addTasks := func(v any) {
		ts, ok := v.([]any)
		if !ok {
			return
		}
		for _, item := range ts {
			if m, ok := item.(map[string]any); ok {
				graph = append(graph, m)
			}
		}
	}
	if planType == "loop" {
		if loop, ok := legacy["loop"].(map[string]any); ok {
			addTasks(loop["tasks"])
		}
	}
	if len(graph) == 0 {
		addTasks(legacy["tasks"])
	}

	nodes = make([]refNode, 0, len(graph))
	edges = make([]refEdge, 0)
	next = make([]string, 0)
	interrupts = make([]refInterrupt, 0)
	completed := map[string]bool{}
	parents := map[string]bool{}
	dependsOn := map[string][]string{}
	for _, t := range graph {
		id := refStr(t, "task_id")
		if id == "" {
			continue
		}
		raw := refStr(t, "status")
		if raw == "completed" {
			completed[id] = true
		}
		if p := refStr(t, "parent_task_id"); p != "" {
			parents[p] = true
		}
		if raw == "blocked" || raw == "cancelled" {
			interrupts = append(interrupts, refInterrupt{ID: id, Value: "blocked"})
		}
		n := refNode{ID: id, Name: refStr(t, "title"), Status: refNorm(raw)}
		if n.Name == "" {
			n.Name = id
		}
		n.ParentTaskID = refStr(t, "parent_task_id")
		n.Assignee = refStr(t, "assigned_to")
		nodes = append(nodes, n)
		if deps, ok := t["depends_on"].([]any); ok {
			for _, d := range deps {
				dep, _ := d.(string)
				if dep == "" {
					continue
				}
				edges = append(edges, refEdge{Source: dep, Target: id})
				dependsOn[id] = append(dependsOn[id], dep)
			}
		}
	}

	// Edges are compared as a set (the DB stores them sorted); keep the
	// reference order here and sort both sides in the comparison.
	loopBlocked := loopStatus == "completed" || loopStatus == "blocked" || loopStatus == "waiting_user" || loopPaused
	if !loopBlocked && (status == "" || status == "active") {
		for _, t := range graph {
			id := refStr(t, "task_id")
			if id == "" || parents[id] {
				continue
			}
			raw := refStr(t, "status")
			if raw != "planned" && raw != "assigned" {
				continue
			}
			allDone := true
			for _, dep := range dependsOn[id] {
				if !completed[dep] {
					allDone = false
					break
				}
			}
			if allDone {
				next = append(next, id)
			}
		}
	}
	if loopStatus == "waiting_user" {
		interrupts = append(interrupts, refInterrupt{ID: "loop", Value: "waiting for human decision"})
	} else if loopStatus == "blocked" {
		interrupts = append(interrupts, refInterrupt{ID: "loop", Value: "blocked"})
	}
	if status == "paused" {
		interrupts = append(interrupts, refInterrupt{
			ID: "project", Value: "paused",
			ActionRequest: &refActionRequest{Action: "resume", Args: map[string]any{"project_id": refStr(legacy, "project_id")}},
			Config:        &refInterruptConfig{AllowAccept: true},
			Description:   refPausedDescription(pauseReason),
		})
	}

	count := map[string]int{}
	for _, n := range nodes {
		count[n.Status]++
	}
	values = refValues{
		ProjectID: refStr(legacy, "project_id"),
		Title:     refStr(legacy, "title"),
		Status:    status,
		PlanType:  planType,
		TeamID:    refStr(legacy, "team_id"),
		Mode:      refStr(legacy, "mode"),
		TaskCount: count,
	}
	return nodes, edges, next, interrupts, values
}

func refPausedDescription(reason string) string {
	if reason == "" {
		return "project is paused"
	}
	return "project is paused: " + reason
}

// mustEqualJSON compares two values after canonical JSON normalization
// (keys sorted, arrays ordered).
func mustEqualJSON(t *testing.T, label string, want, got any) {
	t.Helper()
	wb, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("%s: marshal want: %v", label, err)
	}
	gb, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("%s: marshal got: %v", label, err)
	}
	var wi, gi any
	json.Unmarshal(wb, &wi)
	json.Unmarshal(gb, &gi)
	wc, _ := json.Marshal(wi)
	gc, _ := json.Marshal(gi)
	if !bytes.Equal(wc, gc) {
		t.Fatalf("%s:\n want %s\n got  %s", label, wc, gc)
	}
}

// sortRefEdges returns a copy sorted by source then target (set semantics).
func sortRefEdges(in []refEdge) []refEdge {
	out := append([]refEdge{}, in...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Target < out[j].Target
	})
	return out
}
