package server

// E4 dual-backend matrix — fake R1 task service.
//
// An in-memory stand-in for the agentteams-service task-module REST surface
// (/) that r1TaskStateBackend talks to. Semantics are copied from the
// service source, which is authoritative:
//
// - PUT /internal/v1/tasks/{id}/meta (modules/task/task_meta_commit.go,):
//       If-Match missing              -> 428 {"code":"precondition_required"}
//       If-Match unparseable / < 0    -> 400 invalid_request
//       body not a JSON object        -> 400 invalid_request
//       body {} (empty object)        -> 400 invalid_request
//       body "id" != path id          -> 400 invalid_request
//       unknown task                  -> 404 not_found
//       stale If-Match                -> 409 {"error":{"code":"conflict_version"}}
//       status missing / non-canonical-> 400 invalid_request
//       illegal state edge            -> 409 {"code":"conflict"} (flat shape)
//       no-op commit                  -> 200 current row, NO version bump
//       success                       -> version+1 + row JSON + ETag header
//
//   - POST /internal/v1/tasks (modules/task/handler_projects.go createTask):
//       missing id or title           -> 400
//       duplicate id                  -> 409 {"error":{"code":"conflict"}}
//       success                       -> status forced "planned", version=1, 201
//
// The fake also models concurrent writers (armConflict) so the matrix cases
// can exercise the bounded CAS-reload loops of the controller against the
// same reload contract the production service would apply.

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeR1TypedKeys mirrors the service taskMetaTypedKeys exactly
// (agentteams-service/internal/modules/task/task_meta_commit.go): document
// keys backed by tasks columns. Commit-body keys outside this set become
// the metadata_json residual (REPLACE semantics on every commit).
var fakeR1TypedKeys = map[string]bool{
	"id": true, "project_uid": true, "parent_task_id": true, "executing_team_id": true,
	"task_kind": true, "team_id": true, "main_task_id": true, "scope_type": true, "scope_id": true,
	"review_status": true, "review_round": true, "max_review_rounds": true, "reviewers": true,
	"title": true, "description": true, "status": true, "priority": true,
	"assignee_type": true, "assignee_id": true, "creator_type": true, "creator_id": true,
	"blocked_reason": true, "submission_id": true, "cancel_reason": true,
	"replacement_task_id": true, "cancelled_at": true, "decision_status": true,
	"lease_holder_type": true, "lease_holder_id": true, "lease_until": true,
	"attempt": true, "version": true, "created_at": true, "updated_at": true,
	"retry_of_task_id": true, "source_event_id": true, "final_recipient_type": true,
	"final_recipient_id": true, "dispatch_agent_id": true,
	// persist is a typed column (persist_json) written through the meta
	// commit by the controller state backend (file-protocol parity).
	"persist": true,
}

// fakeR1States + fakeR1Edges mirror the service 9-state machine
// (agentteams-service/internal/modules/task/state.go). Note: in_progress ->
// completed is NOT an edge — ActionComplete only runs on the typed store
// Transition path, never through a meta commit.
var fakeR1States = map[string]bool{
	"planned": true, "prepared": true, "assigned": true, "in_progress": true,
	"submitted": true, "completed": true, "revision": true, "blocked": true,
	"cancelled": true,
}

var fakeR1Edges = map[string][]string{
	"planned":     {"prepared", "assigned", "in_progress", "submitted", "cancelled"},
	"prepared":    {"assigned", "cancelled"},
	"assigned":    {"in_progress", "submitted", "cancelled"},
	"in_progress": {"submitted", "cancelled"},
	"submitted":   {"completed", "revision", "blocked", "cancelled"},
}

func fakeR1HasEdge(from, to string) bool {
	for _, target := range fakeR1Edges[from] {
		if target == to {
			return true
		}
	}
	return false
}

