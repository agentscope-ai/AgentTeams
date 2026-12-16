package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"path"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// readTaskPlan returns the main task document, its saved plan, the backend
// version token ReadTask returned for that document state, and the raw
// document bytes. The token is the CAS precondition for committing changes
// derived from the same read (task/v1 designsection 2.2 CAS alignment; the
// token is opaque to protocol handlers: file mode returns the stored
// object's content ETag, R1 returns the base-10 tasks.version row token).
// See .
func (h *ProjectHandler) readTaskPlan(ctx context.Context, key, planID string) (map[string]any, taskPlan, string, []byte, error) {
	body, version, err := h.taskState.ReadTask(ctx, key)
	var main map[string]any
	var plan taskPlan
	if err != nil || json.Unmarshal(body, &main) != nil {
		return nil, plan, "", nil, fmt.Errorf("main task snapshot unavailable")
	}
	encoded, _ := json.Marshal(main["task_plan"])
	if json.Unmarshal(encoded, &plan) != nil || !validArtifactDigest(plan.ID) || (planID != "" && plan.ID != planID) {
		return nil, plan, "", nil, fmt.Errorf("saved task plan unavailable or changed")
	}
	if main["task_kind"] != "main" || !isSafeTaskID(coordinationString(main, "task_id")) {
		return nil, plan, "", nil, fmt.Errorf("invalid planned main task")
	}
	return main, plan, version, body, nil
}

// mirrorSharedTaskMeta writes the planned execution document into the team
// shared tree immediately. The R1 backend stores the row only; without this
// mirror, TeamHarness workers receive task_assigned before shared/tasks/<id>/
// meta.json exists and their native execution admission cannot engage.
func (h *ProjectHandler) mirrorSharedTaskMeta(ctx context.Context, key string, data []byte) {
	if h.oss == nil {
		return
	}
	if err := h.oss.PutObject(ctx, key, data); err != nil {
		log.Printf("mirror shared task meta %s: %v", key, err)
	}
}

// mirrorAuthoritativeTaskMeta mirrors the authoritative execution record at
// key to the shared tree. The caller passes the snapshot it just tried to
// create, but a planned execution may already have been amended by the Leader
// (or be an existing record that won the create conflict), so a stored record
// always wins over that snapshot. On a read error, skip the mirror instead of
// falling back to the snapshot: the unreadable record may contain exactly the
// Leader's amendment, and mirroring the old snapshot would roll it back.
// Mirroring is a best-effort copy for workers; the task backend remains the
// write authority, and dispatch re-reads it before acting on the record.
func (h *ProjectHandler) mirrorAuthoritativeTaskMeta(ctx context.Context, key string, fallback []byte) {
	current, _, err := h.taskState.ReadTask(ctx, key)
	if err != nil {
		log.Printf("mirror shared task meta %s: read authoritative record: %v (skipping mirror)", key, err)
		return
	}
	mirror := fallback
	if len(current) > 0 {
		mirror = current
	}
	h.mirrorSharedTaskMeta(ctx, key, mirror)
}

