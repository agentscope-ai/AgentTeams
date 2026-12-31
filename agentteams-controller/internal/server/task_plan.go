package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskpresentation"
)

// Nil preserves legacy inheritance. An explicit empty array opts out.
type acceptedInputIDs []string

func (ids *acceptedInputIDs) UnmarshalJSON(data []byte) error {
	var values []string
	if err := json.Unmarshal(data, &values); err != nil || values == nil {
		return fmt.Errorf("acceptedInputIds must be an array")
	}
	*ids = values
	return nil
}

type taskPlanNode struct {
	AcceptedInputIDs     acceptedInputIDs `json:"acceptedInputIds,omitzero"`
	ID                   string           `json:"id"`
	Title                string           `json:"title"`
	AssignedTo           string           `json:"assignedTo"`
	Spec                 string           `json:"spec"`
	DependsOn            []string         `json:"dependsOn"`
	RequireHumanApproval bool             `json:"requireHumanApproval,omitempty"`
	// AssigneeType is resolved by the server ("worker" or "external"). It is
	// not accepted from the client.
	AssigneeType string `json:"assigneeType,omitempty"`
}

type taskPlanRequest struct {
	Nodes    []taskPlanNode `json:"nodes"`
	Overview string         `json:"overview,omitempty"`
}
type taskPlan struct {
	ID              string            `json:"id"`
	RunID           string            `json:"run_id,omitempty"`
	PendingReviews  map[string]string `json:"pending_reviews,omitempty"`
	OverviewEventID string            `json:"overview_event_id,omitempty"`
	ActorName       string            `json:"actor_name"`
	RoomID          string            `json:"room_id,omitempty"`
	Request         taskPlanRequest   `json:"request"`
}

type taskPlanAssignment struct {
	TaskID string `json:"taskId"`
	taskNotificationStatus
}

// The plan, handoff and review APIs expose the same durable assignment
// receipts. A failure on one branch must not erase other queued identities.
type taskDispatch struct {
	main        map[string]any
	status      string
	assignments []taskPlanAssignment
}

func (h *TaskHandler) syncTaskDispatch(ctx context.Context, key string) taskDispatch {
	d := taskDispatch{status: "ready", assignments: []taskPlanAssignment{}}
	if err := h.reconcileTaskPlan(ctx, key); err != nil {
		d.status = "pending"
	}
	main, plan, _, _, err := h.readTaskPlan(ctx, key, "")
	if err != nil {
		d.status = "pending"
		return d
	}
	d.main = main
	nodes, _ := main["tasks"].([]any)
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		if state := coordinationString(node, "status"); state != "planned" && state != "assigned" {
			continue
		}
		id := coordinationString(node, "task_id")
		if !isSafeTaskID(id) {
			d.status = "pending"
			continue
		}
		receipt := h.assignmentReceipt(ctx, path.Join(path.Dir(path.Dir(key)), id, "meta.json"), main, plan, id)
		if receipt.Status == "" {
			continue
		}
		if receipt.Status == "pending" {
			d.status = "pending"
		}
		d.assignments = append(d.assignments, taskPlanAssignment{TaskID: id, taskNotificationStatus: receipt})
	}
	return d
}

func (h *TaskHandler) assignmentReceipt(ctx context.Context, key string, main map[string]any, plan taskPlan, id string) taskNotificationStatus {
	body, err := h.oss.GetObject(ctx, key)
	if errors.Is(err, os.ErrNotExist) {
		return taskNotificationStatus{}
	}
	var child struct {
		TaskID  string                            `json:"task_id"`
		MainID  string                            `json:"main_task_id"`
		PlanID  string                            `json:"task_plan_id"`
		Status  string                            `json:"status"`
		Notices map[string]taskNotificationIntent `json:"task_notifications"`
	}
	if err != nil || json.Unmarshal(body, &child) != nil || child.TaskID != id || child.MainID != main["task_id"] || child.PlanID != plan.ID {
		return taskNotificationStatus{Status: "pending", Error: "Assignment receipt unavailable. The task system will recheck this node."}
	}
	if child.Status != "prepared" && child.Status != "assigned" {
		return taskNotificationStatus{}
	}
	notice := child.Notices["assigned"]
	if notice.Status != "queued" || notice.Recipient == "" || notice.EventID == "" {
		return taskNotificationStatus{Status: "pending", Error: "Worker room membership or queue admission is pending. The task system will retry this node."}
	}
	return taskNotificationStatus{Status: "queued", Recipient: notice.Recipient, EventID: notice.EventID}
}