// fakeR1Row is the fake tasks-row shape (the row JSON the r1 backend decodes;
// it carries the service column names, not protocol names).
type fakeR1Row struct {
	ID           string          `json:"id"`
	Status       string          `json:"status"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	TaskKind     string          `json:"task_kind"`
	TeamID       string          `json:"team_id"`
	MainTaskID   string          `json:"main_task_id"`
	SubmissionID string          `json:"submission_id"`
	AssigneeType string          `json:"assignee_type"`
	AssigneeID   string          `json:"assignee_id"`
	Priority     float64         `json:"priority"`
	Version      int64           `json:"version"`
	MetadataJSON json.RawMessage `json:"metadata_json"`
	// ResultStatus/ResultJSON/ResultDigest mirror the service row result
	// fields set by the complete action (store.go ActionComplete).
	ResultStatus string          `json:"result_status"`
	ResultJSON   json.RawMessage `json:"result_json"`
	ResultDigest string          `json:"result_digest"`
	ParentTaskID string          `json:"parent_task_id,omitempty"`
	PersistJSON  json.RawMessage `json:"persist_json,omitempty"`
}

// fakeR1Attempt records one PUT meta response for observability (reload
// paths must be assertable).
type fakeR1Attempt struct {
	ID               string
	IfMatch          string
	Status           int
	NoOp             bool
	ConflictInjected bool
	Complete         bool
}

// fakeR1Service is the dynamic row store + HTTP server.
type fakeR1Service struct {
	srv *httptest.Server
	mu  sync.Mutex
	// rows is the fake tasks table, keyed by task id.
	rows map[string]*fakeR1Row
	// attempts logs every PUT meta response (reload observability).
	attempts []fakeR1Attempt
	// armed holds, per task id, the concurrent mutation applied (as a full
	// commit by a writer holding the fresh version) before the next PUT is
	// rejected with conflict_version.
	armed map[string]func(doc map[string]any) map[string]any
}

func newFakeR1Service(t *testing.T) *fakeR1Service {
	t.Helper()
	s := &fakeR1Service{
		rows:  map[string]*fakeR1Row{},
		armed: map[string]func(map[string]any) map[string]any{},
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.route))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *fakeR1Service) URL() string { return s.srv.URL }

// seedDocument models a pre-cutover task whose protocol document was
// mirrored into the service row: typed fields from their protocol keys,
// everything else into the residual.
func (s *fakeR1Service) seedDocument(id string, doc map[string]any, version int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := &fakeR1Row{ID: id, Version: version, Status: "planned"}
	if v, ok := doc["status"].(string); ok && v != "" {
		row.Status = v
	}
	if v, ok := doc["title"].(string); ok {
		row.Title = v
	}
	if v, ok := doc["spec"].(string); ok { // protocol key of the description column
		row.Description = v
	}
	if v, ok := doc["task_kind"].(string); ok {
		row.TaskKind = v
	}
	if v, ok := doc["team_id"].(string); ok {
		row.TeamID = v
	}
	if v, ok := doc["main_task_id"].(string); ok {
		row.MainTaskID = v
	}
	if v, ok := doc["submission_id"].(string); ok {
		row.SubmissionID = v
	}
	if v, ok := doc["assignee_type"].(string); ok {
		row.AssigneeType = v
	}
	if v, ok := doc["assignee_id"].(string); ok {
		row.AssigneeID = v
	}
	if v, ok := doc["parent_task_id"].(string); ok {
		row.ParentTaskID = v
	}
	if v, ok := doc["persist"]; ok && v != nil {
		if obj, isObj := v.(map[string]any); isObj {
			b, _ := json.Marshal(obj)
			row.PersistJSON = b
		}
	}
	residual := map[string]any{}
	for k, v := range doc {
		if !fakeR1TypedKeys[k] {
			residual[k] = v
		}
	}
	if len(residual) > 0 {
		raw, _ := json.Marshal(residual)
		row.MetadataJSON = raw
	}
	s.rows[id] = row
}

// documentOf reconstructs the protocol document exactly the way
// r1ReconstructDocument does (residual base + the 8-field typed overlay under
// protocol names; empty row fields never inject keys; row fields win),
// because that is what ReadTask returns to the protocol handlers.
// Callers must hold s.mu.
func (s *fakeR1Service) documentOf(row *fakeR1Row) map[string]any {
	doc := map[string]any{}
	if len(row.MetadataJSON) > 0 && string(row.MetadataJSON) != "null" {
		_ = json.Unmarshal(row.MetadataJSON, &doc)
	}
	overlay := map[string]any{
		"task_id": row.ID, "status": row.Status, "title": row.Title,
		"spec": row.Description, "task_kind": row.TaskKind, "team_id": row.TeamID,
		"main_task_id": row.MainTaskID, "submission_id": row.SubmissionID,
	}
	for k, v := range overlay {
		if v != "" {
			doc[k] = v
		}
	}
	if row.ParentTaskID != "" {
		doc["parent_task_id"] = row.ParentTaskID
	}
	if len(row.PersistJSON) > 0 && string(row.PersistJSON) != "null" {
		doc["persist"] = row.PersistJSON
	}
	return doc
}

// doc returns the reconstructed document for id (nil when absent).
func (s *fakeR1Service) doc(id string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[id]
	if !ok {
		return nil
	}
	return s.documentOf(row)
}

func (s *fakeR1Service) exists(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.rows[id]
	return ok
}

func (s *fakeR1Service) statusOf(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if row, ok := s.rows[id]; ok {
		return row.Status
	}
	return ""
}

func (s *fakeR1Service) versionOf(id string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if row, ok := s.rows[id]; ok {
		return row.Version
	}
	return 0
}

// armConflict makes the next PUT meta for id first land a concurrent full
// document commit (version bump, residual REPLACE) by a writer holding the
// fresh version, then answer the now-stale If-Match with
// 409 conflict_version — the reload contract the bounded retry loops must
// survive.
func (s *fakeR1Service) armConflict(id string, mutate func(doc map[string]any) map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed[id] = mutate
}

// conflictCount reports how many times id was answered 409 because an armed
// concurrent writer landed first.
func (s *fakeR1Service) conflictCount(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, a := range s.attempts {
		if a.ID == id && a.ConflictInjected && a.Status == http.StatusConflict {
			n++
		}
	}
	return n
}

// statusCount reports how many PUT meta attempts for id were answered with
// the given response status.
func (s *fakeR1Service) statusCount(id string, code int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, a := range s.attempts {
		if a.ID == id && a.Status == code {
			n++
		}
	}
	return n
}

func (s *fakeR1Service) route(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case r.Method == http.MethodGet && p == "/internal/v1/healthz":
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/internal/v1/tasks/"):
		s.handleGet(w, strings.TrimPrefix(p, "/internal/v1/tasks/"))
	case r.Method == http.MethodPut && strings.HasPrefix(p, "/internal/v1/tasks/") && strings.HasSuffix(p, "/meta"):
		s.handlePutMeta(w, r, strings.TrimSuffix(strings.TrimPrefix(p, "/internal/v1/tasks/"), "/meta"))
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/internal/v1/tasks/") && strings.HasSuffix(p, "/complete"):
		s.handleComplete(w, r, strings.TrimSuffix(strings.TrimPrefix(p, "/internal/v1/tasks/"), "/complete"))
	case r.Method == http.MethodGet && p == "/internal/v1/tasks":
		s.handleList(w, r)
	case r.Method == http.MethodPost && p == "/internal/v1/tasks":
		s.handleCreate(w, r)
	default:
		writeFakeR1Error(w, http.StatusNotFound, "not_found", "route not found")
	}
}

func (s *fakeR1Service) handleGet(w http.ResponseWriter, id string) {
	s.mu.Lock()
	row, ok := s.rows[id]
	var docBytes []byte
	if ok {
		docBytes, _ = json.Marshal(s.documentOf(row))
	}
	s.mu.Unlock()
	if !ok {
		writeFakeR1Error(w, http.StatusNotFound, "not_found", "task not found")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("ETag", fakeR1MD5(docBytes))
	_ = json.NewEncoder(w).Encode(row)
}

// handlePutMeta mirrors the service contract, check-for-check, in the
// source-verified order (the id check runs before the row fetch; the version
// check runs before status validation).
func (s *fakeR1Service) handlePutMeta(w http.ResponseWriter, r *http.Request, id string) {
	v := strings.TrimSpace(r.Header.Get("If-Match"))
	if v == "" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusPreconditionRequired)
		_, _ = w.Write([]byte(`{"code":"precondition_required","message":"If-Match with the task version is required"}`))
		return
	}
	v = strings.Trim(v, `"`)
	expectedVersion, err := strconv.ParseInt(v, 10, 64)
	if err != nil || expectedVersion < 0 {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: invalid If-Match")
		return
	}
	bodyBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: decode meta commit body")
		return
	}
	var body map[string]any
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: meta commit: body must be a JSON object")
		return
	}
	if len(body) == 0 {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: meta commit: body must be a non-empty JSON object")
		return
	}
	// logAttempt appends to the attempt log; every call site below runs with
	// s.mu already held (locked at the top of the handler), so it must not
	// re-lock (sync.Mutex is not reentrant).
	logAttempt := func(status int, injected, noOp bool) {
		s.attempts = append(s.attempts, fakeR1Attempt{ID: id, IfMatch: v, Status: status, ConflictInjected: injected, NoOp: noOp})
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// id mismatch (checked before the row fetch in the service).
	if idBody, ok := body["id"].(string); ok && strings.TrimSpace(idBody) != "" && idBody != id {
		logAttempt(http.StatusBadRequest, false, false)
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: meta commit: document id does not match the task")
		return
	}

	row, exists := s.rows[id]
	if !exists {
		logAttempt(http.StatusNotFound, false, false)
		writeFakeR1Error(w, http.StatusNotFound, "not_found", "task not found")
		return
	}

	// Armed concurrent writer: it lands a full commit first (the writer holds
	// the fresh version), then the caller If-Match is stale.
	if f, ok := s.armed[id]; ok {
		delete(s.armed, id)
		nextDoc := f(s.documentOf(row))
		applyFakeR1Commit(s, id, nextDoc, row.Version)
		logAttempt(http.StatusConflict, true, false)
		writeFakeR1Error(w, http.StatusConflict, "conflict_version", "task: version conflict")
		return
	}

	if expectedVersion > 0 && row.Version != expectedVersion {
		logAttempt(http.StatusConflict, false, false)
		writeFakeR1Error(w, http.StatusConflict, "conflict_version", "task: version conflict")
		return
	}

	// status is required, canonical, and edge-checked
	// (extractMetaCommitFields in the service).
	statusVal, ok := body["status"].(string)
	if !ok || strings.TrimSpace(statusVal) == "" {
		logAttempt(http.StatusBadRequest, false, false)
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: meta commit: status is required")
		return
	}
	if !fakeR1States[statusVal] {
		logAttempt(http.StatusBadRequest, false, false)
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: meta commit: status "+statusVal+" is not a canonical state")
		return
	}
	if statusVal != row.Status && !fakeR1HasEdge(row.Status, statusVal) {
		logAttempt(http.StatusConflict, false, false)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		// Message shape mirrors the real service (task_meta_commit.go):
		// the r1 backend discriminates this 409 class by the
		// "no legal edge in_progress -> completed" substring.
		_, _ = w.Write([]byte("{\"code\":\"conflict\",\"message\":\"task: meta commit conflict (no legal edge " + row.Status + " -> " + statusVal + ")\"}"))
		return
	}

	// priority must be a non-negative integer when present.
	if p, ok := body["priority"]; ok {
		if num, isNum := p.(float64); !isNum || num < 0 {
			logAttempt(http.StatusBadRequest, false, false)
			writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: meta commit: priority must be a non-negative integer")
			return
		}
	}

	// Apply the writable typed fields (absent = unchanged).
	next := *row
	next.Status = statusVal
	if val, ok := body["title"].(string); ok {
		next.Title = strings.TrimSpace(val)
	}
	if val, ok := body["description"].(string); ok {
		next.Description = val
	} else if val, ok := body["spec"].(string); ok {
		next.Description = val
	}
	if val, ok := body["persist"]; ok {
		if val == nil {
			next.PersistJSON = nil
		} else if obj, isObj := val.(map[string]any); isObj {
			b, _ := json.Marshal(obj)
			next.PersistJSON = b
		}
	}
	if val, ok := body["task_kind"].(string); ok && val != "" {
		next.TaskKind = val
	}
	if val, ok := body["team_id"].(string); ok {
		next.TeamID = val
	}
	if val, ok := body["main_task_id"].(string); ok {
		next.MainTaskID = val
	}
	if val, ok := body["submission_id"].(string); ok {
		next.SubmissionID = val
	}
	if val, ok := body["assignee_type"].(string); ok {
		next.AssigneeType = val
	}
	if val, ok := body["assignee_id"].(string); ok {
		next.AssigneeID = val
	}
	if val, ok := body["priority"].(float64); ok {
		next.Priority = val
	}

	// Residual = every body key not backed by a tasks column (REPLACE).
	residual := map[string]any{}
	for k, val := range body {
		if !fakeR1TypedKeys[k] {
			residual[k] = val
		}
	}
	newMeta := json.RawMessage("null")
	if len(residual) > 0 {
		newMeta, _ = json.Marshal(residual)
	}
	// The service REPLACES metadata_json with the new residual on every
	// commit — without this the row would keep its seed-time residual and
	// server-owned fields (history, receipts, plan nodes) would be lost.
	next.MetadataJSON = newMeta

	// No-op commit: typed fields unchanged AND residual bytes unchanged ->
	// 200 current row, NO version bump (service contract C).
	curMeta := json.RawMessage("null")
	if len(row.MetadataJSON) > 0 && string(row.MetadataJSON) != "null" {
		curMeta = row.MetadataJSON
	}
	typedChanged := next.Status != row.Status || next.Title != row.Title || next.Description != row.Description ||
		next.TaskKind != row.TaskKind || next.TeamID != row.TeamID || next.MainTaskID != row.MainTaskID ||
		next.SubmissionID != row.SubmissionID || next.AssigneeType != row.AssigneeType || next.AssigneeID != row.AssigneeID ||
		next.Priority != row.Priority || !bytes.Equal(row.PersistJSON, next.PersistJSON)
	if !typedChanged && bytes.Equal(curMeta, newMeta) {
		logAttempt(http.StatusOK, false, true)
		serveFakeR1Row(w, s.documentOf(row), row)
		return
	}

	committed := next
	committed.Version = row.Version + 1
	committedPtr := &committed
	s.rows[id] = committedPtr
	logAttempt(http.StatusOK, false, false)
	serveFakeR1Row(w, s.documentOf(committedPtr), committedPtr)
}

