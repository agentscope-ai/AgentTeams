package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// An explicit empty list disables discovery. Absent hints leave it to the client.
func taskWorkbenchHints(record map[string]any) *[]string {
	raw, ok := record["workbenches"]
	if !ok || raw == nil {
		return nil
	}
	var hints []string
	data, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(data, &hints) != nil {
		return nil
	}
	return &hints
}

// Main-task plans are authoritative for dependencies.
// Expand planned children too: they may not have execution records until ready.
func (h *TaskHandler) listMainTasks(ctx context.Context, prefixes []string, accessible map[string]bool, teamFilter string) ([]teamTask, error) {
	tasks := make([]teamTask, 0)
	for _, prefix := range prefixes {
		if accessible != nil && !accessible[prefix] {
			continue
		}
		team := candidateTeam(prefix)
		if teamFilter != "" && team != teamFilter {
			continue
		}
		taskPrefix := prefix
		children, err := h.oss.ListObjects(ctx, taskPrefix)
		if err != nil {
			return nil, err
		}
		records := map[string]map[string]any{}
		type readResult struct {
			record map[string]any
			err    error
		}
		results := make([]readResult, len(children))
		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for i, child := range children {
			key, ok := metaKeyFromListResult(taskPrefix, child)
			if parts := strings.Split(child, "/"); len(parts) == 2 && parts[1] == "meta.json" {
				key, ok = taskPrefix+child, true
			}
			if !ok {
				continue
			}
			sem <- struct{}{}
			wg.Add(1)
			go func(i int, key string) {
				defer wg.Done()
				defer func() { <-sem }()
				b, err := h.oss.GetObject(ctx, key)
				if errors.Is(err, os.ErrNotExist) {
					return
				}
				if err != nil {
					results[i].err = err
					return
				}
				results[i].err = json.Unmarshal(b, &results[i].record)
			}(i, key)
		}
		wg.Wait()
		for _, result := range results {
			if result.err != nil {
				return nil, fmt.Errorf("read task metadata: %w", result.err)
			}
			id := coordinationString(result.record, "task_id")
			if isSafeTaskID(id) {
				records[id] = result.record
			}
		}
		for id, main := range records {
			history := main["task_kind"] == historicalTaskKind
			if !history && coordinationString(main, "task_kind") != "main" {
				continue
			}
			if caller := authpkg.CallerFromContext(ctx); taskHumanCaller(caller) && !h.humanTaskAccess(ctx, caller, main, false) {
				continue
			}
			add := func(record map[string]any, parent string) {
				nodeBytes, _ := json.Marshal(record)
				var node taskIndexNode
				_ = json.Unmarshal(nodeBytes, &node)
				if label := taskDisplayTitle(record); label != "" {
					node.Title = label
				}
				if node.Title == "" {
					node.Title = coordinationString(record, "task_title")
				}
				if node.Title == "" {
					node.Title = node.TaskID
				}
				node.Spec = ""
				if parent != "" {
					node.ParentTaskID = parent
				}
				row := teamTask{Archived: main["task_archived"] == true && coordinationString(main, "room_id") == "", Deleted: record["deleted"] == true || coordinationString(record, "deleted_at") != "", taskIndexNode: node, TeamID: team, MainTaskID: id, TaskKind: coordinationString(record, "task_kind"), RoomID: coordinationString(main, "room_id"), SourceRoomID: coordinationString(main, "source_room_id"), CreatedAt: coordinationString(record, "created_at")}
				if parent != "" && (node.Status == "assigned" || node.Status == "in_progress" || node.Status == "submitted" || node.Status == "blocked") {
					var run taskExecution
					data, _ := json.Marshal(record["execution"])
					if json.Unmarshal(data, &run) == nil {
						row.Issue = stalledIssue(record, run)
					}
				}
				if parent == "" {
					row.Views = taskWorkbenchHints(main)
					row.ProgressGroups = progressGroups(main)
					if history {
						row.LegacyStatus = coordinationString(main, "legacy_status")
						row.LegacyProjectID = coordinationString(main, "legacy_project_id")
					}
				}
				if watch := persistView(main); parent == "" && watch != nil {
					row.Status = taskPublicStatus(main)
					row.Persist = map[string]any{"details": watch["details"]}
					for _, field := range []string{"mode", "state", "generation", "goal"} {
						row.Persist[field] = coordinationString(watch, field)
					}
					for _, field := range []string{"deadline", "maxTokens", "tokensUsed", "checkedAt"} {
						if watch[field] != nil {
							row.Persist[field] = watch[field]
						}
					}
				}
				if parent == "" && row.Status == "in_progress" && h.correctionAwaitingVerification(ctx, team, main, records) {
					row.Status = "blocked"
					row.Issue = &executionIssue{Kind: verificationRequired}
				}
				if row.CreatedAt == "" {
					row.CreatedAt = coordinationString(record, "assigned_at")
				}
				tasks = append(tasks, row)
			}
			parentIndex := len(tasks)
			add(main, "")
			// Historic node IDs were project-local. Never join a snapshot
			// to a live execution that happens to share the same ID.
			if history {
				continue
			}
			nodes, _ := main["tasks"].([]any)
			for _, item := range nodes {
				node, _ := item.(map[string]any)
				childID := coordinationString(node, "task_id")
				if !isSafeTaskID(childID) {
					return nil, fmt.Errorf("invalid subtask ID")
				}
				merged := map[string]any{}
				for k, v := range node {
					merged[k] = v
				}
				if execution := records[childID]; execution != nil {
					if coordinationString(execution, "main_task_id") != id {
						return nil, fmt.Errorf("subtask ownership mismatch")
					}
					for k, v := range execution {
						merged[k] = v
					}
				}
				// Revisions update plan edges without rewriting existing execution
				// records. Keep live execution state, but display the current DAG.
				if dependencies, present := node["depends_on"]; present {
					merged["depends_on"] = dependencies
				}
				add(merged, id)
				parent := &tasks[parentIndex]
				parent.Status = workbenchTaskStatus(ctx, parent.Status, tasks[len(tasks)-1].Status)
			}
		}
	}
	return tasks, nil
}

