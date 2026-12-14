package sess

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Store is the session module's persistence boundary over the sess schema.
type Store struct {
	DB *sql.DB
	// Now defaults to time.Now; tests pin it for deterministic exports.
	Now func() time.Time
	// NewID overrides the default ULID generator; tests may pin it.
	NewID func(prefix string) string
	// Retention is the D8 baseline; zero values fall back to 90/30 days.
	Retention RetentionPolicy
}

const sessionColumns = "session_id, schema_version, work_key, work_kind, worker_identity, parent_session_id, agent_uid, human_uid, team_id, project_uid, task_id, room_id, title, status, last_seq, event_count, content_bytes, current_runtime, current_instance_id, current_process_id, current_generation, e2ee_room, content_mode, retention_class, legal_hold, expires_at, archived_at, deleted_at, redaction_state, created_at, updated_at, last_event_at"

const eventReadColumns = "session_id, seq, schema_version, event_id, replacement_of_event_id, kind, role, actor_type, actor_id, turn_id, turn_index, step_id, step_index, content, content_ref, content_sha256, content_bytes, truncated, tool_name, tool_call_id, tool_state, origin_runtime, origin_instance, origin_process, origin_generation, native_ref, matrix_event_id, matrix_room_id, refs, omissions, tokens, visibility, acl_tags, redaction_state, occurred_at, created_at"

const eventInsertColumns = "session_id, seq, schema_version, event_id, replacement_of_event_id, kind, role, actor_type, actor_id, turn_id, turn_index, step_id, step_index, content, content_ref, content_sha256, content_bytes, truncated, tool_name, tool_call_id, tool_state, origin_runtime, origin_instance, origin_process, origin_generation, native_ref, matrix_event_id, matrix_room_id, refs, omissions, tokens, visibility, acl_tags, redaction_state, occurred_at, created_at, payload_sha256"

