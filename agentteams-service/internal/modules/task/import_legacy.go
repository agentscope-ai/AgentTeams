package task

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
)

// ValidationError is one legacy-import rule violation (13/.
type ValidationError struct {
	Code     string `json:"code"`
	EntityID string `json:"entity_id,omitempty"`
	Field    string `json:"field,omitempty"`
	Message  string `json:"message"`
}

// ValidationReport is the V1-V9 outcome for one legacy project.
type ValidationReport struct {
	Errors       []ValidationError `json:"errors"`
	Quarantined  []string          `json:"quarantined,omitempty"`
	StatusMapped int               `json:"status_mapped"`
}

var roomIDPattern = regexp.MustCompile(`^![^:]+:.+$`)

// normalizeLegacyRoomID strips the legacy "room:"/"matrix:" prefixes and
// returns the Matrix room id, or "" when the value is not a room id (13/28
// §4.4). Validation and import share this helper so the V6 gate and the
// project_rooms write agree on the normalized value.
func normalizeLegacyRoomID(raw string) string {
	s := strings.TrimSpace(raw)
	for _, prefix := range []string{"room:", "matrix:"} {
		if strings.HasPrefix(strings.ToLower(s), prefix) {
			s = strings.TrimSpace(s[len(prefix):])
			break
		}
	}
	if !roomIDPattern.MatchString(s) {
		return ""
	}
	return s
}

var extraLegacyStatus = map[string]State{
	"todo":    StatePlanned,
	"active":  StateInProgress,
	"done":    StateCompleted,
	"failed":  StateRevision,
	"review":  StateSubmitted,
	"waiting": StateBlocked,
}

func legacyStatusKnown(s string) (State, bool) {
	k := strings.ToLower(strings.TrimSpace(s))
	if st, ok := legacyStatusToState[k]; ok {
		return st, true
	}
	if st, ok := extraLegacyStatus[k]; ok {
		return st, true
	}
	return StatePlanned, false
}

// ValidateLegacyProject applies the import rules that do not need a live
// DB (V1/V2/V4/V5/V6/V8/V9). V3/V7/V12 are handled by the importer.
func ValidateLegacyProject(meta map[string]any, dirName string) *ValidationReport {
	rep := &ValidationReport{}
	if meta == nil {
		rep.Errors = append(rep.Errors, ValidationError{Code: "V1", Message: "meta.json is missing or empty"})
		return rep
	}
	projectID := metaString(meta, "project_id")
	if projectID == "" {
		projectID = metaString(meta, "id")
	}
	if dirName != "" && projectID != "" && projectID != dirName {
		rep.Errors = append(rep.Errors, ValidationError{Code: "V2", EntityID: projectID, Message: "project id does not match directory name"})
	}
	for _, field := range []string{"project_room_id", "source_room_id", "room_id"} {
		if room := metaString(meta, field); room != "" && normalizeLegacyRoomID(room) == "" {
			rep.Errors = append(rep.Errors, ValidationError{Code: "V6", EntityID: projectID, Field: field, Message: "invalid matrix room id"})
		}
	}
	for _, field := range []string{"created_at", "updated_at", "completed_at", "confirmed_at"} {
		if v := metaString(meta, field); v != "" {
			if _, err := time.Parse(time.RFC3339, v); err != nil {
				rep.Errors = append(rep.Errors, ValidationError{Code: "V8", EntityID: projectID, Field: field, Message: "time is not RFC3339"})
			}
		}
	}
	tasks := legacyTasks(meta)
	known := map[string]bool{}
	for _, t := range tasks {
		id := metaString(t, "task_id")
		if id != "" {
			known[id] = true
		}
	}
	for _, t := range tasks {
		id := metaString(t, "task_id")
		if raw := metaString(t, "status"); raw != "" {
			if _, ok := legacyStatusKnown(raw); ok {
				rep.StatusMapped++
			} else {
				rep.Errors = append(rep.Errors, ValidationError{Code: "V4", EntityID: id, Field: "status", Message: "unknown legacy status " + raw})
				rep.Quarantined = append(rep.Quarantined, id)
			}
		}
		if room := metaString(t, "room_id"); room != "" && normalizeLegacyRoomID(room) == "" {
			rep.Errors = append(rep.Errors, ValidationError{Code: "V6", EntityID: id, Field: "room_id", Message: "invalid matrix room id"})
		}
		for _, field := range []string{"created_at", "updated_at", "completed_at", "confirmed_at"} {
			if v := metaString(t, field); v != "" {
				if _, err := time.Parse(time.RFC3339, v); err != nil {
					rep.Errors = append(rep.Errors, ValidationError{Code: "V8", EntityID: id, Field: field, Message: "time is not RFC3339"})
				}
			}
		}
		for _, dep := range metaStrings(t, "depends_on") {
			if dep == id {
				rep.Errors = append(rep.Errors, ValidationError{Code: "V5", EntityID: id, Field: "depends_on", Message: "self dependency"})
			} else if !known[dep] {
				rep.Errors = append(rep.Errors, ValidationError{Code: "V5", EntityID: id, Field: "depends_on", Message: "dependency target not in payload: " + dep})
			}
		}
		for _, f := range metaStrings(t, "artifacts") {
			if strings.HasPrefix(f, "/") || strings.Contains(f, "..") {
				rep.Errors = append(rep.Errors, ValidationError{Code: "V9", EntityID: id, Field: "artifacts", Message: "unsafe artifact path"})
			}
		}
	}
	if cycle := detectDependencyCycle(tasks); cycle != "" {
		rep.Errors = append(rep.Errors, ValidationError{Code: "V5", EntityID: cycle, Field: "depends_on", Message: "dependency cycle"})
	}
	return rep
}

