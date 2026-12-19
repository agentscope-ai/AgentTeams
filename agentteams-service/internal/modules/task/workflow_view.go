// F1 (DAG-DESIGN-FINAL section 5): the DB-side projection of the workflow
// five-tuple (nodes/edges/next/interrupts/values).
//
// Reference semantics are the file-mode renderer
// agentteams-controller/internal/server/project_handler.go buildWorkflow:
//   - graph tasks = project tasks, or the loop's tasks for loop plans
//     (mirrors _ready_nodes / _ready_loop_nodes; C8: subtasks never enter
//     next; loop projects render loop.tasks, not meta.tasks);
//   - next: active project + not loop-blocked; raw status planned/assigned;
//     not a parent; all dependencies completed;
//   - interrupts: blocked/cancelled tasks (value "blocked" in both cases,
//     reference quirk preserved for diff=0), loop waiting_user/blocked,
//     paused project (LangChain Agent-Inbox HumanInterrupt shape);
//   - values: project fields + per-status task count.
//
// The projection must be field-for-field equal to the file-mode output on
// the fixed sample set (56 workflow-database-ification section 5),
// freshness fields excluded.
package task

import (
	"strings"
)

// WorkflowViewNode is the LangGraph-aligned node (controller workflowNode).
type WorkflowViewNode struct {
	ID           string `json:"id"`
	ParentTaskID string `json:"parent_task_id,omitempty"`
	Name         string `json:"name"`
	Status       string `json:"status"`
	Assignee     string `json:"assignee,omitempty"`
}

// WorkflowViewEdge is a dependency edge (controller workflowEdge).
type WorkflowViewEdge struct {
	Source      string `json:"source"`
	Target      string `json:"target"`
	Conditional bool   `json:"conditional"`
}

// WorkflowInterruptActionRequest mirrors the LangChain Agent-Inbox
// HumanInterrupt action model (controller interruptActionRequest).
type WorkflowInterruptActionRequest struct {
	Action string         `json:"action"`
	Args   map[string]any `json:"args,omitempty"`
}

// WorkflowInterruptConfig mirrors HumanInterruptConfig (controller
// interruptConfig).
type WorkflowInterruptConfig struct {
	AllowIgnore  bool `json:"allow_ignore"`
	AllowRespond bool `json:"allow_respond"`
	AllowEdit    bool `json:"allow_edit"`
	AllowAccept  bool `json:"allow_accept"`
}

// WorkflowInterrupt is one human-facing interruption point
// (controller workflowInterrupt).
type WorkflowInterrupt struct {
	ID            string                          `json:"id"`
	Value         string                          `json:"value"`
	ActionRequest *WorkflowInterruptActionRequest `json:"action_request,omitempty"`
	Config        *WorkflowInterruptConfig        `json:"config,omitempty"`
	Description   string                          `json:"description,omitempty"`
}

// WorkflowValues is the current-state summary (LangGraph
// StateSnapshot.values analog; controller workflowValues).
type WorkflowValues struct {
	ProjectID string         `json:"project_id"`
	Title     string         `json:"title"`
	Status    string         `json:"status"`
	PlanType  string         `json:"plan_type"`
	TeamID    string         `json:"team_id"`
	Mode      string         `json:"mode"`
	TaskCount map[string]int `json:"task_count"`
}

// viewNodeFacts is one workflow node's projection inputs, in graph order
// (the legacy tasks[] array order, preserved by the import's position).
type viewNodeFacts struct {
	NodeKey      string
	Title        string
	State        string // nine-state model status (work.workflow_nodes.status)
	LegacyStatus string // raw legacy status (config_json.legacy_status); empty for natively created tasks
	ParentTaskID string
	Assignee     string
}

// WorkflowViewFacts bundles everything the five-tuple projection reads.
type WorkflowViewFacts struct {
	ProjectKey  string // legacy project_id (projects.project_key)
	Title       string // projects.name
	Status      string // projects.status (empty is treated as active, like the file mode)
	PlanType    string // "loop" for loop plans (projects.metadata_json.plan_type)
	TeamID      string // projects.metadata_json.team_id
	Mode        string // projects.metadata_json.mode
	PauseReason string // projects.metadata_json.pause_reason
	Source      string // projects.metadata_json.source
	LoopStatus  string // the project loop's status (empty = no loop)
	LoopPaused  bool   // loop carries a non-empty pause source (controller loopPaused)
	Nodes       []viewNodeFacts
	Edges       []WorkflowViewEdge
}

// rawNodeStatus returns the raw status the reference algorithm reasons
// about: the legacy raw status when the node was imported from legacy meta
// (file mode checks the raw meta status, and "pending"/"delegated" are
// NOT next candidates even though they map to planned/assigned), otherwise
// the nine-state status (native tasks use the same vocabulary).
func rawNodeStatus(n viewNodeFacts) string {
	if n.LegacyStatus != "" {
		return n.LegacyStatus
	}
	return n.State
}

