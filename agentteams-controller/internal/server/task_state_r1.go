// r1TaskStateBackend — the R1 (task-service) TaskStateBackend implementation
// (, task/v1 design/§2.3).
//
// Meta operations ride the task service REST surface: the service's typed
// tasks row is the write authority , the protocol meta.json document's
// opaque residual (tasks[] plan nodes, execution identity, task_notifications,
// task_origin, reply_route, handoff fields, submission fields, ...) lives in
// tasks.metadata_json. The controller never decomposes the document beyond
// the typed-field overlay below — it sends the document verbatim to
// (PUT /internal/v1/tasks/{id}/meta) and rebuilds the document from
// "metadata_json residual + typed row fields" on read-back, so round-trip
// stability holds regardless of how much of the document the service mirrors
// into typed columns.
//
// Candidate-blob operations stay on OSS: content-addressed report/spec bytes
// are shared across rounds (c) row-lineage fact) and are unaffected by
// the R1 cutover, so the blob face is the unchanged file backend over the
// same storage client.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// ErrProjectRefUnresolved marks a protocol task document whose project_id
// does not resolve to a service project_uid (uid, project key, or alias). It
// is a caller error (400), never a silent cross-namespace write: writing the
// raw key as project_uid would land the task in a different identity space
// than the project row and its ACL.
var ErrProjectRefUnresolved = errors.New("taskstate: project reference does not resolve")

// ErrProjectRefAmbiguous marks a project reference that resolves to more than
// one project in the scopes the caller may address (for example the same
// project_key in the global and a team namespace). The bridge fails closed
// with a typed 409 instead of guessing which row the task belongs to.
var ErrProjectRefAmbiguous = errors.New("taskstate: project reference is ambiguous")

// R1Dependencies carries the task-service REST dependencies the r1 backend
// needs beyond object storage . Wired once in app.go where the taskforge
// client already exists (the same client the taskforge gateway and the
// reconcile closure use — identical credentials, no second secret).
type R1Dependencies struct {
	// Client is the signed task-service HTTP client (nil = unwired).
	Client *taskforge.Client
	// Audience scopes v1 claims to the service module.
	Audience string
}

// r1TaskStateBackend maps the five TaskStateBackend primitives onto the R1
// service. The version token is tasks.version rendered as a base-10 string
// (task/v1 design CAS alignment); the token is opaque to protocol handlers.
type r1TaskStateBackend struct {
	client   func() *taskforge.Client
	audience string
	oss      oss.StorageClient
	blobs    *fileTaskStateBackend // blob face: unchanged OSS semantics
}

func newR1TaskStateBackend(deps *R1Dependencies, sc oss.StorageClient) *r1TaskStateBackend {
	return &r1TaskStateBackend{
		client:   func() *taskforge.Client { return deps.Client },
		audience: deps.Audience,
		oss:      sc,
		blobs:    newFileTaskStateBackend(sc),
	}
}

// r1TypedFields is the row-field overlay applied on document reconstruction.
// Row fields win over residual fields (the row is the write authority);
// empty row fields never inject keys into the document (round-trip
// byte-stability of the residual face).
type r1TypedFields struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	TaskKind     string `json:"task_kind"`
	TeamID       string `json:"team_id"`
	MainTaskID   string `json:"main_task_id"`
	SubmissionID string `json:"submission_id"`
	ResultStatus string `json:"result_status"`
	// The row's project/assignee columns carry the coordination identity:
	// a service-authoritative task document resolves project_id and
	// assigned_to from the row, not from a file-mode meta.json.
	ProjectUID string `json:"project_uid"`
	AssigneeID string `json:"assignee_id"`
	Version    int64  `json:"version"`
}

