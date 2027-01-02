package task

// Service-side generic CAS commit of the task meta document. The controller's
// r1Backend implements CommitTaskMeta on this endpoint, the service-side
// counterpart of the typed task-meta commit.
//
// Contract:
//   - body = the FULL protocol meta.json document (raw JSON object);
//   - If-Match = the expected tasks.version as a decimal string (the
//     service version-CAS idiom, mirroring parseIfMatch on every typed
//     endpoint). Missing If-Match = 428 (the endpoint never blind-writes);
//     an unparseable value = 400 invalid_request; a stale version =
//     409 conflict_version (ErrVersionConflict mapping);
//   - the service extracts the writable typed fields
//     (taskMetaWritableKeys): status goes through the live state machine
//     (canonical state + a legal edge from the current state; terminal
//     states have no outgoing edge, an illegal edge = 409 conflict), the
//     rest are validated and written to their columns;
//   - every other body key NOT backed by a tasks column is the opaque
//     residual and is stored verbatim in tasks.metadata_json (REPLACE
//     semantics — the body is the full document, mirroring the
// pre- controller meta commit);
//   - typed keys that are server-owned (id, project_uid, creator_*,
// review_*, lease_*, decision_*, the (b) origin family, ...) are
//     carried in the document for round-trip fidelity but ignored in the
// commit (: the typed endpoints own those columns);
//   - a commit that changes nothing is a no-op returning the current row
//     without bumping the version;
//   - success = UPDATE tasks row + version + 1 + task_events row
//     (kind task.meta_committed) + audit row + outbox row, returning the
//     updated taskView (with the new version + metadata_json) and the new
//     document ETag (MD5 of the canonical document bytes) in the ETag
//     header.

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// ErrMetaCommitConflict marks a meta commit whose status change has no
// legal state-machine edge out of the current state. The handler answers
// 409 with the conflict envelope.
var ErrMetaCommitConflict = errors.New("task: meta commit conflict")

// taskMetaCommitMaxBytes is the document body limit (the controller's
// 1 MiB meta-document limit).
const taskMetaCommitMaxBytes = 1 << 20

// taskMetaTypedKeys are the document keys backed by tasks columns. They are
// carried in the document for round-trip fidelity; only
// taskMetaWritableKeys of them are written by the commit, the rest are
// server-owned. Every other key in the commit body is opaque residual
// stored in tasks.metadata_json.
var taskMetaTypedKeys = map[string]bool{
	"id": true, "project_uid": true, "parent_task_id": true, "executing_team_id": true,
	"task_kind": true, "team_id": true, "main_task_id": true, "scope_type": true, "scope_id": true,
	"review_status": true, "review_round": true, "max_review_rounds": true, "reviewers": true,
	"title": true, "description": true, "status": true, "priority": true,
	"assignee_type": true, "assignee_id": true, "creator_type": true, "creator_id": true,
	"blocked_reason": true, "submission_id": true, "cancel_reason": true,
	"replacement_task_id": true, "cancelled_at": true, "decision_status": true,
	"lease_holder_type": true, "lease_holder_id": true, "lease_until": true,
	"attempt": true, "version": true, "created_at": true, "updated_at": true,
	// origin-family fields: server-owned, create-path only (b)).
	"retry_of_task_id": true, "source_event_id": true, "final_recipient_type": true,
	"final_recipient_id": true, "dispatch_agent_id": true,
	// Persist watch: typed column persist_json. The client-facing meta
	// commit path (controller PUT /tasks/{id}/meta) refuses persist changes;
	// the controller state backend commits the controller-computed watch
	// through this same meta commit (file-protocol parity with upstream
	// #2095, where persist lives in meta.json), and POST /tasks/{id}/persist
	// remains the validated direct-client route. See metaPersistUpdate.
	"persist": true,
}

// taskMetaWritableKeys is the typed field set the meta commit may write
// (lead coordination 2026-11-21): status goes through the state machine,
// the rest are validated and written to their columns. Absent = unchanged.
var taskMetaWritableKeys = map[string]bool{
	"status": true, "title": true, "description": true,
	"task_kind": true, "team_id": true, "main_task_id": true,
	"assignee_type": true, "assignee_id": true,
	"submission_id": true, "priority": true,
}