func serveFakeR1Row(w http.ResponseWriter, doc map[string]any, row *fakeR1Row) {
	raw, _ := json.Marshal(doc)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("ETag", fakeR1MD5(raw))
	_ = json.NewEncoder(w).Encode(row)
}

// applyFakeR1Commit lands doc as a full commit by a concurrent writer that
// holds the fresh version: typed fields from their protocol keys, residual
// REPLACE, version bump. Callers must hold s.mu.
func applyFakeR1Commit(s *fakeR1Service, id string, doc map[string]any, fromVersion int64) {
	row := s.rows[id]
	if v, ok := doc["status"].(string); ok && v != "" {
		row.Status = v
	}
	if v, ok := doc["title"].(string); ok {
		row.Title = v
	}
	if v, ok := doc["spec"].(string); ok {
		row.Description = v
	}
	if v, ok := doc["task_kind"].(string); ok {
		row.TaskKind = v
	}
	if v, ok := doc["team_id"].(string); ok {
		row.TeamID = v
	}
	if v, ok := doc["main_task_id"].(string); ok {
		row.MainTaskID = v
	}
	if v, ok := doc["submission_id"].(string); ok {
		row.SubmissionID = v
	}
	if v, ok := doc["parent_task_id"].(string); ok {
		row.ParentTaskID = v
	}
	if v, ok := doc["persist"]; ok {
		if v == nil {
			row.PersistJSON = nil
		} else if obj, isObj := v.(map[string]any); isObj {
			b, _ := json.Marshal(obj)
			row.PersistJSON = b
		}
	}
	residual := map[string]any{}
	for k, val := range doc {
		if !fakeR1TypedKeys[k] {
			residual[k] = val
		}
	}
	if len(residual) > 0 {
		raw, _ := json.Marshal(residual)
		row.MetadataJSON = raw
	} else {
		row.MetadataJSON = nil
	}
	row.Version = fromVersion + 1
}

