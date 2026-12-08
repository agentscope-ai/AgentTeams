package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Checklist limits (P2 checklist A+).
const (
	// ChecklistMaxItems caps the number of entries per task checklist.
	ChecklistMaxItems = 50
	// ChecklistMaxItemLen caps the text of one entry (characters, not bytes).
	ChecklistMaxItemLen = 500
)

// ChecklistItem is one entry of a task checklist.
type ChecklistItem struct {
	Text string `json:"text"`
	Done bool   `json:"done"`
}

// Checklist is the stored form of a task checklist: the entry list plus the
// denormalized counters the accept gate reads.
type Checklist struct {
	Items []ChecklistItem `json:"items"`
	Done  int             `json:"done"`
	Total int             `json:"total"`
}

// ErrChecklistIncomplete marks an accept refused while the task's checklist
// still has unfinished entries (done < total).
var ErrChecklistIncomplete = errors.New("task: checklist incomplete")

// ErrChecklistTooManyItems marks a write over the item cap.
var ErrChecklistTooManyItems = errors.New("task: too many checklist items")

// ErrChecklistItemTooLong marks an entry over the per-item text cap.
var ErrChecklistItemTooLong = errors.New("task: checklist item too long")

// ErrChecklistItemEmpty marks an entry with no text.
var ErrChecklistItemEmpty = errors.New("task: checklist item empty")

// normalizeChecklist validates the replacement list and returns its canonical
// JSON payload plus the done counter.
func normalizeChecklist(items []ChecklistItem) (json.RawMessage, int, error) {
	if len(items) > ChecklistMaxItems {
		return nil, 0, fmt.Errorf("%w: %d items exceed the limit of %d", ErrChecklistTooManyItems, len(items), ChecklistMaxItems)
	}
	done := 0
	for i := range items {
		items[i].Text = strings.TrimSpace(items[i].Text)
		if items[i].Text == "" {
			return nil, 0, fmt.Errorf("%w: item %d has empty text", ErrChecklistItemEmpty, i+1)
		}
		if utf8.RuneCountInString(items[i].Text) > ChecklistMaxItemLen {
			return nil, 0, fmt.Errorf("%w: item %d text exceeds %d characters", ErrChecklistItemTooLong, i+1, ChecklistMaxItemLen)
		}
		if items[i].Done {
			done++
		}
	}
	payload, err := json.Marshal(items)
	if err != nil {
		return nil, 0, fmt.Errorf("task: marshal checklist: %w", err)
	}
	return payload, done, nil
}

// GetChecklist reads a task's checklist with its denormalized counters.
// A task without a checklist returns an empty Checklist (Total == 0).
func (s *Store) GetChecklist(ctx context.Context, taskID string) (*Checklist, int64, error) {
	taskID = strings.TrimSpace(taskID)
	var checklistJSON []byte
	var version int64
	var cl Checklist
	err := s.DB.QueryRowContext(ctx, "SELECT checklist_json, checklist_done, checklist_total, version FROM tasks WHERE id = ?", taskID).
		Scan(&checklistJSON, &cl.Done, &cl.Total, &version)
	if err == sql.ErrNoRows {
		return nil, 0, fmt.Errorf("task: checklist %q: %w", taskID, ErrNotFound)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("task: checklist %q: %w", taskID, err)
	}
	if len(checklistJSON) > 0 && string(checklistJSON) != "null" {
		if err := json.Unmarshal(checklistJSON, &cl.Items); err != nil {
			return nil, 0, fmt.Errorf("task: checklist %q decode: %w", taskID, err)
		}
	}
	if cl.Items == nil {
		cl.Items = []ChecklistItem{}
	}
	return &cl, version, nil
}

// SetChecklist replaces the task's checklist. The CAS gate (expectedVersion,
// 0 = unchecked) and the version bump happen under the row lock, so a
// concurrent transition or checklist write is never lost silently. The
// replacement, the event row, the audit record and the outbox entry commit in
// one transaction.
func (s *Store) SetChecklist(ctx context.Context, taskID string, items []ChecklistItem, a Actor, expectedVersion int64) (*Task, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, invalidRequest("task: checklist: task id is required")
	}
	payload, done, err := normalizeChecklist(items)
	if err != nil {
		return nil, err
	}
	total := len(items)
	var result *Task
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", taskID)
		t, err := scanTask(row)
		if err != nil {
			if err == sql.ErrNoRows {
				return fmt.Errorf("task: checklist %q: %w", taskID, ErrNotFound)
			}
			return fmt.Errorf("task: checklist %q: %w", taskID, err)
		}
		if expectedVersion != 0 && t.Version != expectedVersion {
			return fmt.Errorf("task: checklist %q: %w", taskID, ErrVersionConflict)
		}
		now := s.now()
		var upd string
		var args []any
		if total == 0 {
			upd = "UPDATE tasks SET checklist_json = NULL, checklist_done = 0, checklist_total = 0, version = version + 1, updated_at = ? WHERE id = ?"
			args = []any{now, taskID}
		} else {
			upd = "UPDATE tasks SET checklist_json = ?, checklist_done = ?, checklist_total = ?, version = version + 1, updated_at = ? WHERE id = ?"
			args = []any{payload, done, total, now, taskID}
		}
		if _, err := tx.ExecContext(ctx, upd, args...); err != nil {
			return fmt.Errorf("task: checklist update %q: %w", taskID, err)
		}
		ev := map[string]any{"done": done, "total": total}
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.checklist", Action("checklist"), a, "", now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task.checklist.update", now); err != nil {
			return err
		}
		if err := insertTaskOutbox(ctx, tx, t, "task.checklist.update", ev, now); err != nil {
			return err
		}
		if total == 0 {
			t.ChecklistJSON = nil
			t.ChecklistDone, t.ChecklistTotal = 0, 0
		} else {
			t.ChecklistJSON = payload
			t.ChecklistDone, t.ChecklistTotal = done, total
		}
		t.Version++
		t.UpdatedAt = now
		result = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// checklistWriteBody is the body of POST /api/v1/tasks/{id}/checklist: the
// full replacement list of entries.
type checklistWriteBody struct {
	Items []ChecklistItem `json:"items"`
}

// putChecklist serves POST /tasks/{id}/checklist. The CAS gate is the
// If-Match header carrying the task version the caller read (mismatch ->
// 409 conflict_version); omitting it writes unconditionally.
func (h *Handler) putChecklist(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	version, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	var body checklistWriteBody
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.SetChecklist(r.Context(), taskID, body.Items, actorOf(r), version)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toView(t))
}

func (h *Handler) getChecklist(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, false); err != nil {
		writeTaskError(w, err)
		return
	}
	cl, version, err := h.Store.GetChecklist(r.Context(), taskID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_id": taskID,
		"items":   cl.Items,
		"done":    cl.Done,
		"total":   cl.Total,
		"version": version,
	})
}
