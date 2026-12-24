package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ProgressInput is the body of POST /api/v1/tasks/{id}/progress. The kernel
// task module historically had no progress sub-resource; this appends an
// append-only task event so TeamHarness report_progress is persisted (65 §8).
type ProgressInput struct {
	Status string `json:"status"`
	Notes  string `json:"notes"`
}

// AppendProgress records one progress note as a task event and returns the
// stored event identity.
func (s *Store) AppendProgress(ctx context.Context, taskID string, in ProgressInput, a Actor) (map[string]any, error) {
	taskID = strings.TrimSpace(taskID)
	in.Status = strings.TrimSpace(in.Status)
	in.Notes = strings.TrimSpace(in.Notes)
	if taskID == "" {
		return nil, fmt.Errorf("%w: task id is required", ErrProgressInvalid)
	}
	if len(in.Notes) > 4000 {
		return nil, fmt.Errorf("%w: notes must be <= 4000 characters", ErrProgressInvalid)
	}
	var out map[string]any
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var status State
		var projectUID, assigneeID, creatorType, creatorID string
		if err := tx.QueryRowContext(ctx, "SELECT status, project_uid, COALESCE(assignee_id,''), COALESCE(creator_type,''), COALESCE(creator_id,'') FROM tasks WHERE id = ? FOR UPDATE", taskID).
			Scan(&status, &projectUID, &assigneeID, &creatorType, &creatorID); err != nil {
			if err == sql.ErrNoRows {
				return fmt.Errorf("task: progress %q: %w", taskID, ErrNotFound)
			}
			return fmt.Errorf("task: progress %q: %w", taskID, err)
		}
		if externalActor(a) && !externalCanExecuteTask(&Task{AssigneeID: assigneeID, CreatorType: creatorType, CreatorID: creatorID}, a) {
			return ErrForbidden
		}
		if status != StateAssigned && status != StateInProgress {
			return fmt.Errorf("task: progress %q: %w (status %s)", taskID, ErrProgressInvalid, status)
		}
		now := s.now()
		var seq int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?", taskID).Scan(&seq); err != nil {
			return fmt.Errorf("task: progress seq: %w", err)
		}
		payload, _ := json.Marshal(map[string]any{"status": in.Status, "notes": in.Notes})
		eventID := NewID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_events (event_id, seq, task_id, project_uid, kind, from_status, to_status, actor_type, actor_id, on_behalf_of_type, on_behalf_of_id, action, payload_json, source, created_at) VALUES (?, ?, ?, ?, 'task.progress', ?, ?, ?, ?, ?, ?, 'progress', ?, 'live', ?)`,
			eventID, seq, taskID, projectUID, nullStr(string(status)), nullStr(string(status)),
			nullStr(a.Type), nullStr(a.ID), nullStr(a.OnBehalfOfType), nullStr(a.OnBehalfOfID), payload, now); err != nil {
			return fmt.Errorf("task: progress event: %w", err)
		}
		if err := auditRecord(ctx, tx, &Task{ID: taskID, ProjectUID: projectUID}, a, "task.progress.report", now); err != nil {
			return err
		}
		out = map[string]any{"event_id": eventID, "seq": seq, "task_id": taskID, "status": string(status), "recorded": true}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (h *Handler) progress(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	var in ProgressInput
	if err := decodeBody(r, &in); err != nil {
		writeTaskError(w, err)
		return
	}
	out, err := h.Store.AppendProgress(r.Context(), taskID, in, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ErrProgressInvalid marks malformed progress reports.
var ErrProgressInvalid = errors.New("task: invalid progress report")

var _ = time.Now