// r1ReconstructDocument rebuilds the protocol meta.json document from the
// row: the metadata_json residual is the base, typed row fields are overlaid
// under their protocol names. The mapping is deliberately minimal — only
// fields whose protocol name plainly corresponds to the row column; everything
// else stays in the residual untouched.
func r1ReconstructDocument(residual json.RawMessage, f r1TypedFields) ([]byte, error) {
	doc := map[string]any{}
	if len(residual) > 0 && string(residual) != "null" {
		if err := json.Unmarshal(residual, &doc); err != nil {
			return nil, fmt.Errorf("taskstate: r1 metadata_json residual is not a JSON object: %w", err)
		}
	}
	overlay := map[string]any{
		"task_id":       f.ID,
		"status":        f.Status,
		"title":         f.Title,
		"spec":          f.Description, // protocol document key for the row's description
		"task_kind":     f.TaskKind,
		"team_id":       f.TeamID,
		"main_task_id":  f.MainTaskID,
		"submission_id": f.SubmissionID,
		// Coordination identity keys (service-authoritative task document).
		"project_id":    f.ProjectUID,
		"assigned_to":   f.AssigneeID,
		"result_status": f.ResultStatus,
	}
	for k, v := range overlay {
		if v != "" {
			doc[k] = v
		}
	}
	return json.Marshal(doc)
}

func (b *r1TaskStateBackend) claims() taskforge.Claims {
	return taskforge.Claims{
		ActorType: taskforge.ActorSystem,
		ActorID:   "controller-task-state",
		Audience:  b.audience,
		IssuedAt:  time.Now().Unix(),
	}
}

// taskIDFromKey extracts the task id from the protocol meta key form
// teams/{storageTeam}/shared/tasks/{id}/meta.json (the only key form the
// protocol handlers pass to the backend).
func taskIDFromKey(key string) (string, error) {
	if path.Base(key) != "meta.json" {
		return "", fmt.Errorf("taskstate: r1 backend expects a task meta key (.../shared/tasks/{id}/meta.json), got %q", key)
	}
	dir := path.Dir(key)
	id := path.Base(dir)
	// The meta.json directory must sit directly under .../tasks/ so that
	// plan-document keys (.../plans/{id}/meta.json) and truncated keys are
	// rejected instead of parsed into a bogus task id.
	if id == "" || id == "." || path.Base(path.Dir(dir)) != "tasks" {
		return "", fmt.Errorf("taskstate: r1 backend cannot parse task id from key %q", key)
	}
	return id, nil
}