func normalizeTaskPlan(input *taskPlanRequest) error {
	return normalizePlanNodes(input, false)
}

func normalizePlanNodes(input *taskPlanRequest, allowInputs bool) error {
	input.Overview = strings.TrimSpace(input.Overview)
	if len(input.Nodes) == 0 || len(input.Nodes) > 50 {
		return fmt.Errorf("plan requires 1 to 50 execution nodes")
	}
	byID := map[string]taskPlanNode{}
	for i := range input.Nodes {
		node := &input.Nodes[i]
		if !isSafeTaskID(node.ID) || len(node.ID) > 64 || node.AssignedTo == "" || strings.TrimSpace(node.Spec) == "" {
			return fmt.Errorf("each node requires a safe local id, assignedTo and spec")
		}
		if _, exists := byID[node.ID]; exists {
			return fmt.Errorf("duplicate plan node id")
		}
		node.Title = strings.TrimSpace(node.Title)
		if node.Title == "" {
			node.Title = node.ID
		}
		if node.DependsOn == nil {
			return fmt.Errorf("each node must provide dependsOn; use [] only for independent work and list every required upstream node")
		}
		if node.AcceptedInputIDs != nil {
			if !allowInputs || len(node.AcceptedInputIDs) > 50 {
				return fmt.Errorf("acceptedInputIds requires a main task amendment with at most 50 inputs")
			}
			sort.Strings(node.AcceptedInputIDs)
			for j, id := range node.AcceptedInputIDs {
				if !isSafeTaskID(id) || (j > 0 && node.AcceptedInputIDs[j-1] == id) {
					return fmt.Errorf("invalid or duplicate accepted input")
				}
			}
		}
		sort.Strings(node.DependsOn)
		for j, dependency := range node.DependsOn {
			if dependency == node.ID || !isSafeTaskID(dependency) || (j > 0 && dependency == node.DependsOn[j-1]) {
				return fmt.Errorf("invalid or duplicate dependency")
			}
		}
		byID[node.ID] = *node
	}
	visited, active := map[string]bool{}, map[string]bool{}
	var visit func(string) error
	visit = func(id string) error {
		node, exists := byID[id]
		if !exists {
			return fmt.Errorf("dependency is not a node of this plan")
		}
		if active[id] {
			return fmt.Errorf("cyclic plan dependency")
		}
		if visited[id] {
			return nil
		}
		active[id] = true
		for _, dependency := range node.DependsOn {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		active[id], visited[id] = false, true
		return nil
	}
	for id := range byID {
		if err := visit(id); err != nil {
			return err
		}
	}
	sort.Slice(input.Nodes, func(i, j int) bool { return input.Nodes[i].ID < input.Nodes[j].ID })
	return nil
}

func taskPlanExecutionID(team, main, node string) string {
	identity, _ := json.Marshal([]string{team, main, node})
	sum := sha256.Sum256(identity)
	return "exec-" + hex.EncodeToString(sum[:16])
}

// PlanTask preserves the registered request and stores all future dispatch specs
// before any room or execution side effect. Local node IDs are plan-scoped.
func (h *TaskHandler) PlanTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isSafeTaskID(id) {
		writeError(w, 400, "invalid main task id")
		return
	}
	var request struct {
		taskPlanRequest
		taskpresentation.LegacyPlan
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
	decoder.DisallowUnknownFields()
	var extra any
	if decoder.Decode(&request) != nil || decoder.Decode(&extra) != io.EOF {
		writeError(w, 400, "invalid task plan")
		return
	}
	// Presentation belongs to the main task. A retry must not change the DAG
	// identity or replace the first committed selection.
	input := request.taskPlanRequest
	if !request.LegacyPlan.Valid() {
		writeError(w, 400, "unknown workbench")
		return
	}
	if err := normalizeTaskPlan(&input); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	if h.coordination == nil {
		writeError(w, 503, "task coordination unavailable")
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		body, bodyVersion, err := h.taskState.ReadTask(r.Context(), key)
		var main map[string]any
		if err != nil || json.Unmarshal(body, &main) != nil {
			writeError(w, 503, "main task snapshot unavailable")
			return
		}
		if main["task_id"] != id || main["task_kind"] != "main" {
			writeError(w, 409, "plan requires a registered coordinating main task")
			return
		}
		if !h.ownsMainTask(w, r, main) {
			return
		}
		caller := authpkg.CallerFromContext(r.Context())
		leader, err := h.coordination.worker(r.Context(), caller.Username)
		if err != nil {
			writeError(w, 403, "registered Leader required")
			return
		}
		if !h.validatePlanAssignees(w, r, input.Nodes, leader.Name) {
			return
		}
		canonical, _ := json.Marshal([]any{team, id, input, leader.Name})
		sum := sha256.Sum256(canonical)
		plan := taskPlan{ID: hex.EncodeToString(sum[:]), ActorName: leader.Name, Request: input, RunID: strings.TrimSpace(r.Header.Get("X-AgentTeams-Run-ID"))}
		if raw, exists := main["task_plan"]; exists {
			encoded, _ := json.Marshal(raw)
			var old taskPlan
			if json.Unmarshal(encoded, &old) != nil || old.ID == "" {
				writeError(w, 503, "plan receipt unavailable")
				return
			}
			if old.ID != plan.ID {
				writeError(w, 409, "main task already has a different execution plan")
				return
			}
			h.writeTaskPlan(w, r, key, id, team)
			return
		}
		nodes, _ := main["tasks"].([]any)
		if main["status"] != "planned" || len(nodes) != 0 || strings.TrimSpace(coordinationString(main, "spec")) == "" {
			writeError(w, 409, "main task is not awaiting its first execution plan")
			return
		}
		if !h.taskExecutionAdmission(w, r, key, main) {
			return
		}
		nodes = []any{}
		for _, node := range input.Nodes {
			dependencies := []string{}
			for _, dependency := range node.DependsOn {
				dependencies = append(dependencies, taskPlanExecutionID(team, id, dependency))
			}
			assignment := map[string]any{"task_id": taskPlanExecutionID(team, id, node.ID), "step_id": node.ID, "title": node.Title, "assigned_to": node.AssignedTo, "depends_on": dependencies, "status": "planned", "task_kind": "execution", "parent_task_id": id,
				"spec": "# Original request\n" + coordinationString(main, "spec") + "\n\n# Your assignment\n" + node.Spec}
			if node.RequireHumanApproval {
				assignment["decision_class"] = "r1"
			}
			if node.AssigneeType != "" {
				assignment["assignee_type"] = node.AssigneeType
			}
			nodes = append(nodes, assignment)
		}
		request.LegacyPlan.Apply(main)
		main["task_plan"], main["tasks"], main["plan_type"], main["dispatch_mode"] = plan, nodes, "dag", "automatic"
		next, _ := json.Marshal(main)
		if len(next) > taskMetaCommitMaxBytes {
			writeError(w, 413, "plan exceeds task record limit")
			return
		}
		if _, err := h.taskState.CommitTaskMeta(r.Context(), key, next, bodyVersion); err != nil {
			if errors.Is(err, ErrTaskVersionConflict) {
				continue
			}
			writeError(w, 503, "plan commit uncertain; retry unchanged plan")
			return
		}
		h.writeTaskPlan(w, r, key, id, team)
		return
	}
	writeError(w, 409, "main task changed while saving plan; retry unchanged plan")
}

func (h *TaskHandler) writeTaskPlan(w http.ResponseWriter, r *http.Request, key, id, team string) {
	dispatch := h.syncTaskDispatch(r.Context(), key)
	main, progress := dispatch.main, dispatch.status
	if main == nil {
		writeError(w, 503, "plan saved; retry unchanged plan to obtain its receipt")
		return
	}
	message := "Task system retained your execution plan and synchronized its ready assignments. Do not delegate these nodes again."
	if progress == "pending" {
		message = "Plan saved. Check assignments for queued and pending nodes. The task system retries pending work independently. Do not recreate the task or delegate again."
	}
	plan := coordinationMap(main, "task_plan")
	if coordinationString(coordinationMap(plan, "request"), "overview") != "" && coordinationString(plan, "overview_event_id") == "" {
		message += " The room overview is pending and does not block dispatch."
	}
	if taskStatusIsTerminal(coordinationString(main, "status")) {
		progress = "stopped"
		message = "Task system retained your plan; the main task is terminal and no execution will be reopened."
	}
	httputil.WriteJSON(w, 200, struct {
		Task        taskResource         `json:"task"`
		Progress    string               `json:"progress"`
		NextAction  string               `json:"nextAction"`
		Assignments []taskPlanAssignment `json:"assignments"`
	}{publicTaskResource(id, team, main), progress, message, dispatch.assignments})
}

func validateTaskPlanCommit(w http.ResponseWriter, current, next []byte) bool {
	for _, field := range []string{"task_display_title", "task_title_history", "workbenches", "task_plan", "task_plan_id", "task_plan_amendments", "task_superseded_changes", "task_correction_id", "task_rework_id"} {
		a, had := rawJSONField(current, field)
		b, has := rawJSONField(next, field)
		if had != has || (had && !sameJSONValue(a, b)) {
			writeError(w, 403, "task plans and assignment identities are server-owned; use task plan")
			return false
		}
	}
	if _, had := rawJSONField(current, "task_plan"); had {
		for _, field := range []string{"tasks", "task_attempts", "room_id", "plan_type", "dispatch_mode", "status"} {
			a, had := rawJSONField(current, field)
			b, has := rawJSONField(next, field)
			if had != has || (had && !sameJSONValue(a, b)) {
				writeError(w, 403, "planned main-task projections are server-owned")
				return false
			}
		}
	}
	if _, had := rawJSONField(current, "task_plan_id"); had {
		for _, field := range []string{"task_id", "task_kind", "main_task_id", "parent_task_id", "team_id", "assigned_to", "notifyTxn", "room_id", "spec", "spec_path", "accepted_input_ids", "decision_class", "revision_of", "continuation_id", "continuation_run", "task_review", "blocked_review"} {
			a, had := rawJSONField(current, field)
			b, has := rawJSONField(next, field)
			if had != has || (had && !sameJSONValue(a, b)) {
				writeError(w, 403, "planned execution assignment is server-owned")
				return false
			}
		}
	}
	return true
}

func (h *TaskHandler) validatePlanAssignees(w http.ResponseWriter, r *http.Request, nodes []taskPlanNode, leader string) bool {
	caller := authpkg.CallerFromContext(r.Context())
	for i := range nodes {
		worker, err := h.coordination.worker(r.Context(), nodes[i].AssignedTo)
		if err == nil {
			if worker.Name == leader {
				writeError(w, 403, "execution must target an independent registered Worker")
				return false
			}
			if _, err := h.coordination.memberTeam(r.Context(), worker.Name, "worker", caller.Team); err != nil {
				writeError(w, 403, "execution assignee is outside your Team")
				return false
			}
			var target coordinationEvent
			if err := h.coordination.targetWorker(&target, worker); err != nil {
				writeError(w, 409, "execution assignee is not ready for task coordination")
				return false
			}
			nodes[i].AssignedTo = worker.Name
			continue
		}
		// Not a managed Worker: resolve a registered ExternalAgent. The
		// external worker identity (assistant/secretary or worker slot) is
		// assignable only by the owner Human or a Leader of one of the
		// owner's teams, within the delegated scope. No Team CR membership
		// is required; room membership is handled by the plan room flow.
		reader := externalAgentReader(h.coordination.deps)
		agent, aerr := externalAgentByRef(r.Context(), reader, h.coordination.deps.Namespace, nodes[i].AssignedTo)
		if aerr != nil || agent == nil || agent.Name == leader {
			writeError(w, 403, "execution must target an independent registered Worker")
			return false
		}
		if !externalAgentAssignableBy(r.Context(), reader, h.coordination.deps.Namespace, caller, caller.Team, agent) {
			writeError(w, 403, "execution assignee is outside your Team")
			return false
		}
		nodes[i].AssignedTo = agent.Name
		nodes[i].AssigneeType = string(taskforge.ActorExternal)
	}
	return true
}