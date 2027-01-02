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
//
// Field coverage is the full protocol-facing column set served by the
// service taskView: the file backend's meta.json carries these values, the
// service extracts them from the commit body into typed columns (so they no
// longer live in metadata_json), and the r1 read path must put them back or
// the two backends stop being interchangeable (task-cli-protocol §5: the
// file backend and the future database backend must pass the same tests;
// upstream #2095 reads the raw persist sub-object from the document).
type r1TypedFields struct {
	ID                 string          `json:"id"`
	ProjectUID         string          `json:"project_uid"`
	ParentTaskID       string          `json:"parent_task_id"`
	ExecutingTeamID    string          `json:"executing_team_id"`
	TaskKind           string          `json:"task_kind"`
	TeamID             string          `json:"team_id"`
	MainTaskID         string          `json:"main_task_id"`
	ScopeType          string          `json:"scope_type"`
	ScopeID            string          `json:"scope_id"`
	Title              string          `json:"title"`
	Description        string          `json:"description"`
	Status             string          `json:"status"`
	ResultStatus       string          `json:"result_status"`
	Priority           int             `json:"priority"`
	AssigneeType       string          `json:"assignee_type"`
	AssigneeID         string          `json:"assignee_id"`
	CreatorType        string          `json:"creator_type"`
	CreatorID          string          `json:"creator_id"`
	BlockedReason      string          `json:"blocked_reason"`
	SubmissionID       string          `json:"submission_id"`
	AcceptanceRef      string          `json:"acceptance_ref"`
	CancelReason       string          `json:"cancel_reason"`
	ReplacementTaskID  string          `json:"replacement_task_id"`
	CancelledAt        string          `json:"cancelled_at"`
	DecisionStatus     string          `json:"decision_status"`
	LeaseHolderType    string          `json:"lease_holder_type"`
	LeaseHolderID      string          `json:"lease_holder_id"`
	LeaseUntil         string          `json:"lease_until"`
	Attempt            int64           `json:"attempt"`
	Version            int64           `json:"version"`
	CreatedAt          string          `json:"created_at"`
	UpdatedAt          string          `json:"updated_at"`
	RetryOfTaskID      string          `json:"retry_of_task_id"`
	SourceEventID      string          `json:"source_event_id"`
	FinalRecipientType string          `json:"final_recipient_type"`
	FinalRecipientID   string          `json:"final_recipient_id"`
	DispatchAgentID    string          `json:"dispatch_agent_id"`
	ReviewStatus       string          `json:"review_status"`
	ReviewRound        int             `json:"review_round"`
	MaxReviewRounds    int             `json:"max_review_rounds"`
	Reviewers          json.RawMessage `json:"reviewers"`
	// PersistJSON is the raw stored watch (service column persist_json);
	// Persist is the derived view. Prefer the raw value for round-trip
	// fidelity; fall back to the derived view for services that predate the
	// persist_json field.
	PersistJSON json.RawMessage `json:"persist_json"`
	Persist     json.RawMessage `json:"persist"`
}

