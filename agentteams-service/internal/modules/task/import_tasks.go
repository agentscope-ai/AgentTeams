package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// TaskImportReport is the reconciliation result of one legacy task import.
type TaskImportReport struct {
	Tasks    int
	Inserted int
	// InsertedIDs lists task ids created by this run (used for import
	// provenance/rollback; not serialized to the HTTP response).
	InsertedIDs    []string
	Existing       int
	Dependencies   int
	Skipped        int
	StatusMismatch int
	// Conflicts counts V10 conflict rows written to import_conflicts.
	Conflicts int
}

// ImportProjectTasks imports legacy project meta tasks into work.tasks,
// work.task_dependencies and task_events (source=imported). It is
// insert-only: an existing task keeps its live state, and a status that no
// longer matches the legacy value is reported as a mismatch instead of being
// overwritten. The projects row is ensured under the caller's identity and
// the returned tasks reference the converged uid (F-A/F-D): the ownership
// tuple comes from legacyOwnerScope, the same single source as the workflow
// phase.
func (s *Store) ImportProjectTasks(ctx context.Context, projectUID string, legacy map[string]any, a Actor) (*TaskImportReport, error) {
	// stamp the project main instance onto the imported rows
	// when one exists (the /sync flow creates it in the workflow phase first;
	// a standalone import of a fresh project has none yet and stays NULL).
	instanceID := ""
	if err := s.DB.QueryRowContext(ctx, "SELECT instance_id FROM workflow_instances WHERE project_uid = ? AND scope = 'project' AND instance_key = 'default'", projectUID).Scan(&instanceID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task: import tasks instance lookup: %w", err)
	}
	return s.importProjectTasks(ctx, projectUID, legacy, a, "", true, instanceID)
}

