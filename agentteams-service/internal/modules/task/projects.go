package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/audit"
)

// Project is the business root of a task tree (work.projects).
type Project struct {
	UID           string
	Key           string
	OwnerScope    string
	OwnerTeamID   string
	Name          string
	Status        string
	CreatedByType string
	CreatedByID   string
	PauseSources  []string
	Version       int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
	// residual metadata document (projects.metadata_json),
	// merged by CommitProjectMeta and carried in MetaDocument.
	Metadata map[string]any
	// L1: the Matrix room the project originated from
	// (projects.origin_room_id). Populated by GetProjectByRef only —
	// the rooms endpoint reads it; no other project read needs it yet.
	OriginRoomID string
}

// unmarshalMetadata loads a metadata_json column value into a map, skipping
// NULL/empty/'{}' payloads .
func unmarshalMetadata(raw []byte, dst *map[string]any) {
	if len(raw) == 0 || string(raw) == "{}" || string(raw) == "null" {
		return
	}
	_ = json.Unmarshal(raw, dst)
}

// ErrProjectNotFound marks a missing project row.
var ErrProjectNotFound = errors.New("task: project not found")

// ErrTerminalTask marks a mutation on a terminal task.
var ErrTerminalTask = errors.New("task: task is terminal")

// ErrProjectTerminal marks a lifecycle action refused because the project
// already settled (completed or cancelled): the lifecycle has no outgoing
// edge from a terminal state (R249 #14㉜ contract-consistency fix).
var ErrProjectTerminal = errors.New("task: project is terminal")

// ErrProjectTasksNotTerminal marks a project complete refused while at
// least one task of the project has not settled yet; this enforces the
// CLI contract "all tasks must be terminal" server-side.
var ErrProjectTasksNotTerminal = errors.New("task: project complete requires every task to be terminal")

// projectSettled reports whether the project status is a terminal
// lifecycle state.
func projectSettled(status string) bool {
	return status == "completed" || status == "cancelled"
}

// metadata_json is the residual document carrier of the project
// meta commit; COALESCE to '{}' keeps the scan non-NULL.
const projectColumns = "project_uid, project_key, owner_scope, COALESCE(owner_team_id, ''), name, status, created_by_type, created_by_id, pause_sources_json, version, created_at, updated_at, COALESCE(metadata_json, '{}')"

// CreateProject inserts an active project.
// projectUIDMaxLength mirrors the projects.project_uid column. Creating a
// longer id must be rejected as invalid input instead of surfacing a
// database length error as a 500.
const projectUIDMaxLength = 26

func validProjectUID(uid string) bool {
	return uid != "" && len(uid) <= projectUIDMaxLength
}