func (b *r1TaskStateBackend) ReadTask(ctx context.Context, key string) ([]byte, string, error) {
	id, err := taskIDFromKey(key)
	if err != nil {
		return nil, "", err
	}
	c := b.client()
	resp, err := c.Do(ctx, b.claims(), http.MethodGet, "/internal/v1/tasks/"+id, nil, nil)
	if err != nil {
		return nil, "", fmt.Errorf("taskstate: r1 read %s: %w", id, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("taskstate: r1 read %s: body: %w", id, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", os.ErrNotExist
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("taskstate: r1 read %s: %s: %s", id, resp.Status, strings.TrimSpace(string(body)))
	}
	var row struct {
		MetadataJSON json.RawMessage `json:"metadata_json"`
		r1TypedFields
	}
	if err := json.Unmarshal(body, &row); err != nil {
		return nil, "", fmt.Errorf("taskstate: r1 read %s: decode: %w", id, err)
	}
	data, err := r1ReconstructDocument(row.MetadataJSON, row.r1TypedFields)
	if err != nil {
		return nil, "", fmt.Errorf("taskstate: r1 read %s: %w", id, err)
	}
	return data, strconv.FormatInt(row.Version, 10), nil
}

// ListTaskDocs serves the recovery discovery face from the service's task
// rows : one GET /internal/v1/tasks?team_id=<team>. An empty teamID
// omits the filter (global scope); the caller keeps only team-less rows,
// matching the shared/tasks/ key form. Each row reconstructs its protocol
// document exactly as ReadTask does; Version is tasks.version rendered as a
// base-10 string.
func (b *r1TaskStateBackend) ListTaskDocs(ctx context.Context, teamID string) ([]TaskDocRef, error) {
	q := url.Values{}
	if teamID != "" {
		q.Set("team_id", teamID)
	}
	c := b.client()
	resp, err := c.Do(ctx, b.claims(), http.MethodGet, "/internal/v1/tasks", q, nil)
	if err != nil {
		return nil, fmt.Errorf("taskstate: r1 list %q: %w", teamID, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("taskstate: r1 list %q: body: %w", teamID, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("taskstate: r1 list %q: %s: %s", teamID, resp.Status, strings.TrimSpace(string(body)))
	}
	var list struct {
		Tasks []struct {
			MetadataJSON json.RawMessage `json:"metadata_json"`
			r1TypedFields
		} `json:"tasks"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("taskstate: r1 list %q: decode: %w", teamID, err)
	}
	refs := []TaskDocRef{}
	for i := range list.Tasks {
		row := list.Tasks[i]
		if teamID == "" && row.TeamID != "" {
			// The global scope enumerates only team-less rows; team rows are
			// already covered by their own teams/{team}/... prefix listing.
			continue
		}
		key := "shared/tasks/" + row.ID + "/meta.json"
		if row.TeamID != "" {
			key = "teams/" + row.TeamID + "/shared/tasks/" + row.ID + "/meta.json"
		}
		data, err := r1ReconstructDocument(row.MetadataJSON, row.r1TypedFields)
		if err != nil {
			return nil, fmt.Errorf("taskstate: r1 list %q: row %s: %w", teamID, row.ID, err)
		}
		refs = append(refs, TaskDocRef{Key: key, Data: data, Version: strconv.FormatInt(row.Version, 10)})
	}
	return refs, nil
}

// r1ConflictKind classifies a 409 response body from the service's task
// routes. The meta-commit path answers two structurally different 409s:
// "conflict_version" (problem+json, detail carries the version mismatch -
// the CAS failure) and "conflict" (plain JSON, message carries
// "no legal edge ..." - the status change is not a contract-table edge).
// The in_progress -> completed edge is deliberately outside the contract
// table (; TestContractFileSync pins the table), so it lands in the
// second class and is routed to the service-side complete action below.
func r1ConflictKind(body []byte) string {
	var p struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(body, &p) != nil {
		return ""
	}
	switch {
	case p.Code == "conflict_version":
		return "version"
	case strings.Contains(p.Message, "no legal edge in_progress -> completed") || strings.Contains(p.Detail, "no legal edge in_progress -> completed"):
		return "complete-edge"
	default:
		return "other"
	}
}

// r1RowVersion extracts the tasks.version field from a service row view
// (the 200/201 task bodies carry the full toView row, version included).
func r1RowVersion(body []byte) (string, error) {
	var row struct {
		Version int64 `json:"version"`
	}
	if err := json.Unmarshal(body, &row); err != nil {
		return "", err
	}
	return strconv.FormatInt(row.Version, 10), nil
}

func (b *r1TaskStateBackend) CommitTaskMeta(ctx context.Context, key string, next []byte, expectedVersion string) (string, error) {
	id, err := taskIDFromKey(key)
	if err != nil {
		return "", err
	}
	headers := http.Header{}
	if expectedVersion != "" {
		// If-Match = the tasks.version token ReadTask returned (base-10 string);
		// the service compares it against the row's current version and answers
		// 409 on mismatch (never a blind write).
		headers.Set("If-Match", expectedVersion)
	}
	c := b.client()
	resp, err := c.DoWithHeaders(ctx, b.claims(), http.MethodPut, "/internal/v1/tasks/"+id+"/meta", nil, next, headers)
	if err != nil {
		return "", fmt.Errorf("taskstate: r1 commit %s: %w", id, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("taskstate: r1 commit %s: body: %w", id, err)
	}
	switch {
	case resp.StatusCode == http.StatusConflict:
		switch r1ConflictKind(body) {
		case "complete-edge":
			// the service-side complete action is the authority for
			// in_progress -> completed (report required; result_status SUCCESS
			// rides the row's result fields). Run the action, then re-commit
			// the document residual - the document's status field now equals
			// the row's, so the meta path accepts it as a plain residual write.
			return b.r1CompleteThenCommit(ctx, id, next, expectedVersion)
		default:
			// Version mismatch or any other 409 class: reload-and-retry for
			// the protocol flow (same sentinel as the pre-fix behavior).
			return "", ErrTaskVersionConflict
		}
	case resp.StatusCode == http.StatusNotFound:
		return "", fmt.Errorf("taskstate: r1 commit %s: task row not found", id)
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		v, verr := r1RowVersion(body)
		if verr != nil {
			return "", fmt.Errorf("taskstate: r1 commit %s: response version: %w", id, verr)
		}
		return v, nil
	default:
		return "", fmt.Errorf("taskstate: r1 commit %s: %s: %s", id, resp.Status, strings.TrimSpace(string(body)))
	}
}

// r1CompleteThenCommit is the two-step completion of the R1 backend.
// Step 1 runs the service-side complete action (row in_progress -> completed;
// the final report rides the row's result fields, result_status SUCCESS).
// Step 2 commits the protocol document's residual fields (task_completion
// receipt, file registry, notification intents, operation history) against
// the post-action row version - the document's status field now matches the
// row's status, so the meta path accepts it without an edge.
//
// If step 1 conflicts (the row moved since the flow's read, or a retry after
// a partial failure lands on an already-completed row), the operation
// reports ErrTaskVersionConflict. The protocol flow's retry loop re-reads
// and re-runs, and the re-run converges: row still in_progress -> the action
// is re-attempted; row already completed -> the plain meta commit accepts
// the document (status unchanged) and the residual lands directly.
func (b *r1TaskStateBackend) r1CompleteThenCommit(ctx context.Context, id string, next []byte, expectedVersion string) (string, error) {
	var nd struct {
		Summary string `json:"summary"`
	}
	if json.Unmarshal(next, &nd) != nil || strings.TrimSpace(nd.Summary) == "" {
		return "", fmt.Errorf("taskstate: r1 complete %s: completion document carries no final report (summary field)", id)
	}
	c := b.client()
	headers := http.Header{}
	if expectedVersion != "" {
		headers.Set("If-Match", expectedVersion)
	}
	resp, err := c.DoWithHeaders(ctx, b.claims(), http.MethodPost, "/internal/v1/tasks/"+id+"/complete", nil, jsonBody(map[string]any{"report": nd.Summary}), headers)
	if err != nil {
		return "", fmt.Errorf("taskstate: r1 complete %s: %w", id, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("taskstate: r1 complete %s: body: %w", id, err)
	}
	switch resp.StatusCode {
	case http.StatusConflict, http.StatusNotFound:
		return "", ErrTaskVersionConflict
	case http.StatusOK:
		afterVersion, verr := r1RowVersion(body)
		if verr != nil {
			return "", fmt.Errorf("taskstate: r1 complete %s: response version: %w", id, verr)
		}
		h2 := http.Header{}
		h2.Set("If-Match", afterVersion)
		resp2, err := c.DoWithHeaders(ctx, b.claims(), http.MethodPut, "/internal/v1/tasks/"+id+"/meta", nil, next, h2)
		if err != nil {
			return "", fmt.Errorf("taskstate: r1 complete %s: residual commit: %w", id, err)
		}
		defer resp2.Body.Close()
		body2, err := io.ReadAll(resp2.Body)
		if err != nil {
			return "", fmt.Errorf("taskstate: r1 complete %s: residual commit body: %w", id, err)
		}
		if resp2.StatusCode == http.StatusConflict {
			return "", ErrTaskVersionConflict
		}
		if resp2.StatusCode < 200 || resp2.StatusCode >= 300 {
			return "", fmt.Errorf("taskstate: r1 complete %s: residual commit: %s: %s", id, resp2.Status, strings.TrimSpace(string(body2)))
		}
		v2, verr := r1RowVersion(body2)
		if verr != nil {
			return "", fmt.Errorf("taskstate: r1 complete %s: residual commit version: %w", id, verr)
		}
		return v2, nil
	default:
		return "", fmt.Errorf("taskstate: r1 complete %s: %s: %s", id, resp.Status, strings.TrimSpace(string(body)))
	}
}

// ExistsTask probes service-row presence, ENFORCING the team attribution
// embedded in the key. The file backend's probe is team-scoped by
// construction (the object key contains the team prefix and the object can
// only exist where it was written); the service row store is global (one
// row per task id), so an id-only probe would hit on EVERY team-prefix
// candidate and key resolution would always end "ambiguous_task". A record
// "exists at key" iff the row exists AND row.team_id matches the team
// prefix of the key (teams/<team>/shared/tasks/<id>/meta.json); the
// global-scope key (shared/tasks/<id>/meta.json, no team segment) hits
// iff the row is itself team-less (row.team_id == "") — mirroring the
// file backend, where the global object and each team's object are
// distinct keys.
func (b *r1TaskStateBackend) ExistsTask(ctx context.Context, key string) (bool, error) {
	id, err := taskIDFromKey(key)
	if err != nil {
		return false, err
	}
	resp, err := b.client().Do(ctx, b.claims(), http.MethodGet, "/internal/v1/tasks/"+id, nil, nil)
	if err != nil {
		return false, fmt.Errorf("taskstate: r1 exists %s: %w", id, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, fmt.Errorf("taskstate: r1 exists %s: body: %w", id, err)
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		return false, nil
	case http.StatusOK:
		team := ""
		if idx := strings.Index(key, "teams/"); idx >= 0 {
			rest := key[idx+len("teams/"):]
			if slash := strings.Index(rest, "/"); slash >= 0 {
				team = rest[:slash]
			}
		}
		var row struct {
			TeamID string `json:"team_id"`
		}
		if jerr := json.Unmarshal(body, &row); jerr != nil {
			return false, fmt.Errorf("taskstate: r1 exists %s: row view: %w", id, jerr)
		}
		return row.TeamID == team, nil
	default:
		return false, fmt.Errorf("taskstate: r1 exists %s: %s", id, resp.Status)
	}
}
func (b *r1TaskStateBackend) CreateTaskMeta(ctx context.Context, key string, data []byte) (string, error) {
	id, err := taskIDFromKey(key)
	if err != nil {
		return "", err
	}
	// Extract the typed fields from the protocol document; the WHOLE document
	// also goes to metadata_json so the service-side residual is complete no
	// matter which fields it mirrors into typed columns.
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("taskstate: r1 create %s: document is not a JSON object: %w", id, err)
	}
	req := map[string]any{"id": id}
	for rowKey, docKey := range map[string]string{
		"title": "title", "description": "spec", "status": "status",
		"task_kind": "task_kind", "team_id": "team_id",
		"main_task_id": "main_task_id", "submission_id": "submission_id",
		"parent_task_id": "parent_task_id",
	} {
		if v, ok := doc[docKey]; ok {
			if s, isStr := v.(string); isStr && s != "" {
				req[rowKey] = s
			}
		}
	}
	// The protocol document's project/room identity must travel as explicit
	// typed fields: the service create path validates the parent Task in the
	// same project, and a task-room origin (planned execution) does not infer
	// the project from the room binding. Without these the planned execution
	// create fails with 400 parent_not_found (dispatch stuck pending).
	//
	// The document's project_id is a legacy address (project key or old id),
	// not necessarily the service project_uid (R3: project_uid is a 26-char
	// ULID, project_key is the readable key). Resolve it to the canonical uid
	// BEFORE writing project_uid so the task row, ACL and admission all share
	// one namespace; an unresolved ref fails closed (ErrProjectRefUnresolved,
	// mapped to 400) instead of silently landing as project_uid=<key>. The
	// caller's original address is kept in the residual as legacy_project_key.
	c := b.client()
	projectRef := ""
	if v, ok := doc["project_id"].(string); ok {
		projectRef = strings.TrimSpace(v)
	}
	rawDoc := data
	if projectRef != "" {
		projectUID, rerr := c.ResolveProjectRef(ctx, b.claims(), projectRef)
		if rerr != nil {
			if taskforge.HTTPStatus(rerr) == http.StatusConflict {
				return "", fmt.Errorf("%w: project %q: %v", ErrProjectRefAmbiguous, projectRef, rerr)
			}
			return "", fmt.Errorf("%w: project %q: %v", ErrProjectRefUnresolved, projectRef, rerr)
		}
		req["project_uid"] = projectUID
		if projectUID != projectRef {
			doc["legacy_project_key"] = projectRef
			encoded, merr := json.Marshal(doc)
			if merr != nil {
				return "", fmt.Errorf("taskstate: r1 create %s: residual: %w", id, merr)
			}
			rawDoc = encoded
		}
	}
	// Explicit standalone is the only way a project-less task is accepted by
	// the service now; preserve the protocol flag on the typed create request.
	if v, ok := doc["standalone"].(bool); ok && v {
		req["standalone"] = true
	}
	if v, ok := doc["room_id"].(string); ok && v != "" {
		req["room_id"] = v
	}
	// The planned execution document carries assigned_to; the service typed
	// assignee columns are the worker-recovery discovery filter, so they must
	// be part of the create request (a metadata-only assignment is invisible to
	// the worker and ends in RecoveryConflict).
	if v, ok := doc["assigned_to"].(string); ok && strings.TrimSpace(v) != "" {
		req["assignee_id"] = strings.TrimSpace(v)
		// External worker-capable assignees carry the explicit type; managed
		// Workers keep the legacy default.
		assigneeType := "worker"
		if at, ok := doc["assignee_type"].(string); ok && strings.TrimSpace(at) != "" {
			assigneeType = strings.TrimSpace(at)
		}
		req["assignee_type"] = assigneeType
	}
	// json.RawMessage (not []byte) keeps the document as embedded JSON;
	// a bare []byte would marshal as a base64 string and corrupt the
	// service-side residual.
	req["metadata_json"] = json.RawMessage(rawDoc)
	resp, err := c.Do(ctx, b.claims(), http.MethodPost, "/internal/v1/tasks", nil, jsonBody(req))
	if err != nil {
		return "", fmt.Errorf("taskstate: r1 create %s: %w", id, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("taskstate: r1 create %s: body: %w", id, err)
	}
	switch {
	case resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK:
		v, verr := r1RowVersion(body)
		if verr != nil {
			return "", fmt.Errorf("taskstate: r1 create %s: response version: %w", id, verr)
		}
		return v, nil
	case resp.StatusCode == http.StatusConflict:
		// create-if-absent: the existing row wins (same sentinel as the file
		// backend's If-None-Match miss).
		return "", ErrTaskVersionConflict
	default:
		return "", fmt.Errorf("taskstate: r1 create %s: %s: %s", id, resp.Status, strings.TrimSpace(string(body)))
	}
}

// jsonBody marshals the request map (the client's Do takes raw bytes).
func jsonBody(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// The blob face is byte-identical to the file backend over the same store.
func (b *r1TaskStateBackend) StoreCandidateBlob(ctx context.Context, key string, data []byte) (bool, string, error) {
	return b.blobs.StoreCandidateBlob(ctx, key, data)
}

func (b *r1TaskStateBackend) ReadBlob(ctx context.Context, key string) ([]byte, error) {
	return b.blobs.ReadBlob(ctx, key)
}