func (h *ProjectHandler) reconcileTaskPlan(ctx context.Context, key string) error {
	_, supported := h.oss.(conditionalWriter)
	if !supported || h.coordination == nil {
		return fmt.Errorf("task plan coordination unavailable")
	}
	var main map[string]any
	var plan taskPlan
	for attempt := 0; attempt < 3; attempt++ {
		var err error
		var version string
		main, plan, version, _, err = h.readTaskPlan(ctx, key, "")
		if err != nil {
			return err
		}
		if taskStatusIsTerminal(coordinationString(main, "status")) {
			return nil
		}
		if status, message := h.taskExecutionAdmissionFailure(ctx, key, main); status != 0 {
			return fmt.Errorf("%s", message)
		}
		if strings.HasPrefix(coordinationString(main, "room_id"), "!") && plan.RoomID == main["room_id"] {
			break
		}
		room, err := h.coordination.ensureTaskPlanRoom(ctx, main, plan)
		if err != nil {
			return err
		}
		main["room_id"] = room
		plan.RoomID = room
		main["task_plan"] = plan
		next, _ := json.Marshal(main)
		if _, err := h.taskState.CommitTaskMeta(ctx, key, next, version); err != nil {
			if errors.Is(err, ErrTaskVersionConflict) {
				continue
			}
			return err
		}
		break
	}
	if !strings.HasPrefix(coordinationString(main, "room_id"), "!") {
		return ErrTaskVersionConflict
	}
	main, plan, _, _, err := h.readTaskPlan(ctx, key, plan.ID)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(coordinationString(main, "room_id"), "!") {
		return ErrTaskVersionConflict
	}
	// Publish the saved plan before creating any executable assignment. A lost
	// send response retries the same Matrix transaction; a confirmed send is kept
	// in the plan, including across Controller restarts.
	if plan.Request.Overview != "" && plan.OverviewEventID == "" {
		eventID, err := h.coordination.sendMatrixContent(ctx, authpkg.RoleTeamLeader, plan.ActorName, plan.RoomID, "task-plan-overview:"+plan.ID, taskBusinessText(plan.Request.Overview, plan.RunID), true)
		if err != nil {
			return err
		}
		for attempt := 0; attempt < 3; attempt++ {
			latest, saved, version, _, err := h.readTaskPlan(ctx, key, plan.ID)
			if err != nil {
				return err
			}
			if saved.OverviewEventID != "" {
				plan = saved
				break
			}
			saved.OverviewEventID = eventID
			latest["task_plan"] = saved
			next, _ := json.Marshal(latest)
			if _, err := h.taskState.CommitTaskMeta(ctx, key, next, version); err != nil {
				if errors.Is(err, ErrTaskVersionConflict) {
					continue
				}
				return err
			}
			plan = saved
			break
		}
		if plan.OverviewEventID == "" {
			return ErrTaskVersionConflict
		}
	}
	nodes, _ := main["tasks"].([]any)
	states := map[string]string{}
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		states[coordinationString(node, "task_id")] = coordinationString(node, "status")
	}
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		if state := coordinationString(node, "status"); state != "planned" && state != "assigned" {
			continue
		}
		// A planned node already has a public identity. Persist its record before
		// dependencies are ready so the Leader can inspect and amend future work.
		planned := maps.Clone(node)
		id := coordinationString(node, "task_id")
		planned["task_plan_id"], planned["main_task_id"] = plan.ID, main["task_id"]
		planned["team_id"], planned["project_id"], planned["room_id"] = main["team_id"], coordinationString(main, "project_id"), main["room_id"]
		planned["notifyTxn"] = "assign-" + plan.ID[:16] + "-" + id
		planned["spec_path"] = "shared/tasks/" + id + "/spec.md"
		data, _ := json.Marshal(planned)
		// Create the planned execution record through the task backend:
		// file mode performs the same strict create-if-absent object
		// write, the R1 backend creates the service row (an existing
		// record wins).
		childKey := path.Join(path.Dir(path.Dir(key)), id, "meta.json")
		if _, err := h.taskState.CreateTaskMeta(ctx, childKey, data); err != nil && !errors.Is(err, ErrTaskVersionConflict) {
			return err
		}
		// Mirror the authoritative record rather than the plan snapshot: the
		// Leader may already have amended the planned execution, and mirroring
		// the node snapshot would roll that amendment back on file backends.
		h.mirrorAuthoritativeTaskMeta(ctx, childKey, data)
		encoded, _ := json.Marshal(node["depends_on"])
		var dependencies []string
		if json.Unmarshal(encoded, &dependencies) != nil {
			return fmt.Errorf("invalid planned dependencies")
		}
		ready := true
		for _, dependency := range dependencies {
			if states[dependency] != "completed" {
				ready = false
				break
			}
		}
		if !ready {
			continue
		}
		if err := h.dispatchTaskPlanNode(ctx, key, plan, node); err != nil {
			return err
		}
	}
	return nil
}

