package server

import (
	"bytes"
	"context"
	"log"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// The probe loop lives in the Leader container. Recover missed heartbeats
// without creating a model turn, a delivery or a new execution attempt.
func (h *TaskHandler) recoverPersistLeader(ctx context.Context, key string, task map[string]any, body []byte, now time.Time) {
	if h.coordination == nil || !persistRunnable(task) {
		return
	}
	watch := coordinationMap(task, "persist")
	if coordinationString(watch, "generation") == "" || watch["mode"] == "off" || watch["state"] == "expired" {
		return
	}
	if next := coordinationString(watch, "nextProbe"); next != "" {
		due, err := time.Parse(time.RFC3339Nano, next)
		if err != nil || due.After(now) {
			return
		}
	} else {
		stamp := coordinationString(watch, "checkedAt")
		if stamp == "" {
			stamp = coordinationString(watch, "startedAt")
		}
		checked, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || now.Before(checked.Add(90*time.Second)) {
			return
		}
	}
	id, scope := coordinationString(task, "task_id"), coordinationString(task, "team_id")
	if !isSafeTaskID(id) || scope == "" {
		return
	}
	owner := coordinationString(task, "assigned_to")
	if owner == "" {
		return
	}
	worker, err := h.coordination.worker(ctx, owner)
	if err != nil || worker.Spec.DesiredState() != "Sleeping" {
		return
	}
	team, err := h.coordination.memberTeam(ctx, worker.Name, "team_leader", scope)
	if err != nil || !team.DeletionTimestamp.IsZero() || key != "teams/"+team.Spec.EffectiveTeamName(team.Name)+"/shared/tasks/"+id+"/meta.json" {
		return
	}
	if code, _ := h.taskExecutionAdmissionFailure(ctx, key, task); code != 0 || h.deferPersistWake(ctx, key, task, now) {
		return
	}
	// Recheck the watch after resolving membership. The normal probe still
	// validates the current generation and owns the decision to notify.
	current, err := h.oss.GetObject(ctx, key)
	if err != nil || !bytes.Equal(current, body) || !persistRunnable(task) {
		return
	}
	// Conflicting updates are retried by the next task recovery scan.
	if _, err := service.WakeForTask(ctx, h.coordination.deps.Client, worker, now); err != nil {
		log.Printf("recover persist probe for %s: %v", worker.Name, err)
	}
}