// handleCreate mirrors createTask (handler_projects.go): id+title required,
// duplicate id -> 409 conflict, success forces Status=planned / Version=1
// regardless of the document status.
// handleList serves GET /internal/v1/tasks (the recovery cutover discovery face): the rows
// table filtered by ?team_id= (absent = all rows), in the service response
// shape {"tasks": [...]} sorted by id.
func (s *fakeR1Service) handleList(w http.ResponseWriter, r *http.Request) {
	teamID := r.URL.Query().Get("team_id")
	s.mu.Lock()
	tasks := make([]*fakeR1Row, 0, len(s.rows))
	for _, row := range s.rows {
		if teamID != "" && row.TeamID != teamID {
			continue
		}
		tasks = append(tasks, row)
	}
	s.mu.Unlock()
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(struct {
		Tasks []*fakeR1Row `json:"tasks"`
	}{Tasks: tasks})
}

func (s *fakeR1Service) handleCreate(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: decode create body")
		return
	}
	var req map[string]any
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: create body must be a JSON object")
		return
	}
	id, _ := req["id"].(string)
	title, _ := req["title"].(string)
	if strings.TrimSpace(id) == "" {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task id is required")
		return
	}
	if strings.TrimSpace(title) == "" {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task title is required")
		return
	}
	// metadata_json must be a JSON object when present.
	if mj, ok := req["metadata_json"]; ok {
		if obj, isObj := mj.(map[string]any); !isObj || obj == nil {
			writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: metadata_json must be a JSON object")
			return
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.rows[id]; exists {
		writeFakeR1Error(w, http.StatusConflict, "conflict", "Duplicate entry "+id+" for key PRIMARY")
		return
	}
	row := &fakeR1Row{ID: id, Status: "planned", Version: 1, Title: title}
	if v, ok := req["description"].(string); ok {
		row.Description = v
	}
	if v, ok := req["task_kind"].(string); ok {
		row.TaskKind = v
	}
	if v, ok := req["team_id"].(string); ok {
		row.TeamID = v
	}
	if v, ok := req["main_task_id"].(string); ok {
		row.MainTaskID = v
	}
	if v, ok := req["submission_id"].(string); ok {
		row.SubmissionID = v
	}
	// r1Backend sends the whole protocol document as metadata_json (an
	// embedded JSON object after the client marshal), so the residual is
	// complete no matter which fields the typed extraction picked.
	if mj, ok := req["metadata_json"].(map[string]any); ok {
		raw, _ := json.Marshal(mj)
		row.MetadataJSON = raw
	}
	s.rows[id] = row
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(row)
}

// handleComplete mirrors the service-side complete action (handler.go
// transition + store.go ActionComplete): the row must exist and be
// in_progress, the report must be non-empty, the If-Match version (when
// given) must match; success sets status=completed, result_status=
// SUCCESS, result_json to the report, and bumps the row version.
func (s *fakeR1Service) handleComplete(w http.ResponseWriter, r *http.Request, id string) {
	bodyBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: complete action: decode body")
		return
	}
	var body struct {
		Report string `json:"report"`
	}
	if err := json.Unmarshal(bodyBytes, &body); err != nil || strings.TrimSpace(body.Report) == "" {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: complete action: report is required")
		return
	}
	v := strings.TrimSpace(r.Header.Get("If-Match"))
	v = strings.Trim(v, "\"")
	expectedVersion, perr := strconv.ParseInt(v, 10, 64)
	if perr != nil || expectedVersion < 0 {
		writeFakeR1Error(w, http.StatusBadRequest, "invalid_request", "task: complete action: invalid If-Match")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, exists := s.rows[id]
	if !exists {
		writeFakeR1Error(w, http.StatusNotFound, "not_found", "task not found")
		return
	}
	if expectedVersion > 0 && row.Version != expectedVersion {
		s.attempts = append(s.attempts, fakeR1Attempt{ID: id, IfMatch: v, Status: http.StatusConflict, Complete: true})
		writeFakeR1Error(w, http.StatusConflict, "conflict_version", "task: version conflict")
		return
	}
	if row.Status != "in_progress" {
		s.attempts = append(s.attempts, fakeR1Attempt{ID: id, IfMatch: v, Status: http.StatusConflict, Complete: true})
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte("{\"code\":\"conflict\",\"message\":\"task: complete action: task is not in_progress (status=\" + row.Status + \")\"}"))
		return
	}

	row.Status = "completed"
	row.ResultStatus = "SUCCESS"
	row.ResultJSON = json.RawMessage("\"" + body.Report + "\"")
	row.ResultDigest = fakeR1MD5([]byte(body.Report))
	row.Version++
	s.attempts = append(s.attempts, fakeR1Attempt{ID: id, IfMatch: v, Status: http.StatusOK, Complete: true})
	_ = json.NewEncoder(w).Encode(row)
}

// reportOf returns the complete-action report recorded on the row (empty
// when the action never ran).
func (s *fakeR1Service) reportOf(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[id]
	if !ok || len(row.ResultJSON) == 0 {
		return ""
	}
	var report string
	if err := json.Unmarshal(row.ResultJSON, &report); err != nil {
		return ""
	}
	return report
}

func fakeR1MD5(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// writeFakeR1Error uses the service {"error":{"code","message"}} envelope
// (the 428 and the state-machine-conflict responses use the flat shape and
// are written inline where they occur).
func writeFakeR1Error(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message}})
}