func detectDependencyCycle(tasks []map[string]any) string {
	graph := map[string][]string{}
	for _, t := range tasks {
		id := metaString(t, "task_id")
		if id == "" {
			continue
		}
		for _, dep := range metaStrings(t, "depends_on") {
			if dep != id {
				graph[id] = append(graph[id], dep)
			}
		}
	}
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := map[string]int{}
	var visit func(string) string
	visit = func(n string) string {
		color[n] = gray
		for _, dep := range graph[n] {
			if color[dep] == gray {
				return n
			}
			if color[dep] == white {
				if bad := visit(dep); bad != "" {
					return bad
				}
			}
		}
		color[n] = black
		return ""
	}
	for id := range graph {
		if color[id] == white {
			if bad := visit(id); bad != "" {
				return bad
			}
		}
	}
	return ""
}

// LegacyImportRequest is one legacy meta import (single project).
type LegacyImportRequest struct {
	Source     string
	Scope      string
	Path       string
	SHA256     string
	DirName    string
	ProjectUID string
	Meta       map[string]any
	DryRun     bool
}

// Reconciliation is the V12 pre/post count check.
type Reconciliation struct {
	BeforeTasks   int     `json:"before_tasks"`
	ExpectedTasks int     `json:"expected_tasks"`
	ActualTasks   int     `json:"actual_tasks"`
	ExpectedEdges int     `json:"expected_edges"`
	ActualEdges   int     `json:"actual_edges"`
	Threshold     float64 `json:"threshold"`
	OK            bool    `json:"ok"`
}

// LegacyImportReport is the result of one legacy import.
type LegacyImportReport struct {
	BatchID        string                `json:"batch_id"`
	Reused         bool                  `json:"reused"`
	DryRun         bool                  `json:"dry_run"`
	Validation     *ValidationReport     `json:"validation"`
	Workflow       *WorkflowImportReport `json:"workflow,omitempty"`
	Tasks          *TaskImportReport     `json:"tasks,omitempty"`
	Rooms          *RoomImportReport     `json:"rooms,omitempty"`
	Reconciliation *Reconciliation       `json:"reconciliation,omitempty"`
	Conflicts      int                   `json:"conflicts"`
}

// RoomImportReport is the 13/28 §7.6 project_rooms projection of one legacy
// project image. Conflicts are kept (import_conflicts) and the import
// continues; a room already bound to another project is never silently
// rebound.
type RoomImportReport struct {
	ProjectRoom string   `json:"project_room,omitempty"`
	TaskRooms   []string `json:"task_rooms,omitempty"`
	Bound       int      `json:"bound"`
	Conflicts   int      `json:"conflicts"`
	Skipped     int      `json:"skipped"`
}