// r1ReconstructDocument rebuilds the protocol meta.json document from the
// row: the metadata_json residual is the base, typed row fields are overlaid
// under their protocol names. The mapping mirrors the controller's
// file-backend document keys (task_id/spec/project_id/assigned_to + the
// typed column names); every other key stays in the residual untouched.
func r1ReconstructDocument(residual json.RawMessage, f r1TypedFields) ([]byte, error) {
	doc := map[string]any{}
	if len(residual) > 0 && string(residual) != "null" {
		if err := json.Unmarshal(residual, &doc); err != nil {
			return nil, fmt.Errorf("taskstate: r1 metadata_json residual is not a JSON object: %w", err)
		}
	}
	overlay := map[string]string{
		"task_id":       f.ID,
		"status":        f.Status,
		"title":         f.Title,
		"spec":          f.Description, // protocol document key for the row's description
		"task_kind":     f.TaskKind,
		"team_id":       f.TeamID,
		"main_task_id":  f.MainTaskID,
		"submission_id": f.SubmissionID,
		// Coordination identity keys (service-authoritative task document).
		"project_id":           f.ProjectUID,
		"assigned_to":          f.AssigneeID,
		"result_status":        f.ResultStatus,
		"parent_task_id":       f.ParentTaskID,
		"executing_team_id":    f.ExecutingTeamID,
		"scope_type":           f.ScopeType,
		"scope_id":             f.ScopeID,
		"assignee_type":        f.AssigneeType,
		"creator_type":         f.CreatorType,
		"creator_id":           f.CreatorID,
		"blocked_reason":       f.BlockedReason,
		"acceptance_ref":       f.AcceptanceRef,
		"cancel_reason":        f.CancelReason,
		"replacement_task_id":  f.ReplacementTaskID,
		"decision_status":      f.DecisionStatus,
		"lease_holder_type":    f.LeaseHolderType,
		"lease_holder_id":      f.LeaseHolderID,
		"retry_of_task_id":     f.RetryOfTaskID,
		"source_event_id":      f.SourceEventID,
		"final_recipient_type": f.FinalRecipientType,
		"final_recipient_id":   f.FinalRecipientID,
		"dispatch_agent_id":    f.DispatchAgentID,
		"review_status":        f.ReviewStatus,
	}
	for k, v := range overlay {
		if v != "" {
			doc[k] = v
		}
	}
	if f.Priority != 0 {
		doc["priority"] = f.Priority
	}
	if f.Attempt != 0 {
		doc["attempt"] = f.Attempt
	}
	if f.ReviewRound != 0 {
		doc["review_round"] = f.ReviewRound
	}
	if f.MaxReviewRounds != 0 {
		doc["max_review_rounds"] = f.MaxReviewRounds
	}
	if len(f.PersistJSON) > 0 && string(f.PersistJSON) != "null" {
		doc["persist"] = f.PersistJSON
	} else if len(f.Persist) > 0 && string(f.Persist) != "null" {
		doc["persist"] = f.Persist
	}
	if len(f.Reviewers) > 0 && string(f.Reviewers) != "null" {
		doc["reviewers"] = f.Reviewers
	}
	// Time columns: taskView renders time.Time (zero value serializes as
	// 0001-01-01T00:00:00Z despite omitempty); only non-zero row values may
	// overlay the document.
	for k, v := range map[string]string{
		"created_at":   f.CreatedAt,
		"updated_at":   f.UpdatedAt,
		"cancelled_at": f.CancelledAt,
		"lease_until":  f.LeaseUntil,
	} {
		if v != "" && !strings.HasPrefix(v, "0001-01-01") {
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
	next = r1DocumentPersist(next)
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

// r1DocumentPersist normalizes the protocol document for the r1 meta commit.
// The controller state backend always commits a whole document rebuilt from
// ReadTask, so an absent "persist" key means the caller cleared the watch
// (SetPersist mode=off calls clearPersist, which deletes the key). The
// service meta commit reads an absent key as "unchanged" (direct PUT /meta
// never changes persist, upstream #2095 parity) and only clears on an
// explicit null, so the r1 backend spells the clear out explicitly. Documents
// that already carry the key are sent unchanged. A non-object document is
// returned as-is; the service rejects it with its own validation error.
func r1DocumentPersist(next []byte) []byte {
	var doc map[string]json.RawMessage
	if json.Unmarshal(next, &doc) != nil || doc == nil {
		return next
	}
	if _, ok := doc["persist"]; ok {
		return next
	}
	doc["persist"] = json.RawMessage("null")
	out, err := json.Marshal(doc)
	if err != nil {
		return next
	}
	return out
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
	if v, ok := doc["project_id"].(string); ok && v != "" {
		req["project_uid"] = v
	}
	// The project is optional (A1): a project-less create is accepted by
	// the service without any flag; preserve an explicit standalone flag
	// when the protocol document carries one (legacy materialisation path).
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
		req["assignee_type"] = "worker"
	}
	// json.RawMessage (not []byte) keeps the document as embedded JSON;
	// a bare []byte would marshal as a base64 string and corrupt the
	// service-side residual.
	req["metadata_json"] = json.RawMessage(data)
	c := b.client()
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