func (h *ProjectHandler) dispatchTaskPlanNode(ctx context.Context, mainKey string, plan taskPlan, node map[string]any) error {
	main, _, _, _, err := h.readTaskPlan(ctx, mainKey, plan.ID)
	if err != nil {
		return err
	}
	if taskStatusIsTerminal(coordinationString(main, "status")) {
		return fmt.Errorf("main task is terminal")
	}
	if status, message := h.taskExecutionAdmissionFailure(ctx, mainKey, main); status != 0 {
		return fmt.Errorf("%s", message)
	}
	id, mainID := coordinationString(node, "task_id"), coordinationString(main, "task_id")
	if !isSafeTaskID(id) || coordinationString(node, "spec") == "" {
		return fmt.Errorf("invalid execution node")
	}
	key := path.Join(path.Dir(path.Dir(mainKey)), id, "meta.json")
	actorRole, actorName := authpkg.RoleTeamLeader, plan.ActorName
	handoffNote := ""
	revision := coordinationString(node, "revision_of")
	var lastCompletion time.Time
	// Validate actual accepted dependency identities before creating work. Begin
	// repeats this check and materializes their exact immutable file versions.
	dependencies, _ := node["depends_on"].([]any)
	if dependencies == nil {
		data, _ := json.Marshal(node["depends_on"])
		_ = json.Unmarshal(data, &dependencies)
	}
	for _, dependency := range dependencies {
		name, ok := dependency.(string)
		if !ok || !isSafeTaskID(name) {
			return fmt.Errorf("invalid prerequisite")
		}
		body, _, err := h.taskState.ReadTask(ctx, path.Join(path.Dir(path.Dir(mainKey)), name, "meta.json"))
		var child map[string]any
		if err != nil || json.Unmarshal(body, &child) != nil {
			return fmt.Errorf("accepted prerequisite unavailable")
		}
		if child["main_task_id"] != mainID || !taskResultCompleted(child) || !taskReviewMembership(main, child) {
			return fmt.Errorf("prerequisite is not an accepted candidate of this main task")
		}
		// An inherited input predates the rejection. The Leader dispatches the
		// first correction; subsequent corrections can hand off directly.
		if revision != "" && coordinationString(child, "revision_of") != revision {
			continue
		}
		if handoff := taskHandoffOf(child); handoff != nil {
			completed, err := time.Parse(time.RFC3339Nano, coordinationString(child, "submitted_at"))
			if err != nil {
				return fmt.Errorf("prerequisite completion time unavailable")
			}
			if lastCompletion.IsZero() || completed.After(lastCompletion) {
				actorRole, actorName, lastCompletion = handoff.ActorRole, handoff.ActorName, completed
				handoffNote = handoff.Note
			}
		}
	}
	spec := []byte(coordinationString(node, "spec"))
	created, _, err := h.taskState.StoreCandidateBlob(ctx, path.Dir(key)+"/spec.md", spec)
	if err != nil {
		return err
	}
	if !created {
		saved, readErr := h.taskState.ReadBlob(ctx, path.Dir(key)+"/spec.md")
		if readErr != nil || string(saved) != string(spec) {
			return fmt.Errorf("execution specification collision")
		}
	}
	delivery := "assign-" + plan.ID[:16] + "-" + id
	child := map[string]any{"task_id": id, "task_kind": "execution", "task_plan_id": plan.ID, "main_task_id": mainID, "parent_task_id": mainID,
		"project_id": coordinationString(main, "project_id"), "team_id": coordinationString(main, "team_id"), "assigned_to": node["assigned_to"], "title": node["title"],
		"spec": node["spec"], "spec_path": "shared/tasks/" + id + "/spec.md", "room_id": main["room_id"], "status": "prepared", "notifyTxn": delivery, "decision_class": "r3",
		"task_notifications": map[string]taskNotificationIntent{"assigned": {Event: coordinationEvent{Kind: "task_assigned", TaskID: id, MainTaskID: mainID, ProjectID: coordinationString(main, "project_id"), DeliveryID: delivery, Handoff: handoffNote}, ActorRole: actorRole, ActorName: actorName, Team: coordinationString(main, "team_id"), Status: "pending"}}}
	if class := coordinationString(node, "decision_class"); class != "" {
		child["decision_class"] = class
	}
	if previous := coordinationString(node, "revision_of"); previous != "" {
		child["revision_of"] = previous
	}
	appendTaskOperationHistory(child, "planned", "prepared", "prepare_task", "task-system")
	prepared := child
	encoded, _ := json.Marshal(child)
	if len(encoded) > taskMetaCommitMaxBytes {
		return fmt.Errorf("execution record limit exceeded")
	}
	if _, err := h.taskState.CreateTaskMeta(ctx, key, encoded); err != nil && !errors.Is(err, ErrTaskVersionConflict) {
		return err
	}
	// A planned record may already exist (and be amended by the Leader):
	// mirror the authoritative record, never the fresh prepare snapshot.
	h.mirrorAuthoritativeTaskMeta(ctx, key, encoded)
	for attempt := 0; attempt < 3; attempt++ {
		body, version, err := h.taskState.ReadTask(ctx, key)
		child = nil
		if err != nil || json.Unmarshal(body, &child) != nil {
			return fmt.Errorf("prepared execution unavailable")
		}
		if child["task_plan_id"] != plan.ID || child["main_task_id"] != mainID || child["assigned_to"] != node["assigned_to"] || child["notifyTxn"] != delivery || (child["spec"] != node["spec"] && child["original_spec"] != node["spec"]) {
			return fmt.Errorf("execution identity collision")
		}
		state := coordinationString(child, "status")
		if state == "planned" {
			child["status"], child["task_notifications"] = "prepared", prepared["task_notifications"]
			appendTaskOperationHistory(child, "planned", "prepared", "prepare_task", "task-system")
			next, _ := json.Marshal(child)
			// Commit through the task backend so file mode performs the same
			// strict If-Match object write and R1 mode commits through the
			// service's meta CAS (the row is the write authority there; a
			// raw object write would never reach the row). .
			if _, err := h.taskState.CommitTaskMeta(ctx, key, next, version); err != nil {
				if errors.Is(err, ErrTaskVersionConflict) {
					continue
				}
				return err
			}
			h.mirrorSharedTaskMeta(ctx, key, next)
			continue
		}
		if state == "in_progress" || state == "submitted" || state == "completed" || state == "revision" || state == "blocked" {
			return nil
		}
		if state != "prepared" && state != "assigned" {
			return fmt.Errorf("execution cannot be assigned")
		}
		if notice := h.flushTaskNotification(ctx, key, "assigned"); notice.Status != "queued" {
			return fmt.Errorf("execution notification pending")
		}
		if err := h.assignTaskPlanNode(ctx, mainKey, plan.ID, id); err != nil {
			return err
		}
		// flushTaskNotification may have updated the child CAS token.
		body, version, _ = h.taskState.ReadTask(ctx, key)
		child = nil
		if err != nil || json.Unmarshal(body, &child) != nil {
			return fmt.Errorf("queued execution unavailable")
		}
		if child["task_plan_id"] != plan.ID || child["notifyTxn"] != delivery {
			return fmt.Errorf("queued execution identity changed")
		}
		if state := coordinationString(child, "status"); state != "prepared" {
			if state == "assigned" || state == "in_progress" || state == "submitted" || state == "completed" || state == "revision" || state == "blocked" {
				return nil
			}
			return fmt.Errorf("queued execution can no longer be activated")
		}
		child["status"] = "assigned"
		appendTaskOperationHistory(child, "prepared", "assigned", "assign_task", "task-system")
		next, _ := json.Marshal(child)
		if _, err := h.taskState.CommitTaskMeta(ctx, key, next, version); err != nil {
			if errors.Is(err, ErrTaskVersionConflict) {
				continue
			}
			return err
		}
		h.mirrorSharedTaskMeta(ctx, key, next)
		h.coordination.wakeRunner()
		return nil
	}
	return ErrTaskVersionConflict
}