// reconcileImport checks that the rows the import claims to have created are
// actually present (V12). A tolerance of importReconcileThreshold absorbs
// pre-existing live rows; a larger gap aborts the batch.
func (s *Store) reconcileImport(ctx context.Context, projectUID string, wf *WorkflowImportReport, beforeTasks int, tk *TaskImportReport) (*Reconciliation, error) {
	rec := &Reconciliation{BeforeTasks: beforeTasks, ExpectedTasks: beforeTasks + tk.Inserted, ExpectedEdges: wf.Edges, Threshold: importReconcileThreshold}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE project_uid = ?", projectUID).Scan(&rec.ActualTasks); err != nil {
		return nil, fmt.Errorf("task: reconcile tasks: %w", err)
	}
	if wf.InstanceID != "" {
		if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_edges WHERE instance_id = ? AND edge_type = 'depends_on'", wf.InstanceID).Scan(&rec.ActualEdges); err != nil {
			return nil, fmt.Errorf("task: reconcile edges: %w", err)
		}
	}
	diff := func(want, got int) float64 {
		if want == 0 {
			if got == 0 {
				return 0
			}
			return 1
		}
		ratio := float64(got-want) / float64(want)
		if ratio < 0 {
			ratio = -ratio
		}
		return ratio
	}
	rec.OK = diff(rec.ExpectedTasks, rec.ActualTasks) <= rec.Threshold && diff(rec.ExpectedEdges, rec.ActualEdges) <= rec.Threshold
	return rec, nil
}

const importReconcileThreshold = 0.10

// ImportBatch is one import_batches row.
type ImportBatch struct {
	ID           string          `json:"id"`
	Source       string          `json:"source"`
	Scope        string          `json:"scope"`
	Path         string          `json:"path,omitempty"`
	ContentSHA   string          `json:"content_sha256,omitempty"`
	Status       string          `json:"status"`
	Stats        json.RawMessage `json:"stats,omitempty"`
	Errors       json.RawMessage `json:"errors,omitempty"`
	StartedAt    time.Time       `json:"started_at"`
	FinishedAt   time.Time       `json:"finished_at,omitempty"`
	RolledBackAt time.Time       `json:"rolled_back_at,omitempty"`
}

