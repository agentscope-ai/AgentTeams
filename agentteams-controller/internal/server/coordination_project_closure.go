package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// projectClosureEnabled gates the explicit-project closure notification
// (project_ready). It is a feature of a later layer, not part of the kernel
// contract, so it stays off unless explicitly enabled.
func projectClosureEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AGENTTEAMS_PROJECT_CLOSURE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// queueExplicitProjectClosure implements the H-7 B decision: a project that
// owns a project room is an explicit user project. Once every task row of
// that project is completed, notify its leader with project_ready so the
// leader can call projectflow complete_project with the final report.
//
// Optional projects (no project room) keep the existing behaviour: a
// main-only task only gets main_task_ready, never project_ready.
func (h *CoordinationHandler) queueExplicitProjectClosure(ctx context.Context, team, projectID, leader string) error {
	if !projectClosureEnabled() {
		return nil
	}
	if h == nil || h.deps.TaskForgeClient == nil || strings.TrimSpace(projectID) == "" || strings.TrimSpace(leader) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cl := taskforge.Claims{
		ActorType:  taskforge.ActorSystem,
		ActorID:    "controller-project-closure",
		TeamID:     team,
		ProjectUID: projectID,
		Audience:   h.deps.TaskForgeClaimsAudience,
		IssuedAt:   time.Now().Unix(),
	}
	roomsRaw, err := h.deps.TaskForgeClient.GetProjectRooms(ctx, cl, projectID)
	if err != nil {
		return err
	}
	var rooms struct {
		Rooms []struct {
			RoomID string `json:"room_id"`
			Kind   string `json:"kind"`
		} `json:"rooms"`
	}
	if json.Unmarshal(roomsRaw, &rooms) != nil {
		return nil
	}
	projectRoom := projectRoomID(rooms.Rooms)
	if projectRoom == "" {
		return nil
	}
	leaderWorker, err := h.worker(ctx, leader)
	if err != nil || leaderWorker.Status.MatrixUserID == "" {
		return fmt.Errorf("closure leader %q unavailable", leader)
	}
	tasksRaw, err := h.deps.TaskForgeClient.ListProjectTasks(ctx, cl, projectID)
	if err != nil {
		return err
	}
	var body struct {
		Tasks []struct {
			ID           string `json:"id"`
			TaskID       string `json:"task_id"`
			ParentTaskID string `json:"parent_task_id"`
			Status       string `json:"status"`
			Title        string `json:"title"`
			AssigneeID   string `json:"assignee_id"`
			Description  string `json:"description"`
		} `json:"tasks"`
	}
	if json.Unmarshal(tasksRaw, &body) != nil || len(body.Tasks) == 0 {
		return nil
	}
	nodes := make([]any, 0, len(body.Tasks))
	for _, t := range body.Tasks {
		if t.Status != "completed" {
			return nil
		}
		id := t.TaskID
		if id == "" {
			id = t.ID
		}
		nodes = append(nodes, map[string]any{
			"task_id":        id,
			"parent_task_id": t.ParentTaskID,
			"status":         t.Status,
			"title":          t.Title,
			"assigned_to":    t.AssigneeID,
			"spec":           t.Description,
		})
	}
	p := map[string]any{"project_id": projectID, "status": "active", "tasks": nodes}
	if !coordinationReady(p) {
		return nil
	}
	e := coordinationEvent{
		Kind:          "project_ready",
		ProjectID:     projectID,
		Team:          team,
		StorageTeam:   team,
		RecipientName: leader,
		ActorName:     leader,
		ProjectTasks:  nodes,
		ProjectRoomID: projectRoom,
		RequesterRoute: map[string]any{
			"channel":        "matrix",
			"target_user":    leaderWorker.Status.MatrixUserID,
			"target_session": projectRoom,
		},
	}
	if err := h.queueClosure(ctx, e, p); err != nil {
		log.Printf("H7B queue project=%s err=%v", projectID, err)
		return err
	}
	log.Printf("H7B project_ready queued project=%s room=%s tasks=%d", projectID, projectRoom, len(body.Tasks))
	return nil
}

func projectRoomID(rooms []struct {
	RoomID string `json:"room_id"`
	Kind   string `json:"kind"`
}) string {
	for _, r := range rooms {
		if r.Kind == "project" {
			return r.RoomID
		}
	}
	return ""
}