func (h *ProjectHandler) assignTaskPlanNode(ctx context.Context, key, planID, id string) error {
	for attempt := 0; attempt < 3; attempt++ {
		main, _, version, _, err := h.readTaskPlan(ctx, key, planID)
		if err != nil {
			return err
		}
		if taskStatusIsTerminal(coordinationString(main, "status")) {
			return fmt.Errorf("main task is terminal")
		}
		if status, message := h.taskExecutionAdmissionFailure(ctx, key, main); status != 0 {
			return fmt.Errorf("%s", message)
		}
		nodes, _ := main["tasks"].([]any)
		found := false
		for _, item := range nodes {
			node, _ := item.(map[string]any)
			if node["task_id"] != id {
				continue
			}
			found = true
			if node["status"] == "assigned" {
				return nil
			}
			if node["status"] != "planned" {
				return fmt.Errorf("execution node is no longer awaiting assignment")
			}
			node["status"] = "assigned"
		}
		if !found {
			return fmt.Errorf("execution node missing from plan")
		}
		if main["status"] == "planned" {
			main["status"] = "assigned"
			appendTaskOperationHistory(main, "planned", "assigned", "assign_task", "task-system")
		}
		next, _ := json.Marshal(main)
		if _, err := h.taskState.CommitTaskMeta(ctx, key, next, version); err != nil {
			if errors.Is(err, ErrTaskVersionConflict) {
				continue
			}
			return err
		}
		return nil
	}
	return ErrTaskVersionConflict
}

func taskBusinessText(text, runID string) map[string]any {
	content := map[string]any{"msgtype": "m.text", "body": text}
	if runID != "" {
		content["org.agentteams.run"] = map[string]any{"version": "1", "run_id": runID, "blocks": []any{map[string]any{"type": "text", "text": text}}}
	}
	return content
}