func contentHash(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// previewLegacyRooms reports the 13/28 §7.6 room projection without touching
// the DB. The actual import uses importLegacyProjectRooms with the same
// normalization.
func previewLegacyRooms(meta map[string]any) *RoomImportReport {
	rep := &RoomImportReport{}
	if room := normalizeLegacyRoomID(metaString(meta, "project_room_id")); room != "" {
		rep.ProjectRoom = room
		rep.Bound++
	}
	seen := map[string]bool{}
	for _, t := range legacyTasks(meta) {
		room := normalizeLegacyRoomID(metaString(t, "room_id"))
		if room == "" || seen[room] || room == rep.ProjectRoom {
			continue
		}
		seen[room] = true
		rep.TaskRooms = append(rep.TaskRooms, room)
		rep.Bound++
	}
	return rep
}

// ImportLegacyProject validates and imports one legacy project meta.
func (s *Store) ImportLegacyProject(ctx context.Context, req LegacyImportRequest, a Actor) (*LegacyImportReport, error) {
	if req.Source == "" {
		req.Source = "legacy-meta"
	}
	if req.Scope == "" {
		req.Scope = "global"
	}
	if strings.TrimSpace(req.ProjectUID) == "" {
		return nil, invalidRequest("task: import legacy: project_uid is required (map the legacy project_id first)")
	}
	val := ValidateLegacyProject(req.Meta, req.DirName)
	rep := &LegacyImportReport{DryRun: req.DryRun, Validation: val}
	if req.DryRun {
		rep.Rooms = previewLegacyRooms(req.Meta)
		return rep, nil
	}
	if req.SHA256 == "" {
		req.SHA256 = contentHash(req.Meta)
	}
	// Idempotent rerun: same source/path/content already completed.
	var existingID string
	// NULL-safe path equality: pathless imports store NULL, and NULL = NULL
	// never matches, which broke idempotent reruns (duplicate batches).
	err := s.DB.QueryRowContext(ctx, "SELECT id FROM import_batches WHERE source = ? AND path <=> ? AND content_sha256 = ? AND status = 'completed' LIMIT 1", req.Source, nullStr(req.Path), req.SHA256).Scan(&existingID)
	if err == nil {
		rep.BatchID, rep.Reused = existingID, true
		return rep, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task: import legacy lookup: %w", err)
	}
	now := s.now()
	batchID := NewID()
	errJSON, _ := json.Marshal(val.Errors)
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO import_batches (id, source, scope, path, content_sha256, status, stats_json, errors_json, started_at) VALUES (?, ?, ?, ?, ?, 'running', NULL, ?, ?)",
		batchID, req.Source, req.Scope, nullStr(req.Path), nullStr(req.SHA256), string(errJSON), now); err != nil {
		return nil, fmt.Errorf("task: import legacy batch: %w", err)
	}
	var converged string
	finish := func(status string, stats map[string]any, projectUID string) error {
		raw, _ := json.Marshal(stats)
		now := s.now()
		return s.withTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "UPDATE import_batches SET status = ?, stats_json = ?, finished_at = ? WHERE id = ?", status, string(raw), now, batchID); err != nil {
				return err
			}
			if status != "completed" {
				return nil // failed batch: no allow row
			}
			return auditRecordResource(ctx, tx, a, "import.legacy", projectUID, "", nil, now)
		})
	}
	// The workflow phase owns the projects row (F-A single source): it
	// converges on the one (owner_scope, owner_team_key, project_key) row,
	// logs a V10 dual-write conflict with kept_live semantics when a
	// different import identity already owns the key (F-B, task/v1 designV10:
	// write conflict log, do not block), and writes the key->uid alias. The
	// tasks phase no longer upserts the projects row at all in this flow.
	wf, err := s.importProjectWorkflow(ctx, req.ProjectUID, req.Meta, a, batchID, "")
	if err != nil {
		_ = finish("failed", map[string]any{"error": err.Error()}, "")
		return nil, err
	}
	// Every later statement — task count, task insert, legacy_sources,
	// import_rows, reconciliation — runs under the converged uid (F-D).
	converged = wf.ProjectUID
	var beforeTasks int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE project_uid = ?", converged).Scan(&beforeTasks); err != nil {
		return nil, fmt.Errorf("task: import legacy pre-count: %w", err)
	}
	tk, err := s.importProjectTasks(ctx, converged, req.Meta, a, batchID, false, wf.InstanceID)
	if err != nil {
		_ = finish("failed", map[string]any{"error": err.Error()}, "")
		return nil, err
	}
	rooms, err := s.importLegacyProjectRooms(ctx, converged, req.Meta, batchID)
	if err != nil {
		_ = finish("failed", map[string]any{"error": err.Error()}, "")
		return nil, err
	}
	var conflicts int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM import_conflicts WHERE batch_id = ?", batchID).Scan(&conflicts); err != nil {
		return nil, fmt.Errorf("task: import legacy conflicts: %w", err)
	}
	rec, err := s.reconcileImport(ctx, converged, wf, beforeTasks, tk)
	if err != nil {
		_ = finish("failed", map[string]any{"error": err.Error()}, "")
		return nil, err
	}
	if !rec.OK {
		raw, _ := json.Marshal(rec)
		_, _ = s.DB.ExecContext(ctx, "UPDATE import_batches SET status = 'failed', errors_json = ?, finished_at = ? WHERE id = ?", string(raw), s.now(), batchID)
		return nil, fmt.Errorf("task: import legacy reconciliation failed for batch %s: tasks %d/%d edges %d/%d", batchID, rec.ActualTasks, rec.ExpectedTasks, rec.ActualEdges, rec.ExpectedEdges)
	}
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO legacy_sources (id, scope, path, sha256, imported_at) VALUES (?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE sha256 = VALUES(sha256), imported_at = VALUES(imported_at)", NewID(), req.Scope, req.Path, req.SHA256, now); err != nil {
		return nil, fmt.Errorf("task: import legacy source: %w", err)
	}
	for _, id := range tk.InsertedIDs {
		if _, err := s.DB.ExecContext(ctx, "INSERT IGNORE INTO import_rows (id, batch_id, entity_type, entity_id, content_hash, created_at) VALUES (?, ?, 'task', ?, NULL, ?)", NewID(), batchID, id, now); err != nil {
			return nil, fmt.Errorf("task: import legacy row: %w", err)
		}
	}
	if wf.InstanceID != "" {
		if _, err := s.DB.ExecContext(ctx, "INSERT IGNORE INTO import_rows (id, batch_id, entity_type, entity_id, content_hash, created_at) VALUES (?, ?, 'workflow_instance', ?, NULL, ?)", NewID(), batchID, wf.InstanceID, now); err != nil {
			return nil, fmt.Errorf("task: import legacy workflow row: %w", err)
		}
	}
	stats := map[string]any{
		"validation_errors": len(val.Errors), "quarantined": len(val.Quarantined),
		"tasks": tk.Tasks, "inserted": tk.Inserted, "existing": tk.Existing,
		"nodes": wf.Nodes, "edges": wf.Edges,
		"conflicts": conflicts, "reconciliation": rec,
	}
	if err := finish("completed", stats, converged); err != nil {
		return nil, err
	}
	rep.BatchID, rep.Workflow, rep.Tasks, rep.Rooms, rep.Reconciliation, rep.Conflicts = batchID, wf, tk, rooms, rec, conflicts
	return rep, nil
}

