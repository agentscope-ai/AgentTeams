package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const historicalTaskKind = "history"

// Import once at startup, outside the request path. All replicas can race
// safely. Storage or team discovery may still be starting at this point.
func (h *TaskHandler) importTaskHistory(ctx context.Context) {
	logger := log.FromContext(ctx).WithName("task-history")
	writer, ok := h.oss.(createIfAbsentWriter)
	if !ok {
		logger.Info("Skipping historical tasks without conditional storage")
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(attempt) * 5 * time.Second):
			}
		}
		if err := h.importTaskHistoryPass(ctx, writer); err == nil || ctx.Err() != nil {
			return
		} else {
			logger.Error(err, "Incomplete historical task import", "attempt", attempt+1)
		}
	}
}

func (h *TaskHandler) importTaskHistoryPass(ctx context.Context, writer createIfAbsentWriter) error {
	prefixes, names, err := h.taskMetaPrefixes(ctx)
	if err != nil {
		return err
	}
	logger := log.FromContext(ctx).WithName("task-history")
	var first error
	for _, prefix := range prefixes {
		if err := ctx.Err(); err != nil {
			return err
		}
		team := candidateTeam(prefix)
		source := strings.TrimSuffix(prefix, "tasks/") + "projects/"
		entries, err := h.oss.ListObjects(ctx, source)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) && first == nil {
				first = err
			}
			continue
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			id, suffix, found := strings.Cut(entry, "/")
			if !found || (suffix != "" && suffix != "meta.json") || !isSafeTaskID(id) {
				continue
			}
			data, err := h.oss.GetObject(ctx, source+id+"/meta.json")
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) && first == nil {
					first = err
				}
				continue
			}
			snapshot, err := historicalTask(data, id, team, names)
			if err != nil {
				logger.Error(err, "Skipping invalid historical record", "team", team, "id", id)
				continue
			}
			if snapshot == nil {
				continue
			}
			key := prefix + "legacy-" + id + "/meta.json"
			// Avoid even a conditional PUT on a normal restart. The strict
			// precondition is still required between the read and creation.
			existing, err := h.oss.GetObject(ctx, key)
			if errors.Is(err, os.ErrNotExist) {
				err = writer.PutObjectIfNoneMatchStrict(ctx, key, snapshot)
				if err == nil {
					continue
				}
				if errors.Is(err, oss.ErrPreconditionFailed) {
					existing, err = h.oss.GetObject(ctx, key)
				}
			}
			if err != nil {
				if first == nil {
					first = err
				}
				continue
			}
			if !bytes.Equal(snapshot, existing) {
				logger.Info("Preserving existing task with different content", "team", team, "id", id)
			}
		}
	}
	return first
}

// Snapshot only display fields. Retain the original object and all associated
// files in place. No task_plan, room binding, notification intent, approval,
// execution or persisted loop can be inherited from an old record.
func historicalTask(data []byte, id, team string, names map[string]string) ([]byte, error) {
	var old struct {
		ID        string          `json:"project_id"`
		Team      string          `json:"team_id"`
		Title     string          `json:"title"`
		Status    string          `json:"status"`
		Deleted   bool            `json:"deleted"`
		DeletedAt string          `json:"deleted_at"`
		CreatedAt string          `json:"created_at"`
		Tasks     []taskIndexNode `json:"tasks"`
	}
	if err := json.Unmarshal(data, &old); err != nil {
		return nil, err
	}
	if old.Deleted || old.DeletedAt != "" || strings.EqualFold(old.Status, "deleted") {
		return nil, nil
	}
	if old.ID != id || old.Status == "" || !isSafeTaskID(id) || !isSafeTaskID("legacy-"+id) {
		return nil, fmt.Errorf("invalid historical identity or status")
	}
	if old.Team != "" && old.Team != team && (team == "" || names[old.Team] != team) {
		return nil, fmt.Errorf("historical team mismatch")
	}
	status := "blocked"
	switch old.Status {
	case "completed", "cancelled":
		status = old.Status
	case "canceled":
		status = "cancelled"
	}
	for i := range old.Tasks {
		node := &old.Tasks[i]
		if !isSafeTaskID(node.TaskID) {
			return nil, fmt.Errorf("invalid historical node")
		}
		node.Spec = ""
		node.Cancellation = nil
	}
	return json.Marshal(map[string]any{
		"task_id": "legacy-" + id, "task_kind": historicalTaskKind, "team_id": team,
		"title": old.Title, "created_at": old.CreatedAt, "status": status,
		"task_archived": true, "tasks": old.Tasks, "legacy_project_id": id, "legacy_status": old.Status,
		"workbenches": []string{},
	})
}