// importProjectTasks is the internal form. batchID non-empty enables the V10
// conflict log (kept-live resolution, deduped by entity+field). ensure
// non-empty means this call owns the projects row (standalone entry points);
// the legacy batch flow passes false because the workflow phase already
// ensured and converged the row for the whole import.
// workflowInstanceID (, is stamped onto every imported task
// row (workflow_node_key = task id, the convention) in the same
// transaction; empty leaves the columns NULL (standalone task import).
func (s *Store) importProjectTasks(ctx context.Context, projectUID string, legacy map[string]any, a Actor, batchID string, ensure bool, workflowInstanceID string) (*TaskImportReport, error) {
	if strings.TrimSpace(projectUID) == "" {
		return nil, invalidRequest("task: import tasks: project_uid is required")
	}
	tasks := legacyTasks(legacy)
	rep := &TaskImportReport{}
	var attr legacyProjectAttribution
	if ensure {
		attr = s.legacyProjectAttribution(ctx, legacy)
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		projectKey := legacyProjectKey(legacy)
		if projectKey == "" {
			return invalidRequest("task: import tasks: project_id or title is required")
		}
		uid := projectUID
		if ensure {
			// A legacy image usually carries its team id; keep the project
			// row readable by the project API (owner_team_id is NULL for
			// global images, hence the COALESCE in projectColumns).
			ownerScope, ownerTeamID := legacyOwnerScope(legacy)
			var err error
			uid, err = s.ensureProjectRow(ctx, tx, projectUID, projectKey, fallback(metaString(legacy, "title"), projectKey), ownerScope, ownerTeamID, batchID, attr, now)
			if err != nil {
				return err
			}
		}

		seen := map[string]bool{}
		for _, lt := range tasks {
			id := metaString(lt, "task_id")
			if id == "" {
				rep.Skipped++
				continue
			}
			seen[id] = true
			rep.Tasks++
			status := MapLegacyStatus(metaString(lt, "status"))
			taskMeta := map[string]any{
				"legacy_status": metaString(lt, "status"),
				"legacy_source": "imported",
			}
			roomRaw := metaString(lt, "room_id")
			if roomRaw == "" {
				roomRaw = metaString(lt, "roomId")
			}
			if roomRaw != "" {
				taskMeta["legacy_room_id"] = roomRaw
			}
			meta, _ := json.Marshal(taskMeta)
			originRoomID := normalizeLegacyRoomID(roomRaw)
			// #1640 hierarchy: a converted legacy image (see
			// scripts/migrate-task-hierarchy.py) carries parent_task_id on the
			// subtasks; keep it so the DB copy matches the file-backed tree.
			parentTaskID := metaString(lt, "parent_task_id")
			if parentTaskID == "" {
				parentTaskID = metaString(lt, "parentTaskId")
			}
			res, err := tx.ExecContext(ctx, "INSERT IGNORE INTO tasks (id, project_uid, parent_task_id, title, status, priority, assignee_type, assignee_id, creator_type, origin_room_id, version, metadata_json, workflow_instance_id, workflow_node_key, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 3, 'worker', ?, 'imported', ?, 1, ?, ?, ?, ?, ?)",
				id, uid, nullStr(parentTaskID), fallback(metaString(lt, "title"), id), string(status), nullStr(metaString(lt, "assigned_to")), nullStr(originRoomID), meta, nullStr(workflowInstanceID), id, now, now)
			if err != nil {
				return fmt.Errorf("task: import task %q: %w", id, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("task: import task %q rows: %w", id, err)
			}
			if n == 1 {
				rep.Inserted++
				rep.InsertedIDs = append(rep.InsertedIDs, id)
				if _, err := tx.ExecContext(ctx, "INSERT INTO task_events (event_id, seq, task_id, project_uid, kind, from_status, to_status, actor_type, actor_id, action, payload_json, source, created_at) VALUES (?, 1, ?, ?, 'task.created', NULL, ?, 'system', ?, 'import', ?, 'imported', ?)",
					NewID(), id, uid, string(status), fallback(a.ID, "importer"), meta, now); err != nil {
					return fmt.Errorf("task: import event %q: %w", id, err)
				}
			} else {
				rep.Existing++
				var current string
				if err := tx.QueryRowContext(ctx, "SELECT status FROM tasks WHERE id = ?", id).Scan(&current); err != nil {
					return fmt.Errorf("task: import task %q status: %w", id, err)
				}
				if current != string(status) {
					rep.StatusMismatch++
					if batchID != "" {
						if _, err := tx.ExecContext(ctx, "INSERT INTO import_conflicts (id, batch_id, entity_type, entity_id, field, legacy_value, live_value, resolution, created_at) VALUES (?, ?, 'task', ?, 'status', ?, ?, 'kept_live', ?) ON DUPLICATE KEY UPDATE batch_id = VALUES(batch_id), legacy_value = VALUES(legacy_value), live_value = VALUES(live_value)",
							NewID(), batchID, id, string(status), current, now); err != nil {
							return fmt.Errorf("task: import conflict %q: %w", id, err)
						}
						rep.Conflicts++
					}
				}
			}
		}

		// Parent references are validated after the rows land so an import
		// batch cannot leave an unknown parent or a cycle behind (the whole
		// transaction rolls back on error).
		if err := validateImportedParents(ctx, tx, uid); err != nil {
			return err
		}

		for _, lt := range tasks {
			id := metaString(lt, "task_id")
			if id == "" || !seen[id] {
				continue
			}
			for _, dep := range metaStrings(lt, "depends_on") {
				if dep == "" || !seen[dep] {
					rep.Skipped++
					continue
				}
				if _, err := tx.ExecContext(ctx, "INSERT IGNORE INTO task_dependencies (task_id, depends_on_task_id, state, updated_at) VALUES (?, ?, 'pending', ?)",
					id, dep, now); err != nil {
					return fmt.Errorf("task: import dependency %q->%q: %w", dep, id, err)
				}
				rep.Dependencies++
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// validateImportedParents checks the parent graph of one project inside the
// import transaction: every parent must exist in the same project and the
// ancestor chain must not close a cycle.
func validateImportedParents(ctx context.Context, tx *sql.Tx, projectUID string) error {
	rows, err := tx.QueryContext(ctx, "SELECT id, COALESCE(parent_task_id, '') FROM tasks WHERE project_uid = ?", projectUID)
	if err != nil {
		return fmt.Errorf("task: import parent scan: %w", err)
	}
	defer rows.Close()
	parentOf := map[string]string{}
	for rows.Next() {
		var id, parent string
		if err := rows.Scan(&id, &parent); err != nil {
			return fmt.Errorf("task: import parent scan: %w", err)
		}
		parentOf[id] = parent
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("task: import parent scan: %w", err)
	}
	for id, parent := range parentOf {
		if parent == "" {
			continue
		}
		if _, ok := parentOf[parent]; !ok {
			return fmt.Errorf("%w: %s (import %s)", ErrParentNotFound, parent, id)
		}
	}
	for id := range parentOf {
		seen := map[string]bool{}
		for cur := parentOf[id]; cur != ""; cur = parentOf[cur] {
			if seen[cur] || len(seen) > maxParentDepth {
				return fmt.Errorf("%w: %s (import %s)", ErrParentCycle, cur, id)
			}
			seen[cur] = true
		}
	}
	return nil
}