// GetImportBatch reads one batch.
func (s *Store) GetImportBatch(ctx context.Context, id string) (*ImportBatch, error) {
	var b ImportBatch
	var path, sha sql.NullString
	var stats, errs []byte
	var finished, rolled sql.NullTime
	err := s.DB.QueryRowContext(ctx, "SELECT id, source, scope, path, content_sha256, status, stats_json, errors_json, started_at, finished_at, rolled_back_at FROM import_batches WHERE id = ?", id).
		Scan(&b.ID, &b.Source, &b.Scope, &path, &sha, &b.Status, &stats, &errs, &b.StartedAt, &finished, &rolled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get import batch: %w", err)
	}
	b.Path, b.ContentSHA = path.String, sha.String
	b.Stats, b.Errors = stats, errs
	if finished.Valid {
		b.FinishedAt = finished.Time
	}
	if rolled.Valid {
		b.RolledBackAt = rolled.Time
	}
	return &b, nil
}

// ListImportBatches lists recent batches.
func (s *Store) ListImportBatches(ctx context.Context, limit int) ([]*ImportBatch, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT id FROM import_batches ORDER BY started_at DESC LIMIT ?", limit)
	if err != nil {
		return nil, fmt.Errorf("task: list import batches: %w", err)
	}
	defer rows.Close()
	var out []*ImportBatch
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		b, err := s.GetImportBatch(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// RollbackImportBatch removes the rows created by one completed batch.

// importLegacyProjectRooms projects the legacy room fields onto
// res.project_rooms (13/28 §7.6): project_room_id -> role=project primary,
// each task room_id -> role=task. source_room_id is provenance and is handled
// separately by importProjectWorkflow. A room already bound to another
// project is recorded as an import conflict and kept live (no silent rebind).
func (s *Store) importLegacyProjectRooms(ctx context.Context, projectUID string, meta map[string]any, batchID string) (*RoomImportReport, error) {
	preview := previewLegacyRooms(meta)
	rep := &RoomImportReport{ProjectRoom: preview.ProjectRoom, TaskRooms: preview.TaskRooms}
	if s.Res == nil {
		rep.Skipped = preview.Bound
		return rep, nil
	}
	now := s.now()
	conflict := func(roomID, live string) error {
		rep.Conflicts++
		_, err := s.DB.ExecContext(ctx,
			"INSERT INTO import_conflicts (id, batch_id, entity_type, entity_id, field, legacy_value, live_value, resolution, created_at) VALUES (?, ?, 'project_room', ?, 'room_id', ?, ?, 'kept_live', ?) ON DUPLICATE KEY UPDATE batch_id = VALUES(batch_id), legacy_value = VALUES(legacy_value), live_value = VALUES(live_value)",
			NewID(), batchID, roomID, roomID, live, now)
		return err
	}
	bind := func(roomID, role string, wantPrimary bool) error {
		roomID = normalizeLegacyRoomID(roomID)
		if roomID == "" {
			return nil
		}
		var existing string
		err := s.Res.QueryRowContext(ctx, "SELECT project_uid FROM project_rooms WHERE room_id = ?", roomID).Scan(&existing)
		switch {
		case err == nil:
			if existing == projectUID {
				return nil
			}
			return conflict(roomID, existing)
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("task: import legacy room %q: %w", roomID, err)
		}
		primary := wantPrimary
		if primary {
			var n int
			if err := s.Res.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_rooms WHERE project_uid = ? AND is_primary = 1 AND invalidated_at IS NULL", projectUID).Scan(&n); err != nil {
				return fmt.Errorf("task: import legacy primary check %q: %w", roomID, err)
			}
			primary = n == 0
		}
		kind := "project_room"
		if role == "task" {
			kind = "task_room"
		}
		_, err = s.Res.ExecContext(ctx,
			"INSERT INTO project_rooms (room_id, project_uid, role, is_primary, room_kind, bound_by, created_at) VALUES (?, ?, ?, ?, ?, 'legacy', ?)",
			roomID, projectUID, role, boolInt(primary), kind, now)
		if err != nil {
			if isDuplicateKey(err) {
				return conflict(roomID, "raced")
			}
			return fmt.Errorf("task: import legacy bind room %q: %w", roomID, err)
		}
		if _, err := s.DB.ExecContext(ctx,
			"INSERT IGNORE INTO import_rows (id, batch_id, entity_type, entity_id, content_hash, created_at) VALUES (?, ?, 'project_room', ?, NULL, ?)",
			NewID(), batchID, roomID, now); err != nil {
			return fmt.Errorf("task: import legacy room row %q: %w", roomID, err)
		}
		rep.Bound++
		return nil
	}
	if rep.ProjectRoom != "" {
		if err := bind(rep.ProjectRoom, "project", true); err != nil {
			return nil, err
		}
	}
	seen := map[string]bool{rep.ProjectRoom: true}
	for _, t := range legacyTasks(meta) {
		roomID := normalizeLegacyRoomID(metaString(t, "room_id"))
		if roomID == "" || seen[roomID] {
			continue
		}
		seen[roomID] = true
		if err := bind(roomID, "task", false); err != nil {
			return nil, err
		}
	}
	return rep, nil
}

// boolInt is the MySQL tinyint projection used by the room import.
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (s *Store) RollbackImportBatch(ctx context.Context, batchID string, a Actor) error {
	now := s.now()
	var roomIDs []string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var status string
		if err := tx.QueryRowContext(ctx, "SELECT status FROM import_batches WHERE id = ? FOR UPDATE", batchID).Scan(&status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if status != "completed" {
			return stateConflict("task: rollback requires a completed batch")
		}
		rows, err := tx.QueryContext(ctx, "SELECT entity_type, entity_id FROM import_rows WHERE batch_id = ?", batchID)
		if err != nil {
			return fmt.Errorf("task: rollback rows: %w", err)
		}
		type row struct{ kind, id string }
		var list []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.kind, &r.id); err != nil {
				rows.Close()
				return err
			}
			list = append(list, r)
		}
		rows.Close()
		for _, r := range list {
			switch r.kind {
			case "project_room":
				roomIDs = append(roomIDs, r.id)
			case "task":
				for _, q := range []string{
					"DELETE FROM task_events WHERE task_id = ?",
					"DELETE FROM task_dependencies WHERE task_id = ? OR depends_on_task_id = ?",
					"DELETE FROM task_checkpoints WHERE task_id = ?",
					"DELETE FROM task_artifacts WHERE task_id = ?",
					"DELETE FROM tasks WHERE id = ?",
				} {
					if strings.Contains(q, "OR depends_on_task_id") {
						if _, err := tx.ExecContext(ctx, q, r.id, r.id); err != nil {
							return fmt.Errorf("task: rollback %s: %w", r.id, err)
						}
					} else if _, err := tx.ExecContext(ctx, q, r.id); err != nil {
						return fmt.Errorf("task: rollback %s: %w", r.id, err)
					}
				}
			case "workflow_instance":
				// Dual-write pairs converge on one shared instance (F-D): if
				// another non-rolled-back batch also records this instance,
				// deleting it would destroy that batch's workflow, so keep it.
				var shared int
				if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM import_rows r JOIN import_batches b ON b.id = r.batch_id WHERE r.entity_type = 'workflow_instance' AND r.entity_id = ? AND b.id != ? AND b.status <> 'rolled_back'", r.id, batchID).Scan(&shared); err != nil {
					return fmt.Errorf("task: rollback instance check %s: %w", r.id, err)
				}
				if shared > 0 {
					continue
				}
				for _, q := range []string{
					"DELETE FROM workflow_events WHERE instance_id = ?",
					"DELETE FROM workflow_edges WHERE instance_id = ?",
					"DELETE FROM workflow_nodes WHERE instance_id = ?",
					"DELETE FROM workflow_approvals WHERE instance_id = ?",
					"DELETE FROM workflow_checkpoints WHERE instance_id = ?",
					"DELETE FROM workflow_instances WHERE instance_id = ?",
				} {
					if _, err := tx.ExecContext(ctx, q, r.id); err != nil {
						return fmt.Errorf("task: rollback instance %s: %w", r.id, err)
					}
				}
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM import_rows WHERE batch_id = ?", batchID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE import_batches SET status = 'rolled_back', rolled_back_at = ? WHERE id = ?", now, batchID); err != nil {
			return err
		}
		return recordProjectAudit(ctx, tx, batchID, a, "import.rollback", now)
	})
	if err != nil {
		return err
	}
	if len(roomIDs) > 0 && s.Res != nil {
		for _, roomID := range roomIDs {
			if _, err := s.Res.ExecContext(ctx, "DELETE FROM project_rooms WHERE room_id = ?", roomID); err != nil {
				return fmt.Errorf("task: rollback project room %q: %w", roomID, err)
			}
		}
	}
	return nil
}