// normalizeNodeStatus mirrors controller normalizeTaskStatus exactly.
func normalizeNodeStatus(status string) string {
	switch status {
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

// projectLoopBlocked mirrors the controller's loopBlocked derivation:
// a completed/blocked/waiting_user loop, or a loop with a pause source,
// must not dispatch ready nodes.
func projectLoopBlocked(loopStatus string, loopPaused bool) bool {
	switch loopStatus {
	case "completed", "blocked", "waiting_user":
		return true
	}
	return loopPaused
}

// ProjectWorkflowView computes the five-tuple from DB facts. It is pure:
// the SQL layer supplies WorkflowViewFacts, the tests supply fixtures, and
// both paths share this single implementation (no SQL in the projection).
func ProjectWorkflowView(f WorkflowViewFacts) (nodes []WorkflowViewNode, edges []WorkflowViewEdge, next []string, interrupts []WorkflowInterrupt, values *WorkflowValues) {
	nodes = make([]WorkflowViewNode, 0, len(f.Nodes))
	edges = make([]WorkflowViewEdge, 0, len(f.Edges))
	next = make([]string, 0)
	interrupts = make([]WorkflowInterrupt, 0)

	dependsOn := map[string][]string{} // target -> sources
	for _, e := range f.Edges {
		dependsOn[e.Target] = append(dependsOn[e.Target], e.Source)
	}
	parents := map[string]bool{}
	completed := map[string]bool{}
	for _, n := range f.Nodes {
		raw := rawNodeStatus(n)
		if n.ParentTaskID != "" {
			parents[n.ParentTaskID] = true
		}
		if raw == "completed" {
			completed[n.NodeKey] = true
		}
		if raw == "blocked" || raw == "cancelled" {
			// Reference quirk preserved for diff=0: a cancelled task
			// surfaces with value "blocked" too.
			interrupts = append(interrupts, WorkflowInterrupt{ID: n.NodeKey, Value: "blocked"})
		}
		nodes = append(nodes, WorkflowViewNode{
			ID:           n.NodeKey,
			ParentTaskID: n.ParentTaskID,
			Name:         n.Title,
			Status:       normalizeNodeStatus(raw),
			Assignee:     n.Assignee,
		})
		for _, dep := range dependsOn[n.NodeKey] {
			edges = append(edges, WorkflowViewEdge{Source: dep, Target: n.NodeKey, Conditional: false})
		}
	}

	loopBlocked := projectLoopBlocked(f.LoopStatus, f.LoopPaused)
	// Ready nodes: only for active projects (and an active loop).
	if !loopBlocked && (f.Status == "" || f.Status == "active") {
		for _, n := range f.Nodes {
			raw := rawNodeStatus(n)
			// Mirror _ready_nodes/_ready_loop_nodes exactly: only tasks
			// whose raw status is planned/assigned can be ready; a parent
			// task never enters next (C8).
			if parents[n.NodeKey] || (raw != "planned" && raw != "assigned") {
				continue
			}
			allDone := true
			for _, dep := range dependsOn[n.NodeKey] {
				if !completed[dep] {
					allDone = false
					break
				}
			}
			if allDone {
				next = append(next, n.NodeKey)
			}
		}
	}

	// Loop interrupts mirror _ready_loop_nodes.
	if f.LoopStatus == "waiting_user" {
		interrupts = append(interrupts, WorkflowInterrupt{ID: "loop", Value: "waiting for human decision"})
	} else if f.LoopStatus == "blocked" {
		interrupts = append(interrupts, WorkflowInterrupt{ID: "loop", Value: "blocked"})
	}

	// A paused project is a human interrupt in LangGraph terms.
	if f.Status == "paused" {
		interrupt := WorkflowInterrupt{ID: "project", Value: "paused"}
		interrupt.ActionRequest = &WorkflowInterruptActionRequest{Action: "resume", Args: map[string]any{"project_id": f.ProjectKey}}
		interrupt.Config = &WorkflowInterruptConfig{AllowAccept: true}
		desc := "project is paused"
		if strings.TrimSpace(f.PauseReason) != "" {
			desc += ": " + f.PauseReason
		}
		interrupt.Description = desc
		interrupts = append(interrupts, interrupt)
	}

	// values: current state summary (LangGraph StateSnapshot.values analog).
	taskCount := map[string]int{}
	for _, n := range nodes {
		taskCount[n.Status]++
	}
	values = &WorkflowValues{
		ProjectID: f.ProjectKey,
		Title:     f.Title,
		Status:    f.Status,
		PlanType:  f.PlanType,
		TeamID:    f.TeamID,
		Mode:      f.Mode,
		TaskCount: taskCount,
	}
	return nodes, edges, next, interrupts, values
}