// MetaDocument builds the canonical task meta document from the row: the
// typed fields plus the residual metadata fields at top level. A Go map
// marshals with sorted keys, which is what makes the document — and its
// ETag — deterministic. Residual keys shadowing a typed key are dropped:
// the typed column wins.
func (t *Task) MetaDocument() map[string]any {
	doc := map[string]any{
		"id": t.ID, "project_uid": t.ProjectUID, "parent_task_id": t.ParentTaskID,
		"executing_team_id": t.ExecutingTeamID, "task_kind": t.TaskKind,
		"team_id": t.TeamID, "main_task_id": t.MainTaskID,
		"scope_type": t.ScopeType, "scope_id": t.ScopeID,
		"review_status": t.ReviewStatus, "review_round": t.ReviewRound,
		"max_review_rounds": t.MaxReviewRounds,
		"title":             t.Title, "description": t.Description, "status": string(t.Status),
		"priority":      t.Priority,
		"assignee_type": t.AssigneeType, "assignee_id": t.AssigneeID,
		"creator_type": t.CreatorType, "creator_id": t.CreatorID,
		"blocked_reason": t.BlockedReason, "submission_id": t.SubmissionID,
		"cancel_reason": t.CancelReason, "replacement_task_id": t.ReplacementTaskID,
		"decision_status":   t.DecisionStatus,
		"lease_holder_type": t.LeaseHolderType, "lease_holder_id": t.LeaseHolderID,
		"attempt": t.Attempt, "version": t.Version,
		"created_at": t.CreatedAt.Format(timeFormat), "updated_at": t.UpdatedAt.Format(timeFormat),
		"retry_of_task_id": t.RetryOfTaskID, "source_event_id": t.SourceEventID,
		"final_recipient_type": t.FinalRecipientType,
		"final_recipient_id":   t.FinalRecipientID, "dispatch_agent_id": t.DispatchAgentID,
	}
	if !t.CancelledAt.IsZero() {
		doc["cancelled_at"] = t.CancelledAt.Format(timeFormat)
	}
	if !t.LeaseUntil.IsZero() {
		doc["lease_until"] = t.LeaseUntil.Format(timeFormat)
	}
	if len(t.ReviewersJSON) > 0 {
		doc["reviewers"] = json.RawMessage(t.ReviewersJSON)
	}
	if len(t.PersistJSON) > 0 {
		doc["persist"] = json.RawMessage(t.PersistJSON)
	}
	var residual map[string]any
	if len(t.MetadataJSON) > 0 {
		_ = json.Unmarshal(t.MetadataJSON, &residual)
	}
	for k, v := range residual {
		if taskMetaTypedKeys[k] {
			continue
		}
		doc[k] = v
	}
	return doc
}

// contentETag is the document ETag: the MD5 hex digest of the canonical
// JSON bytes (Go maps marshal with sorted keys, which is what makes the
// bytes — and the digest — deterministic). The project meta commit
// returns it as the ETag header because its GET response bytes ARE the
// document bytes. The task meta commit instead returns
// taskViewETag — its response bytes are the taskView serialization,
// and the client-visible ETag must be the MD5 of what GET returned.
func contentETag(doc map[string]any) string {
	raw, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	sum := md5.Sum(raw)
	return hex.EncodeToString(sum[:])
}