func (s *Store) CreateProject(ctx context.Context, p *Project, a Actor) (*Project, error) {
	if p == nil || strings.TrimSpace(p.UID) == "" || strings.TrimSpace(p.Key) == "" || strings.TrimSpace(p.Name) == "" {
		return nil, invalidRequest("task: project create: uid, key and name are required")
	}
	if !validProjectUID(p.UID) {
		return nil, invalidRequest("task: project create: project_uid must be 1-26 characters")
	}
	if p.OwnerScope == "" {
		p.OwnerScope = "team"
	}
	p.Status, p.Version = "active", 1
	now := s.now()
	p.CreatedAt, p.UpdatedAt = now, now
	p.CreatedByType, p.CreatedByID = a.Type, a.ID
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		// rooms (16-数据模型 §2.4/§4.1): origin_room_id is provenance
		// only (the room the project was initiated from). Written ONLY on
		// the create path (app-level immutability) and never into
		// project_rooms bindings - source rooms are not project rooms.
		_, err := tx.ExecContext(ctx, `INSERT INTO projects (project_uid, project_key, owner_scope, owner_team_id, name, status, created_by_type, created_by_id, pause_sources_json, version, created_at, updated_at, origin_room_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			p.UID, p.Key, p.OwnerScope, nullStr(p.OwnerTeamID), p.Name, p.Status, nullStr(p.CreatedByType), nullStr(p.CreatedByID), nil, now, now, nullStr(p.OriginRoomID))
		if err != nil {
			return fmt.Errorf("task: create project %q: %w", p.UID, err)
		}
		if err := recordProjectAudit(ctx, tx, p.UID, a, "project.create", now); err != nil {
			return err
		}
		return s.recordProjectHistoryInline(ctx, tx, p, a, "project.created", now)
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// GetProject reads one project.
func (s *Store) GetProject(ctx context.Context, uid string) (*Project, error) {
	var p Project
	var raw, metaRaw []byte
	var cbType, cbID sql.NullString
	err := s.DB.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE project_uid = ?", uid).
		Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.Name, &p.Status, &cbType, &cbID, &raw, &p.Version, &p.CreatedAt, &p.UpdatedAt, &metaRaw)
	p.CreatedByType, p.CreatedByID = cbType.String, cbID.String
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get project: %w", err)
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p.PauseSources)
	}
	unmarshalMetadata(metaRaw, &p.Metadata)
	return &p, nil
}

// projectColumnsRoom extends projectColumns with origin_room_id — the
// L1 rooms endpoint reads the project's origin room, no other project read
// needs the column yet (keeping projectColumns unchanged keeps every
// existing scan site intact).
const projectColumnsRoom = projectColumns + ", COALESCE(origin_room_id, '')"

// scanProjectRowWithRoom scans one projects row selected through
// projectColumnsRoom into p (the shared tail of GetProjectByRef).
func scanProjectRowWithRoom(p *Project, raw, metaRaw []byte, cbType, cbID sql.NullString) {
	p.CreatedByType, p.CreatedByID = cbType.String, cbID.String
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p.PauseSources)
	}
	unmarshalMetadata(metaRaw, &p.Metadata)
}

// GetProjectByRef resolves a project reference that may be either the
// project UID or the project key (L1: the rooms endpoint — and the
// detail endpoint — accept both addressing forms). The UID lookup wins;
// only on a miss is the key addressed, so a UID-addressed request behaves
// exactly like GetProject. An unknown ref returns ErrProjectNotFound.
func (s *Store) GetProjectByRef(ctx context.Context, ref string) (*Project, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, ErrProjectNotFound
	}
	var p Project
	var raw, metaRaw []byte
	var cbType, cbID sql.NullString
	scan := func(row interface{ Scan(...any) error }) error {
		return row.Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.Name, &p.Status, &cbType, &cbID, &raw, &p.Version, &p.CreatedAt, &p.UpdatedAt, &metaRaw, &p.OriginRoomID)
	}
	if err := scan(s.DB.QueryRowContext(ctx, "SELECT "+projectColumnsRoom+" FROM projects WHERE project_uid = ?", ref)); err == nil {
		scanProjectRowWithRoom(&p, raw, metaRaw, cbType, cbID)
		return &p, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task: get project by ref %q: %w", ref, err)
	}
	if err := scan(s.DB.QueryRowContext(ctx, "SELECT "+projectColumnsRoom+" FROM projects WHERE project_key = ?", ref)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, fmt.Errorf("task: get project by ref %q: %w", ref, err)
	}
	scanProjectRowWithRoom(&p, raw, metaRaw, cbType, cbID)
	return &p, nil
}

// ResProjectRoom is one res.project_rooms binding row of the project (L1
// rooms endpoint). Role is the res schema role enum value
// (project|task|review|handoff|notification).
type ResProjectRoom struct {
	RoomID string
	Role   string
}

// ListResProjectRooms reads the res.project_rooms rows bound to the project.
// The res pool is optional (nil Res keeps single-schema test stores): it
// returns an empty list, never an error.
func (s *Store) ListResProjectRooms(ctx context.Context, uid string) ([]ResProjectRoom, error) {
	if s.Res == nil {
		return nil, nil
	}
	rows, err := s.Res.QueryContext(ctx, "SELECT room_id, role FROM project_rooms WHERE project_uid = ?", uid)
	if err != nil {
		return nil, fmt.Errorf("task: list res project rooms: %w", err)
	}
	defer rows.Close()
	out := make([]ResProjectRoom, 0, 4)
	for rows.Next() {
		var b ResProjectRoom
		if err := rows.Scan(&b.RoomID, &b.Role); err != nil {
			return nil, fmt.Errorf("task: scan res project room: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// GetProjectUIDByRoom resolves the project bound to a Matrix room
// (res.project_rooms, room_id primary key = O(1) lookup). The room_id
// primary key admits at most one binding row per room, so an unbound
// room resolves to ("", nil): the project stays optional (A1).
func (s *Store) GetProjectUIDByRoom(ctx context.Context, roomID string) (string, error) {
	if s.Res == nil {
		return "", nil
	}
	var uid string
	err := s.Res.QueryRowContext(ctx, "SELECT project_uid FROM project_rooms WHERE room_id = ?", roomID).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("task: resolve project by room %q: %w", roomID, err)
	}
	return uid, nil
}

// UpsertResProjectRoom writes one res.project_rooms binding (the C-side
// write API; SPEC-PROJECT-UID-CA v2). Despite the name it is NOT
// last-wins: room_id is the primary key, so a room already bound to any
// project fails with the driver's duplicate-entry error (the handler
// maps it to 409), and the DDL's UNIQUE uk_project_primary likewise
// denies a project's second primary room.
func (s *Store) UpsertResProjectRoom(ctx context.Context, projectUID, roomID, role string, isPrimary bool, a Actor) error {
	if s.Res == nil {
		return fmt.Errorf("task: bind res project room %q: the res schema pool is not configured", roomID)
	}
	primary := 0
	if isPrimary {
		primary = 1
	}
	now := s.now()
	tx, err := s.Res.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("task: bind res project room %q: %w", roomID, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "INSERT INTO project_rooms (room_id, project_uid, role, is_primary, created_at) VALUES (?, ?, ?, ?, ?)", roomID, projectUID, role, primary, now); err != nil {
		return fmt.Errorf("task: bind res project room %q to project %q: %w", roomID, projectUID, err)
	}
	if err := auditRecordResource(ctx, tx, a, "project.bindRoom", projectUID, "", nil, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("task: bind res project room %q: %w", roomID, err)
	}
	return nil
}

// DeleteResProjectRoom removes one room binding of the project. The bool
// reports whether a row matched (false = the room was not bound).
func (s *Store) DeleteResProjectRoom(ctx context.Context, projectUID, roomID string, a Actor) (bool, error) {
	if s.Res == nil {
		return false, fmt.Errorf("task: unbind res project room %q: the res schema pool is not configured", roomID)
	}
	now := s.now()
	tx, err := s.Res.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("task: unbind res project room %q: %w", roomID, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, "DELETE FROM project_rooms WHERE room_id = ? AND project_uid = ?", roomID, projectUID)
	if err != nil {
		return false, fmt.Errorf("task: unbind res project room %q from project %q: %w", roomID, projectUID, err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		if err := auditRecordResource(ctx, tx, a, "project.unbindRoom", projectUID, "", nil, now); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("task: unbind res project room %q: %w", roomID, err)
	}
	return n > 0, nil
}

// TaskProjectRoom is one task's origin-room binding (work.tasks.
// origin_room_id) under the project (L1 rooms endpoint).
type TaskProjectRoom struct {
	TaskID string
	Title  string
	RoomID string
}

// ListProjectTaskRooms reads the project's tasks that declare an origin room.
func (s *Store) ListProjectTaskRooms(ctx context.Context, uid string) ([]TaskProjectRoom, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT id, COALESCE(title, ''), COALESCE(origin_room_id, '') FROM tasks WHERE project_uid = ? AND origin_room_id IS NOT NULL AND origin_room_id <> ''", uid)
	if err != nil {
		return nil, fmt.Errorf("task: list project task rooms: %w", err)
	}
	defer rows.Close()
	out := make([]TaskProjectRoom, 0, 4)
	for rows.Next() {
		var t TaskProjectRoom
		if err := rows.Scan(&t.TaskID, &t.Title, &t.RoomID); err != nil {
			return nil, fmt.Errorf("task: scan project task room: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListProjects lists projects (optional owner/status filters).
func (s *Store) ListProjects(ctx context.Context, ownerScope, ownerTeamID, status string, limit int) ([]*Project, error) {
	q := "SELECT " + projectColumns + " FROM projects WHERE 1=1"
	args := []any{}
	if ownerScope != "" {
		q += " AND owner_scope = ?"
		args = append(args, ownerScope)
	}
	if ownerTeamID != "" {
		q += " AND owner_team_id = ?"
		args = append(args, ownerTeamID)
	}
	if status != "" {
		q += " AND status = ?"
		args = append(args, status)
	}
	q += " ORDER BY updated_at DESC"
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	q += " LIMIT ?"
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("task: list projects: %w", err)
	}
	defer rows.Close()
	var out []*Project
	for rows.Next() {
		var p Project
		var raw, metaRaw []byte
		var cbType, cbID sql.NullString
		if err := rows.Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.Name, &p.Status, &cbType, &cbID, &raw, &p.Version, &p.CreatedAt, &p.UpdatedAt, &metaRaw); err != nil {
			return nil, err
		}
		p.CreatedByType, p.CreatedByID = cbType.String, cbID.String
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p.PauseSources)
		}
		unmarshalMetadata(metaRaw, &p.Metadata)
		out = append(out, &p)
	}
	return out, rows.Err()
}

// ProjectAction applies pause/resume/complete/cancel with version CAS.
// projectEventKind maps a project action to its notify catalog kind ,
// kernel/notify/notify.go eventKinds). cancel/replan have no writer yet.
var projectEventKind = map[string]string{
	"pause":    "project.pause",
	"resume":   "project.resume",
	"complete": "project.complete",
	"replan":   "project.replan",
}

func (s *Store) ProjectAction(ctx context.Context, uid, action, source string, expectedVersion int64, a Actor) (*Project, error) {
	if source == "" {
		source = "user"
	}
	now := s.now()
	var out *Project
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var p Project
		var raw, metaRaw []byte
		var cbType, cbID sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE project_uid = ? FOR UPDATE", uid).
			Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.Name, &p.Status, &cbType, &cbID, &raw, &p.Version, &p.CreatedAt, &p.UpdatedAt, &metaRaw)
		p.CreatedByType, p.CreatedByID = cbType.String, cbID.String
		if errors.Is(err, sql.ErrNoRows) {
			return ErrProjectNotFound
		}
		if err != nil {
			return fmt.Errorf("task: project action read: %w", err)
		}
		if expectedVersion > 0 && p.Version != expectedVersion {
			return ErrVersionConflict
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p.PauseSources)
		}
		unmarshalMetadata(metaRaw, &p.Metadata)
		sources := p.PauseSources
		status := p.Status
		// Terminal lifecycle fence: a settled project refuses the four
		// transition actions. Replan is an intent event without a lifecycle
		// change and stays allowed so the trace of a settled project remains
		// complete.
		if action != "replan" && projectSettled(status) {
			return fmt.Errorf("%w: project %s is %s", ErrProjectTerminal, uid, status)
		}
		switch action {
		case "pause":
			status = "paused"
			found := false
			for _, x := range sources {
				if x == source {
					found = true
				}
			}
			if !found {
				sources = append(sources, source)
			}
		case "resume":
			next := make([]string, 0, len(sources))
			for _, x := range sources {
				if x != source {
					next = append(next, x)
				}
			}
			sources = next
			if len(sources) > 0 {
				status = "paused"
			} else {
				status = "active"
			}
		case "replan":
			// Replan does not change the lifecycle state; it is an intent event
			// consumed by the notifier/Matrix adapter (project.replanned).
		case "complete":
			// Precondition contract (CLI "all tasks must be terminal"): the
			// project may only settle when every task has settled.
			if pending, err := s.nonTerminalTasks(ctx, tx, uid); err != nil {
				return err
			} else if len(pending) > 0 {
				return fmt.Errorf("%w: %s", ErrProjectTasksNotTerminal, strings.Join(pending, ", "))
			}
			status = "completed"
		case "cancel":
			status = "cancelled"
		default:
			return invalidRequest("task: project action must be pause|resume|replan|complete|cancel")
		}
		var rawOut any
		if len(sources) > 0 {
			enc, _ := json.Marshal(sources)
			rawOut = string(enc)
		}
		res, err := tx.ExecContext(ctx, `UPDATE projects SET status = ?, pause_sources_json = ?, version = version + 1, updated_at = ? WHERE project_uid = ? AND version = ?`,
			status, rawOut, now, uid, p.Version)
		if err != nil {
			return fmt.Errorf("task: project action update: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrVersionConflict
		}
		// 16 section 10 L579/L580: the project lifecycle cascades onto the
		// workflow instances (project + per-team workstream) in the same
		// transaction; replan bumps the project instance version without a
		// lifecycle change; every action leaves a workflow_events row on
		// the project instance so the timeline stays traceable.
		if err := s.projectActionWorkflowCascade(ctx, tx, uid, action, status, sources, source, a, now); err != nil {
			return err
		}
		if err := recordProjectAudit(ctx, tx, uid, a, "project."+action, now); err != nil {
			return err
		}
		// Project lifecycle events feed the same transactional outbox as task
		// events so the notify publisher (and the Matrix adapter behind the
		// route table) sees pause/resume/complete without the controller
		// emitting a duplicate signal. `cancel` has no catalog entry .
		if kind, ok := projectEventKind[action]; ok {
			payload := map[string]any{"action": action, "status": status, "sources": sources, "source": source}
			if err := insertTaskOutboxRow(ctx, tx, uid, "", kind, payload, now); err != nil {
				return err
			}
		}
		p.Status, p.PauseSources, p.Version, p.UpdatedAt = status, sources, p.Version+1, now
		out = &p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// nonTerminalTasks lists the "id(status)" pairs of the project's tasks that
// have not settled yet (planned/prepared/assigned/in_progress/submitted).
func (s *Store) nonTerminalTasks(ctx context.Context, tx *sql.Tx, projectUID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, status FROM tasks WHERE project_uid = ? AND status NOT IN ('completed','revision','blocked','cancelled') ORDER BY id", projectUID)
	if err != nil {
		return nil, fmt.Errorf("task: project complete task scan: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return nil, err
		}
		out = append(out, id+"("+status+")")
	}
	return out, rows.Err()
}

// projectTerminalGuardTx refuses task start inside a project whose
// lifecycle has settled (completed or cancelled); an unknown project row
// falls back to the task-level state machine.
func projectTerminalGuardTx(ctx context.Context, tx *sql.Tx, projectUID string) error {
	if projectUID == "" {
		return nil
	}
	var status string
	err := tx.QueryRowContext(ctx, "SELECT status FROM projects WHERE project_uid = ?", projectUID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("task: project terminal check: %w", err)
	}
	if projectSettled(status) {
		return fmt.Errorf("%w: project %s is %s", ErrProjectTerminal, projectUID, status)
	}
	return nil
}

// projectActionWorkflowCascade applies the 16 section 10 L579/L580
// instance effects of a project action inside the caller's transaction:
// pause cascades to every project instance (project + workstream) while
// active; resume releases only its own source, so instances un-pause only
// when the last source leaves; complete/cancel settle the instances;
// replan bumps the project instance version (the consistency anchor)
// without a lifecycle change. A team pause source never cascades upward:
// no writer exists that turns a workstream pause into a project pause.
// Projects without a workflow instance have no cascade target; the audit
// and outbox rows remain the trace.
func (s *Store) projectActionWorkflowCascade(ctx context.Context, tx *sql.Tx, projectUID, action, newStatus string, sources []string, source string, a Actor, now time.Time) error {
	var instanceID string
	err := tx.QueryRowContext(ctx, "SELECT instance_id FROM workflow_instances WHERE project_uid = ? AND scope = 'project'", projectUID).Scan(&instanceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("task: project action instance read: %w", err)
	}
	eventType := ""
	switch action {
	case "pause":
		eventType = "project_paused"
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET status = 'paused', version = version + 1, updated_at = ? WHERE project_uid = ? AND status = 'active'", now, projectUID); err != nil {
			return fmt.Errorf("task: project action cascade: %w", err)
		}
	case "resume":
		if len(sources) > 0 {
			return nil // other sources still hold the pause; nothing cascades
		}
		eventType = "project_resumed"
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET status = 'active', version = version + 1, updated_at = ? WHERE project_uid = ? AND status = 'paused'", now, projectUID); err != nil {
			return fmt.Errorf("task: project action cascade: %w", err)
		}
	case "complete":
		eventType = "project_completed"
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET status = 'completed', version = version + 1, updated_at = ? WHERE project_uid = ? AND status IN ('active','paused')", now, projectUID); err != nil {
			return fmt.Errorf("task: project action cascade: %w", err)
		}
	case "cancel":
		eventType = "project_cancelled"
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET status = 'cancelled', version = version + 1, updated_at = ? WHERE project_uid = ? AND status IN ('active','paused')", now, projectUID); err != nil {
			return fmt.Errorf("task: project action cascade: %w", err)
		}
	case "replan":
		eventType = "project_replanned"
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET version = version + 1, updated_at = ? WHERE project_uid = ? AND scope = 'project'", now, projectUID); err != nil {
			return fmt.Errorf("task: project action instance version: %w", err)
		}
	}
	if eventType == "" {
		return nil
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) + 1 FROM workflow_events WHERE instance_id = ?", instanceID).Scan(&seq); err != nil {
		return fmt.Errorf("task: project action event seq: %w", err)
	}
	payload, _ := json.Marshal(map[string]any{"action": action, "status": newStatus, "sources": sources, "source": source})
	if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_events (event_id, project_uid, instance_id, seq, event_type, actor_type, actor_id, payload_json, source, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'live', ?)",
		NewID(), projectUID, instanceID, seq, eventType, nullStr(a.Type), nullStr(a.ID), string(payload), now); err != nil {
		return fmt.Errorf("task: project action event: %w", err)
	}
	return nil
}

// ReassignTask updates the assignee with version CAS; the state does not change.
func (s *Store) ReassignTask(ctx context.Context, id, assigneeType, assigneeID string, expectedVersion int64, a Actor) (*Task, error) {
	if assigneeType == "" || assigneeID == "" {
		return nil, invalidRequest("task: reassign requires assignee_type and assignee_id")
	}
	t, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if expectedVersion > 0 && t.Version != expectedVersion {
		return nil, ErrVersionConflict
	}
	if IsTerminal(t.Status) {
		return nil, ErrTerminalTask
	}
	if err := s.checkAllowlist(ctx, t.ProjectUID, t.ExecutingTeamID, assigneeID); err != nil {
		return nil, err
	}
	now := s.now()
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET assignee_type = ?, assignee_id = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?`,
			assigneeType, assigneeID, now, id, t.Version)
		if err != nil {
			return fmt.Errorf("task: reassign: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrVersionConflict
		}
		t.AssigneeType, t.AssigneeID = assigneeType, assigneeID
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.reassigned", ActionAssign, a, "", now); err != nil {
			return err
		}
		return auditRecord(ctx, tx, t, a, "task.reassign", now)
	})
	if err != nil {
		return nil, err
	}
	t.Version, t.UpdatedAt = t.Version+1, now
	return t, nil
}

// recordProjectAudit writes one project action audit row in tx.
func recordProjectAudit(ctx context.Context, tx *sql.Tx, uid string, a Actor, action string, now time.Time) error {
	return audit.Record(ctx, tx, audit.Event{
		RequestID: a.RequestID, ActorType: a.Type, ActorID: a.ID,
		OnBehalfOfType: a.OnBehalfOfType, OnBehalfOfID: a.OnBehalfOfID,
		ProjectUID: uid, Action: action, Decision: "allow",
		TokenJTI: a.TokenJTI, Client: a.Client,
	}, now)
}