// isDuplicateKey reports whether err is a MySQL/OceanBase duplicate-entry
// error (1062), the same detection pattern used by anchors and resources.
func isDuplicateKey(err error) bool {
	var mysqlErr *gomysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

// lookupProjectRow reads the projects row that owns one
// (owner_scope, owner_team_key, project_key) tuple.
func (s *Store) lookupProjectRow(ctx context.Context, tx *sql.Tx, ownerScope, ownerTeamID, projectKey string) (projectUID, scopeVal, teamVal string, found bool, err error) {
	err = tx.QueryRowContext(ctx,
		"SELECT project_uid, owner_scope, COALESCE(owner_team_id, '') FROM projects WHERE owner_scope = ? AND IFNULL(owner_team_id, '') = ? AND project_key = ?",
		ownerScope, ownerTeamID, projectKey).Scan(&projectUID, &scopeVal, &teamVal)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	return projectUID, scopeVal, teamVal, true, nil
}

// ensureProjectRow converges the projects row of one legacy image (F-A/F-B/F-D).
//
// It resolves the unique (owner_scope, owner_team_key, project_key) row:
//   - absent: create it under projectUID (the caller's import identity);
//   - present under projectUID: the same import identity is re-running —
//     refresh name/updated_at silently, no conflict;
//   - present under a different projectUID: a second legacy source claims
//     the same key — a V10 dual-write conflict. Record kept_live in
//     import_conflicts (only when batchID is set) and converge on the
//
// existing row's uid; the import proceeds (task/v1 designV10: write the
//
//	conflict log, do not block; F-B replaces the hard 1062 error).
//
// The returned uid is the one aliases, workflow instances, and tasks must
// reference (F-D). The helper never rewrites owner_scope/owner_team_id on
// an existing row, so the generated owner_team_key column and the unique
// key are never touched by an upsert — the two-phase ON-DUP-UPDATE path
// that made SeekDB return 1062 for corpus dual-write pairs is gone. A
// plain INSERT is used when the row is absent; a concurrent 1062 race is
// re-read and treated as the existing-row case.
func (s *Store) ensureProjectRow(ctx context.Context, tx *sql.Tx, projectUID, projectKey, title, ownerScope, ownerTeamID, batchID string, attr legacyProjectAttribution, now time.Time) (string, error) {
	uid, _, _, found, err := s.lookupProjectRow(ctx, tx, ownerScope, ownerTeamID, projectKey)
	if err != nil {
		return "", fmt.Errorf("task: ensure project %q lookup: %w", projectKey, err)
	}
	if !found {
		_, err := tx.ExecContext(ctx,
			"INSERT INTO projects (project_uid, project_key, owner_scope, owner_team_id, name, status, owner_type, owner_id, created_by_type, created_by_id, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'active', ?, ?, ?, ?, 1, ?, ?)",
			projectUID, projectKey, ownerScope, nullStr(ownerTeamID), title, nullStr(attr.OwnerType), nullStr(attr.OwnerID), nullStr(attr.CreatedByType), nullStr(attr.CreatedByID), now, now)
		if err == nil {
			uid = projectUID
		} else if !isDuplicateKey(err) {
			return "", fmt.Errorf("task: ensure project %q insert: %w", projectKey, err)
		} else {
			// A concurrent writer created the row between SELECT and INSERT.
			uid, _, _, found, err = s.lookupProjectRow(ctx, tx, ownerScope, ownerTeamID, projectKey)
			if err != nil {
				return "", fmt.Errorf("task: ensure project %q race lookup: %w", projectKey, err)
			}
			if !found {
				return "", fmt.Errorf("task: ensure project %q: duplicate key but row not found", projectKey)
			}
		}
	}
	if uid != projectUID {
		// V10 dual-write conflict: kept_live — the live row's uid wins.
		// field='project_uid' because the conflicting attribute is the row's
		// identity: legacy_value is the caller's fresh uid, live_value the
		// uid kept in projects. One row per key (uk dedup); the latest
		// second writer's batch_id wins.
		if batchID != "" {
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO import_conflicts (id, batch_id, entity_type, entity_id, field, legacy_value, live_value, resolution, created_at) VALUES (?, ?, 'project', ?, 'project_uid', ?, ?, 'kept_live', ?) ON DUPLICATE KEY UPDATE batch_id = VALUES(batch_id), legacy_value = VALUES(legacy_value), live_value = VALUES(live_value)",
				NewID(), batchID, projectKey, projectUID, uid, now); err != nil {
				return "", fmt.Errorf("task: ensure project conflict %q: %w", projectKey, err)
			}
		}
		// kept_live: never rewrite owner_scope/owner_team_id on the live row.
	}
	if _, err := tx.ExecContext(ctx, "UPDATE projects SET name = ?, updated_at = ? WHERE project_uid = ?", title, now, uid); err != nil {
		return "", fmt.Errorf("task: ensure project %q refresh: %w", projectKey, err)
	}
	// Attribution is fill-only: a live row's existing owner/creator wins.
	// The one repair allowed is an earlier import that could not resolve the
	// requester ("unknown") now resolving to a confirmed Human.
	if attr.OwnerType != "" {
		if _, err := tx.ExecContext(ctx,
			"UPDATE projects SET owner_type = ?, owner_id = ? WHERE project_uid = ? AND (owner_type IS NULL OR owner_type = '' OR (owner_type = 'unknown' AND ? = 'human'))",
			attr.OwnerType, attr.OwnerID, uid, attr.OwnerType); err != nil {
			return "", fmt.Errorf("task: ensure project %q owner attribution: %w", projectKey, err)
		}
	}
	if attr.CreatedByType != "" {
		if _, err := tx.ExecContext(ctx,
			"UPDATE projects SET created_by_type = ?, created_by_id = ? WHERE project_uid = ? AND (created_by_type IS NULL OR created_by_type = '')",
			attr.CreatedByType, attr.CreatedByID, uid); err != nil {
			return "", fmt.Errorf("task: ensure project %q created_by attribution: %w", projectKey, err)
		}
	}
	// The alias always points at the converged (live) uid — a second writer
	// never redirects the key to its own fresh uid (the dangling-alias bug
	// behind F-D). The alias is stored in the target project's owner scope:
	// work.project_aliases is keyed by (owner_scope, owner_team_key,
	// alias_key), so a global and a team copy of the same legacy key can
	// coexist and resolve only inside their own namespace.
	var aliasScope, aliasTeamKey string
	if err := tx.QueryRowContext(ctx,
		"SELECT owner_scope, owner_team_key FROM projects WHERE project_uid = ?", uid).
		Scan(&aliasScope, &aliasTeamKey); err != nil {
		return "", fmt.Errorf("task: ensure project alias %q: read scope: %w", projectKey, err)
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO project_aliases (owner_scope, owner_team_key, alias_key, project_uid, source, created_at) VALUES (?, ?, ?, ?, 'legacy', ?) ON DUPLICATE KEY UPDATE project_uid = VALUES(project_uid), created_at = VALUES(created_at)",
		aliasScope, aliasTeamKey, projectKey, uid, now); err != nil {
		return "", fmt.Errorf("task: ensure project alias %q: %w", projectKey, err)
	}
	return uid, nil
}