// isContentETag reports whether v is a 32-character lowercase hex digest —
// the shape of contentETag output, as opposed to a decimal task version.
// Only values that fail decimal parsing ever reach this check, so a pure
// decimal string can never be misclassified as a digest.
func isContentETag(v string) bool {
	if len(v) != 32 {
		return false
	}
	for _, c := range v {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// taskViewETag is the ETag of a task row's taskView serialization: the
// MD5 of the exact bytes GET /tasks/{id} returns (writeJSON marshals
// toView without a trailing newline). The controller cutover read of
// GET /tasks/{id}/meta sets the client-visible ETag to the MD5 of those
// same response bytes, so the view-CAS branch of putTaskMeta compares
// the client's If-Match against THIS digest — not against the
// MetaDocument digest, which serializes a different (internal) shape
// and would never equal what the client read.
func taskViewETag(t *Task) (string, error) {
	raw, err := json.Marshal(toView(t))
	if err != nil {
		return "", err
	}
	sum := md5.Sum(raw)
	return hex.EncodeToString(sum[:]), nil
}

// stateHasEdgeTo reports whether the live transition table has any edge
// from current to target (decides whether a meta-commit status change is
// legal; terminal states have no outgoing edges).
func stateHasEdgeTo(current, target State) bool {
	for _, to := range Targets(current) {
		if to == target {
			return true
		}
	}
	return false
}

// extractMetaCommitFields validates the writable typed fields of the
// document and returns the next values for every writable column
// (absent fields keep the current row value).
func extractMetaCommitFields(t *Task, body map[string]any) (nextStatus State, nextTitle, nextDesc, nextKind, nextTeam, nextMain, nextAssigneeType, nextAssigneeID, nextSubmission string, nextPriority int, err error) {
	nextTitle, nextDesc = t.Title, t.Description
	nextKind, nextTeam, nextMain = t.TaskKind, t.TeamID, t.MainTaskID
	nextAssigneeType, nextAssigneeID, nextSubmission = t.AssigneeType, t.AssigneeID, t.SubmissionID
	nextPriority = t.Priority
	statusVal, ok := body["status"].(string)
	if !ok || strings.TrimSpace(statusVal) == "" {
		return State(""), "", "", "", "", "", "", "", "", 0, invalidRequest("task: meta commit: status is required")
	}
	if !ValidState(State(statusVal)) {
		return State(""), "", "", "", "", "", "", "", "", 0, invalidRequest("task: meta commit: status " + statusVal + " is not a canonical state")
	}
	if State(statusVal) != t.Status && !stateHasEdgeTo(t.Status, State(statusVal)) {
		return State(""), "", "", "", "", "", "", "", "", 0,
			fmt.Errorf("task: meta commit: %w (no legal edge %s -> %s)", ErrMetaCommitConflict, t.Status, statusVal)
	}
	nextStatus = State(statusVal)
	if v, ok := body["title"].(string); ok {
		if strings.TrimSpace(v) == "" {
			return State(""), "", "", "", "", "", "", "", "", 0, invalidRequest("task: meta commit: title must be non-empty")
		}
		nextTitle = strings.TrimSpace(v)
	}
	if v, ok := body["description"].(string); ok {
		nextDesc = v
	} else if v, ok := body["spec"].(string); ok {
		// Protocol meta.json documents carry the description column as
		// "spec" (the controller's file-backend key, e.g. task create/amend
		// and the r1 state backend's commit body). Accept it when the row
		// key is absent so the commit body may stay a protocol document.
		nextDesc = v
	}
	if v, ok := body["task_kind"].(string); ok {
		if v == "" {
			v = t.TaskKind
		} else if e := validateTaskKind(v); e != nil {
			return State(""), "", "", "", "", "", "", "", "", 0, e
		}
		nextKind = v
	}
	if v, ok := body["team_id"].(string); ok {
		nextTeam = v
	}
	if v, ok := body["main_task_id"].(string); ok {
		nextMain = v
	}
	if v, ok := body["assignee_type"].(string); ok {
		nextAssigneeType = v
	}
	if v, ok := body["assignee_id"].(string); ok {
		nextAssigneeID = v
	}
	// Mirror the protocol document assignment (assigned_to) into the typed
	// columns so worker recovery discovery by assignee_id can find the row.
	if nextAssigneeID == "" {
		if v, ok := body["assigned_to"].(string); ok && strings.TrimSpace(v) != "" {
			nextAssigneeID = strings.TrimSpace(v)
		}
	}
	if nextAssigneeType == "" && nextAssigneeID != "" {
		nextAssigneeType = "worker"
	}
	if v, ok := body["submission_id"].(string); ok {
		nextSubmission = v
	}
	if v, ok := body["priority"]; ok {
		n, ok := v.(float64)
		if !ok || n != float64(int64(n)) || int64(n) < 0 {
			return State(""), "", "", "", "", "", "", "", "", 0, invalidRequest("task: meta commit: priority must be a non-negative integer")
		}
		nextPriority = int(n)
	}
	return nextStatus, nextTitle, nextDesc, nextKind, nextTeam, nextMain, nextAssigneeType, nextAssigneeID, nextSubmission, nextPriority, nil
}

// metaPersistUpdate resolves the protocol document's persist sub-object.
//
// Upstream #2095 stores the Persist watch inside meta.json; the DB row keeps
// it in tasks.persist_json. The controller state backend commits the
// controller-computed watch through CommitTaskMeta (the file-protocol
// parity lane), so persist is writable here when present: an object
// replaces the watch, null clears it, and an absent key leaves it
// unchanged. Semantic equality keeps a no-op commit from rewriting the
// column (and from bumping the version). The validated direct-client route
// remains POST /tasks/{id}/persist (SetPersist); controller PUT /meta
// refuses persist changes at the controller layer.
func metaPersistUpdate(t *Task, body map[string]any) (json.RawMessage, bool, error) {
	raw, ok := body["persist"]
	if !ok {
		return t.PersistJSON, false, nil
	}
	var next json.RawMessage
	if raw != nil {
		obj, isObj := raw.(map[string]any)
		if !isObj {
			return nil, false, invalidRequest("task: meta commit: persist must be an object or null")
		}
		encoded, err := json.Marshal(obj)
		if err != nil {
			return nil, false, invalidRequest("task: meta commit: persist is not encodable")
		}
		next = encoded
	}
	decode := func(buf json.RawMessage) any {
		if len(buf) == 0 || string(buf) == "null" {
			return nil
		}
		var v any
		if err := json.Unmarshal(buf, &v); err != nil {
			return nil
		}
		return v
	}
	if reflect.DeepEqual(decode(t.PersistJSON), decode(next)) {
		return t.PersistJSON, false, nil
	}
	return next, true, nil
}

// CommitTaskMeta applies one CAS meta commit under a row lock. body is the
// full task meta document, expectedVersion the tasks.version the client
// read (the If-Match header value). Returns the updated task and its new
// document ETag.
func (s *Store) CommitTaskMeta(ctx context.Context, id string, body map[string]any, expectedVersion int64, a Actor) (*Task, string, error) {
	if idBody, ok := body["id"].(string); ok && strings.TrimSpace(idBody) != "" && idBody != id {
		return nil, "", invalidRequest("task: meta commit: document id does not match the task")
	}
	// Protocol meta.json documents identify the task as task_id (the
	// controller's document key); apply the same identity guard.
	if idBody, ok := body["task_id"].(string); ok && strings.TrimSpace(idBody) != "" && idBody != id {
		return nil, "", invalidRequest("task: meta commit: document task_id does not match the task")
	}
	// Shape guard (the metadata_json double-wrap incident, 11-27 probe):
	// metadata_json is the service's storage column name, never a key of
	// the protocol meta.json document. Its presence marks a serialized
	// service view sent back as the commit body; accepting it would store
	// the column name inside itself. Reject it as a 400, not a write.
	if _, hasMeta := body["metadata_json"]; hasMeta {
		return nil, "", invalidRequest("task: meta commit: body carries metadata_json, the service's storage column name; the commit body must be the protocol meta.json document, not a serialized service view")
	}
	// Microsecond precision = the storage domain: the row's updated_at is
	// persisted at microsecond resolution, so serializing the commit
	// response from the truncated value keeps the write-response bytes in
	// the same domain as the read-response bytes (the ETag comparison the
	// client performs only compares like-for-like bytes).
	now := s.now().Truncate(time.Microsecond)
	var out *Task
	var newETag string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", id)
		t, err := scanTask(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task: meta commit %q: %w", id, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("task: meta commit %q: %w", id, err)
		}
		if projBody, ok := body["project_uid"].(string); ok && strings.TrimSpace(projBody) != "" && projBody != t.ProjectUID {
			return invalidRequest("task: meta commit: document project_uid does not match the task")
		}
		if _, has := body["project_uid"]; !has {
			if projBody, ok := body["project_id"].(string); ok && strings.TrimSpace(projBody) != "" && projBody != t.ProjectUID {
				return invalidRequest("task: meta commit: document project_id does not match the task")
			}
		}
		if expectedVersion > 0 && t.Version != expectedVersion {
			return fmt.Errorf("task: meta commit %q: %w", id, ErrVersionConflict)
		}
		nextStatus, nextTitle, nextDesc, nextKind, nextTeam, nextMain, nextAssigneeType, nextAssigneeID, nextSubmission, nextPriority, err :=
			extractMetaCommitFields(t, body)
		if err != nil {
			return err
		}
		if err := guardWorkerTaskMeta(t, a, nextStatus, nextKind, nextTeam, nextMain, nextAssigneeType, nextAssigneeID, nextPriority); err != nil {
			return err
		}
		nextPersist, persistChanged, perr := metaPersistUpdate(t, body)
		if perr != nil {
			return perr
		}
		// Residual = every key not backed by a tasks column, stored
		// verbatim. It REPLACES tasks.metadata_json (the body is the full
		// document).
		residual := map[string]any{}
		for k, v := range body {
			if taskMetaTypedKeys[k] {
				continue
			}
			residual[k] = v
		}
		newMeta := []byte("{}")
		if len(residual) > 0 {
			raw, err := json.Marshal(residual)
			if err != nil {
				return fmt.Errorf("task: meta commit %q residual: %w", id, err)
			}
			newMeta = raw
		}
		currentDoc := t.MetaDocument()
		currentResidual := map[string]any{}
		for k, v := range currentDoc {
			if !taskMetaTypedKeys[k] {
				currentResidual[k] = v
			}
		}
		curRaw, _ := json.Marshal(currentResidual)
		metaChanged := !bytes.Equal(curRaw, newMeta)
		typedChanged := nextStatus != t.Status || nextTitle != t.Title || nextDesc != t.Description ||
			nextKind != t.TaskKind || nextTeam != t.TeamID || nextMain != t.MainTaskID ||
			nextAssigneeType != t.AssigneeType || nextAssigneeID != t.AssigneeID ||
			nextSubmission != t.SubmissionID || nextPriority != t.Priority || persistChanged
		if !typedChanged && !metaChanged && !persistChanged {
			// Nothing to write: return the current row untouched.
			out = t
			etag, verr := taskViewETag(t)
			if verr != nil {
				return fmt.Errorf("task: meta commit %q view ETag: %w", id, verr)
			}
			newETag = etag
			return nil
		}
		var metaArg any
		if len(residual) > 0 {
			metaArg = string(newMeta)
		}
		res, err := tx.ExecContext(ctx, "UPDATE tasks SET status = ?, title = ?, description = ?, task_kind = ?, team_id = ?, main_task_id = ?, assignee_type = ?, assignee_id = ?, submission_id = ?, priority = ?, metadata_json = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?",
			string(nextStatus), nextTitle, nullStr(nextDesc), nextKind, nullStr(nextTeam), nullStr(nextMain),
			nullStr(nextAssigneeType), nullStr(nextAssigneeID), nullStr(nextSubmission), nextPriority,
			metaArg, now, id, t.Version)
		if err != nil {
			return fmt.Errorf("task: meta commit %q update: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("task: meta commit %q: %w", id, ErrVersionConflict)
		}
		// Persist lives in its own typed column; write it separately so the
		// long-standing meta UPDATE (pinned by the sqlmock suite) keeps its
		// shape. Same tx as the version bump above.
		if persistChanged {
			var persistArg any
			if len(nextPersist) > 0 {
				persistArg = string(nextPersist)
			}
			if _, err := tx.ExecContext(ctx, "UPDATE tasks SET persist_json = ? WHERE id = ?", persistArg, id); err != nil {
				return fmt.Errorf("task: meta commit %q persist update: %w", id, err)
			}
		}
		// Event + audit + outbox in the same tx; the notify publisher
		// drops the uncatalogued kind gracefully (notify.go dispatch).
		if err := insertEvent(ctx, tx, t, t.Status, nextStatus, "task.meta_committed", Action("meta_commit"), a, "", now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task.meta_commit", now); err != nil {
			return err
		}
		if err := insertTaskOutboxRow(ctx, tx, t.ProjectUID, id, "task.meta_committed", map[string]any{"status": string(nextStatus), "version": t.Version + 1}, now); err != nil {
			return err
		}
		t.Status, t.Title, t.Description = nextStatus, nextTitle, nextDesc
		t.TaskKind, t.TeamID, t.MainTaskID = nextKind, nextTeam, nextMain
		t.AssigneeType, t.AssigneeID, t.SubmissionID, t.Priority = nextAssigneeType, nextAssigneeID, nextSubmission, nextPriority
		if persistChanged {
			t.PersistJSON = nextPersist
		}
		if len(residual) > 0 {
			t.MetadataJSON = json.RawMessage(newMeta)
		} else {
			t.MetadataJSON = nil
		}
		t.Version++
		t.UpdatedAt = now
		out = t
		etag, verr := taskViewETag(t)
		if verr != nil {
			return fmt.Errorf("task: meta commit %q view ETag: %w", id, verr)
		}
		newETag = etag
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return out, newETag, nil
}

// guardWorkerTaskMeta keeps the whole-document commit from bypassing the
// Worker action boundary. Workers may still persist their own progress
// (prepare/start/submit/block) and non-ownership metadata, but they cannot
// assign, retarget, reprioritise or accept/complete a task through this path.
func guardWorkerTaskMeta(t *Task, a Actor, nextStatus State, nextKind, nextTeam, nextMain, nextAssigneeType, nextAssigneeID string, nextPriority int) error {
	if a.Type != "worker" {
		return nil
	}
	if nextKind != t.TaskKind || nextTeam != t.TeamID || nextMain != t.MainTaskID ||
		nextAssigneeType != t.AssigneeType || nextAssigneeID != t.AssigneeID || nextPriority != t.Priority {
		return ErrForbidden
	}
	if nextStatus == t.Status {
		return nil
	}
	allowed := map[Action]bool{
		ActionPrepare: true, ActionStart: true, ActionSubmit: true, ActionBlock: true,
	}
	for action, next := range transitions[t.Status] {
		if allowed[action] && next == nextStatus {
			return nil
		}
	}
	return ErrForbidden
}

// putTaskMeta serves PUT /tasks/{id}/meta .
func (h *Handler) putTaskMeta(w http.ResponseWriter, r *http.Request) {
	v := strings.TrimSpace(r.Header.Get("If-Match"))
	if v == "" {
		// The endpoint never blind-writes (pre- semantics).
		writeJSON(w, http.StatusPreconditionRequired, map[string]string{
			"code":    "precondition_required",
			"message": "If-Match with the task version is required",
		})
		return
	}
	v = strings.Trim(v, string(rune(34)))
	expectedVersion, perr := strconv.ParseInt(v, 10, 64)
	if perr != nil || expectedVersion < 0 {
		// Dual-mode If-Match (a2): a client that read the task view ETag
		// (MD5 of the bytes GET /tasks/{id} returns — the controller
		// cutover read of /tasks/{id}/meta sets the client ETag to the MD5
		// of exactly those response bytes) sends that digest back as
		// If-Match instead of the decimal row version. Accept it as
		// view-CAS mode: compare it against the digest of the current
		// row's taskView, reject a mismatch with 409/conflict, and commit
		// against the true row version so a concurrent writer still loses
		// exactly one row-lock CAS (no TOCTOU — the version check in
		// CommitTaskMeta remains the authoritative guard). A value that is
		// neither a non-negative decimal nor a 32-hex digest is rejected.
		if !isContentETag(v) {
			writeTaskError(w, invalidRequest("task: invalid If-Match"))
			return
		}
		cur, gerr := h.Store.Get(r.Context(), r.PathValue("id"))
		if gerr != nil {
			writeTaskError(w, gerr)
			return
		}
		viewETag, verr := taskViewETag(cur)
		if verr != nil {
			writeTaskError(w, verr)
			return
		}
		if viewETag != v {
			writeJSON(w, http.StatusConflict, map[string]string{
				"code":    "conflict",
				"message": "task meta commit: If-Match does not match the current task view ETag",
			})
			return
		}
		expectedVersion = cur.Version
	}
	var body map[string]any
	if err := decodeBodyLimit(r, &body, taskMetaCommitMaxBytes); err != nil {
		writeTaskError(w, err)
		return
	}
	if len(body) == 0 {
		writeTaskError(w, invalidRequest("task: meta commit: body must be a non-empty JSON object"))
		return
	}
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), true); err != nil {
		writeTaskError(w, err)
		return
	}
	t, etag, err := h.Store.CommitTaskMeta(r.Context(), r.PathValue("id"), body, expectedVersion, actorOf(r))
	if err != nil {
		if errors.Is(err, ErrMetaCommitConflict) {
			writeJSON(w, http.StatusConflict, map[string]string{
				"code":    "conflict",
				"message": "task meta commit: " + err.Error(),
			})
			return
		}
		writeTaskError(w, err)
		return
	}
	w.Header().Set("ETag", etag)
	// Shape symmetry with the project meta commit (whose 200 body carries
	// {"document":..., "etag":...}): the TeamHarness client reads the new
	// ETag from the response BODY (sync.py _commit_task_meta), so the
	// header alone is not enough — the body materializes the field.
	writeJSON(w, http.StatusOK, struct {
		taskView
		ETag string `json:"etag"`
	}{toView(t), etag})
}