func (s *Store) now() time.Time {
	t := time.Now()
	if s.Now != nil {
		t = s.Now()
	}
	return t.UTC().Truncate(time.Microsecond)
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newID returns prefix + 26-character ULID. The session id stays opaque and
// non-enumerable; it is never derived from a Matrix/MXID or task key.
func (s *Store) newID(prefix string) string {
	if s.NewID != nil {
		return s.NewID(prefix)
	}
	ms := uint64(time.Now().UnixMilli())
	var b [26]byte
	for i := 9; i >= 0; i-- {
		b[i] = crockford[ms&31]
		ms >>= 5
	}
	var rnd [10]byte
	_, _ = rand.Read(rnd[:])
	for i := 0; i < 16; i++ {
		var v byte
		if i%2 == 0 {
			v = rnd[i/2] >> 5
		} else {
			v = rnd[i/2] & 31
		}
		b[10+i] = crockford[v]
	}
	return prefix + string(b[:])
}

// CreateSession creates a session idempotently on (worker_identity, work_key).
// A repeated start returns the existing session with created=false.
func (s *Store) CreateSession(ctx context.Context, in CreateSessionInput) (*Session, bool, error) {
	if err := validateSessionInput(in); err != nil {
		return nil, false, err
	}
	now := s.now()
	class := in.RetentionClass
	if class == "" {
		class = RetentionDefault
	}
	legalHold := in.LegalHold || class == RetentionLegalHold
	mode, err := resolveContentMode(in.E2EERoom, in.ContentMode)
	if err != nil {
		return nil, false, err
	}
	expires := computeExpiresAt(now, class, legalHold, s.Retention.hotDays())
	redaction := "none"
	if mode == ContentModeMetadataOnly {
		redaction = "metadata_only"
	}
	sess := &Session{
		SessionID: s.newID("ses_"), SchemaVersion: SchemaVersion,
		WorkKey: in.WorkKey, WorkKind: in.WorkKind, WorkerIdentity: in.WorkerIdentity,
		ParentSessionID: in.ParentSessionID, AgentUID: in.AgentUID, HumanUID: in.HumanUID,
		TeamID: in.TeamID, ProjectUID: in.ProjectUID, TaskID: in.TaskID, RoomID: in.RoomID,
		Title: in.Title, Status: StatusActive, E2EERoom: in.E2EERoom,
		ContentMode: mode, RetentionClass: class, LegalHold: legalHold, ExpiresAt: expires,
		RedactionState: redaction, CreatedAt: now, UpdatedAt: now,
	}
	if in.Fence != nil {
		sess.CurrentRuntime = in.Fence.Runtime
		sess.CurrentInstanceID = in.Fence.InstanceID
		sess.CurrentProcessID = in.Fence.ProcessID
		sess.CurrentGeneration = in.Fence.Generation
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("sess: create begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	args := []any{
		sess.SessionID, sess.SchemaVersion, sess.WorkKey, sess.WorkKind, sess.WorkerIdentity,
		nullIfEmpty(sess.ParentSessionID), nullIfEmpty(sess.AgentUID), nullIfEmpty(sess.HumanUID),
		nullIfEmpty(sess.TeamID), nullIfEmpty(sess.ProjectUID), nullIfEmpty(sess.TaskID),
		nullIfEmpty(sess.RoomID), nullIfEmpty(sess.Title), sess.Status, int64(0), int64(0), int64(0),
		nullIfEmpty(sess.CurrentRuntime), nullIfEmpty(sess.CurrentInstanceID), nullIfEmpty(sess.CurrentProcessID),
		nullableInt64(sess.CurrentGeneration), boolInt(sess.E2EERoom), sess.ContentMode,
		sess.RetentionClass, boolInt(sess.LegalHold), nullableTime(sess.ExpiresAt), nil, nil,
		sess.RedactionState, sess.CreatedAt, sess.UpdatedAt, nil,
	}
	query := "INSERT INTO sessions (" + sessionColumns + ") VALUES (" + placeholders(32) + ") ON DUPLICATE KEY UPDATE session_id = session_id"
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("sess: create session: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		existing, err := s.sessionByWorkKey(ctx, tx, in.WorkerIdentity, in.WorkKey)
		if err != nil {
			return nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return nil, false, fmt.Errorf("sess: create commit: %w", err)
		}
		return existing, false, nil
	}
	if err := insertOutbox(ctx, tx, "session.created", sess, map[string]any{
		"session_id": sess.SessionID, "work_kind": sess.WorkKind, "status": sess.Status,
	}, now); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("sess: create commit: %w", err)
	}
	return sess, true, nil
}

// GetSession returns metadata; soft-deleted sessions answer ErrNotFound.
func (s *Store) GetSession(ctx context.Context, sessionID string) (*Session, error) {
	sess, err := s.sessionByID(ctx, s.DB, sessionID)
	if err != nil {
		return nil, err
	}
	if sess.Status == StatusDeleted {
		return nil, ErrNotFound
	}
	return sess, nil
}

// AppendEvents validates, fences, deduplicates and appends one batch. seq is
// assigned inside the session row lock; a retried event_id with the same
// normalized payload is reported in Duplicates and does not advance seq.
func (s *Store) AppendEvents(ctx context.Context, sessionID string, fence Fence, events []IngestEvent) (AppendResult, error) {
	if fence.Runtime == "" {
		return AppendResult{}, fmt.Errorf("%w: fence.runtime is required", ErrInvalidEvent)
	}
	if len(events) == 0 {
		return AppendResult{}, fmt.Errorf("%w: batch is empty", ErrInvalidEvent)
	}
	if len(events) > MaxBatchEvents {
		return AppendResult{}, fmt.Errorf("%w: %d events exceeds %d", ErrBatchTooLarge, len(events), MaxBatchEvents)
	}
	now := s.now()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return AppendResult{}, fmt.Errorf("sess: append begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	sess, err := s.selectSessionForUpdate(ctx, tx, sessionID)
	if err != nil {
		return AppendResult{}, err
	}
	switch sess.Status {
	case StatusDeleted:
		return AppendResult{}, ErrNotFound
	case StatusEnded, StatusArchived:
		return AppendResult{}, ErrSessionEnded
	}
	adopt, err := checkFence(sess, fence)
	if err != nil {
		return AppendResult{}, err
	}

	type item struct {
		event     Event
		hash      string
		duplicate bool
	}
	items := make([]item, 0, len(events))
	seen := make(map[string]string, len(events))
	seenOrder := make([]string, 0, len(events))
	totalBytes := 0
	for _, in := range events {
		event, err := NormalizeEvent(sess, fence, in, now)
		if err != nil {
			return AppendResult{}, err
		}
		b, err := canonicalJSON(event)
		if err != nil {
			return AppendResult{}, err
		}
		totalBytes += len(b)
		if totalBytes > MaxBatchBytes {
			return AppendResult{}, fmt.Errorf("%w: batch exceeds %d bytes", ErrBatchTooLarge, MaxBatchBytes)
		}
		hash, err := eventPayloadHash(event)
		if err != nil {
			return AppendResult{}, err
		}
		if prev, ok := seen[event.EventID]; ok {
			if prev != hash {
				return AppendResult{}, fmt.Errorf("%w: %s appears twice with different payloads", ErrEventConflict, event.EventID)
			}
			items = append(items, item{event: event, hash: hash, duplicate: true})
			continue
		}
		seen[event.EventID] = hash
		seenOrder = append(seenOrder, event.EventID)
		items = append(items, item{event: event, hash: hash})
	}

	existing, err := eventHashes(ctx, tx, sessionID, seenOrder)
	if err != nil {
		return AppendResult{}, err
	}
	for id, hash := range existing {
		if want, ok := seen[id]; ok && want != hash {
			return AppendResult{}, fmt.Errorf("%w: event %s already exists with a different payload", ErrEventConflict, id)
		}
	}

	result := AppendResult{Accepted: make([]AcceptedEvent, 0, len(items)), Duplicates: []string{}, LastSeq: sess.LastSeq}
	nextSeq := sess.LastSeq
	accepted := make([]Event, 0, len(items))
	acceptedHashes := make([]string, 0, len(items))
	var addedBytes int64
	dupSeen := map[string]bool{}
	for _, it := range items {
		if it.duplicate || existing[it.event.EventID] != "" {
			if !dupSeen[it.event.EventID] {
				result.Duplicates = append(result.Duplicates, it.event.EventID)
				dupSeen[it.event.EventID] = true
			}
			continue
		}
		nextSeq++
		it.event.Seq = nextSeq
		accepted = append(accepted, it.event)
		acceptedHashes = append(acceptedHashes, it.hash)
		addedBytes += it.event.ContentBytes
		result.Accepted = append(result.Accepted, AcceptedEvent{EventID: it.event.EventID, Seq: nextSeq})
	}
	if len(accepted) > 0 {
		if err := insertEventRows(ctx, tx, accepted, acceptedHashes); err != nil {
			return AppendResult{}, err
		}
		newLast := nextSeq
		newUpdated := now
		if adopt {
			sess.CurrentRuntime = fence.Runtime
			sess.CurrentInstanceID = fence.InstanceID
			sess.CurrentProcessID = fence.ProcessID
			sess.CurrentGeneration = fence.Generation
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET last_seq = ?, event_count = ?, content_bytes = ?, last_event_at = ?, updated_at = ?, current_runtime = ?, current_instance_id = ?, current_process_id = ?, current_generation = ? WHERE session_id = ?",
			newLast, sess.EventCount+int64(len(accepted)), sess.ContentBytes+addedBytes, now, newUpdated,
			nullIfEmpty(sess.CurrentRuntime), nullIfEmpty(sess.CurrentInstanceID), nullIfEmpty(sess.CurrentProcessID),
			nullableInt64(sess.CurrentGeneration), sessionID); err != nil {
			return AppendResult{}, fmt.Errorf("sess: update session append counters: %w", err)
		}
		if err := insertOutbox(ctx, tx, "session.events_appended", sess, map[string]any{
			"session_id": sessionID, "from_seq": sess.LastSeq + 1, "to_seq": nextSeq,
			"event_count": len(accepted),
		}, now); err != nil {
			return AppendResult{}, err
		}
		result.LastSeq = nextSeq
	} else if adopt {
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET updated_at = ?, current_runtime = ?, current_instance_id = ?, current_process_id = ?, current_generation = ? WHERE session_id = ?",
			now, nullIfEmpty(fence.Runtime), nullIfEmpty(fence.InstanceID), nullIfEmpty(fence.ProcessID),
			nullableInt64(fence.Generation), sessionID); err != nil {
			return AppendResult{}, fmt.Errorf("sess: adopt session fence: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return AppendResult{}, fmt.Errorf("sess: append commit: %w", err)
	}
	return result, nil
}

// EndSession marks an active session ended. Repeating end is idempotent.
func (s *Store) EndSession(ctx context.Context, sessionID string, fence Fence) error {
	if fence.Runtime == "" {
		return fmt.Errorf("%w: fence.runtime is required", ErrInvalidEvent)
	}
	now := s.now()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sess: end begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	sess, err := s.selectSessionForUpdate(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if sess.Status == StatusDeleted {
		return ErrNotFound
	}
	if _, err := checkFence(sess, fence); err != nil {
		return err
	}
	if sess.Status == StatusEnded {
		return tx.Commit()
	}
	if sess.Status == StatusArchived {
		return ErrSessionEnded
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET status = ?, updated_at = ? WHERE session_id = ?", StatusEnded, now, sessionID); err != nil {
		return fmt.Errorf("sess: end session: %w", err)
	}
	if err := insertOutbox(ctx, tx, "session.ended", sess, map[string]any{
		"session_id": sessionID, "last_seq": sess.LastSeq,
	}, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sess: end commit: %w", err)
	}
	return nil
}

// ListEvents returns events in ascending seq order, optionally after after_seq.
func (s *Store) ListEvents(ctx context.Context, sessionID string, opts ListEventsOptions) ([]Event, error) {
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultListEventsLimit
	}
	if limit > MaxListEventsLimit {
		limit = MaxListEventsLimit
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT "+eventReadColumns+" FROM session_events WHERE session_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?",
		sessionID, opts.AfterSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("sess: list events: %w", err)
	}
	defer rows.Close()
	out := make([]Event, 0, limit)
	for rows.Next() {
		e, err := scanEvent(rows, sess.E2EERoom)
		if err != nil {
			return nil, fmt.Errorf("sess: scan event: %w", err)
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// ListGaps returns explicit gap records for a session.
func (s *Store) ListGaps(ctx context.Context, sessionID string) ([]Gap, error) {
	if _, err := s.GetSession(ctx, sessionID); err != nil {
		return nil, err
	}
	return s.listGaps(ctx, sessionID)
}

func (s *Store) listGaps(ctx context.Context, sessionID string) ([]Gap, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT start_seq, end_seq, reason, detected_by, detail, created_at, resolved_at FROM session_gaps WHERE session_id = ? ORDER BY start_seq ASC, end_seq ASC", sessionID)
	if err != nil {
		return nil, fmt.Errorf("sess: list gaps: %w", err)
	}
	defer rows.Close()
	out := make([]Gap, 0)
	for rows.Next() {
		var g Gap
		var detail sql.NullString
		var createdAt time.Time
		var resolvedAt sql.NullTime
		if err := rows.Scan(&g.StartSeq, &g.EndSeq, &g.Reason, &g.DetectedBy, &detail, &createdAt, &resolvedAt); err != nil {
			return nil, fmt.Errorf("sess: scan gap: %w", err)
		}
		if detail.Valid {
			g.Detail = json.RawMessage(detail.String)
		}
		g.CreatedAt = formatTime(createdAt)
		if resolvedAt.Valid {
			g.ResolvedAt = formatTime(resolvedAt.Time)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// RecordGap records an explicit loss/omission range. It does not fabricate seq.
func (s *Store) RecordGap(ctx context.Context, sessionID string, startSeq, endSeq int64, reason, detectedBy string, detail json.RawMessage) error {
	if startSeq < 1 || endSeq < startSeq {
		return fmt.Errorf("%w: invalid gap range [%d,%d]", ErrInvalidEvent, startSeq, endSeq)
	}
	if reason == "" || detectedBy == "" {
		return fmt.Errorf("%w: reason and detected_by are required", ErrInvalidEvent)
	}
	if err := maxRunes("reason", reason, 64); err != nil {
		return err
	}
	if err := maxRunes("detected_by", detectedBy, 64); err != nil {
		return err
	}
	var detailArg any
	if len(detail) > 0 {
		canonical, err := canonicalizeJSON(detail)
		if err != nil {
			return fmt.Errorf("%w: gap detail is not valid JSON", ErrInvalidEvent)
		}
		detailArg = string(canonical)
	}
	now := s.now()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sess: gap begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	sess, err := s.selectSessionForUpdate(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if sess.Status == StatusDeleted {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO session_gaps (session_id, start_seq, end_seq, reason, detected_by, detail, created_at, resolved_at) VALUES (?, ?, ?, ?, ?, ?, ?, NULL) ON DUPLICATE KEY UPDATE reason = VALUES(reason), detected_by = VALUES(detected_by), detail = VALUES(detail)",
		sessionID, startSeq, endSeq, reason, detectedBy, detailArg, now); err != nil {
		return fmt.Errorf("sess: insert gap: %w", err)
	}
	if err := insertOutbox(ctx, tx, "session.gap_recorded", sess, map[string]any{
		"session_id": sessionID, "start_seq": startSeq, "end_seq": endSeq, "reason": reason,
	}, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sess: gap commit: %w", err)
	}
	return nil
}

// Export renders the requested seq range as deterministic JSONL + manifest.
// Defaults: from_seq=1 (or 0 for an empty session), to_seq=session.last_seq.
func (s *Store) Export(ctx context.Context, sessionID string, fromSeq, toSeq int64) (ExportResult, error) {
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return ExportResult{}, err
	}
	if sess.LastSeq == 0 {
		if fromSeq != 0 || toSeq != 0 {
			return ExportResult{}, fmt.Errorf("%w: empty session has no seq range", ErrInvalidRange)
		}
		fromSeq, toSeq = 0, 0
	} else {
		if fromSeq <= 0 {
			fromSeq = 1
		}
		if toSeq <= 0 {
			toSeq = sess.LastSeq
		}
		if fromSeq < 1 || toSeq < fromSeq || toSeq > sess.LastSeq {
			return ExportResult{}, fmt.Errorf("%w: [%d,%d] outside 1..%d", ErrInvalidRange, fromSeq, toSeq, sess.LastSeq)
		}
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT "+eventReadColumns+" FROM session_events WHERE session_id = ? AND seq >= ? AND seq <= ? ORDER BY seq ASC",
		sessionID, fromSeq, toSeq)
	if err != nil {
		return ExportResult{}, fmt.Errorf("sess: export events: %w", err)
	}
	defer rows.Close()
	events := make([]Event, 0)
	for rows.Next() {
		e, err := scanEvent(rows, sess.E2EERoom)
		if err != nil {
			return ExportResult{}, fmt.Errorf("sess: scan export event: %w", err)
		}
		events = append(events, *e)
	}
	if err := rows.Err(); err != nil {
		return ExportResult{}, err
	}
	gaps, err := s.listGaps(ctx, sessionID)
	if err != nil {
		return ExportResult{}, err
	}
	return BuildExport(sess, events, gaps, fromSeq, toSeq, s.now())
}

func (s *Store) sessionByID(ctx context.Context, q queryer, sessionID string) (*Session, error) {
	row := q.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE session_id = ?", sessionID)
	sess, err := scanSession(row)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("sess: get session: %w", err)
	}
	return sess, nil
}

func (s *Store) sessionByWorkKey(ctx context.Context, q queryer, workerIdentity, workKey string) (*Session, error) {
	row := q.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE worker_identity = ? AND work_key = ?", workerIdentity, workKey)
	sess, err := scanSession(row)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("sess: get session by work key: %w", err)
	}
	return sess, nil
}

func (s *Store) selectSessionForUpdate(ctx context.Context, tx *sql.Tx, sessionID string) (*Session, error) {
	row := tx.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE session_id = ? FOR UPDATE", sessionID)
	sess, err := scanSession(row)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("sess: lock session: %w", err)
	}
	return sess, nil
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type scanner interface {
	Scan(dest ...any) error
}

func scanSession(row scanner) (*Session, error) {
	var parent, agent, human, team, project, task, room, title sql.NullString
	var currentRuntime, currentInstance, currentProcess sql.NullString
	var currentGeneration sql.NullInt64
	var e2ee, legalHold bool
	var expires, archived, deleted, lastEvent sql.NullTime
	var s Session
	if err := row.Scan(&s.SessionID, &s.SchemaVersion, &s.WorkKey, &s.WorkKind, &s.WorkerIdentity,
		&parent, &agent, &human, &team, &project, &task, &room, &title,
		&s.Status, &s.LastSeq, &s.EventCount, &s.ContentBytes,
		&currentRuntime, &currentInstance, &currentProcess, &currentGeneration,
		&e2ee, &s.ContentMode, &s.RetentionClass, &legalHold,
		&expires, &archived, &deleted, &s.RedactionState, &s.CreatedAt, &s.UpdatedAt, &lastEvent); err != nil {
		return nil, err
	}
	s.ParentSessionID = nullString(parent)
	s.AgentUID = nullString(agent)
	s.HumanUID = nullString(human)
	s.TeamID = nullString(team)
	s.ProjectUID = nullString(project)
	s.TaskID = nullString(task)
	s.RoomID = nullString(room)
	s.Title = nullString(title)
	s.CurrentRuntime = nullString(currentRuntime)
	s.CurrentInstanceID = nullString(currentInstance)
	s.CurrentProcessID = nullString(currentProcess)
	if currentGeneration.Valid {
		v := currentGeneration.Int64
		s.CurrentGeneration = &v
	}
	s.E2EERoom = e2ee
	s.LegalHold = legalHold
	s.ExpiresAt = nullTimePtr(expires)
	s.ArchivedAt = nullTimePtr(archived)
	s.DeletedAt = nullTimePtr(deleted)
	s.LastEventAt = nullTimePtr(lastEvent)
	return &s, nil
}

func scanEvent(row scanner, e2eeRoom bool) (*Event, error) {
	var (
		e                Event
		replacement      sql.NullString
		role             sql.NullString
		actorID          sql.NullString
		turnID           sql.NullString
		stepID           sql.NullString
		content          sql.NullString
		contentRef       sql.NullString
		contentSHA       sql.NullString
		toolName         sql.NullString
		toolCallID       sql.NullString
		toolState        sql.NullString
		originInstance   sql.NullString
		originProcess    sql.NullString
		nativeRef        sql.NullString
		matrixEvent      sql.NullString
		matrixRoom       sql.NullString
		refs             sql.NullString
		omissions        sql.NullString
		aclTags          sql.NullString
		redactionState   string
		turnIndex        sql.NullInt64
		stepIndex        sql.NullInt64
		originGeneration sql.NullInt64
		tokens           sql.NullInt64
		truncated        bool
		occurredAt       sql.NullTime
		createdAt        time.Time
		actorType        string
		kind             string
		visibility       string
		originRuntime    string
		eventID          string
		sessionID        string
	)
	if err := row.Scan(&sessionID, &e.Seq, &e.SchemaVersion, &eventID, &replacement, &kind, &role,
		&actorType, &actorID, &turnID, &turnIndex, &stepID, &stepIndex, &content, &contentRef,
		&contentSHA, &e.ContentBytes, &truncated, &toolName, &toolCallID, &toolState,
		&originRuntime, &originInstance, &originProcess, &originGeneration, &nativeRef,
		&matrixEvent, &matrixRoom, &refs, &omissions, &tokens, &visibility, &aclTags,
		&redactionState, &occurredAt, &createdAt); err != nil {
		return nil, err
	}
	e.SessionID = sessionID
	e.EventID = eventID
	e.Kind = kind
	e.Role = nullString(role)
	e.Actor = Actor{Type: actorType, ID: nullString(actorID)}
	e.Origin = Origin{Runtime: originRuntime, InstanceID: nullString(originInstance), ProcessID: nullString(originProcess)}
	if originGeneration.Valid {
		v := originGeneration.Int64
		e.Origin.Generation = &v
	}
	if turnID.Valid || turnIndex.Valid {
		e.Turn = &Turn{ID: nullString(turnID)}
		if turnIndex.Valid {
			v := int(turnIndex.Int64)
			e.Turn.Index = &v
		}
	}
	if stepID.Valid || stepIndex.Valid {
		e.Step = &Step{ID: nullString(stepID)}
		if stepIndex.Valid {
			v := int(stepIndex.Int64)
			e.Step.Index = &v
		}
	}
	if content.Valid && content.String != "" {
		e.Content = json.RawMessage(content.String)
	} else {
		e.Content = json.RawMessage("[]")
	}
	if contentRef.Valid && contentRef.String != "" {
		var ref BlobRef
		if err := json.Unmarshal([]byte(contentRef.String), &ref); err != nil {
			return nil, fmt.Errorf("sess: decode content_ref: %w", err)
		}
		e.ContentRef = &ref
	}
	e.ContentSHA256 = nullString(contentSHA)
	e.Truncated = truncated
	if toolName.Valid || toolCallID.Valid || toolState.Valid {
		e.Tool = &Tool{Name: nullString(toolName), CallID: nullString(toolCallID), State: nullString(toolState)}
	}
	e.NativeRef = nullString(nativeRef)
	e.ReplacementOf = nullString(replacement)
	e.Refs = nil
	if refs.Valid && refs.String != "" {
		var r Refs
		if err := json.Unmarshal([]byte(refs.String), &r); err != nil {
			return nil, fmt.Errorf("sess: decode refs: %w", err)
		}
		e.Refs = &r
	}
	if e.Refs == nil && (matrixEvent.Valid || matrixRoom.Valid) {
		e.Refs = &Refs{}
	}
	if e.Refs != nil {
		if e.Refs.MatrixEventID == "" {
			e.Refs.MatrixEventID = nullString(matrixEvent)
		}
		if e.Refs.MatrixRoomID == "" {
			e.Refs.MatrixRoomID = nullString(matrixRoom)
		}
	}
	if omissions.Valid && omissions.String != "" && omissions.String != "null" {
		if err := json.Unmarshal([]byte(omissions.String), &e.Omissions); err != nil {
			return nil, fmt.Errorf("sess: decode omissions: %w", err)
		}
	}
	if tokens.Valid {
		v := int(tokens.Int64)
		e.Tokens = &v
	}
	tags := []string{}
	if aclTags.Valid && aclTags.String != "" && aclTags.String != "null" {
		if err := json.Unmarshal([]byte(aclTags.String), &tags); err != nil {
			return nil, fmt.Errorf("sess: decode acl_tags: %w", err)
		}
	}
	e.Visibility = Visibility{Scope: "session", Class: visibility, E2EERoom: e2eeRoom, ACLTags: tags}
	e.Redaction = Redaction{State: redactionState}
	if occurredAt.Valid {
		e.OccurredAt = formatTime(occurredAt.Time)
	}
	e.RecordedAt = formatTime(createdAt)
	return &e, nil
}

func eventHashes(ctx context.Context, tx *sql.Tx, sessionID string, eventIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(eventIDs))
	if len(eventIDs) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(eventIDs)+1)
	args = append(args, sessionID)
	for _, id := range eventIDs {
		args = append(args, id)
	}
	query := "SELECT event_id, payload_sha256 FROM session_events WHERE session_id = ? AND event_id IN (" + placeholders(len(eventIDs)) + ")"
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sess: read existing event hashes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, hash string
		if err := rows.Scan(&id, &hash); err != nil {
			return nil, err
		}
		out[id] = hash
	}
	return out, rows.Err()
}

func insertEventRows(ctx context.Context, tx *sql.Tx, events []Event, hashes []string) error {
	rowSQL := "(" + placeholders(37) + ")"
	valueSQL := make([]string, len(events))
	args := make([]any, 0, len(events)*37)
	for i := range events {
		rowArgs, err := eventArgs(events[i], events[i].SessionID, events[i].Seq, hashes[i])
		if err != nil {
			return err
		}
		valueSQL[i] = rowSQL
		args = append(args, rowArgs...)
	}
	query := "INSERT INTO session_events (" + eventInsertColumns + ") VALUES " + strings.Join(valueSQL, ",")
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("sess: insert events: %w", err)
	}
	return nil
}

func eventArgs(e Event, sessionID string, seq int64, payloadHash string) ([]any, error) {
	content := string(e.Content)
	if content == "" {
		content = "[]"
	}
	var contentRef, refsRaw, omissionsRaw any
	if e.ContentRef != nil {
		b, err := canonicalJSON(*e.ContentRef)
		if err != nil {
			return nil, err
		}
		contentRef = string(b)
	}
	if e.Refs != nil {
		b, err := canonicalJSON(*e.Refs)
		if err != nil {
			return nil, err
		}
		refsRaw = string(b)
	}
	if len(e.Omissions) > 0 {
		b, err := canonicalJSON(e.Omissions)
		if err != nil {
			return nil, err
		}
		omissionsRaw = string(b)
	}
	aclTags, err := canonicalJSON(e.Visibility.ACLTags)
	if err != nil {
		return nil, err
	}
	var matrixEvent, matrixRoom string
	if e.Refs != nil {
		matrixEvent, matrixRoom = e.Refs.MatrixEventID, e.Refs.MatrixRoomID
	}
	var turnID, stepID, toolName, toolCallID, toolState string
	var turnIndex, stepIndex any
	var gen any = nullableInt64(e.Origin.Generation)
	var tokens any
	if e.Turn != nil {
		turnID = e.Turn.ID
		if e.Turn.Index != nil {
			turnIndex = *e.Turn.Index
		}
	}
	if e.Step != nil {
		stepID = e.Step.ID
		if e.Step.Index != nil {
			stepIndex = *e.Step.Index
		}
	}
	if e.Tool != nil {
		toolName, toolCallID, toolState = e.Tool.Name, e.Tool.CallID, e.Tool.State
	}
	if e.Tokens != nil {
		tokens = *e.Tokens
	}
	var occurredAt any
	if e.OccurredAt != "" {
		t, err := time.Parse(time.RFC3339Nano, e.OccurredAt)
		if err != nil {
			return nil, fmt.Errorf("sess: parse occurred_at: %w", err)
		}
		occurredAt = t.UTC()
	}
	createdAt, err := time.Parse(time.RFC3339Nano, e.RecordedAt)
	if err != nil {
		return nil, fmt.Errorf("sess: parse recorded_at: %w", err)
	}
	return []any{
		sessionID, seq, e.SchemaVersion, e.EventID, nullIfEmpty(e.ReplacementOf), e.Kind,
		nullIfEmpty(e.Role), e.Actor.Type, nullIfEmpty(e.Actor.ID), nullIfEmpty(turnID), turnIndex,
		nullIfEmpty(stepID), stepIndex, content, contentRef, nullIfEmpty(e.ContentSHA256),
		e.ContentBytes, boolInt(e.Truncated), nullIfEmpty(toolName), nullIfEmpty(toolCallID),
		nullIfEmpty(toolState), e.Origin.Runtime, nullIfEmpty(e.Origin.InstanceID),
		nullIfEmpty(e.Origin.ProcessID), gen, nullIfEmpty(e.NativeRef), nullIfEmpty(matrixEvent),
		nullIfEmpty(matrixRoom), refsRaw, omissionsRaw, tokens, e.Visibility.Class, string(aclTags),
		e.Redaction.State, occurredAt, createdAt.UTC(), payloadHash,
	}, nil
}

func checkFence(sess *Session, fence Fence) (bool, error) {
	hasFence := sess.CurrentRuntime != "" || sess.CurrentInstanceID != "" ||
		sess.CurrentProcessID != "" || sess.CurrentGeneration != nil
	if !hasFence {
		return true, nil
	}
	if sess.CurrentRuntime != fence.Runtime || sess.CurrentInstanceID != fence.InstanceID ||
		sess.CurrentProcessID != fence.ProcessID {
		return false, ErrStaleExecution
	}
	if !generationEqual(sess.CurrentGeneration, fence.Generation) {
		return false, ErrStaleExecution
	}
	return false, nil
}

func generationEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func insertOutbox(ctx context.Context, tx *sql.Tx, eventType string, sess *Session, payload map[string]any, now time.Time) error {
	b, err := canonicalJSON(payload)
	if err != nil {
		return fmt.Errorf("sess: canonical outbox payload: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO session_outbox (aggregate_type, aggregate_id, session_id, team_id, event_type, payload, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
		"session", sess.SessionID, sess.SessionID, nullIfEmpty(sess.TeamID), eventType, string(b), now); err != nil {
		return fmt.Errorf("sess: insert session outbox: %w", err)
	}
	return nil
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullString(v sql.NullString) string {
	if v.Valid {
		return v.String
	}
	return ""
}

func nullableTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

func nullTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time
	return &t
}

func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