// Project a stalled Leader correction without changing the durable plan or
// the replay fence. A revision alone can be normal work awaiting a decision.
func (h *TaskHandler) correctionAwaitingVerification(ctx context.Context, team string, main map[string]any, records map[string]map[string]any) bool {
	nodes, _ := main["tasks"].([]any)
	stalled := false
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		status := coordinationString(node, "status")
		if current := coordinationString(records[coordinationString(node, "task_id")], "status"); current != "" {
			status = current
		}
		switch status {
		case "revision", "blocked":
			stalled = true
		case "completed", "cancelled":
		default:
			return false
		}
	}
	actor := coordinationString(coordinationMap(main, "task_plan"), "actor_name")
	if !stalled || actor == "" {
		return false
	}
	id := coordinationString(main, "task_id")
	key := canonicalNativeLedgerKey([]string{h.namespace, "worker", actor, "task", team, id})
	raw, err := h.oss.GetObject(ctx, key)
	var op canonicalNativeOperation
	if err != nil || json.Unmarshal(raw, &op) != nil || op.Team != team || op.TaskID != id || op.Action != "amend" || op.State != "unknown" || op.CorrectionID == "" {
		return false
	}
	// A lost response can leave an unknown receipt for an already applied change.
	return coordinationMap(main, "task_plan_amendments")[op.CorrectionID] == nil
}

// A blocked current step prevents delivery even when siblings can still run.
// Keep the stored phase and Agent-facing API live for recovery and dispatch.
func workbenchTaskStatus(ctx context.Context, phase, step string) string {
	if phase == "in_progress" && step == "blocked" {
		if caller := authpkg.CallerFromContext(ctx); caller != nil && (caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleHuman) {
			return "blocked"
		}
	}
	return phase
}
