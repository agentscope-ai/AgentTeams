package server

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver; read-only queries here

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/workflow"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ProjectHandler exposes project / workflow data stored in object storage
// (shared/projects/{id}/meta.json) so humans and frontends can inspect and
// (optionally) intervene in agent-orchestrated workflows.
//
// The TeamHarness MCP projectflow/taskflow actions run inside the worker
// process (stdio JSON-RPC), so the Controller cannot call them directly.
// Instead this handler reads the same MinIO objects the workers sync.
//
// Response schema is aligned with LangGraph Graph.to_json() / StateSnapshot
// (MIT License, © LangChain, Inc.) — see the workflow API design doc.

type ProjectHandler struct {
	client        client.Client
	configReader  client.Reader
	namespace     string
	oss           oss.StorageClient
	matrix        matrix.Client // for intervention notifications; nil to skip
	taskAssigned  func()        // local queue hint after a durable assignment commit
	recovery      *TaskRecoveryHandler
	coordination  *CoordinationHandler
	taskReconcile TaskReconcileFunc
	signalOutbox  SignalOutboxFunc
	workflowRead  WorkflowReadFunc
	// requireMatrixReady gates task handoff creation on the Team Leader
	// Harness having reported Matrix sync readiness for its current start.
	requireMatrixReady bool
	// Meta cutover (nil reader = legacy behavior).
	taskForgeReader         TaskForgeReader
	taskForgeClaimsAudience string

	// stopMetaWrites is the stop window : while the task module is
	// the write authority, PutTaskMeta refuses every commit with
	// 409/meta_writes_stopped. This line has no legacy project-meta PUT, so
	// the flag only governs the task-meta commit path.
	stopMetaWrites bool

	// taskState is the task/v1 protocol state backend (task/v1 design).
	// NewProjectHandler defaults it to the file backend (the existing OSS
	// meta.json ETag/If-Match CAS logic); NewServer reselects it from
	// AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND at startup.
	taskState TaskStateBackend
}

// TaskSyncSnapshot is the project/task mirror image of one committed meta
// write (task dual write, slice A).
type TaskSyncSnapshot struct {
	ProjectUID string
	ProjectKey string
	Title      string
	TeamID     string
	Status     string
	Tasks      []TaskSyncTask
}

// TaskSyncTask is one task of the mirrored project.
type TaskSyncTask struct {
	TaskID       string
	ParentTaskID string
	Title        string
	AssigneeID   string
	DependsOn    []string
	Status       string
}

// TaskReconcileMismatch is one task whose service parent differs from meta.
type TaskReconcileMismatch struct {
	TaskID        string `json:"task_id"`
	MetaParent    string `json:"meta_parent"`
	ServiceParent string `json:"service_parent"`
}

// TaskReconcileReport is the dry-run meta vs task-module comparison (
// parent reconciliation, slice B).
type TaskReconcileReport struct {
	ProjectUID       string                  `json:"project_uid"`
	InSync           bool                    `json:"in_sync"`
	Expected         int                     `json:"expected"`
	Mirrored         int                     `json:"mirrored"`
	MissingTasks     []string                `json:"missing_tasks,omitempty"`
	ParentMismatches []TaskReconcileMismatch `json:"parent_mismatches,omitempty"`
	ExtraTasks       []string                `json:"extra_tasks,omitempty"`
}

// TaskReconcileFunc runs the read-only reconciliation for one snapshot.
type TaskReconcileFunc func(ctx context.Context, snap TaskSyncSnapshot) (TaskReconcileReport, error)

// SetTaskReconcile installs the task reconciliation hook (nil disables the
// reconcile endpoint with 503).
func (h *ProjectHandler) SetTaskReconcile(fn TaskReconcileFunc) { h.taskReconcile = fn }

// SignalOutboxFunc publishes one controller signal into the task module's
// transactional outbox .
type SignalOutboxFunc func(ctx context.Context, eventKind, projectUID, taskID string, payload map[string]any) error

// SetSignalOutbox installs the outbox mirror hook (nil disables it).
func (h *ProjectHandler) SetSignalOutbox(fn SignalOutboxFunc) { h.signalOutbox = fn }

// ReconcileProjectMeta is the dry-run endpoint comparing a project meta image
// with the task module rows (missing tasks / parent mismatches / extra rows).
func (h *ProjectHandler) ReconcileProjectMeta(w http.ResponseWriter, r *http.Request) {
	if h.taskReconcile == nil {
		writeError(w, http.StatusServiceUnavailable,
			"taskforge_reconcile_unavailable: task dual write is not configured")
		return
	}
	pwc, failed := h.readProjectWriteContext(w, r)
	if failed {
		return
	}
	data, err := h.oss.GetObject(r.Context(), pwc.key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read project meta: "+err.Error())
		return
	}
	meta := projectMetaFromCommit(data, r.PathValue("id"))
	if meta == nil {
		writeError(w, http.StatusInternalServerError, "decode project meta for reconcile")
		return
	}
	report, err := h.taskReconcile(r.Context(), taskSyncSnapshot(meta))
	if err != nil {
		writeError(w, http.StatusBadGateway, "taskforge_reconcile_failed: "+err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, report)
}

// taskSyncSnapshot projects one committed meta image onto the mirror payload.
func taskSyncSnapshot(meta *projectMeta) TaskSyncSnapshot {
	snap := TaskSyncSnapshot{
		ProjectUID: meta.ProjectID, ProjectKey: meta.ProjectID,
		Title: meta.Title, TeamID: meta.TeamID, Status: meta.Status,
		Tasks: make([]TaskSyncTask, 0, len(meta.Tasks)),
	}
	for _, t := range meta.Tasks {
		snap.Tasks = append(snap.Tasks, TaskSyncTask{
			TaskID: t.TaskID, ParentTaskID: t.ParentTaskID, Title: t.Title,
			AssigneeID: t.AssignedTo, DependsOn: append([]string(nil), t.DependsOn...),
			Status: t.Status,
		})
	}
	return snap
}

// projectMetaFromCommit decodes a raw meta commit into the tolerant meta model
// so the task mirror sees the task list (the raw commit path otherwise only
// knows the project id).
func projectMetaFromCommit(body []byte, fallbackID string) *projectMeta {
	var meta projectMeta
	if err := json.Unmarshal(body, &meta); err != nil {
		return nil
	}
	if meta.ProjectID == "" {
		meta.ProjectID = fallbackID
	}
	return &meta
}

// DBWorkflowNode/DBWorkflowEdge/DBWorkflowView are the task-module DB
// projection of a project workflow (read cutover).
type DBWorkflowNode struct {
	NodeKey string
	Title   string
	Status  string
}

type DBWorkflowEdge struct {
	From string
	To   string
}

type DBWorkflowView struct {
	InstanceID string
	Status     string
	// Version is the service workflow_instances version counter (
	// consistency anchor; surfaced as X-Workflow-Version).
	Version int64
	Nodes   []DBWorkflowNode
	Edges   []DBWorkflowEdge
}

// WorkflowReadFunc reads the DB projection; an error means "fall back to
// meta" (keeps meta as the fallback path).
type WorkflowReadFunc func(ctx context.Context, projectUID string) (*DBWorkflowView, error)

// SetWorkflowRead installs the read-cutover hook (nil disables it).
func (h *ProjectHandler) SetWorkflowRead(fn WorkflowReadFunc) { h.workflowRead = fn }

// TaskForgeReader serves the service-backed reads (detail cutover)
// and the L1 room bindings (rooms cutover). The handler injects the
// request's claims into ctx before calling; any error (including
// ErrNotFound) means the service did not answer authoritatively and the
// caller falls back to the legacy meta object.
type TaskForgeReader interface {
	GetProjectMeta(ctx context.Context, projectUID string) ([]byte, error)
	GetTaskMeta(ctx context.Context, taskID string) ([]byte, error)
	GetProjectRooms(ctx context.Context, projectUID string) ([]byte, error)
	PutProjectRoom(ctx context.Context, projectUID string, body []byte) (int, []byte, error)
	DeleteProjectRoom(ctx context.Context, projectUID, roomID string) (int, []byte, error)
	GetProjectEvents(ctx context.Context, projectUID string, limit int, cursor string) ([]byte, error)
	// GetProjectHistory reads the service-plane lifecycle history (C①
	// new feature). A 200 (including an honest empty list) is authoritative;
	// any error means the service did not answer and the caller falls back to
	// the legacy OSS history/ directory.
	GetProjectHistory(ctx context.Context, projectUID string) ([]byte, error)
}

// SetTaskForgeReader installs the Meta-cutover reader (nil disables
// it). claimsAudience scopes the v1 claims derived from the caller.
func (h *ProjectHandler) SetTaskForgeReader(r TaskForgeReader, claimsAudience string) {
	h.taskForgeReader = r
	h.taskForgeClaimsAudience = claimsAudience
}

// SetStopMetaWrites enables the stop window on task meta commits .
func (h *ProjectHandler) SetStopMetaWrites(stop bool) { h.stopMetaWrites = stop }

// SetMetaWritePolicy is the policy setter kept for compatibility with the
// test surface. This line has no dual-write mirror, so
// dualWriteRequired is accepted and ignored.
func (h *ProjectHandler) SetMetaWritePolicy(dualWriteRequired, stopMetaWrites bool) {
	_ = dualWriteRequired
	h.stopMetaWrites = stopMetaWrites
}

// NewProjectHandler creates a handler reading project state from object storage.
func NewProjectHandler(c client.Client, namespace string, o oss.StorageClient, m ...matrix.Client) *ProjectHandler {
	h := &ProjectHandler{client: c, configReader: c, namespace: namespace, oss: o}
	// The file backend resolves its storage client at call time (h.oss) so
	// the task-state path and the handler's keep-direct h.oss surface always
	// address the same store — including fault-injection tests that swap
	// h.oss after construction. In production h.oss never changes, so this
	// is a no-op indirection.
	h.taskState = newLiveFileTaskStateBackend(func() oss.StorageClient { return h.oss })
	if len(m) > 0 {
		h.matrix = m[0]
	}
	return h
}

// writeProjectStorageError maps a storage-layer error to its HTTP form on
// the projects API, mirroring the human files API's unified storage mapping
// (writeStorageError / writeStorageUnavailable in human_files_handler.go):
// oss.ErrStorageUnavailable means the object store could not answer at all
// (connection fault, transport timeout, HTTP 5xx) — the object's state is
// unknown — so the caller must get the stable 503 storage_unavailable body
// ("retry later") and never absence (404 — a sync client would delete its
// local copy, the failure mode) or a server fault (500). Every other
// error keeps the endpoint's original status and message, so no non-
// availability semantics change.
func writeProjectStorageError(w http.ResponseWriter, err error, status int, message string) {
	if errors.Is(err, oss.ErrStorageUnavailable) {
		writeStorageUnavailable(w)
		return
	}
	httputil.WriteError(w, status, message)
}

// --- internal model (mirrors meta.json, tolerant to extra fields) ---

type projectMeta struct {
	ProjectID    string `json:"project_id"`
	Title        string `json:"title"`
	Status       string `json:"status"`
	PlanType     string `json:"plan_type"`
	TeamID       string `json:"team_id"`
	Mode         string `json:"mode"`
	DispatchMode string `json:"dispatch_mode,omitempty"`
	RoomID       string `json:"room_id,omitempty"`
	// ProjectRoomID is the legacy-generation meta field for the
	// project's own room (28-真实语料-字段级分析 §4.4; import mapping
	// project_room_id → project_rooms role=project is_primary=1). JSON
	// tolerated the field forever without reading it; the rooms rail now
	// consumes it read-only as a compatibility source (kind "project";
	// room_id wins on duplicate room ids).
	ProjectRoomID       string            `json:"project_room_id,omitempty"`
	Source              string            `json:"source,omitempty"`
	Tasks               []projectTaskMeta `json:"tasks"`
	Loop                *loopMeta         `json:"loop,omitempty"`
	Requester           string            `json:"requester,omitempty"`
	RequesterReport     map[string]any    `json:"requester_report,omitempty"`
	ReplyRoute          map[string]any    `json:"reply_route,omitempty"`
	RequesterReplyRoute map[string]any    `json:"requester_reply_route,omitempty"`
	SourceRoomID        string            `json:"source_room_id,omitempty"`
	// human-intervention audit fields (written by the lifecycle write API;
	// tolerated by json.Unmarshal when absent, and passed through here so
	// consumers can show who paused/resumed and why).
	UpdatedBy   string `json:"updated_by,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
	PauseReason string `json:"pause_reason,omitempty"`
	// AuditSeq is the project's committed-operation revision (id_rule v1.2):
	// a monotonically increasing counter advanced by markAuditFields on every
	// committed intervention write. It is the persistent identity of a
	// committed operation — two distinct operations never share a seq even
	// when they land in the same wall-clock second and would otherwise write
	// byte-identical state (same-actor pause→resume→pause with the same
	// reason). It is hashed into the signal event id, which is what keeps
	// same-second repeats distinct while a retry of the same operation
	// (same seq, same bytes) re-lands on the same id. Always serialized (no
	// omitempty) so the field is a stable part of the stored bytes.
	AuditSeq int `json:"audit_seq"`
	// Control-action audit ledger (dual ledger, audit side): one entry per
	// control action (pause/resume/replan/cancel/complete), ok or error.
	// Written by the same meta write as the intervention itself; capped at
	// controlActionsLimit with the dropped count preserved.
	ControlActions               []controlActionEntry `json:"controlActions,omitempty"`
	ControlActionsTruncatedCount int                  `json:"controlActionsTruncatedCount,omitempty"`
}

type projectTaskMeta struct {
	TaskID       string                    `json:"task_id"`
	RevisionOf   string                    `json:"revision_of,omitempty"`
	ParentTaskID string                    `json:"parent_task_id,omitempty"`
	Title        string                    `json:"title"`
	AssignedTo   string                    `json:"assigned_to"`
	Spec         string                    `json:"spec,omitempty"`
	DependsOn    []string                  `json:"depends_on"`
	Status       string                    `json:"status"`
	Cancellation *taskCancellationDecision `json:"cancellation,omitempty"`
}

// taskCancellationDecision is written into the project node before TaskMeta.
// It lets a retry validate the original human decision when the project write
// succeeded but the following TaskMeta write failed.
type taskCancellationDecision struct {
	SubmissionID      string `json:"submission_id,omitempty"`
	Reason            string `json:"reason"`
	ReplacementTaskID string `json:"replacement_task_id,omitempty"`
	CancelledAt       string `json:"cancelled_at"`
}

type loopMeta struct {
	Goal              string            `json:"goal"`
	StopCondition     string            `json:"stop_condition"`
	IterationTemplate string            `json:"iteration_template,omitempty"`
	CurrentIteration  int               `json:"current_iteration"`
	MaxIterations     int               `json:"max_iterations"`
	Status            string            `json:"status"`
	PauseSources      []string          `json:"pause_sources,omitempty"`
	Tasks             []projectTaskMeta `json:"tasks,omitempty"`
	History           []json.RawMessage `json:"history,omitempty"`
	// Extra keeps the loop keys this struct does not model. A project
	// write must round-trip the durable loop block byte-for-byte — the
	// worker-side pause veto (pause_sources, and any future field) is
	// owned by the loop endpoints and the worker gate
	// (_loop_pause_state), so dropping an unmodeled key here would
	// silently clear state only the worker side understands (#1402).
	Extra map[string]json.RawMessage `json:"-"`
}

// loopModeled is loopMeta without its custom JSON methods, so
// json.Unmarshal/Marshal on it cannot recurse into them.
type loopModeled loopMeta

// loopModeledKeys is the set of JSON keys the loopMeta struct models,
// derived from the struct tags: a field added to the struct must never
// also survive in Extra (that would emit the key twice), and drift in
// the other direction would silently drop it.
var loopModeledKeys = func() map[string]bool {
	set := make(map[string]bool)
	typ := reflect.TypeOf(loopMeta{})
	for i := 0; i < typ.NumField(); i++ {
		tag := typ.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		if name := strings.Split(tag, ",")[0]; name != "" {
			set[name] = true
		}
	}
	return set
}()

// UnmarshalJSON decodes the modeled fields and keeps every unmodeled key
// verbatim in Extra, so project writes preserve the loop block.
func (m *loopMeta) UnmarshalJSON(data []byte) error {
	var modeled loopModeled
	if err := json.Unmarshal(data, &modeled); err != nil {
		return err
	}
	*m = loopMeta(modeled)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for key, value := range raw {
		if !loopModeledKeys[key] {
			if m.Extra == nil {
				m.Extra = make(map[string]json.RawMessage)
			}
			m.Extra[key] = value
		}
	}
	return nil
}

// MarshalJSON emits the modeled fields (struct order, exactly as before)
// followed by the Extra keys sorted, with their stored bytes verbatim.
// With no Extra keys the output is byte-identical to the plain struct
// marshal, so stored JSON stays byte-stable for unchanged input.
func (m loopMeta) MarshalJSON() ([]byte, error) {
	base, err := json.Marshal(loopModeled(m))
	if err != nil {
		return nil, err
	}
	if len(m.Extra) == 0 {
		return base, nil
	}
	keys := make([]string, 0, len(m.Extra))
	for key := range m.Extra {
		if !loopModeledKeys[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return base, nil
	}
	// A struct marshal is always an object: append the extra keys before
	// the closing brace.
	out := make([]byte, 0, len(base)+16*len(keys))
	out = append(out, base[:len(base)-1]...)
	// "{}" is the empty object; any other base already carries fields, so
	// the first extra key needs a separator.
	hasBase := len(base) > 2
	for i, key := range keys {
		quoted, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		if hasBase || i > 0 {
			out = append(out, ',')
		}
		out = append(out, quoted...)
		out = append(out, ':')
		out = append(out, m.Extra[key]...)
	}
	out = append(out, '}')
	return out, nil
}

// loopPaused reports whether the loop block holds a pause source,
// mirroring the worker-side _loop_pause_state veto: while any
// pause_sources entry is non-empty (after trimming), dispatch stays
// blocked even if the project itself is active.
func loopPaused(loop *loopMeta) bool {
	if loop == nil {
		return false
	}
	for _, source := range loop.PauseSources {
		if strings.TrimSpace(source) != "" {
			return true
		}
	}
	return false
}

// --- workflow response (LangGraph-aligned) ---

type workflowResponse struct {
	ProjectID       string              `json:"project_id"`
	Title           string              `json:"title"`
	Status          string              `json:"status"`
	PlanType        string              `json:"plan_type"`
	TeamID          string              `json:"team_id"`
	Mode            string              `json:"mode"`
	Source          string              `json:"source,omitempty"`
	Nodes           []workflowNode      `json:"nodes"`
	Edges           []workflowEdge      `json:"edges"`
	Next            []string            `json:"next"`
	Interrupts      []workflowInterrupt `json:"interrupts"`
	Values          *workflowValues     `json:"values,omitempty"`
	Loop            *loopMeta           `json:"loop,omitempty"`
	Requester       string              `json:"requester,omitempty"`
	RequesterReport map[string]any      `json:"requester_report,omitempty"`
	ReplyRoute      map[string]any      `json:"reply_route,omitempty"`
	SourceRoomID    string              `json:"source_room_id,omitempty"`
	// ProjectRoomID is the project's collaboration room (meta.json room_id,
	// written by TeamHarness start_project). It is the authoritative
	// project↔room key for UI navigation (workbench project→rooms rail);
	// SourceRoomID is the intake/DM room where the task was submitted and
	// the two are distinct rooms. omitempty: projects created before the
	// TeamHarness write the field have no room yet, and consumers must treat
	// absence as "no authoritative room" (honest fallback), not an error.
	ProjectRoomID string `json:"project_room_id,omitempty"`
	// TasksDetail is populated only when ?includeTasks=true; otherwise it is
	// omitted so the default workflow response stays lightweight.
	TasksDetail []taskDetail `json:"tasks_detail,omitempty"`
	// human-intervention audit fields.
	UpdatedBy   string `json:"updated_by,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
	PauseReason string `json:"pause_reason,omitempty"`

	// INT-8: projection freshness. The view is computed on demand from the
	// filesync mirror, so ProjectionAgeMs (now - newest mirror mtime among
	// the objects actually read) is the observable for mirror lag (#1391).
	// 0 means no anchor could be read (all stats failed); IsStale compares
	// the age against env PROJECTION_STALE_MS (default 30000 ms).
	ProjectionAgeMs int64 `json:"projection_age_ms"`
	IsStale         bool  `json:"is_stale"`
}

// workflowValues is the current state summary (LangGraph StateSnapshot.values
// analog): project-level fields plus a per-status task count.
type workflowValues struct {
	ProjectID string         `json:"project_id"`
	Title     string         `json:"title"`
	Status    string         `json:"status"`
	PlanType  string         `json:"plan_type"`
	TeamID    string         `json:"team_id"`
	Mode      string         `json:"mode"`
	TaskCount map[string]int `json:"task_count"`
}

type workflowNode struct {
	ID           string `json:"id"`
	ParentTaskID string `json:"parent_task_id,omitempty"`
	Name         string `json:"name"`
	Status       string `json:"status"`
	Assignee     string `json:"assignee,omitempty"`
}

type workflowEdge struct {
	Source      string `json:"source"`
	Target      string `json:"target"`
	Conditional bool   `json:"conditional"`
}

type workflowInterrupt struct {
	ID    string `json:"id"`
	Value string `json:"value"`
	// ActionRequest mirrors the LangChain Agent Inbox HumanInterrupt model:
	// the action a human can take on this interrupt (e.g. resume a paused
	// project). Consumers render a button/action from it; the actual write
	// goes to the lifecycle write endpoints.
	ActionRequest *interruptActionRequest `json:"action_request,omitempty"`
	// Config mirrors HumanInterruptConfig: which response kinds the
	// interrupt supports. For a paused project, allow_accept = the human can
	// resume it.
	Config *interruptConfig `json:"config,omitempty"`
	// Description is a human-readable explanation of the interrupt.
	Description string `json:"description,omitempty"`
}

type interruptActionRequest struct {
	Action string         `json:"action"`
	Args   map[string]any `json:"args,omitempty"`
}

type interruptConfig struct {
	AllowIgnore  bool `json:"allow_ignore"`
	AllowRespond bool `json:"allow_respond"`
	AllowEdit    bool `json:"allow_edit"`
	AllowAccept  bool `json:"allow_accept"`
}

// taskDetail is the per-task detail payload returned when
// ?includeTasks=true. It surfaces TaskMeta (shared/tasks/{id}/meta.json)
// fields that are not part of the project-level tasks[] node summary: the
// spec path, submission summary/result status, deliverables list and result
// path. TaskMeta is written by TeamHarness taskflow (delegate_task creates
// spec.md + meta.json, submit_task adds summary/result_status/deliverables/
// result_path) and pushed to shared storage via _sync_task. Reads stay in the
// project's owning scope and never fall back across team/global boundaries.
type taskDetail struct {
	TaskID       string `json:"task_id"`
	ParentTaskID string `json:"parent_task_id,omitempty"`
	RoomID       string `json:"room_id,omitempty"`
	SourceRoomID string `json:"source_room_id,omitempty"`
	ProjectID    string `json:"project_id,omitempty"`
	Status       string `json:"status,omitempty"`
	SpecPath     string `json:"spec_path,omitempty"`
	AssignedTo   string `json:"assigned_to,omitempty"`
	Summary      string `json:"summary,omitempty"`
	ResultStatus string `json:"result_status,omitempty"`
	Deliverables []any  `json:"deliverables,omitempty"`
	ResultPath   string `json:"result_path,omitempty"`
	CancelReason string `json:"cancel_reason,omitempty"`
	SubmissionID string `json:"submission_id,omitempty"`
	// History carries the task's transition audit trail, passed through
	// from the task meta (written by the TeamHarness transition engine).
	History []taskTransition `json:"history,omitempty"`
}

// taskTransition is one auditable task state change recorded in the task
// meta `history` array. The allowed transitions are defined by the shared
// fixture plugins/teamharness/contracts/task-transitions.json, which both
// the Python write side and these Go tests load as the single source of
// truth.
type taskTransition struct {
	Ts     string `json:"ts"`
	From   string `json:"from"`
	To     string `json:"to"`
	Action string `json:"action"`
	Actor  string `json:"actor,omitempty"`
	Note   string `json:"note,omitempty"`
	// Seq is the writer-persisted per-task sequence number: unique per
	// task, stable across the 50-entry cap truncation. Zero for pre-seq
	// legacy entries (they order by ts + position only).
	Seq int64 `json:"seq,omitempty"`
}

// parseTaskHistory converts the task meta `history` array into the typed
// audit trail. Malformed entries are skipped, never surfaced as an error:
// the detail endpoints degrade gracefully (the node summary stays).
func parseTaskHistory(value any) []taskTransition {
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	var out []taskTransition
	for _, entry := range list {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		t := taskTransition{
			Ts:     str(m["ts"]),
			From:   str(m["from"]),
			To:     str(m["to"]),
			Action: str(m["action"]),
			Actor:  str(m["actor"]),
			Note:   str(m["note"]),
		}
		// JSON numbers decode as float64; absent seq (legacy entries)
		// stays 0.
		if f, ok := m["seq"].(float64); ok {
			t.Seq = int64(f)
		}
		// A lifecycle record must carry both a timestamp (so it can be
		// ordered) and an action (so it is a real event). "from" stays
		// optional: the "create" event has no prior state (from == "") and
		// must still surface in the history (#1230 inspection contract).
		if t.Ts == "" || t.Action == "" {
			continue
		}
		out = append(out, t)
	}
	return out
}

// taskInspection is the node-level inspection payload: the task's graph node
// plus its TaskMeta, transition history, and a trace hint for deep-linking
// into a tracing backend (worker entry spans are tagged with
// agentteams.project.id / agentteams.task.id).
type taskInspection struct {
	taskDetail
	Dependencies []string      `json:"dependencies,omitempty"`
	Trace        taskTraceHint `json:"trace,omitempty"`
}

// taskTraceHint is a tracing-backend filter hint: project_id / task_id are
// the values to match against the span attributes agentteams.project.id /
// agentteams.task.id, which worker entry spans already carry. No URL is
// constructed here: the tracing backend is deployment-specific.
type taskTraceHint struct {
	ProjectID string `json:"project_id"`
	TaskID    string `json:"task_id"`
}

// normalizeTaskStatus maps ProjectMeta task status to the frontend-friendly
// enum: pending | delegated | in-progress | completed | revision | blocked.
//
// Project task nodes are updated by TeamHarness taskflow through their full
// lifecycle (server.py _update_project_task): planned (create/plan_dag) →
// assigned (delegate_task) → in_progress (ack_task) → submitted (submit_task)
// → completed/revision (accept_task_result), plus cancelled (cancel_task).
func normalizeTaskStatus(status string) string {
	switch status {
	case "planned", "":
		return "pending"
	case "assigned":
		return "delegated"
	case "in_progress", "submitted":
		return "in-progress"
	case "completed":
		return "completed"
	case "revision":
		return "revision"
	case "blocked", "cancelled":
		return "blocked"
	default:
		return "pending"
	}
}

// --- prefix resolution ---

// teamProjectPrefixes returns the MinIO prefixes that hold project metadata.
// Team members sync shared/ to teams/{team}/shared/, standalone agents use the
// global shared/ prefix (see sync.py and runtime_config.go SharedPrefix).
//
// The storage prefix uses TeamSpec.EffectiveTeamName (spec.teamName when set,
// else the Team CR name) — the same value EnsureTeamStorage uses. However
// workers resolve their team from the Worker API response (resp.Team = CR
// name), so when spec.teamName differs from the CR name we enumerate BOTH
// prefixes to tolerate the mismatch. The second return maps CR name →
// effective team name for TeamLeader scoping.
func (h *ProjectHandler) teamProjectPrefixes(ctx context.Context) ([]string, map[string]string, error) {
	var teams v1beta1.TeamList
	if err := h.client.List(ctx, &teams, client.InNamespace(h.namespace)); err != nil {
		return nil, nil, err
	}
	prefixes := make([]string, 0, len(teams.Items)+1)
	crToEffective := make(map[string]string, len(teams.Items))
	seen := map[string]bool{}
	for i := range teams.Items {
		effective := teams.Items[i].Spec.EffectiveTeamName(teams.Items[i].Name)
		crToEffective[teams.Items[i].Name] = effective
		for _, name := range []string{effective, teams.Items[i].Name} {
			prefix := "teams/" + name + "/shared/projects/"
			if !seen[prefix] {
				seen[prefix] = true
				prefixes = append(prefixes, prefix)
			}
		}
	}
	prefixes = append(prefixes, "shared/projects/")
	return prefixes, crToEffective, nil
}

// metaKeyFromListResult builds the full object key (relative to the storage
// prefix) for a project's meta.json from an mc ls child entry.
//
// oss.ListObjects runs `mc ls <prefix>` and returns the bare child names —
// project directories end with "/" (e.g. "demo-project-001/"). The meta.json
// lives one level below, so the full key is prefix + dir + "meta.json".
func metaKeyFromListResult(prefix, child string) (string, bool) {
	if !strings.HasSuffix(child, "/") {
		return "", false
	}
	return prefix + child + "meta.json", true
}

// projectMatch is one project id resolved at a specific storage prefix.
type projectMatch struct {
	meta *projectMeta
	team string
	key  string
	// etag is the object's content hash at read time (from the stat that
	// immediately follows the GetObject). Write endpoints use it for the
	// conditional write — the read version is bound to the write.
	etag string
}

// resolveProjectMeta locates and reads a project's meta.json across the given
// prefixes and returns ALL matches (deduplicated by owning team). Project ids
// are only unique per worker workspace upstream, so two teams may hold the
// same id; handlers turn 1 match into a resolved project and >1 matches into
// a 409 asking for an explicit ?team= qualifier (never a silent first-match
// that would hide one team's project).
//
// teamFilter narrows the scan to one team's prefix (the ?team= query param).
// Scoped callers (team leader / L2 human) additionally see only matches for
// teams they may access; a scoped caller whose team shares the id is served
// their own team's project without ambiguity.
//
// prefixes must come from teamProjectPrefixes so callers that also need the
// crToEffective map (e.g. for access checks) can share a single K8s List call
// instead of paying two round-trips per request.
func (h *ProjectHandler) resolveProjectMeta(ctx context.Context, projectID string, prefixes []string, teamFilter string, caller *authpkg.CallerIdentity, crToEffective map[string]string) ([]projectMatch, error) {
	var matches []projectMatch
	seenTeam := map[string]bool{}
	accessible := callerAccessiblePrefixes(caller, crToEffective)
	for _, prefix := range prefixes {
		if teamFilter != "" && teamFromPrefix(prefix) != teamFilter {
			continue
		}
		if accessible != nil && !accessible[prefix] {
			continue
		}
		children, err := h.oss.ListObjects(ctx, prefix)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			key, ok := metaKeyFromListResult(prefix, child)
			if !ok || child != projectID+"/" {
				continue
			}
			data, err := h.oss.GetObject(ctx, key)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue // project dir exists but meta.json not yet written
				}
				return nil, err
			}
			var meta projectMeta
			if err := json.Unmarshal(data, &meta); err != nil {
				// meta.json is written non-atomically upstream (write_text);
				// a crash can leave truncated JSON. Treat as not found for
				// this prefix and keep scanning rather than 500.
				continue
			}
			team := teamFromPrefix(prefix)
			if meta.TeamID == "" {
				meta.TeamID = team
			}
			// The same team may be reachable under both its CR name and its
			// effective name (teamProjectPrefixes emits both); dedupe by the
			// team recorded in the meta so one project never looks like two.
			if seenTeam[meta.TeamID] {
				continue
			}
			seenTeam[meta.TeamID] = true
			// The ETag is computed from the bytes actually returned by
			// GetObject (MinIO single-part ETag == MD5 of content). This
			// binds the version to the READ ITSELF: a Worker write between
			// the read and the conditional write changes the remote ETag
			// away from this value and the If-Match fails. Never empty when
			// the read succeeded — fail closed, no unconditional fallback.
			matches = append(matches, projectMatch{meta: &meta, team: team, key: key, etag: contentETag(data)})
		}
	}
	return matches, nil
}

// resolveSingleProject applies the 0/1/many resolution of resolveProjectMeta
// and writes the corresponding error responses. Returns (meta, team, true)
// when exactly one match was resolved.
func (h *ProjectHandler) resolveSingleProject(w http.ResponseWriter, matches []projectMatch) (*projectMeta, string, bool) {
	match, ok := h.resolveSingleProjectMatch(w, matches)
	if !ok {
		return nil, "", false
	}
	return match.meta, match.team, true
}

// resolveSingleProjectMatch applies the same 0/1/many resolution but returns
// the whole match (including the storage key), so handlers that need to
// derive sibling paths (e.g. the project history/ directory) can do so.
func (h *ProjectHandler) resolveSingleProjectMatch(w http.ResponseWriter, matches []projectMatch) (*projectMatch, bool) {
	switch len(matches) {
	case 0:
		httputil.WriteError(w, http.StatusNotFound, "project not found")
		return nil, false
	case 1:
		return &matches[0], true
	default:
		httputil.WriteError(w, http.StatusConflict, "project id is ambiguous across teams; retry with ?team=")
		return nil, false
	}
}

// teamFromPrefix extracts the team name from a project prefix, or "" for the
// global shared/ prefix.
func teamFromPrefix(prefix string) string {
	if strings.HasPrefix(prefix, "teams/") {
		parts := strings.SplitN(prefix, "/", 3)
		if len(parts) == 3 {
			return parts[1]
		}
	}
	return ""
}

// checkProjectAccess performs the handler-side team check for scoped readers
// (team leaders and L2 humans). They may only access projects owned by their
// team(s) (team-scoped prefix). Global projects and other teams' projects are
// denied.
//
// caller.Team is the legacy single Team CR name; caller.Teams is the L2 human
// multi-team set (Human CR accessibleTeams, CR names). crToEffective
// translates each to the effective storage team name (spec.teamName may
// differ from the CR name), so both the CR name and the effective name match.
func (h *ProjectHandler) checkProjectAccess(caller *authpkg.CallerIdentity, team string, crToEffective map[string]string) error {
	if caller == nil || (caller.Role != authpkg.RoleTeamLeader && caller.Role != authpkg.RoleHuman) {
		return nil
	}
	teams := caller.Teams
	if len(teams) == 0 && caller.Team != "" {
		teams = []string{caller.Team}
	}
	for _, t := range teams {
		eff := t
		if mapped, ok := crToEffective[t]; ok && mapped != "" {
			eff = mapped
		}
		if eff == team {
			return nil
		}
	}
	return &accessDeniedError{msg: "team-leader cannot access project outside team " + caller.Team}
}

// callerAccessiblePrefixes expands a scoped reader's accessible teams (legacy
// single Team or L2 human multi-team set) into the set of project prefixes
// they may read. Projects live under the effective storage name
// (TeamSpec.EffectiveTeamName via EnsureTeamStorage), so each accessible CR
// name maps to its effective prefix; an unresolvable team falls back to its
// own name.
func callerAccessiblePrefixes(caller *authpkg.CallerIdentity, crToEffective map[string]string) map[string]bool {
	if caller == nil || (caller.Role != authpkg.RoleTeamLeader && caller.Role != authpkg.RoleHuman) {
		return nil
	}
	teams := caller.Teams
	if len(teams) == 0 && caller.Team != "" {
		teams = []string{caller.Team}
	}
	out := make(map[string]bool, len(teams))
	for _, t := range teams {
		eff := t
		if mapped, ok := crToEffective[t]; ok && mapped != "" {
			eff = mapped
		}
		out["teams/"+eff+"/shared/projects/"] = true
	}
	return out
}

// A worker's token carries Team CR names; storage uses EffectiveTeamName.
func callerMatchesStorageTeam(caller *authpkg.CallerIdentity, team string, crToEffective map[string]string) bool {
	if team == "" {
		return false
	}
	if caller.TeamMatches(team) {
		return true
	}
	for crName, effective := range crToEffective {
		if effective == team && caller.TeamMatches(crName) {
			return true
		}
	}
	return false
}

type accessDeniedError struct{ msg string }

func (e *accessDeniedError) Error() string { return e.msg }

// --- handlers ---

// GET /api/v1/projects
func (h *ProjectHandler) ListProjects(w http.ResponseWriter, r *http.Request) {
	h.listProjects(w, r, false)
}

// ListTasks lists Task-owned plans and legacy Project graphs in the same team scope.
func (h *ProjectHandler) ListTasks(w http.ResponseWriter, r *http.Request) {
	h.listProjects(w, r, true)
}

func (h *ProjectHandler) listProjects(w http.ResponseWriter, r *http.Request, tasksOnly bool) {
	caller := authpkg.CallerFromContext(r.Context())
	teamFilter := r.URL.Query().Get("team")

	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "list projects: resolve prefixes", err)
		return
	}
	if tasksOnly {
		if effective := crToEffective[teamFilter]; effective != "" {
			teamFilter = effective
		}
	}

	type projectSummary struct {
		ProjectID string `json:"project_id"`
		Title     string `json:"title"`
		Status    string `json:"status"`
		PlanType  string `json:"plan_type"`
		TeamID    string `json:"team_id"`
		Mode      string `json:"mode"`
		// UpdatedAt surfaces projectMeta.UpdatedAt (written by the lifecycle
		// write API) so list consumers can sort by real activity time. Empty
		// for projects never touched by a lifecycle write — consumers fall
		// back to their own heuristics (omitempty keeps the payload unchanged
		// for such projects).
		UpdatedAt string `json:"updated_at,omitempty"`
	}
	projects := make([]projectSummary, 0)
	tasks := make([]teamTask, 0)
	skippedProjects := 0
	seen := map[string]bool{}

	// Team leaders (legacy single-team SA or L2 human multi-team) only scan
	// their accessible prefixes. The caller's Teams are Team CR names;
	// crToEffective expands to the effective storage names too.
	accessible := callerAccessiblePrefixes(caller, crToEffective)

	// collect all candidate keys first, then fetch meta.json concurrently.
	// Each GetObject is a separate mc subprocess, so N projects would
	// otherwise pay N process spawns serially. A small worker pool collapses
	// that to ~ceil(N/concurrency) rounds.
	type candidate struct {
		prefix string
		key    string
	}
	var cands []candidate
	for _, prefix := range prefixes {
		if accessible != nil && !accessible[prefix] {
			continue
		}
		// ?team= filter: skip prefixes that cannot hold the requested team
		// before hitting OSS (O2). teamFromPrefix("shared/projects/") is ""
		// and standalone projects only match when no filter is set — identical
		// to the meta-level filter below, so this is a pure early-exit.
		if teamFilter != "" && teamFromPrefix(prefix) != teamFilter {
			continue
		}
		children, err := h.oss.ListObjects(r.Context(), prefix)
		if err != nil {
			// The store may not have answered at all (oss.ErrStorageUnavailable):
			// the candidate set is then unknown, not empty — 503, never 500.
			writeProjectStorageError(w, err, http.StatusInternalServerError, "list projects: "+err.Error())
			return
		}
		for _, child := range children {
			key, ok := metaKeyFromListResult(prefix, child)
			if !ok {
				continue
			}
			cands = append(cands, candidate{prefix: prefix, key: key})
		}
	}

	const listConcurrency = 8
	type result struct {
		candidate
		data []byte
		err  error
	}
	results := make([]result, len(cands))
	sem := make(chan struct{}, listConcurrency)
	var wg sync.WaitGroup
	for i, c := range cands {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, c candidate) {
			defer wg.Done()
			defer func() { <-sem }()
			data, err := h.oss.GetObject(r.Context(), c.key)
			results[i] = result{candidate: c, data: data, err: err}
		}(i, c)
	}
	wg.Wait()

	// storeDown flips when any per-object meta read hit a store-availability
	// fault (oss.ErrStorageUnavailable): every unread project's state is
	// then unknown, not absent, so the list must not report it as missing.
	storeDown := false
	for _, res := range results {
		if res.err != nil {
			skippedProjects++
			if errors.Is(res.err, os.ErrNotExist) {
				continue // project dir without meta.json yet; skip, not 500
			}
			// a single project read failure must not fail the whole
			// list (one bad/transient object would 500 everything else);
			// per-object data failures are skipped like malformed meta.
			// Exception: a store-availability fault means the store did not
			// answer at all — the unread meta.json's state is unknown, and a
			// list that omits it would read as "absent" (the failure mode
			// oss.ErrStorageUnavailable exists to prevent). List-level
			// failures (ListObjects above) and per-object faults alike
			// answer 503 storage_unavailable; the flag makes the whole list
			// fail closed below.
			if errors.Is(res.err, oss.ErrStorageUnavailable) {
				storeDown = true
			}
			continue
		}
		var meta projectMeta
		if err := json.Unmarshal(res.data, &meta); err != nil {
			skippedProjects++
			continue // skip malformed meta instead of failing the whole list
		}
		if meta.ProjectID == "" {
			skippedProjects++
			continue
		}
		team := teamFromPrefix(res.prefix)
		if meta.TeamID == "" {
			meta.TeamID = team
		}
		// Project ids are only unique per worker workspace upstream; two teams
		// may hold the same id. Dedupe by (team, project_id) so both appear
		// (disambiguated by team_id) instead of one hiding the other.
		if seen[meta.TeamID+"\x00"+meta.ProjectID] {
			continue
		}
		seen[meta.TeamID+"\x00"+meta.ProjectID] = true
		// Optional ?team= filter (mirrors ListWorkers). Team leaders are
		// already scoped by their own prefix; standalone projects have an
		// empty team and are only matched when no filter is set.
		if teamFilter != "" && meta.TeamID != teamFilter {
			continue
		}
		if tasksOnly {
			for _, task := range projectTraceTasks(&meta) {
				tasks = append(tasks, teamTask{projectTaskMeta: task, ProjectID: meta.ProjectID, TeamID: meta.TeamID})
			}
		}
		projects = append(projects, projectSummary{
			ProjectID: meta.ProjectID,
			Title:     meta.Title,
			Status:    meta.Status,
			PlanType:  meta.PlanType,
			TeamID:    meta.TeamID,
			Mode:      meta.Mode,
			UpdatedAt: meta.UpdatedAt,
		})
	}

	if storeDown {
		// At least one meta.json read never got a semantic response: the
		// list's contents are unprovable, so it answers retry-later
		// instead of a 200 whose shorter body reads as deletion.
		writeStorageUnavailable(w)
		return
	}

	// Deterministic ordering across prefixes.
	sort.Slice(projects, func(i, j int) bool { return projects[i].ProjectID < projects[j].ProjectID })
	if tasksOnly {
		tasks, err = h.appendMainTasks(r.Context(), tasks, prefixes, accessible, teamFilter)
		if err != nil {
			writeError(w, 503, "task index unavailable")
			return
		}
		sort.Slice(tasks, func(i, j int) bool {
			return tasks[i].TeamID+"/"+tasks[i].ProjectID+"/"+tasks[i].TaskID < tasks[j].TeamID+"/"+tasks[j].ProjectID+"/"+tasks[j].TaskID
		})
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"tasks": tasks, "total": len(tasks), "complete": skippedProjects == 0, "skipped_projects": skippedProjects})
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{"projects": projects, "total": len(projects)})
}

// GET /api/v1/projects/{id}/workflow
func (h *ProjectHandler) GetProjectWorkflow(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "project id is required")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	includeTasks := r.URL.Query().Get("includeTasks") == "true"
	format := r.URL.Query().Get("format")
	teamFilter := r.URL.Query().Get("team")

	// L1 workflow cutover: service-first, 404-fallback-legacy (same
	// shape as the Meta cutover). The service row doubles as the
	// existence probe and the data source: its residual metadata fields
	// (tasks/loop/room_id/source_room_id/plan_type/status) unmarshal onto
	// the legacy projectMeta shape and buildWorkflow renders them exactly
	// like the legacy snapshot path. X-Workflow-Source: service marks a
	// service-row response; on ErrNotFound the request falls through to
	// the legacy chain below, byte-identical to the pre-change behavior.
	if h.taskForgeReader != nil && caller != nil {
		ctx := taskforge.WithClaims(r.Context(), taskForgeClaims(caller, r, h.taskForgeClaimsAudience))
		svc, rerr := h.taskForgeReader.GetProjectMeta(ctx, projectID)
		if rerr == nil {
			var doc struct {
				ProjectUID   string            `json:"project_uid"`
				ProjectKey   string            `json:"project_key"`
				OwnerTeamID  string            `json:"owner_team_id"`
				Name         string            `json:"name"`
				Status       string            `json:"status"`
				RoomID       string            `json:"room_id"`
				SourceRoomID string            `json:"source_room_id"`
				PlanType     string            `json:"plan_type"`
				Tasks        []projectTaskMeta `json:"tasks"`
				Loop         *loopMeta         `json:"loop"`
			}
			if json.Unmarshal(svc, &doc) != nil {
				slog.Warn("D1 L1 workflow cutover: undecodable service row; falling back to legacy workflow", "project", projectID)
			} else {
				meta := projectMeta{
					ProjectID:    doc.ProjectUID,
					Title:        doc.Name,
					Status:       doc.Status,
					PlanType:     doc.PlanType,
					TeamID:       doc.OwnerTeamID,
					RoomID:       doc.RoomID,
					SourceRoomID: doc.SourceRoomID,
					Tasks:        doc.Tasks,
					Loop:         doc.Loop,
				}
				if meta.ProjectID == "" {
					meta.ProjectID = doc.ProjectKey
				}
				if format == "mermaid" {
					resp := h.buildWorkflow(&meta, meta.TeamID, false, time.Time{})
					snap := workflow.Snapshot{Next: resp.Next}
					snap.Nodes = make([]workflow.Node, len(resp.Nodes))
					for i, n := range resp.Nodes {
						snap.Nodes[i] = workflow.Node{ID: n.ID, Name: n.Name, Status: n.Status, Assignee: n.Assignee}
					}
					snap.Edges = make([]workflow.Edge, len(resp.Edges))
					for i, e := range resp.Edges {
						snap.Edges[i] = workflow.Edge{Source: e.Source, Target: e.Target, Conditional: e.Conditional}
					}
					w.Header().Set("X-Workflow-Source", "service")
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					w.WriteHeader(http.StatusOK)
					fmt.Fprint(w, workflow.RenderMermaid(&snap))
					return
				}
				if format != "" {
					httputil.WriteError(w, http.StatusBadRequest, fmt.Sprintf("unsupported format %q: allowed: mermaid", format))
					return
				}
				resp := h.buildWorkflow(&meta, meta.TeamID, includeTasks, time.Time{})
				w.Header().Set("X-Workflow-Source", "service")
				httputil.WriteJSON(w, http.StatusOK, resp)
				return
			}
		}
		if !errors.Is(rerr, taskforge.ErrNotFound) {
			slog.Warn("D1 L1 workflow cutover: service read failed; falling back to legacy workflow", "project", projectID, "err", rerr)
		}
	}

	// Single K8s List for both meta resolution and the access check (O1).
	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "get project workflow: resolve prefixes", err)
		return
	}
	matches, err := h.resolveProjectMeta(r.Context(), projectID, prefixes, teamFilter, caller, crToEffective)
	if err != nil {
		// resolveProjectMeta only touches object storage: map a store
		// availability fault to 503 storage_unavailable (state unknown,
		// retry later), keep the 500 for any other error.
		writeProjectStorageError(w, err, http.StatusInternalServerError, "get project workflow: "+err.Error())
		return
	}
	match, ok := h.resolveSingleProjectMatch(w, matches)
	if !ok {
		return
	}
	meta, team := match.meta, match.team
	// hide project existence from scoped callers (L2 / team leader) who
	// do not own this project. resolveProjectMeta scans all prefixes, so a
	// cross-team project is found; returning 403 would let callers enumerate
	// other teams' project ids. Return 404 to hide existence (same as a
	// non-existent id). Admin/Manager (checkProjectAccess returns nil) are
	// unaffected.
	if err := h.checkProjectAccess(caller, team, crToEffective); err != nil {
		if _, ok := err.(*accessDeniedError); ok {
			httputil.WriteError(w, http.StatusNotFound, "project not found")
			return
		}
		httputil.WriteError(w, http.StatusForbidden, err.Error())
		return
	}
	if format == "mermaid" {
		// Pure rendering of the same snapshot (buildWorkflow); per-task
		// TaskMeta is not needed, so includeTasks is ignored.
		resp := h.buildWorkflow(meta, team, false, time.Time{})
		snap := workflow.Snapshot{Next: resp.Next}
		snap.Nodes = make([]workflow.Node, len(resp.Nodes))
		for i, n := range resp.Nodes {
			snap.Nodes[i] = workflow.Node{ID: n.ID, Name: n.Name, Status: n.Status, Assignee: n.Assignee}
		}
		snap.Edges = make([]workflow.Edge, len(resp.Edges))
		for i, e := range resp.Edges {
			snap.Edges[i] = workflow.Edge{Source: e.Source, Target: e.Target, Conditional: e.Conditional}
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, workflow.RenderMermaid(&snap))
		return
	}
	if format != "" {
		httputil.WriteError(w, http.StatusBadRequest, fmt.Sprintf("unsupported format %q: allowed: mermaid", format))
		return
	}

	// INT-8: freshness anchor bound to the snapshot actually read. The
	// anchor stat samples the mirror AFTER the content read, so
	// verifyProjectMetaSnapshot checks the object's current ETag against
	// the read bytes (with one bounded re-read on mismatch) before the
	// anchor — and anything derived from it, e.g. projection_age_ms — is
	// used.
	meta, mtime, servedETag, verified := h.verifyProjectMetaSnapshot(r.Context(), match)
	resp := h.buildWorkflow(meta, team, includeTasks, mtime)
	if r.URL.Query().Get("consistency") == "strong" {
		// Close the bracket: the verifying stat only proves the snapshot
		// was stable at its instant. When storage has moved on, one
		// bounded re-read (verifyProjectMetaSnapshot) is attempted and the
		// bracket checked once more. X-Consistency: strong is set only
		// when a stat confirms storage still holds the exact bytes being
		// served — a failed re-read or an advance racing the re-read
		// serves the content at hand WITHOUT the claim.
		strong := false
		for i := 0; i < 2 && !strong && verified; i++ {
			m2, serr := h.oss.StatMeta(r.Context(), match.key)
			if serr != nil || m2.ETag != servedETag {
				meta, mtime, servedETag, verified = h.verifyProjectMetaSnapshot(r.Context(), match)
				resp = h.buildWorkflow(meta, team, includeTasks, mtime)
				continue
			}
			strong = true
		}
		if strong {
			w.Header().Set("X-Consistency", "strong")
		}
	}

	// read cutover: when enabled and the task module is reachable, serve
	// the graph from the DB projection while keeping every other field from
	// the meta snapshot (UI shape unchanged). DB errors fall back to meta.
	if h.workflowRead != nil {
		uid := meta.ProjectID
		if uid == "" {
			uid = projectID
		}
		if view, err := h.workflowRead(r.Context(), uid); err == nil && view != nil {
			resp.Nodes = make([]workflowNode, 0, len(view.Nodes))
			for _, n := range view.Nodes {
				resp.Nodes = append(resp.Nodes, workflowNode{ID: n.NodeKey, Name: fallbackString(n.Title, n.NodeKey), Status: n.Status})
			}
			resp.Edges = make([]workflowEdge, 0, len(view.Edges))
			for _, e := range view.Edges {
				resp.Edges = append(resp.Edges, workflowEdge{Source: e.From, Target: e.To})
			}
			w.Header().Set("X-Workflow-Source", "db")
			w.Header().Set("X-Workflow-Version", strconv.FormatInt(view.Version, 10))
		} else {
			w.Header().Set("X-Workflow-Source", "meta")
		}
	} else {
		w.Header().Set("X-Workflow-Source", "meta")
	}

	httputil.WriteJSON(w, http.StatusOK, resp)
}

func fallbackString(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

// verifyProjectMetaSnapshot binds the freshness anchor to the project meta
// snapshot actually served.
//
// The anchor StatMeta samples the mirror AFTER resolveProjectMeta's
// GetObject. A filesync mirror advance landing in between makes the anchor
// describe a newer version than the bytes actually read — the round-2
// advanceAt=1 repro: stale content served with a fresh anchor and, on the
// ?consistency=strong path, an unverified X-Consistency: strong header.
//
// Binding the version token to the read itself: the object's current ETag
// (content hash — MinIO single-part ETag == MD5 of content, as in the
// in-memory fake) must equal the ETag computed from the bytes we read
// (match.etag). When it does not, the held snapshot is superseded and one
// bounded re-read is attempted under the same verification (the post-read
// stat's ETag must equal the re-read bytes' own hash). A failed re-read, an
// unparseable re-read, or an advance racing the re-read serves the content
// at hand with NO anchor and verified=false: the response degrades rather
// than claiming freshness it cannot prove — a failed re-read must never be
// reported as strong. When a backend cannot report an ETag the held
// snapshot is assumed current (no re-read), but callers must still obtain a
// positive ETag match before claiming strong consistency.
//
// A stat error degrades to "no anchor" and never fails the request
// (audit.go idiom).
func (h *ProjectHandler) verifyProjectMetaSnapshot(ctx context.Context, match *projectMatch) (*projectMeta, time.Time, string, bool) {
	m, serr := h.oss.StatMeta(ctx, match.key)
	if serr != nil {
		return match.meta, time.Time{}, match.etag, false
	}
	if m.ETag == "" || m.ETag == match.etag {
		return match.meta, m.ModTime, match.etag, true
	}
	// The mirror advanced between the read and the anchor stat: the held
	// snapshot is superseded. One bounded re-read, verified the same way.
	data, gerr := h.oss.GetObject(ctx, match.key)
	if gerr != nil {
		return match.meta, time.Time{}, match.etag, false
	}
	var newMeta projectMeta
	if uerr := json.Unmarshal(data, &newMeta); uerr != nil {
		return match.meta, time.Time{}, match.etag, false
	}
	if newMeta.TeamID == "" {
		newMeta.TeamID = match.team
	}
	reETag := contentETag(data)
	m2, serr := h.oss.StatMeta(ctx, match.key)
	if serr != nil {
		return &newMeta, time.Time{}, reETag, false
	}
	if m2.ETag != "" && m2.ETag != reETag {
		// An advance raced the re-read: serve the fresher re-read bytes,
		// but no anchor can be bound to them.
		return &newMeta, time.Time{}, reETag, false
	}
	return &newMeta, m2.ModTime, reETag, true
}

// buildWorkflow converts project meta into the LangGraph-aligned response.
// When includeTasks is true it additionally reads per-task TaskMeta from
// shared storage and attaches tasks_detail. projectMtime is the StatMeta
// mtime of the project meta object backing this read (zero time = no
// anchor); together with the newest task-meta mtime it drives the
// projection_age_ms / is_stale response fields.
func (h *ProjectHandler) buildWorkflow(meta *projectMeta, team string, includeTasks bool, projectMtime time.Time) *workflowResponse {
	nodes := make([]workflowNode, 0, len(meta.Tasks))
	edges := make([]workflowEdge, 0)
	next := make([]string, 0)
	interrupts := make([]workflowInterrupt, 0)

	// For loop plans the executable graph lives in loop.tasks; otherwise in
	// project.tasks. Mirrors _ready_nodes / _ready_loop_nodes semantics.
	graphTasks := meta.Tasks
	if meta.PlanType == "loop" && meta.Loop != nil {
		graphTasks = meta.Loop.Tasks
	}

	completed := map[string]bool{}
	parents := map[string]bool{}
	for _, t := range graphTasks {
		if t.ParentTaskID != "" {
			parents[t.ParentTaskID] = true
		}
	}
	for _, t := range graphTasks {
		if t.Status == "completed" {
			completed[t.TaskID] = true
		}
		if t.Status == "blocked" || t.Status == "cancelled" {
			interrupts = append(interrupts, workflowInterrupt{ID: t.TaskID, Value: "blocked"})
		}
		nodes = append(nodes, workflowNode{
			ID:           t.TaskID,
			ParentTaskID: t.ParentTaskID,
			Name:         t.Title,
			Status:       normalizeTaskStatus(t.Status),
			Assignee:     t.AssignedTo,
		})
		for _, dep := range t.DependsOn {
			edges = append(edges, workflowEdge{Source: dep, Target: t.TaskID, Conditional: false})
		}
	}

	// Ready nodes: only for active projects (and an active loop); tasks
	// pending/delegated whose dependencies are all completed (mirrors
	// _ready_nodes / _ready_loop_nodes semantics).
	loopBlocked := false
	if meta.Loop != nil {
		if meta.Loop.Status == "completed" || meta.Loop.Status == "blocked" || meta.Loop.Status == "waiting_user" {
			loopBlocked = true
		}
		// The pause veto is independent of the loop status: a loop paused
		// by a human keeps its "running" status but must not dispatch
		// until every pause source is released. Mirrors _ready_loop_nodes,
		// which checks _loop_pause_state before computing ready nodes.
		if !loopBlocked && loopPaused(meta.Loop) {
			loopBlocked = true
		}
	}
	if !loopBlocked && (meta.Status == "" || meta.Status == "active") {
		for _, t := range graphTasks {
			// Mirror upstream _ready_nodes/_ready_loop_nodes exactly: only
			// tasks whose raw status is planned/assigned can be ready.
			// Checking the raw status (not the normalized output) avoids
			// treating "" or unknown statuses as pending — upstream skips
			// those, so a consumer must not see them as executable.
			if parents[t.TaskID] || t.Status != "planned" && t.Status != "assigned" {
				continue
			}
			allDone := true
			for _, dep := range t.DependsOn {
				if !completed[dep] {
					allDone = false
					break
				}
			}
			if allDone {
				next = append(next, t.TaskID)
			}
		}
	}

	// Loop interrupts mirror _ready_loop_nodes: a loop waiting on a human
	// decision or blocked surfaces as an interrupt.
	if meta.Loop != nil {
		if meta.Loop.Status == "waiting_user" {
			interrupts = append(interrupts, workflowInterrupt{ID: "loop", Value: "waiting for human decision"})
		} else if meta.Loop.Status == "blocked" {
			interrupts = append(interrupts, workflowInterrupt{ID: "loop", Value: "blocked"})
		}
	}

	// a paused project is a human interrupt in LangGraph terms — the
	// workflow is suspended awaiting a human decision (resume). Surfacing it
	// as an interrupt (in addition to status=paused) lets consumers show
	// "paused by human" without parsing project status separately. The
	// action_request/config fields align with the LangChain Agent Inbox
	// HumanInterrupt model so a dashboard/plugin can render a "Resume"
	// button directly (lifecycle write endpoint POST /pause|/resume).
	if meta.Status == "paused" {
		interrupt := workflowInterrupt{ID: "project", Value: "paused"}
		interrupt.ActionRequest = &interruptActionRequest{Action: "resume", Args: map[string]any{"project_id": meta.ProjectID}}
		interrupt.Config = &interruptConfig{AllowAccept: true}
		desc := "project is paused"
		if meta.PauseReason != "" {
			desc += ": " + meta.PauseReason
		}
		interrupt.Description = desc
		interrupts = append(interrupts, interrupt)
	}

	// values: current state summary (LangGraph StateSnapshot.values analog).
	taskCount := map[string]int{}
	for _, n := range nodes {
		taskCount[n.Status]++
	}

	// includeTasks: read per-task TaskMeta (shared/tasks/{id}/meta.json)
	// from the same dual-prefix layout as projects and attach tasks_detail.
	// Tasks without a TaskMeta file are skipped (the node summary remains
	// authoritative); per-task read errors are skipped too so one bad task
	// does not fail the whole workflow response.
	var tasksDetail []taskDetail
	var taskMaxMtime time.Time
	if includeTasks {
		tasksDetail, taskMaxMtime = h.readTasksDetail(meta, team)
	}

	// INT-8: freshness from the mirror mtimes of the objects this view used
	// (project meta always; task metas when includeTasks).
	ageMs, isStale := projectionFreshness(projectMtime, taskMaxMtime)

	return &workflowResponse{
		ProjectID:  meta.ProjectID,
		Title:      meta.Title,
		Status:     meta.Status,
		PlanType:   meta.PlanType,
		TeamID:     meta.TeamID,
		Mode:       meta.Mode,
		Source:     meta.Source,
		Nodes:      nodes,
		Edges:      edges,
		Next:       next,
		Interrupts: interrupts,
		Values: &workflowValues{
			ProjectID: meta.ProjectID,
			Title:     meta.Title,
			Status:    meta.Status,
			PlanType:  meta.PlanType,
			TeamID:    meta.TeamID,
			Mode:      meta.Mode,
			TaskCount: taskCount,
		},
		Loop:            meta.Loop,
		Requester:       meta.Requester,
		RequesterReport: meta.RequesterReport,
		ReplyRoute:      meta.ReplyRoute,
		SourceRoomID:    meta.SourceRoomID,
		ProjectRoomID:   legacyProjectRoom(meta),
		TasksDetail:     tasksDetail,
		UpdatedBy:       meta.UpdatedBy,
		UpdatedAt:       meta.UpdatedAt,
		PauseReason:     meta.PauseReason,
		ProjectionAgeMs: ageMs,
		IsStale:         isStale,
	}
}

// legacyProjectRoom returns the project collaboration room for the
// workflow response: the current meta field room_id, falling back to the
// legacy-generation field project_room_id (yellow #30 read-path
// compatibility) when the current field is absent.
func legacyProjectRoom(meta *projectMeta) string {
	if meta.RoomID != "" {
		return meta.RoomID
	}
	return meta.ProjectRoomID
}

// readTasksDetail reads TaskMeta (shared/tasks/{id}/meta.json) for every task
// in the project's graph and returns the detail list in node order.
//
// TaskMeta is read only from the project's owning scope:
// teams/{team}/shared/tasks/{id}/meta.json for team projects, or
// shared/tasks/{id}/meta.json for standalone projects. Reads are concurrent
// (pattern) so N tasks cost ~ceil(N/8) storage rounds instead of N serial
// reads.
func (h *ProjectHandler) readTasksDetail(meta *projectMeta, team string) ([]taskDetail, time.Time) {
	// Collect unique task ids from the graph (project tasks, or loop tasks
	// for loop plans — same set buildWorkflow renders).
	graphTasks := meta.Tasks
	if meta.PlanType == "loop" && meta.Loop != nil {
		graphTasks = meta.Loop.Tasks
	}
	taskIDs := make([]string, 0, len(graphTasks))
	seen := map[string]bool{}
	for _, t := range graphTasks {
		if t.TaskID == "" || seen[t.TaskID] {
			continue
		}
		seen[t.TaskID] = true
		taskIDs = append(taskIDs, t.TaskID)
	}
	if len(taskIDs) == 0 {
		return nil, time.Time{}
	}

	// Candidate TaskMeta keys: the project's owning scope ONLY, via
	// taskMetaKeys — no cross-scope fallback (reviewer feedback: a team
	// project whose TaskMeta is missing must not leak a global TaskMeta for
	// the same task id).
	var keys []string
	for _, id := range taskIDs {
		keys = append(keys, taskMetaKeys(id, team)...)
	}

	const detailConcurrency = 8
	type keyResult struct {
		taskID string
		key    string
		data   []byte
	}
	results := make([]keyResult, len(keys))
	sem := make(chan struct{}, detailConcurrency)
	var wg sync.WaitGroup
	for i, key := range keys {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, taskID, key string) {
			defer wg.Done()
			defer func() { <-sem }()
			data, err := h.oss.GetObject(context.Background(), key)
			if err != nil {
				results[i] = keyResult{taskID: taskID, key: key}
				return
			}
			results[i] = keyResult{taskID: taskID, key: key, data: data}
		}(i, keyForTaskID(key, taskIDs), key)
	}
	wg.Wait()

	// First non-empty match per task id wins (team prefix takes precedence
	// because it is listed first; a task published to the global prefix is a
	// fallback for standalone projects).
	detailByTask := make(map[string]taskDetail, len(taskIDs))
	winningKeys := make(map[string]bool, len(taskIDs))
	for _, res := range results {
		if len(res.data) == 0 {
			continue
		}
		if _, ok := detailByTask[res.taskID]; ok {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal(res.data, &raw); err != nil {
			continue // malformed TaskMeta; keep node summary only
		}
		// Ownership check: TaskMeta must name exactly this project's graph
		// task — both task_id and project_id must match; absent or mismatched
		// fields are rejected, never mixed in.
		if str(raw["task_id"]) != res.taskID || str(raw["project_id"]) != meta.ProjectID {
			continue
		}
		detail := taskDetail{
			TaskID:       str(taskIDFromRaw(raw, res.taskID)),
			RoomID:       str(raw["room_id"]),
			SourceRoomID: str(raw["source_room_id"]),
			Status:       str(raw["status"]),
			SpecPath:     str(raw["spec_path"]),
			AssignedTo:   str(raw["assigned_to"]),
			Summary:      str(raw["summary"]),
			ResultStatus: str(raw["result_status"]),
			ResultPath:   str(raw["result_path"]),
			CancelReason: str(raw["cancel_reason"]),
			SubmissionID: str(raw["submission_id"]),
		}
		if raw["project_id"] != nil {
			detail.ProjectID = str(raw["project_id"])
		}
		if raw["deliverables"] != nil {
			if list, ok := raw["deliverables"].([]any); ok {
				detail.Deliverables = list
			}
		}
		detail.History = parseTaskHistory(raw["history"])
		detailByTask[res.taskID] = detail
		winningKeys[res.key] = true
	}

	// Return in graph order for stable output.
	out := make([]taskDetail, 0, len(taskIDs))
	for _, id := range taskIDs {
		if d, ok := detailByTask[id]; ok {
			for _, t := range graphTasks {
				if t.TaskID == id {
					d.ParentTaskID = t.ParentTaskID
					break
				}
			}
			out = append(out, d)
		}
	}

	// INT-8: freshness anchors — best-effort StatMeta on every task meta the
	// detail actually came from (sequential after the concurrent GetObject
	// phase; stat errors degrade to the remaining anchors, never fail the
	// read).
	var maxMtime time.Time
	for key := range winningKeys {
		if m, err := h.oss.StatMeta(context.Background(), key); err == nil && m.ModTime.After(maxMtime) {
			maxMtime = m.ModTime
		}
	}
	return out, maxMtime
}

// projectionFreshness derives the workflow response freshness fields from
// the mirror mtimes of the objects the view was computed from: the newest
// anchor wins, age is clamped at zero (clock-skew safe), and zero anchors
// (every stat failed) degrade to (0, false).
func projectionFreshness(anchors ...time.Time) (int64, bool) {
	var newest time.Time
	for _, a := range anchors {
		if a.After(newest) {
			newest = a
		}
	}
	if newest.IsZero() {
		return 0, false
	}
	age := time.Since(newest).Milliseconds()
	if age < 0 {
		age = 0
	}
	return age, age > staleThresholdMs()
}

// staleThresholdMs reads PROJECTION_STALE_MS (milliseconds); an invalid or
// non-positive value falls back to the 30s default.
func staleThresholdMs() int64 {
	if v, err := strconv.Atoi(os.Getenv("PROJECTION_STALE_MS")); err == nil && v > 0 {
		return int64(v)
	}
	return 30000
}

// keyForTaskID maps a candidate key back to the task id by extracting the
// directory component after ".../tasks/". All keys are built from taskIDs in
// readTasksDetail, so a simple suffix search is sufficient; if the lookup
// fails the key index order (team-first) still yields the right task id.
func keyForTaskID(key string, taskIDs []string) string {
	for _, id := range taskIDs {
		if strings.Contains(key, "/tasks/"+id+"/") {
			return id
		}
	}
	return ""
}

// GetTaskInspection serves node-level state for one task.
//
// GET /api/v1/projects/{id}/tasks/{taskId}
//
// Aggregates the task's graph node (status/assignee/dependencies), its
// TaskMeta (spec/summary/deliverables/result), the append-only transition
// history, and a trace hint (worker entry spans carry agentteams.project.id
// / agentteams.task.id attributes). TaskMeta is read from the project's
// owning scope only — same no-cross-scope-fallback rule as readTasksDetail.
func (h *ProjectHandler) GetTaskInspection(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	taskID := r.PathValue("taskId")
	if projectID == "" || taskID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "project id and task id are required")
		return
	}
	if !isSafeTaskID(taskID) {
		httputil.WriteError(w, http.StatusBadRequest, "invalid task id")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	teamFilter := r.URL.Query().Get("team")

	// Single K8s List for both meta resolution and the access check (O1
	// pattern). Reuse the same dual-prefix layout as GetProjectWorkflow.
	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "get task inspection: resolve prefixes", err)
		return
	}
	matches, err := h.resolveProjectMeta(r.Context(), projectID, prefixes, teamFilter, caller, crToEffective)
	if err != nil {
		writeProjectStorageError(w, err, http.StatusInternalServerError, "get task inspection: "+err.Error())
		return
	}
	meta, team, ok := h.resolveSingleProject(w, matches)
	if !ok {
		return
	}
	// hide project existence from scoped callers who do not own this
	// project (L2 / team leader). Same 404 semantics as GetProjectWorkflow.
	if err := h.checkProjectAccess(caller, team, crToEffective); err != nil {
		if _, ok := err.(*accessDeniedError); ok {
			httputil.WriteError(w, http.StatusNotFound, "project not found")
			return
		}
		httputil.WriteError(w, http.StatusForbidden, err.Error())
		return
	}

	// The task must belong to this project's graph (project.tasks, or
	// loop.tasks for loop plans) — same membership rule as GetTaskArtifact.
	graphTasks := meta.Tasks
	if meta.PlanType == "loop" && meta.Loop != nil {
		graphTasks = meta.Loop.Tasks
	}
	var node *projectTaskMeta
	for i := range graphTasks {
		if graphTasks[i].TaskID == taskID {
			node = &graphTasks[i]
			break
		}
	}
	if node == nil {
		httputil.WriteError(w, http.StatusNotFound, "task not found")
		return
	}

	// TaskMeta from the owning scope only (team prefix first, then global —
	// the global prefix is a fallback for standalone projects, mirroring
	// readTasksDetail; a team project never leaks a global TaskMeta).
	detail := taskDetail{TaskID: node.TaskID, ProjectID: meta.ProjectID, Status: normalizeTaskStatus(node.Status), AssignedTo: node.AssignedTo}
	for _, key := range taskMetaKeys(taskID, team) {
		data, err := h.oss.GetObject(r.Context(), key)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			// A store-availability fault is "retry later" (503), not a
			// server bug (500): the meta's state is unknown, not corrupt.
			writeProjectStorageError(w, err, http.StatusInternalServerError, "read task meta: "+err.Error())
			return
		}
		var raw map[string]any
		if err := json.Unmarshal(data, &raw); err != nil {
			continue // malformed TaskMeta; keep node summary only
		}
		// Ownership check: TaskMeta must name exactly this project's graph
		// task (same rule as readTasksDetail).
		if str(raw["task_id"]) != taskID || str(raw["project_id"]) != meta.ProjectID {
			continue
		}
		detail.Status = str(raw["status"])
		detail.SpecPath = str(raw["spec_path"])
		if a := str(raw["assigned_to"]); a != "" {
			detail.AssignedTo = a
		}
		detail.Summary = str(raw["summary"])
		detail.ResultStatus = str(raw["result_status"])
		detail.ResultPath = str(raw["result_path"])
		detail.CancelReason = str(raw["cancel_reason"])
		detail.SubmissionID = str(raw["submission_id"])
		if raw["deliverables"] != nil {
			if list, ok := raw["deliverables"].([]any); ok {
				detail.Deliverables = list
			}
		}
		if raw["history"] != nil {
			if list, ok := raw["history"].([]any); ok {
				detail.History = parseTaskHistory(list)
			}
		}
		break // first non-empty match wins (team prefix takes precedence)
	}

	insp := taskInspection{
		taskDetail:   detail,
		Dependencies: node.DependsOn,
		Trace:        taskTraceHint{ProjectID: meta.ProjectID, TaskID: taskID},
	}
	httputil.WriteJSON(w, http.StatusOK, insp)
}

// GetTaskArtifact serves the result artifact of one task.
//
// GET /api/v1/projects/{id}/tasks/{taskId}/artifact
//
// The artifact path is NOT taken from the client: it is read from the task's
// TaskMeta (shared/tasks/{id}/meta.json) `result_path` field, which is written
// by TeamHarness submit_task when the worker publishes a result. This keeps
// the endpoint read-only and prevents callers from downloading arbitrary
// objects. The path is then validated against a strict allowlist of prefixes
// so a malicious/compromised worker cannot craft a path that escapes the
// project/task storage area (path traversal / arbitrary file read).
func (h *ProjectHandler) GetTaskArtifact(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	taskID := r.PathValue("taskId")
	if projectID == "" || taskID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "project id and task id are required")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	requestedPath := r.URL.Query().Get("path")
	teamFilter := r.URL.Query().Get("team")

	// Single K8s List for both meta resolution and the access check (O1
	// pattern). Reuse the same dual-prefix layout as GetProjectWorkflow.
	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "get task artifact: resolve prefixes", err)
		return
	}
	matches, err := h.resolveProjectMeta(r.Context(), projectID, prefixes, teamFilter, caller, crToEffective)
	if err != nil {
		writeProjectStorageError(w, err, http.StatusInternalServerError, "get task artifact: "+err.Error())
		return
	}
	meta, team, ok := h.resolveSingleProject(w, matches)
	if !ok {
		return
	}
	// hide project existence from scoped callers who do not own this
	// project (L2 / team leader). Same 404 semantics as GetProjectWorkflow.
	if err := h.checkProjectAccess(caller, team, crToEffective); err != nil {
		if _, ok := err.(*accessDeniedError); ok {
			httputil.WriteError(w, http.StatusNotFound, "project not found")
			return
		}
		httputil.WriteError(w, http.StatusForbidden, err.Error())
		return
	}

	// The task must belong to this project's graph (project.tasks, or
	// loop.tasks for loop plans). This prevents downloading a result from a
	// task id that exists in shared storage but belongs to another project.
	graphTasks := meta.Tasks
	if meta.PlanType == "loop" && meta.Loop != nil {
		graphTasks = meta.Loop.Tasks
	}
	belongsToProject := false
	for _, t := range graphTasks {
		if t.TaskID == taskID {
			belongsToProject = true
			break
		}
	}
	if !belongsToProject {
		httputil.WriteError(w, http.StatusNotFound, "task not found")
		return
	}

	// Read TaskMeta from the dual-prefix layout (team first, global
	// fallback), mirroring readTasksDetail. Collect the artifact paths the
	// task declares: result_path (published result), spec_path (task spec)
	// and deliverables (published artifact list). The client may request any
	// of them via ?path=; without ?path= the result_path is served (default).
	resultPath, specPath := "", ""
	deliverables := []string{}
	for _, key := range taskMetaKeys(taskID, team) {
		data, err := h.oss.GetObject(r.Context(), key)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			// A store-availability fault is "retry later" (503), not a
			// server bug (500): the meta's state is unknown, not corrupt.
			writeProjectStorageError(w, err, http.StatusInternalServerError, "read task meta: "+err.Error())
			return
		}
		var raw map[string]any
		if err := json.Unmarshal(data, &raw); err != nil {
			continue // malformed TaskMeta; keep scanning other prefixes
		}
		// Ownership check: TaskMeta must name exactly the requested task —
		// task_id and project_id must both match; absent or mismatched fields
		// never serve artifacts.
		if str(raw["task_id"]) != taskID || str(raw["project_id"]) != projectID {
			continue
		}
		resultPath = str(raw["result_path"])
		specPath = str(raw["spec_path"])
		deliverables = nil
		if list, ok := raw["deliverables"].([]any); ok {
			for _, item := range list {
				if s := str(item); s != "" {
					deliverables = append(deliverables, s)
				}
			}
		}
		break // first readable TaskMeta wins (team prefix listed first)
	}

	// Decide which artifact to serve. Without ?path= we serve result_path
	// (the default published result); with ?path= the requested path must be
	// one of the task's declared artifacts — this prevents downloading files
	// that live in the task dir but were never published (defense in depth
	// beyond the prefix allowlist).
	artifactRelative := ""
	switch {
	case requestedPath == "":
		if resultPath == "" {
			httputil.WriteError(w, http.StatusNotFound, "task has no artifact")
			return
		}
		artifactRelative = resultPath
	default:
		allowed := map[string]bool{resultPath: resultPath != "", specPath: specPath != ""}
		for _, d := range deliverables {
			allowed[d] = true
		}
		if !allowed[requestedPath] {
			httputil.WriteError(w, http.StatusNotFound, "task has no such artifact")
			return
		}
		artifactRelative = requestedPath
	}

	// Path safety: the artifact path is worker-written (result_path /
	// spec_path / deliverables); validate it against the project/task
	// storage area so a bad path cannot escape to arbitrary MinIO objects.
	// Allowed: shared/tasks/{taskID}/... and shared/projects/{projectID}/...
	// (result files live in the task dir, but accept_task_result may also
	// publish a project-level result.md). Reject any path with `..` or an
	// absolute path outright.
	switch {
	case strings.HasPrefix(artifactRelative, "shared/tasks/"+taskID+"/"):
		// OK
	case strings.HasPrefix(artifactRelative, "shared/projects/"+projectID+"/"):
		// OK
	default:
		httputil.WriteError(w, http.StatusNotFound, "task has no artifact")
		return
	}
	if strings.Contains(artifactRelative, "..") || strings.HasPrefix(artifactRelative, "/") {
		httputil.WriteError(w, http.StatusNotFound, "task has no artifact")
		return
	}

	// The artifact lives under the same dual-prefix layout as TaskMeta: a
	// team member's files sync to teams/{team}/shared/..., a standalone
	// worker's to global shared/.... Try the team-scoped key first, then the
	// global one (mirrors taskMetaKeys ordering).
	var data []byte
	var readErr error
	var storeFault error
	for _, key := range artifactKeys(artifactRelative, team) {
		d, err := h.oss.GetObject(r.Context(), key)
		if err == nil {
			data = d
			break
		}
		readErr = err
		// Remember a store-availability fault even if a later scope key
		// yields a different error: the artifact's state in that scope is
		// then unknown, so absence (404) must not be reported.
		if storeFault == nil && errors.Is(err, oss.ErrStorageUnavailable) {
			storeFault = err
		}
	}
	if data == nil {
		if storeFault != nil {
			writeStorageUnavailable(w)
			return
		}
		if errors.Is(readErr, os.ErrNotExist) {
			httputil.WriteError(w, http.StatusNotFound, "artifact not found")
			return
		}
		writeProjectStorageError(w, readErr, http.StatusInternalServerError, "read artifact: "+errStr(readErr))
		return
	}

	// Stream back with an attachment disposition so the file downloads
	// rather than rendering inline. The filename is the basename of the
	// artifact path; Content-Type is inferred from the extension.
	//
	// mime.FormatMediaType produces RFC 5987 filename*=utf-8''... for
	// non-ASCII names (Chinese etc.) and plain filename="..." for ASCII, so
	// browsers decode the download name correctly in both cases.
	fileName := path.Base(artifactRelative)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": fileName}))
	w.Header().Set("Content-Type", contentTypeFor(fileName))
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// artifactKeys returns candidate object keys for an artifact relative path
// under the given team ("" for global), team-scoped prefix first. Mirrors
// taskMetaKeys: team members sync to teams/{team}/shared/..., standalone
// workers to global shared/...
func artifactKeys(relative, team string) []string {
	keys := make([]string, 0, 2)
	if team != "" && strings.HasPrefix(relative, "shared/") {
		keys = append(keys, "teams/"+team+"/"+relative)
	}
	keys = append(keys, relative)
	return keys
}

// errStr returns err's message or "" for nil, avoiding a nil deref in error
// paths where the last read error may be nil when the key list is empty.
func errStr(err error) string {
	if err == nil {
		return "unknown error"
	}
	return err.Error()
}

// taskMetaKeys returns the candidate TaskMeta keys for a task in the given
// team ("" for global), team-scoped prefix first. Mirrors readTasksDetail.
// taskMetaKeys returns the TaskMeta object keys for a task under the project's
// owning scope. Team-scoped projects read ONLY their team prefix; standalone
// projects read ONLY the global prefix. There is deliberately no cross-scope
// fallback: a team project must never mix in an unrelated global task that
// happens to share the task id (reviewer feedback — ownership must be
// verified, not guessed across scopes).
func taskMetaKeys(taskID, team string) []string {
	if team != "" {
		return []string{"teams/" + team + "/shared/tasks/" + taskID + "/meta.json"}
	}
	return []string{"shared/tasks/" + taskID + "/meta.json"}
}

// contentTypeFor maps a file extension to a Content-Type for artifact
// downloads. Unknown extensions fall back to application/octet-stream.
func contentTypeFor(name string) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".md", ".markdown", ".txt":
		return "text/markdown; charset=utf-8"
	case ".pdf":
		return "application/pdf"
	case ".json":
		return "application/json"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".svg":
		return "image/svg+xml"
	case ".doc", ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".xls", ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ".ppt", ".pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case ".zip":
		return "application/zip"
	case ".csv":
		return "text/csv; charset=utf-8"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// str is a small helper to coerce a JSON value to string ("" for nil).
func str(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// taskIDFromRaw prefers the raw task_id field, falling back to the key-derived id.
func taskIDFromRaw(raw map[string]any, fallback string) string {
	if s := str(raw["task_id"]); s != "" {
		return s
	}
	return fallback
}

// --- spawn aggregation (GET /api/v1/projects/{id}/spawns) ---
//
// Spawn subagents (spawn_subagent) are the primary workhorses of the
// AgentTeam architecture: workers schedule, spawns execute. The TeamHarness
// meta.json only tracks the team-level task state, so this endpoint reads
// each team worker's chats.json (mirrored into object storage by the
// worker's FileSync) and aggregates the spawn sessions.
//
// Parent-child linkage (meta.root_session_id / meta.spawn) is persisted by
// the QwenPaw spawn-linkage feature (2.1+). On 2.0.1 workers those fields
// are absent; the endpoint degrades gracefully (root_session_id null, sub-
// prefix detection) so the client can fall back to a flat list.

// workerChatsFile mirrors the worker-side chats.json written by QwenPaw's
// JsonChatRepository. Both 2.0.1 and 2.1 write {version, chats: [...]}.
type workerChatsFile struct {
	Version int          `json:"version"`
	Chats   []workerChat `json:"chats"`
}

// workerChat is the per-chat subset needed for spawn aggregation.
type workerChat struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	SessionID string         `json:"session_id"`
	UserID    string         `json:"user_id"`
	Channel   string         `json:"channel"`
	CreatedAt string         `json:"created_at"`
	UpdatedAt string         `json:"updated_at"`
	Meta      map[string]any `json:"meta"`
	Status    string         `json:"status"`
	Source    string         `json:"source"`
}

// projectSpawnsResponse is the GET /api/v1/projects/{id}/spawns payload.
type projectSpawnsResponse struct {
	ProjectID string         `json:"project_id"`
	Workers   []workerSpawns `json:"workers"`
}

type workerSpawns struct {
	Worker string      `json:"worker"`
	Spawns []spawnInfo `json:"spawns"`
}

type spawnInfo struct {
	SessionID     string   `json:"session_id"`
	Name          string   `json:"name,omitempty"`
	Status        string   `json:"status"`
	CreatedAt     string   `json:"created_at,omitempty"`
	UpdatedAt     string   `json:"updated_at,omitempty"`
	RootSessionID *string  `json:"root_session_id"` // null on 2.0.1 workers
	Spawn         bool     `json:"spawn"`
	AllowedTools  []string `json:"subagent_allowed_tools,omitempty"`
	Skills        []string `json:"subagent_skills,omitempty"`
}

// normalizeSessionKey canonicalizes a Matrix room id or channel session id
// into the chats.json session_id form. Bare room ids (!abc:server) gain the
// canonical lowercase `matrix:` prefix; full session keys keep their channel
// prefix but fold it to lowercase (Matrix:!abc -> matrix:!abc). Empty stays
// empty. This lets room_id values from TaskMeta and session_id values from
// chats.json be compared reliably.
//
// A leading "!" disambiguates a bare Matrix room id (which itself contains
// a ":" domain separator) from a channel session key.
func normalizeSessionKey(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "!") {
		return "matrix:" + s
	}
	if i := strings.Index(s, ":"); i > 0 {
		return strings.ToLower(s[:i]) + s[i:]
	}
	return "matrix:" + s
}

// isSpawnChat reports whether a chat entry represents a spawn subagent
// session. 2.1 persists meta.spawn; 2.0.1 only leaves the `sub-` session id
// prefix as a signal. Both are accepted (plus a future source="spawn").
func isSpawnChat(c workerChat) bool {
	if b, ok := c.Meta["spawn"].(bool); ok && b {
		return true
	}
	if c.Source == "spawn" {
		return true
	}
	return strings.HasPrefix(c.SessionID, "sub-")
}

// spawnRootSession returns the persisted root session id (normalized) or
// nil when absent (2.0.1 workers).
func spawnRootSession(c workerChat) *string {
	if s := str(c.Meta["root_session_id"]); s != "" {
		normalized := normalizeSessionKey(s)
		return &normalized
	}
	return nil
}

// spawnAllowedTools returns the tool whitelist persisted in the chat meta
// (absent on 2.0.1). spawnSkills is the same for the skill whitelist; both
// are written by the QwenPaw spawn linkage feature from the spawn's
// request_context.
func spawnAllowedTools(c workerChat) []string {
	return spawnMetaList(c, "subagent_allowed_tools")
}

func spawnSkills(c workerChat) []string {
	return spawnMetaList(c, "subagent_skills")
}

func spawnMetaList(c workerChat, key string) []string {
	raw, ok := c.Meta[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s := str(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// teamWorkerNames resolves the Worker CRs referenced by the team's
// WorkerMembers into their MinIO storage names (WorkerSpec.WorkerName is the
// OSS path key; fall back to the CR name).
func (h *ProjectHandler) teamWorkerNames(ctx context.Context, team string) []string {
	var teams v1beta1.TeamList
	if err := h.client.List(ctx, &teams, client.InNamespace(h.namespace)); err != nil {
		return nil
	}
	var memberNames []string
	for i := range teams.Items {
		if teams.Items[i].Spec.EffectiveTeamName(teams.Items[i].Name) != team {
			continue
		}
		for _, m := range teams.Items[i].Spec.WorkerMembers {
			memberNames = append(memberNames, m.Name)
		}
		break
	}
	if len(memberNames) == 0 {
		return nil
	}

	byName := map[string]string{}
	var workers v1beta1.WorkerList
	if err := h.client.List(ctx, &workers, client.InNamespace(h.namespace)); err == nil {
		for i := range workers.Items {
			name := workers.Items[i].Spec.WorkerName
			if name == "" {
				name = workers.Items[i].Name
			}
			byName[workers.Items[i].Name] = name
		}
	}
	out := make([]string, 0, len(memberNames))
	for _, n := range memberNames {
		if storage, ok := byName[n]; ok {
			out = append(out, storage)
		}
	}
	sort.Strings(out)
	return out
}

// collectProjectRooms derives the set of session/room ids that belong to
// this project: the project's source_room_id plus every graph task's
// TaskMeta.room_id. Spawn association is derived through this set — a spawn's
// persisted root_session_id (QwenPaw 2.1+) is the session that called
// spawn_subagent, i.e. one of these rooms. Missing/malformed TaskMeta is
// skipped, but storage unavailability leaves association unknown.
func (h *ProjectHandler) collectProjectRooms(ctx context.Context, meta *projectMeta, team string) (map[string]bool, error) {
	rooms := map[string]bool{}
	if r := normalizeSessionKey(meta.SourceRoomID); r != "" {
		rooms[r] = true
	}
	graphTasks := meta.Tasks
	if meta.PlanType == "loop" && meta.Loop != nil {
		graphTasks = meta.Loop.Tasks
	}
	seen := map[string]bool{}
	for _, t := range graphTasks {
		if t.TaskID == "" || seen[t.TaskID] {
			continue
		}
		seen[t.TaskID] = true
		for _, key := range taskMetaKeys(t.TaskID, team) {
			data, err := h.oss.GetObject(ctx, key)
			if err != nil {
				if errors.Is(err, oss.ErrStorageUnavailable) {
					return nil, err
				}
				continue
			}
			var raw map[string]any
			if err := json.Unmarshal(data, &raw); err != nil {
				continue
			}
			if str(raw["task_id"]) != t.TaskID || str(raw["project_id"]) != meta.ProjectID {
				continue // another task/project sharing this id
			}
			if r := normalizeSessionKey(str(raw["room_id"])); r != "" {
				rooms[r] = true
			}
			break
		}
	}
	return rooms, nil
}

// projectRoomInfo is one authoritative room associated with a project.
//
// Kind is the source of the association:
//
//	"project" — meta.json room_id (the project's collaboration room, written
//	by TeamHarness start_project); the room the UI project rail leads with.
//	"source"  — meta.json source_room_id (intake/DM room the task was
//	submitted in).
//	"task"    — per-task TaskMeta room_id (shared/tasks/{id}/meta.json,
//	the task assignment room).
//
// RoomID is the raw Matrix room id exactly as the writer persisted it
// (no normalization — the UI needs it verbatim for Matrix addressing;
// collectProjectRooms' matrix: normalization is spawn-association-only).
type projectRoomInfo struct {
	RoomID string `json:"room_id"`
	Kind   string `json:"kind"`
	TaskID string `json:"task_id,omitempty"`
	Title  string `json:"title,omitempty"`
}

type projectRoomsResponse struct {
	ProjectID string            `json:"project_id"`
	TeamID    string            `json:"team_id,omitempty"`
	Rooms     []projectRoomInfo `json:"rooms"`
}

// PutProjectRoom binds one Matrix room to the project (SPEC-PROJECT-UID-CA
// v2 C-side public write face). The service keeps the authoritative
// uniqueness rules (room_id primary key, uk_project_primary) and its
// 201/409/400 envelope is served verbatim.
func (h *ProjectHandler) PutProjectRoom(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	caller := authpkg.CallerFromContext(r.Context())
	if projectID == "" || h.taskForgeReader == nil || caller == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "project room binding unavailable")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid room binding request")
		return
	}
	ctx := taskforge.WithClaims(r.Context(), taskForgeClaims(caller, r, h.taskForgeClaimsAudience))
	status, respBody, werr := h.taskForgeReader.PutProjectRoom(ctx, projectID, body)
	if werr != nil {
		slog.Warn("project room binding: service write failed", "project", projectID, "err", werr)
		httputil.WriteError(w, http.StatusBadGateway, "project room binding unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Workflow-Source", "service")
	w.WriteHeader(status)
	_, _ = w.Write(respBody)
}

// DeleteProjectRoom removes one room binding of the project (SPEC-PROJECT-
// UID-CA v2 C-side unbind). The service answers 200 {deleted:true} or 404
// when the room is not bound; the envelope is served verbatim.
func (h *ProjectHandler) DeleteProjectRoom(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	caller := authpkg.CallerFromContext(r.Context())
	if projectID == "" || h.taskForgeReader == nil || caller == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "project room unbind unavailable")
		return
	}
	var input struct {
		RoomID string `json:"room_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&input); err != nil || strings.TrimSpace(input.RoomID) == "" {
		httputil.WriteError(w, http.StatusBadRequest, "invalid room unbind request")
		return
	}
	roomID := strings.TrimSpace(input.RoomID)
	ctx := taskforge.WithClaims(r.Context(), taskForgeClaims(caller, r, h.taskForgeClaimsAudience))
	status, respBody, werr := h.taskForgeReader.DeleteProjectRoom(ctx, projectID, roomID)
	if werr != nil {
		slog.Warn("project room unbind: service write failed", "project", projectID, "err", werr)
		httputil.WriteError(w, http.StatusBadGateway, "project room unbind unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Workflow-Source", "service")
	w.WriteHeader(status)
	_, _ = w.Write(respBody)
}

// GetProjectRooms returns the project's authoritative room association list
// (read-only; the workbench project→rooms navigation rail, stage 1).
//
// Data sources are all authoritative writer-side fields — no naming-
// convention guessing (the frontend previously had to infer rooms from
// "TASK:<id>" prefixes and "Project: <title>" room names, which broke on
// renamed rooms and non-standard titles):
//
//  1. meta.json room_id           → kind "project"
//     1b. meta.json project_room_id  → kind "project" (legacy-generation
//     name for the same project room; read-only compatibility, room_id
//     wins on duplicate room ids)
//  2. meta.json source_room_id    → kind "source"
//  3. shared/tasks/{id}/meta.json room_id → kind "task" (same read +
//     task/project id validation as collectProjectRooms; unreadable TaskMeta
//     contributes nothing, never a 500)
//
// ACL mirrors the other project GET endpoints (RequireAuthz ActionGet +
// checkProjectAccess; : scoped callers hitting a project they do not own
// get 404, never 403, so project ids cannot be enumerated). Duplicate room
// ids collapse in priority order project > source > task (first wins).
func (h *ProjectHandler) GetProjectRooms(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "project id is required")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	teamFilter := r.URL.Query().Get("team")

	// L1 rooms cutover: service-first, 404-fallback-legacy (same shape
	// as the Meta cutover). The path segment may be the project UID
	// or the project key; the service resolves both. A service hit serves
	// the service row body verbatim with X-Workflow-Source: service; on
	// ErrNotFound the request falls through to the legacy chain below,
	// which stays byte-identical to the pre-change behavior (the legacy
	// rooms response carries no source header).
	if h.taskForgeReader != nil && caller != nil {
		ctx := taskforge.WithClaims(r.Context(), taskForgeClaims(caller, r, h.taskForgeClaimsAudience))
		svc, rerr := h.taskForgeReader.GetProjectRooms(ctx, projectID)
		if rerr == nil {
			etag := contentETag(svc)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("ETag", etag)
			w.Header().Set("X-Workflow-Source", "service")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(svc)
			return
		}
		if !errors.Is(rerr, taskforge.ErrNotFound) {
			slog.Warn("D1 L1 rooms cutover: service read failed; falling back to legacy rooms", "project", projectID, "err", rerr)
		}
	}

	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "get project rooms: resolve prefixes", err)
		return
	}
	matches, err := h.resolveProjectMeta(r.Context(), projectID, prefixes, teamFilter, caller, crToEffective)
	if err != nil {
		writeK8sError(w, "get project rooms", err)
		return
	}
	match, ok := h.resolveSingleProjectMatch(w, matches)
	if !ok {
		return
	}
	meta, team := match.meta, match.team
	if err := h.checkProjectAccess(caller, team, crToEffective); err != nil {
		if _, ok := err.(*accessDeniedError); ok {
			httputil.WriteError(w, http.StatusNotFound, "project not found")
			return
		}
		httputil.WriteError(w, http.StatusForbidden, err.Error())
		return
	}

	rooms := make([]projectRoomInfo, 0, 4)
	seen := make(map[string]bool)
	addRoom := func(roomID, kind, taskID, title string) {
		roomID = strings.TrimSpace(roomID)
		if roomID == "" || seen[roomID] {
			return
		}
		seen[roomID] = true
		rooms = append(rooms, projectRoomInfo{RoomID: roomID, Kind: kind, TaskID: taskID, Title: title})
	}
	addRoom(meta.RoomID, "project", "", meta.Title)
	// Legacy-generation meta documents name the project's own room
	// project_room_id (28-真实语料-字段级分析 §4.4). Read-only
	// compatibility: same class as room_id, which wins on duplicates.
	addRoom(meta.ProjectRoomID, "project", "", meta.Title)
	addRoom(meta.SourceRoomID, "source", "", meta.Title)

	// Task rooms: same graph selection as collectProjectRooms (loop plans
	// read Loop.Tasks), keeping each task's id + title for the UI labels.
	graphTasks := meta.Tasks
	if meta.PlanType == "loop" && meta.Loop != nil {
		graphTasks = meta.Loop.Tasks
	}
	seenTask := make(map[string]bool)
	for _, task := range graphTasks {
		taskID := strings.TrimSpace(task.TaskID)
		if taskID == "" || seenTask[taskID] {
			continue
		}
		seenTask[taskID] = true
		title := strings.TrimSpace(task.Title)
		if title == "" {
			title = taskID
		}
		for _, key := range taskMetaKeys(taskID, team) {
			data, gerr := h.oss.GetObject(r.Context(), key)
			if gerr != nil {
				continue
			}
			var raw map[string]any
			if json.Unmarshal(data, &raw) != nil {
				continue
			}
			if str(raw["task_id"]) != taskID || str(raw["project_id"]) != meta.ProjectID {
				continue // another task/project sharing this id
			}
			addRoom(str(raw["room_id"]), "task", taskID, title)
			break
		}
	}

	httputil.WriteJSON(w, http.StatusOK, projectRoomsResponse{
		ProjectID: meta.ProjectID,
		TeamID:    meta.TeamID,
		Rooms:     rooms,
	})
}

// spawnBelongsToProject reports whether a spawn chat belongs to the project's
// room set. A spawn without a persisted root_session_id (2.0.1 legacy) cannot
// be associated safely and is omitted; a root outside the project's rooms is
// another project's activity (same team, different project) and is omitted
// too. Reviewer feedback: never attach a spawn to every project of its team.
func spawnBelongsToProject(c workerChat, rooms map[string]bool) bool {
	root := spawnRootSession(c)
	if root == nil {
		return false
	}
	return rooms[*root]
}

// workerChatsPath is the workspace-relative path of a worker's chats.json.
// The worker FileSync mirrors its workspace (including .qwenpaw/workspaces/
// default/chats.json — not in the background-push exclusion list) under
// agents/{worker}/.
const workerChatsPath = ".qwenpaw/workspaces/default/chats.json"

func (h *ProjectHandler) readWorkerSpawns(ctx context.Context, worker string, rooms map[string]bool) ([]spawnInfo, error) {
	out := make([]spawnInfo, 0)
	data, err := h.oss.GetObject(ctx, "agents/"+worker+"/"+workerChatsPath)
	if err != nil {
		if errors.Is(err, oss.ErrStorageUnavailable) {
			return nil, err
		}
		return out, nil // genuinely missing/unreadable legacy index
	}
	var file workerChatsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return out, nil // truncated/legacy shape: skip worker
	}
	for _, c := range file.Chats {
		if !isSpawnChat(c) {
			continue
		}
		if !spawnBelongsToProject(c, rooms) {
			continue // unassociated (legacy) or another project's spawn
		}
		out = append(out, spawnInfo{
			SessionID:     c.SessionID,
			Name:          c.Name,
			Status:        c.Status,
			CreatedAt:     c.CreatedAt,
			UpdatedAt:     c.UpdatedAt,
			RootSessionID: spawnRootSession(c),
			Spawn:         true,
			AllowedTools:  spawnAllowedTools(c),
			Skills:        spawnSkills(c),
		})
	}
	return out, nil
}

// GetProjectSpawns handles GET /api/v1/projects/{id}/spawns.
// Auth/RBAC mirrors GetProjectWorkflow: RoleHuman read + team-scope check,
// cross-team access hidden as 404.
func (h *ProjectHandler) GetProjectSpawns(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "project id is required")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	teamFilter := r.URL.Query().Get("team")

	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "get project spawns: resolve prefixes", err)
		return
	}
	matches, err := h.resolveProjectMeta(r.Context(), projectID, prefixes, teamFilter, caller, crToEffective)
	if err != nil {
		writeProjectStorageError(w, err, http.StatusInternalServerError, "get project spawns: "+err.Error())
		return
	}
	meta, team, ok := h.resolveSingleProject(w, matches)
	if !ok {
		return
	}
	// hide existence from scoped callers who do not own this project.
	if err := h.checkProjectAccess(caller, team, crToEffective); err != nil {
		if _, ok := err.(*accessDeniedError); ok {
			httputil.WriteError(w, http.StatusNotFound, "project not found")
			return
		}
		httputil.WriteError(w, http.StatusForbidden, err.Error())
		return
	}

	rooms, err := h.collectProjectRooms(r.Context(), meta, team)
	if err != nil {
		writeStorageUnavailable(w)
		return
	}
	workers := h.teamWorkerNames(r.Context(), team)
	resp := projectSpawnsResponse{ProjectID: projectID, Workers: make([]workerSpawns, 0, len(workers))}
	for _, worker := range workers {
		spawns, err := h.readWorkerSpawns(r.Context(), worker, rooms)
		if err != nil {
			writeStorageUnavailable(w)
			return
		}
		resp.Workers = append(resp.Workers, workerSpawns{
			Worker: worker,
			Spawns: spawns,
		})
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

// --- spawn messages (GET /api/v1/projects/{id}/spawns/{sessionId}/messages) ---
//
// The aggregation endpoint above returns per-session metadata only. This
// endpoint drills into one spawn session and returns its conversation stream
// from the worker's history.db (QwenPaw's scroll HistoryStore, mirrored into
// object storage by FileSync). The schema is stable across 2.0.1 and 2.1
// (verified against both tags): the same conversation_history table with
// seq/session_id/kind/role/name/content/tool_state/headline/created_at.
//
// Reading is strictly read-only against a temp copy: the db (plus -wal/-shm
// when present) is pulled from object storage and opened with mode=ro,
// falling back to immutable=1 when the WAL sidecars are missing or
// inconsistent (a worker-side snapshot may capture the main file between
// checkpoints; immutable reads the checkpointed portion only).
//
// The stream keeps user context messages, model turns and tool results in
// ascending order, most recent limit items; has_more reports whether older
// rows exist. task carries the first user message — the spawn task text.

// workerHistoryDBPath is the workspace-relative path of a worker's
// history.db (QwenPaw scroll HistoryStore).
const workerHistoryDBPath = ".qwenpaw/workspaces/default/history.db"

const (
	defaultSpawnMessagesLimit = 20
	maxSpawnMessagesLimit     = 50
)

type spawnMessage struct {
	Seq       int64  `json:"seq"`
	Kind      string `json:"kind"`
	Role      string `json:"role,omitempty"`
	Name      string `json:"name,omitempty"`
	Content   string `json:"content,omitempty"`
	ToolState string `json:"tool_state,omitempty"`
	Headline  string `json:"headline,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

type spawnMessagesResponse struct {
	SessionID string         `json:"session_id"`
	Task      string         `json:"task,omitempty"`
	Messages  []spawnMessage `json:"messages"`
	HasMore   bool           `json:"has_more"`
}

// findSpawnWorker returns the worker whose chats.json contains the spawn
// session plus the chat's raw session id (the value history.db rows are
// keyed by), or "" when no team worker owns it. Session keys are normalized
// on both sides so bare room ids and channel-prefixed keys compare reliably;
// the raw value is kept for the SQL lookup because history.db stores the
// original key.
func (h *ProjectHandler) findSpawnWorker(ctx context.Context, workers []string, sessionID string) (string, string, *string, error) {
	for _, worker := range workers {
		data, err := h.oss.GetObject(ctx, "agents/"+worker+"/"+workerChatsPath)
		if err != nil {
			if errors.Is(err, oss.ErrStorageUnavailable) {
				return "", "", nil, err
			}
			continue
		}
		var file workerChatsFile
		if err := json.Unmarshal(data, &file); err != nil {
			continue
		}
		for _, c := range file.Chats {
			if !isSpawnChat(c) {
				continue
			}
			if normalizeSessionKey(c.SessionID) == sessionID {
				return worker, c.SessionID, spawnRootSession(c), nil
			}
		}
	}
	return "", "", nil, nil
}

// openReadOnlySQLite opens a SQLite database read-only, falling back to
// immutable mode (skips WAL/lock handling) when the normal open fails —
// e.g. a worker snapshot whose -wal/-shm sidecars are missing or stale.
func openReadOnlySQLite(path string) (*sql.DB, error) {
	for _, uri := range []string{
		"file:" + path + "?mode=ro",
		"file:" + path + "?mode=ro&immutable=1",
	} {
		db, err := sql.Open("sqlite", uri)
		if err == nil {
			if err = db.Ping(); err == nil {
				return db, nil
			}
			_ = db.Close()
		}
	}
	return nil, fmt.Errorf("open %s: not a readable sqlite database", path)
}

// readSpawnMessages pulls the worker's history.db from object storage and
// returns the spawn session's conversation stream. A genuinely missing or
// non-SQLite db degrades to a non-200 status (never a 500). A store-
// availability fault (oss.ErrStorageUnavailable) is reported through
// storeErr so the caller answers 503 storage_unavailable — the db's state
// is then unknown, not absent (a 404 would read as deletion, the
// failure mode).
func (h *ProjectHandler) readSpawnMessages(ctx context.Context, worker, sessionID string, limit int) (spawnMessagesResponse, int, error) {
	resp := spawnMessagesResponse{SessionID: sessionID, Messages: make([]spawnMessage, 0)}
	unavailable := func() (spawnMessagesResponse, int, error) {
		return resp, http.StatusNotFound, nil
	}

	dbData, err := h.oss.GetObject(ctx, "agents/"+worker+"/"+workerHistoryDBPath)
	if err != nil {
		if errors.Is(err, oss.ErrStorageUnavailable) {
			// The store did not answer at all: unknown state — the caller
			// answers retry-later (503), never absence (404).
			return resp, 0, err
		}
		return unavailable()
	}
	tmp, err := os.MkdirTemp("", "spawn-msgs-")
	if err != nil {
		return resp, http.StatusInternalServerError, nil
	}
	defer os.RemoveAll(tmp)
	dbPath := filepath.Join(tmp, "history.db")
	if err := os.WriteFile(dbPath, dbData, 0o600); err != nil {
		return resp, http.StatusInternalServerError, nil
	}
	// Best-effort WAL sidecars: the most recent rows live in -wal until a
	// checkpoint; without them (or when stale) the immutable fallback below
	// still serves the checkpointed portion.
	for _, suffix := range []string{"-wal", "-shm"} {
		if sidecar, err := h.oss.GetObject(ctx, "agents/"+worker+"/"+workerHistoryDBPath+suffix); err == nil {
			_ = os.WriteFile(dbPath+suffix, sidecar, 0o600)
		}
	}

	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return unavailable()
	}
	defer db.Close()

	// task: the first user message is the spawn task text.
	_ = db.QueryRow(
		"SELECT content FROM conversation_history WHERE session_id=? AND role='user' ORDER BY seq ASC LIMIT 1",
		sessionID,
	).Scan(&resp.Task)

	rows, err := db.Query(
		"SELECT seq, kind, role, name, content, tool_state, headline, created_at "+
			"FROM conversation_history WHERE session_id=? ORDER BY seq DESC LIMIT ?",
		sessionID, limit+1,
	)
	if err != nil {
		return unavailable()
	}
	defer rows.Close()

	desc := make([]spawnMessage, 0, limit)
	for rows.Next() {
		var m spawnMessage
		var role, name, content, toolState, headline, createdAt sql.NullString
		if err := rows.Scan(&m.Seq, &m.Kind, &role, &name, &content, &toolState, &headline, &createdAt); err != nil {
			continue
		}
		m.Role, m.Name, m.Content = role.String, name.String, content.String
		m.ToolState, m.Headline, m.CreatedAt = toolState.String, headline.String, createdAt.String
		desc = append(desc, m)
	}
	if len(desc) > limit {
		resp.HasMore = true
		desc = desc[:limit]
	}
	resp.Messages = make([]spawnMessage, len(desc))
	for i := range desc {
		resp.Messages[len(desc)-1-i] = desc[i]
	}
	return resp, http.StatusOK, nil
}

// GetProjectSpawnMessages handles GET /api/v1/projects/{id}/spawns/{sessionId}/messages.
// Auth/RBAC mirrors GetProjectSpawns: RoleHuman read + team-scope check,
// cross-team access and unknown sessions hidden as 404.
func (h *ProjectHandler) GetProjectSpawnMessages(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	sessionID := normalizeSessionKey(r.PathValue("sessionId"))
	if projectID == "" || sessionID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "project id and session id are required")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	teamFilter := r.URL.Query().Get("team")

	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "get spawn messages: resolve prefixes", err)
		return
	}
	matches, err := h.resolveProjectMeta(r.Context(), projectID, prefixes, teamFilter, caller, crToEffective)
	if err != nil {
		writeProjectStorageError(w, err, http.StatusInternalServerError, "get spawn messages: "+err.Error())
		return
	}
	meta, team, ok := h.resolveSingleProject(w, matches)
	if !ok {
		return
	}
	// hide existence from scoped callers who do not own this project.
	if err := h.checkProjectAccess(caller, team, crToEffective); err != nil {
		if _, ok := err.(*accessDeniedError); ok {
			httputil.WriteError(w, http.StatusNotFound, "project not found")
			return
		}
		httputil.WriteError(w, http.StatusForbidden, err.Error())
		return
	}

	limit := defaultSpawnMessagesLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
			if limit > maxSpawnMessagesLimit {
				limit = maxSpawnMessagesLimit
			}
		}
	}

	worker, rawSessionID, root, err := h.findSpawnWorker(r.Context(), h.teamWorkerNames(r.Context(), team), sessionID)
	if err != nil {
		writeStorageUnavailable(w)
		return
	}
	if worker == "" {
		httputil.WriteError(w, http.StatusNotFound, "spawn session not found")
		return
	}
	// Project scoping: the spawn must belong to this project (root session in
	// the project's room set). Legacy spawns without a root and other
	// projects' spawns are hidden as 404.
	rooms, err := h.collectProjectRooms(r.Context(), meta, team)
	if err != nil {
		writeStorageUnavailable(w)
		return
	}
	spawnChat := workerChat{Meta: map[string]any{}}
	if root != nil {
		spawnChat.Meta["root_session_id"] = *root
	}
	if !spawnBelongsToProject(spawnChat, rooms) {
		httputil.WriteError(w, http.StatusNotFound, "spawn session not found")
		return
	}
	resp, status, storeErr := h.readSpawnMessages(r.Context(), worker, rawSessionID, limit)
	if storeErr != nil {
		// The object store did not answer at all: the history.db's state is
		// unknown — stable 503 storage_unavailable, never 404 "absent".
		writeStorageUnavailable(w)
		return
	}
	if status != http.StatusOK {
		httputil.WriteError(w, status, "spawn messages unavailable")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

// ============================================================================
// human intervention + lifecycle write endpoints
//
// All write endpoints follow the same pattern: resolve the project meta and
// its exact object key (resolveProjectMeta + projectMatch.key), run the
// handler-side team
// check (checkProjectAccess — the middleware cannot resolve project -> team,
// so requireSameTeam short-circuits on an empty ResourceTeam; this explicit
// call is the real cross-team write boundary), apply the state-machine
// validation, then write back with an mtime optimistic lock (StatMeta
// compare-before-write → 409 on conflict).
// ============================================================================

// --- project history (GET /api/v1/projects/{id}/history) ---
//
// The write side (snapshotProjectMeta below) stores a meta.json copy into
// history/{unixNano}.json before every intervention. These endpoints read
// the timeline back so humans and frontends can inspect the intervention
// audit trail (who paused/resumed/replanned and why, via the snapshot's
// updated_by / pause_reason fields).

// historyTimestampPattern accepts exactly 19 digits (a unixNano timestamp) —
// the snapshot filename. It also doubles as the path-traversal guard: the
// only characters accepted are digits.
var historyTimestampPattern = regexp.MustCompile(`^[0-9]{19}$`)

// projectHistoryResponse is the GET /api/v1/projects/{id}/history payload.
type projectHistoryResponse struct {
	ProjectID string            `json:"project_id"`
	Snapshots []projectSnapshot `json:"snapshots"`
}

// projectSnapshot is one history entry. Timestamp is the unixNano filename,
// kept as a string because 19-digit nanoseconds exceed the JS Number
// safe-integer range (clients would silently lose precision as a number).
type projectSnapshot struct {
	Timestamp string `json:"timestamp"`
}

// GetProjectHistory handles GET /api/v1/projects/{id}/history.
// Auth/RBAC mirrors GetProjectWorkflow: RoleHuman read + team-scope check,
// cross-team access hidden as 404.
func (h *ProjectHandler) GetProjectHistory(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "project id is required")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	teamFilter := r.URL.Query().Get("team")

	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "get project history: resolve prefixes", err)
		return
	}
	matches, err := h.resolveProjectMeta(r.Context(), projectID, prefixes, teamFilter, caller, crToEffective)
	if err != nil {
		writeProjectStorageError(w, err, http.StatusInternalServerError, "get project history: "+err.Error())
		return
	}
	match, ok := h.resolveSingleProjectMatch(w, matches)
	if !ok {
		return
	}
	if err := h.checkProjectAccess(caller, match.team, crToEffective); err != nil {
		if _, ok := err.(*accessDeniedError); ok {
			httputil.WriteError(w, http.StatusNotFound, "project not found")
			return
		}
		httputil.WriteError(w, http.StatusForbidden, err.Error())
		return
	}

	// Service-plane history cutover (C① new feature): when configured and the
	// caller is authenticated, the service is authoritative. A 200 response —
	// including the honest empty list a pre-feature project answers — is served
	// verbatim. A transport error or non-2xx status falls through to the legacy
	// OSS history/ directory below (byte-identical pre-change behavior), so a
	// service outage never turns a readable project into a failure.
	if h.taskForgeReader != nil && caller != nil {
		ctx := taskforge.WithClaims(r.Context(), taskForgeClaims(caller, r, h.taskForgeClaimsAudience))
		svc, rerr := h.taskForgeReader.GetProjectHistory(ctx, projectID)
		if rerr == nil {
			w.Header().Set("X-Project-History-Source", "service")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(svc)
			return
		}
		slog.Warn("project history cutover: service did not answer authoritatively; falling back to OSS",
			"project", projectID, "err", rerr)
	}

	historyPrefix := strings.TrimSuffix(match.key, "meta.json") + "history/"
	children, err := h.oss.ListObjects(r.Context(), historyPrefix)
	if err != nil {
		writeProjectStorageError(w, err, http.StatusInternalServerError, "list project history: "+err.Error())
		return
	}
	snapshots := make([]projectSnapshot, 0, len(children))
	for _, child := range children {
		base := strings.TrimSuffix(child, ".json")
		// Defensive filter: the history directory only ever contains
		// snapshot files, but ignore anything unexpected instead of
		// surfacing garbage.
		if base == child || !historyTimestampPattern.MatchString(base) {
			continue
		}
		snapshots = append(snapshots, projectSnapshot{Timestamp: base})
	}
	// Newest first. Numeric string sort == chronological order for fixed
	// 19-digit unixNano names (same reasoning as the write-side gc).
	sort.Slice(snapshots, func(i, j int) bool {
		return snapshots[i].Timestamp > snapshots[j].Timestamp
	})
	httputil.WriteJSON(w, http.StatusOK, projectHistoryResponse{ProjectID: projectID, Snapshots: snapshots})
}

// GetProjectHistorySnapshot handles GET /api/v1/projects/{id}/history/{timestamp}.
// Returns one snapshot's raw meta JSON verbatim — the read side stays
// decoupled from the meta schema.
func (h *ProjectHandler) GetProjectHistorySnapshot(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	timestamp := r.PathValue("timestamp")
	if projectID == "" || !historyTimestampPattern.MatchString(timestamp) {
		httputil.WriteError(w, http.StatusBadRequest, "project id and a 19-digit nanosecond timestamp are required")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	teamFilter := r.URL.Query().Get("team")

	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "get project history snapshot: resolve prefixes", err)
		return
	}
	matches, err := h.resolveProjectMeta(r.Context(), projectID, prefixes, teamFilter, caller, crToEffective)
	if err != nil {
		writeProjectStorageError(w, err, http.StatusInternalServerError, "get project history snapshot: "+err.Error())
		return
	}
	match, ok := h.resolveSingleProjectMatch(w, matches)
	if !ok {
		return
	}
	if err := h.checkProjectAccess(caller, match.team, crToEffective); err != nil {
		if _, ok := err.(*accessDeniedError); ok {
			httputil.WriteError(w, http.StatusNotFound, "project not found")
			return
		}
		httputil.WriteError(w, http.StatusForbidden, err.Error())
		return
	}

	historyKey := strings.TrimSuffix(match.key, "meta.json") + "history/" + timestamp + ".json"
	data, err := h.oss.GetObject(r.Context(), historyKey)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			httputil.WriteError(w, http.StatusNotFound, "snapshot not found")
			return
		}
		writeProjectStorageError(w, err, http.StatusInternalServerError, "read project history snapshot: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// projectEvent is one task transition surfaced by the events endpoint.
type projectEvent struct {
	Ts     string `json:"ts"`
	TaskID string `json:"task_id"`
	From   string `json:"from"`
	To     string `json:"to"`
	Actor  string `json:"actor,omitempty"`
	Action string `json:"action"`
	Note   string `json:"note,omitempty"`
	// Seq: the writer-persisted event identity (see taskTransition).
	Seq int64 `json:"seq,omitempty"`
}

// projectEventsResponse is the GET /api/v1/projects/{id}/events payload.
//
// next_cursor is an opaque, URL-safe string encoding the page's last
// event identity: (ts, task_id, seq), where seq is the writer-persisted
// per-task sequence number. Pass it back as cursor to continue. The
// anchor is located by exact identity in the freshly rebuilt list, so
// the cursor stays valid while new transitions are appended at the tail
// and even while the per-task history cap (50 entries, oldest dropped)
// truncates events the client already read. Duplicates (same second,
// same task, same content — permitted by the writer) carry distinct seq
// values and are never skipped or repeated. An empty next_cursor means
// the tail was reached.
//
// A bare offset cursor cannot be used: truncation shifts every offset
// and silently skips unread events. A content-tuple cursor cannot be
// used either: timestamps are second-resolution and repeated progress
// entries are allowed, so content equality is not event identity — a
// content anchor silently skips or repeats duplicates. Cursors in the
// pre-seq content-tuple format (no version field) are answered with
// cursor_expired: the client re-fetches from the start.
//
// Seq-less legacy entries are the one identity the exact-match contract
// cannot name uniquely: several duplicates written in the same second
// share (ts, task_id, seq=0). Cursors anchored inside such a group
// additionally carry the event's occurrence index and the list length
// as a snapshot marker, so they advance exactly one event at a time
// over stable or read-only histories — including completed projects
// whose history will never be backfilled with seq — and answer
// cursor_expired if the snapshot truncates before the client catches
// up. No cursor can ever be issued that fails to advance.
type projectEventsResponse struct {
	ProjectID  string         `json:"project_id"`
	Events     []projectEvent `json:"events"`
	NextCursor string         `json:"next_cursor,omitempty"`
	// CursorExpired is true when the presented cursor is well-formed but
	// its anchor event no longer exists in the retained history (the
	// writer's 50-entry cap truncated it away), its seq-less duplicate
	// snapshot was truncated (its occurrence index may have shifted),
	// or the cursor predates the sequence format (its content anchor has
	// no unambiguous identity). Events is empty on such a response: the
	// client must discard the cursor and re-fetch from the start.
	// Offsets would instead silently skip unread events here.
	CursorExpired bool `json:"cursor_expired,omitempty"`
}

// eventsCursorAnchor identifies the last event of a page — the position a
// client cursor points at. Identity is (ts, task_id, seq): seq is the
// writer-persisted per-task sequence number (plugins/teamharness
// _append_transition_history), unique per task and stable across the
// 50-entry cap truncation. Content (from/to/actor/action/note) is not
// part of the identity: timestamps are second-resolution and repeated
// progress entries are allowed, so content equality cannot identify an
// event. V marks the cursor format; anchors without it (pre-seq
// content-tuple cursors) are answered with cursor_expired.
//
// Kind records the ledger family the cursor was issued from: "" for the
// default task-transition feed, "control_action" for the audit feed. The
// two feeds share no positions, so a cursor presented to a feed of a
// different kind is rejected with 400 cursor_kind_mismatch. Cursors
// issued before the kind field existed carry no Kind (format upgrade):
// they stay valid on the default feed and are rejected on the
// control-action feed.
//
// Occ and N only concern seq-less legacy entries, whose identity
// (ts, task_id, seq=0) is shared by every duplicate written in the same
// second:
//   - Occ is the 0-based index of the anchored event within that
//     same-identity group of the ascending list, so a cursor can always
//     resume strictly past the event it names.
//   - N is the length of the aggregated list when the cursor was issued
//     (a snapshot marker). While the list only grows — new transitions
//     append at the tail — the occurrences keep their positions. Once
//     the writer's cap truncates anything (len < N) the occurrence index
//     may no longer name the anchored event, and the cursor is answered
//     with cursor_expired instead of resuming at a shifted position.
//
// Cursors anchored at a unique identity carry neither field.
type eventsCursorAnchor struct {
	V      int    `json:"v"`
	Kind   string `json:"kind,omitempty"`
	Ts     string `json:"ts"`
	TaskID string `json:"task_id"`
	Seq    int64  `json:"seq"`
	Occ    int64  `json:"occ,omitempty"`
	N      int64  `json:"n,omitempty"`
}

const eventsCursorVersion = 1

func anchorOfEvent(e projectEvent, occ, n int64, kind string) eventsCursorAnchor {
	return eventsCursorAnchor{
		V:      eventsCursorVersion,
		Kind:   kind,
		Ts:     e.Ts,
		TaskID: e.TaskID,
		Seq:    e.Seq,
		Occ:    occ,
		N:      n,
	}
}

// encodeEventsCursorFor encodes the event at pos as the page's
// next_cursor. A seq-less legacy event can share its (ts, task_id,
// seq=0) identity with other events of the same second; the cursor then
// carries the event's occurrence index within that group plus the list
// length as a snapshot marker, so the next request resumes exactly past
// this event — and expires explicitly if the snapshot truncated —
// instead of issuing a cursor that cannot advance.
func encodeEventsCursorFor(events []projectEvent, pos int, kind string) string {
	e := events[pos]
	total, occ := int64(0), int64(0)
	for i, f := range events {
		if f.Ts != e.Ts || f.TaskID != e.TaskID || f.Seq != e.Seq {
			continue
		}
		total++
		if i < pos {
			occ++
		}
	}
	if total <= 1 {
		return encodeEventsCursor(e, 0, 0, kind)
	}
	return encodeEventsCursor(e, occ, int64(len(events)), kind)
}

// encodeEventsCursor packs an anchor as an opaque cursor. Raw URL-safe
// base64 keeps it free to pass as a query parameter unescaped.
func encodeEventsCursor(e projectEvent, occ, n int64, kind string) string {
	b, err := json.Marshal(anchorOfEvent(e, occ, n, kind))
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeEventsCursor parses a client cursor. ok=false means the value is
// not well-formed (400); a well-formed cursor whose anchor has been
// truncated out of the retained history — or whose format predates the
// sequence version — is reported separately as CursorExpired.
func decodeEventsCursor(raw string) (eventsCursorAnchor, bool) {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return eventsCursorAnchor{}, false
	}
	var a eventsCursorAnchor
	if err := json.Unmarshal(b, &a); err != nil {
		return eventsCursorAnchor{}, false
	}
	// ts is the minimum identity of a transition. task_id is NOT required:
	// the control-action feed has no task (events carry task_id ""), and
	// pre-kind cursors may legitimately omit it. from/to/action would be
	// empty only for a malformed event that collectProjectEvents never
	// produces; an unknown kind is rejected because it cannot bind to any
	// feed.
	if a.Ts == "" || a.Occ < 0 || a.N < 0 {
		return eventsCursorAnchor{}, false
	}
	if a.Kind != "" && a.Kind != "control_action" {
		return eventsCursorAnchor{}, false
	}
	return a, true
}

const (
	projectEventsDefaultLimit = 50
	projectEventsMaxLimit     = 200
)

// GetProjectEvents handles GET /api/v1/projects/{id}/events?limit=&cursor=.
//
// Read-time aggregation of the per-task transition history: every task
// meta of the project graph is read (same scope rules as readTasksDetail —
// the project's owning prefix only, no cross-scope fallback) and its
// `history` entries are merged into one ascending list. No new storage and
// no write-side hook.
//
// The kind query parameter selects the ledger family: absent (default)
// serves the task-transition aggregation exactly as before;
// "control_action" serves the control-action audit ledger derived from the
// project meta's controlActions entries (action values "control.pause" /
// "control.resume" / "control.replan" / "control.cancel" / "control.complete").
// Any other value is rejected with 400. Cursors are bound to the feed
// they were issued from via the anchor's kind field: presenting a
// cursor issued for one feed on the other is rejected with 400
// cursor_kind_mismatch, and a cursor issued before the kind field
// existed (no kind) is only valid on the default feed.
//
// Auth mirrors GetProjectHistory: cross-team access is hidden as 404.
func (h *ProjectHandler) GetProjectEvents(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "project id is required")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	teamFilter := r.URL.Query().Get("team")

	// L1 events cutover: service-first, 404-fallback-legacy (same
	// shape as the L1 rooms cutover in GetProjectRooms). A
	// service-plane project (uid unknown to the local plane) is served
	// from the service's task_events ledger in this endpoint's
	// response shape, with X-Workflow-Source: service; on ErrNotFound
	// the legacy chain below stays byte-identical to pre-change
	// behavior. Only the default task-transition family is cut over:
	// the control_action family is local-plane semantics (derived from
	// the project meta) and has no service-plane equivalent.
	if h.taskForgeReader == nil {
		slog.Warn("D1 L1 events: taskForge reader is nil; serving legacy events", "project", projectID)
	}
	if h.taskForgeReader != nil && caller != nil &&
		strings.TrimSpace(r.URL.Query().Get("kind")) == "" {
		slog.Info("D1 L1 events: service read attempt", "project", projectID, "role", caller.Role, "username", caller.Username, "humanLevel", caller.HumanPermissionLevel)
		ctx := taskforge.WithClaims(r.Context(), taskForgeClaims(caller, r, h.taskForgeClaimsAudience))
		svcLimit := projectEventsDefaultLimit
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			if n, aerr := strconv.Atoi(raw); aerr == nil && n >= 1 {
				svcLimit = n
			}
		}
		if svcLimit >= projectEventsMaxLimit {
			// The service event feed returns its default page at exactly the
			// documented max (limit+1 probe edge); one below keeps the full feed.
			svcLimit = projectEventsMaxLimit - 1
		}
		svc, rerr := h.taskForgeReader.GetProjectEvents(ctx, projectID, svcLimit, strings.TrimSpace(r.URL.Query().Get("cursor")))
		if rerr == nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("X-Workflow-Source", "service")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(svc)
			return
		}
		slog.Warn("D1 L1 events: service read returned error; falling back to legacy events", "project", projectID, "err", rerr, "notFound", errors.Is(rerr, taskforge.ErrNotFound))
	}

	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "get project events: resolve prefixes", err)
		return
	}
	matches, err := h.resolveProjectMeta(r.Context(), projectID, prefixes, teamFilter, caller, crToEffective)
	if err != nil {
		writeProjectStorageError(w, err, http.StatusInternalServerError, "get project events: "+err.Error())
		return
	}
	match, ok := h.resolveSingleProjectMatch(w, matches)
	if !ok {
		return
	}
	if err := h.checkProjectAccess(caller, match.team, crToEffective); err != nil {
		if _, ok := err.(*accessDeniedError); ok {
			httputil.WriteError(w, http.StatusNotFound, "project not found")
			return
		}
		httputil.WriteError(w, http.StatusForbidden, err.Error())
		return
	}

	limit := projectEventsDefaultLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			httputil.WriteError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = n
	}
	if limit > projectEventsMaxLimit {
		limit = projectEventsMaxLimit
	}
	// kind selects the ledger family; anything but "" / "control_action"
	// is rejected so a typo cannot silently filter the wrong ledger.
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	switch kind {
	case "", "control_action":
	default:
		httputil.WriteError(w, http.StatusBadRequest, "kind must be empty or control_action")
		return
	}
	anchor := eventsCursorAnchor{}
	hasCursor := false
	if raw := strings.TrimSpace(r.URL.Query().Get("cursor")); raw != "" {
		a, ok := decodeEventsCursor(raw)
		if !ok {
			httputil.WriteError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		// Cursors are bound to the feed they were issued from: the anchor
		// records the issuing kind ("" = default task-transition feed)
		// and the two feeds share no positions, so a cross-feed cursor
		// would resume at a meaningless offset. Cursors issued before the
		// kind field existed carry no Kind (format upgrade); they are
		// only meaningful for the default feed, so a non-empty kind
		// rejects them exactly like any other mismatch.
		if a.Kind != kind {
			httputil.WriteError(w, http.StatusBadRequest, "cursor_kind_mismatch")
			return
		}
		anchor = a
		hasCursor = true
	}

	events := h.collectProjectEvents(r.Context(), match.meta, match.team)
	if kind == "control_action" {
		// Audit ledger family: replace the task-transition aggregation with
		// the control-actions derived from the project meta. The cursor and
		// pagination machinery below is reused unchanged.
		events = controlActionEvents(match.meta)
	}
	resp := projectEventsResponse{ProjectID: projectID, Events: []projectEvent{}}
	if hasCursor && anchor.V != eventsCursorVersion {
		// A pre-seq (content-tuple) cursor has no unambiguous identity
		// under the new contract; answer an explicit reset instead of
		// matching by ambiguous content.
		resp.CursorExpired = true
		httputil.WriteJSON(w, http.StatusOK, resp)
		return
	}
	offset := 0
	if hasCursor {
		resume, ok := resumeAfterAnchor(events, anchor)
		if !ok {
			// The anchor cannot be located unambiguously: it was
			// truncated out of the retained history, it never existed,
			// or it points into a seq-less duplicate group whose snapshot
			// was truncated (its occurrence index may have shifted).
			// Resuming would silently skip or repeat events, so signal an
			// explicit reset instead.
			resp.CursorExpired = true
			httputil.WriteJSON(w, http.StatusOK, resp)
			return
		}
		offset = resume
	}
	if offset < len(events) {
		pageEnd := offset + limit
		if pageEnd > len(events) {
			pageEnd = len(events)
		}
		resp.Events = events[offset:pageEnd]
		if pageEnd < len(events) {
			resp.NextCursor = encodeEventsCursorFor(events, pageEnd-1, kind)
		}
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

// resumeAfterAnchor maps a decoded cursor to the position immediately
// after its anchored event in the freshly rebuilt list. ok=false means
// the anchor cannot be resumed unambiguously; the caller answers
// cursor_expired.
//
// An identity with exactly one occurrence resumes by exact match —
// robust while the per-task cap truncates already-read events and new
// events append at the tail (the documented cursor-validity contract).
// A seq-less legacy identity can occur several times (duplicates in one
// second share seq=0); those cursors carry Occ (which occurrence) and N
// (list length at issuance) and resume only while the snapshot has not
// shrunk, so the occurrence index still names the anchored event.
func resumeAfterAnchor(events []projectEvent, a eventsCursorAnchor) (int, bool) {
	if a.N > 0 && int64(len(events)) < a.N {
		// The snapshot truncated: the oldest entries dropped, and a
		// legacy occurrence index may have shifted. Refuse rather than
		// guess.
		return 0, false
	}
	occ := int64(0)
	lastPos := -1
	for i, e := range events {
		if e.Ts != a.Ts || e.TaskID != a.TaskID || e.Seq != a.Seq {
			continue
		}
		if a.N > 0 {
			if occ == a.Occ {
				return i + 1, true
			}
		} else {
			lastPos = i
		}
		occ++
	}
	if a.N > 0 {
		return 0, false // the anchored occurrence is gone (truncated)
	}
	if lastPos == -1 {
		return 0, false // anchor truncated away or never existed
	}
	if occ != 1 {
		// Became ambiguous (a seq-less duplicate group without a
		// snapshot marker — a cursor issued before the occurrence
		// format). Refuse rather than guess an occurrence direction.
		return 0, false
	}
	return lastPos + 1, true
}

// collectProjectEvents reads every task meta of the project graph and
// merges their transition histories into one ascending list (ts, then
// task_id, then action for a stable order within a shared timestamp).
func (h *ProjectHandler) collectProjectEvents(ctx context.Context, meta *projectMeta, team string) []projectEvent {
	graphTasks := meta.Tasks
	if meta.PlanType == "loop" && meta.Loop != nil {
		graphTasks = meta.Loop.Tasks
	}
	taskIDs := make([]string, 0, len(graphTasks))
	seen := map[string]bool{}
	for _, t := range graphTasks {
		if t.TaskID == "" || seen[t.TaskID] {
			continue
		}
		seen[t.TaskID] = true
		taskIDs = append(taskIDs, t.TaskID)
	}
	if len(taskIDs) == 0 {
		return nil
	}
	var keys []string
	for _, id := range taskIDs {
		keys = append(keys, taskMetaKeys(id, team)...)
	}
	type histResult struct {
		taskID  string
		history []taskTransition
	}
	results := make([]histResult, len(keys))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, key := range keys {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, key string) {
			defer wg.Done()
			defer func() { <-sem }()
			data, err := h.oss.GetObject(ctx, key)
			if err != nil || len(data) == 0 {
				return
			}
			var raw map[string]any
			if json.Unmarshal(data, &raw) != nil {
				return
			}
			// Ownership check, mirroring readTasksDetail: the meta must
			// name this graph task and this project, or it is not mixed in.
			taskID := keyForTaskID(key, taskIDs)
			if str(raw["task_id"]) != taskID || str(raw["project_id"]) != meta.ProjectID {
				return
			}
			results[i] = histResult{taskID: taskID, history: parseTaskHistory(raw["history"])}
		}(i, key)
	}
	wg.Wait()

	// First non-empty match per task id wins (team prefix first, same
	// precedence as readTasksDetail).
	byTask := make(map[string][]taskTransition, len(taskIDs))
	for _, res := range results {
		if res.taskID == "" || len(res.history) == 0 {
			continue
		}
		if _, ok := byTask[res.taskID]; ok {
			continue
		}
		byTask[res.taskID] = res.history
	}
	var events []projectEvent
	for id, history := range byTask {
		for _, t := range history {
			events = append(events, projectEvent{
				Ts:     t.Ts,
				TaskID: id,
				From:   t.From,
				To:     t.To,
				Actor:  t.Actor,
				Action: t.Action,
				Note:   t.Note,
				Seq:    t.Seq,
			})
		}
	}
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].Ts != events[j].Ts {
			return events[i].Ts < events[j].Ts
		}
		if events[i].TaskID != events[j].TaskID {
			return events[i].TaskID < events[j].TaskID
		}
		return events[i].Action < events[j].Action
	})
	return events
}

// controlActionEvents derives the project's control-action audit ledger as
// projectEvent values for the ?kind=control_action feed. Each entry is
// project-level (task_id empty, no writer-persisted seq), so cursors
// anchored inside this feed use the occurrence/snapshot mechanism the
// feed already provides for seq-less identities.
func controlActionEvents(meta *projectMeta) []projectEvent {
	if len(meta.ControlActions) == 0 {
		return nil
	}
	events := make([]projectEvent, 0, len(meta.ControlActions))
	for _, a := range meta.ControlActions {
		events = append(events, projectEvent{
			Ts:     a.At,
			TaskID: "",
			Actor:  a.Actor,
			Action: "control." + a.Action,
			Note:   a.Reason,
		})
	}
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].Ts != events[j].Ts {
			return events[i].Ts < events[j].Ts
		}
		return events[i].Action < events[j].Action
	})
	return events
}

// projectHistoryLimit caps the retained meta.json snapshots per project.
// Snapshots are written on every human intervention (pause/resume/replan/
// cancel/complete), so the limit bounds storage growth while keeping a
// meaningful timeline window for inspection and rollback.
const projectHistoryLimit = 50

// projectMetaCommitMaxBytes caps the commit body at 1 MiB: a project meta is
// small by construction, and the cap bounds the request before it reaches
// storage.
const projectMetaCommitMaxBytes = 1 << 20

// pauseSourcesField is the exact JSON key the task runtime persists and
// reads. Go's struct decoding matches JSON names case-insensitively, so a
// struct-based presence check accepts "PAUSE_SOURCES":["user"] while the
// runtime reads the exact lowercase key (the round-11 maintainer repro:
// the check passed and the durable pause stayed cleared). The helpers below
// therefore parse the object maps and bind to the exact key; a case variant
// is reported as an ambiguity the caller rejects.
const pauseSourcesField = "pause_sources"

// canonicalProjectStatuses are the exact project-status values the rest of
// the system reads: the Controller's own PauseProject / ResumeProject /
// ReplanProject compare with ==, and the TeamHarness gate treats exactly
// "paused" as paused and exactly "active" as runnable. The metadata
// endpoint stores the body byte-for-byte, so any other spelling — " paused ",
// "PAUSED", "" — would persist a value no reader interprets the way the
// writer meant (round 15).
var canonicalProjectStatuses = map[string]struct{}{
	"active":    {},
	"paused":    {},
	"completed": {},
}

// writeMetaConflict writes the standard 409 body for a stale meta commit:
// the caller must re-read, merge and retry (#1402).
func writeMetaConflict(w http.ResponseWriter) {
	httputil.WriteJSON(w, http.StatusConflict, struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{Code: "conflict", Message: "project meta changed since the read; re-read, merge and retry"})
}

// PutProjectMeta conditionally commits a project's full meta.json against
// the version the caller read (the controller-side conditional commit
// endpoint, #1402). The worker's filesync path used to `mc stat` and then
// `mc cp` unconditionally: when a Controller handler committed a pause into
// the meta in between, the blind copy clobbered it (remote
// pause_sources=[], gate unpaused) while the sync still reported
// ok=true/synced=true. This endpoint removes the blind write — the commit
// is a strict If-Match CAS (PutObjectIfMatchStrict) bound to the ETag the
// caller passes, and a mismatch is a 409 the client must resolve by
// re-reading, merging and retrying.
//
// PUT /api/v1/projects/{id}/meta
//
//	Header If-Match: <ETag from the read / previous commit> (required)
//	Body: the full meta.json as a JSON object (<= 1 MiB), written through
//	byte-for-byte (no re-marshal, so the stored bytes equal the commit).
//
// Responses: 428 missing If-Match · 413 body > 1 MiB · 400 body not a JSON
// object · 404 unknown project · 403 worker outside its team · 409 ETag
// mismatch · 503 backend without strict conditional writes ·
// 200 {"etag": <new ETag of the committed version>}.
//
// No history snapshot and no control-action audit entry: this is the
// worker's high-frequency commit path, and amplifying every commit with
// extra writes would widen the write storm this endpoint exists to close.
// The intervention audit trail stays on the lifecycle endpoints.
// Idempotency is intrinsic to If-Match: re-sending the same body against
// the same version succeeds once; the second attempt sees the new ETag and
// fails with 409 until it re-reads.
// GetProjectMeta serves GET /api/v1/projects/{id}/meta: the stored meta.json
// verbatim plus its ETag — the read half of the conditional commit pair
// (PutProjectMeta requires that ETag as If-Match). Access rules are the same
// as every other project read (: scoped callers see 404, never 403).
func (h *ProjectHandler) GetProjectMeta(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if projectID == "" {
		writeError(w, http.StatusBadRequest, "project id is required")
		return
	}
	// Meta cutover: the service row is authoritative when the reader is
	// installed and the caller is authenticated. The service enforces its own
	// project read gate on the claims (denied reads of existing projects stay
	// 403; hidden ones 404), so trying it first does not bypass hiding.
	// A 404/5xx falls back to the legacy OSS meta below, where the legacy
	// access checks re-apply. X-Workflow-Source reports which source served.
	metaSource := false
	if h.taskForgeReader != nil {
		if caller := authpkg.CallerFromContext(r.Context()); caller != nil {
			ctx := taskforge.WithClaims(r.Context(), taskForgeClaims(caller, r, h.taskForgeClaimsAudience))
			svc, rerr := h.taskForgeReader.GetProjectMeta(ctx, projectID)
			if rerr == nil {
				etag := contentETag(svc)
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("ETag", etag)
				w.Header().Set("X-Workflow-Source", "service")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(svc)
				return
			}
			if !errors.Is(rerr, taskforge.ErrNotFound) {
				slog.Warn("U4-3 meta cutover: service read failed; falling back to OSS meta", "project", projectID, "err", rerr)
			}
			metaSource = true
		}
	}
	pwc, failed := h.readProjectWriteContext(w, r)
	if failed {
		return
	}
	if metaSource {
		w.Header().Set("X-Workflow-Source", "meta")
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil && caller.Role == authpkg.RoleWorker && !callerMatchesStorageTeam(caller, pwc.team, pwc.crToEffective) {
		writeError(w, http.StatusForbidden, "worker can only read project meta in its own team")
		return
	}
	data, err := h.oss.GetObject(r.Context(), pwc.key)
	if err != nil {
		writeProjectStorageError(w, err, http.StatusInternalServerError, "read project meta: "+err.Error())
		return
	}
	etag := contentETag(data)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// contentETag returns the MD5 hex digest of data — the ETag MinIO assigns
// to a single-part PutObject. Computing it from the read bytes (rather than
// a separate stat) binds the write's precondition to exactly the version
// that was read.
func contentETag(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// nowFunc is the clock behind utcTimestamp. It is a package-level var (not a
// let-bound function) so tests can pin it to a fixed instant and exercise
// operation sequences inside a single wall-clock second deterministically —
// the id_rule v1.2 regression, where pause→resume→pause within one second
// must still yield three distinct events because the identity is the
// committed audit_seq, never the clock.
var nowFunc = time.Now

// utcTimestamp returns an RFC3339 UTC timestamp for the audit fields
// (updated_at / created_at).
func utcTimestamp() string {
	return nowFunc().UTC().Format(time.RFC3339)
}

// authzActor returns the human-readable identity of the caller for the audit
// fields (updated_by). Admin/Manager use their username; team leaders and L2
// humans use "username (role)".
func authzActor(caller *authpkg.CallerIdentity) string {
	if caller == nil || caller.Username == "" {
		return "unknown"
	}
	if caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleManager {
		return caller.Username
	}
	return fmt.Sprintf("%s (%s)", caller.Username, caller.Role)
}

// controlActionEntry is one record in the project's control-action audit
// ledger (meta.json controlActions). One entry is written per control
// action — pause/resume/replan/cancel/complete — on both the success and
// the failure path of the write endpoint.
type controlActionEntry struct {
	ActionID  string `json:"action_id"`
	ProjectID string `json:"project_id"`
	Action    string `json:"action"` // pause|resume|replan|cancel|complete
	Actor     string `json:"actor"`
	Role      string `json:"role"`
	At        string `json:"at"`
	Reason    string `json:"reason,omitempty"`
	Result    string `json:"result"` // ok|error
}

// controlActionsLimit caps the retained control-action audit entries per
// project (oldest dropped, count preserved) so a long-running project's
// meta.json cannot grow unbounded.
const controlActionsLimit = 200

// projectWriteContext is the resolved write target: the project meta, its
// owning team, its exact object key, and the object's ETag at read time.
// The ETag binds the read version to the write — writeProjectMeta performs
// a conditional write against it, so any concurrent modification between
// read and write fails with 409 instead of being silently overwritten.
type projectWriteContext struct {
	meta          *projectMeta
	team          string
	key           string
	etag          string
	crToEffective map[string]string
}

// readProjectWriteContext resolves the project + key + access check for a
// write endpoint. Returns (meta, team, key, false) on success; on failure it
// writes the HTTP error response and returns (nil, "", "", true).
func (h *ProjectHandler) readProjectWriteContext(w http.ResponseWriter, r *http.Request) (*projectWriteContext, bool) {
	projectID := r.PathValue("id")
	if projectID == "" {
		writeError(w, http.StatusBadRequest, "project id is required")
		return nil, true
	}
	caller := authpkg.CallerFromContext(r.Context())
	teamFilter := r.URL.Query().Get("team")
	prefixes, crToEffective, err := h.teamProjectPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "resolve prefixes", err)
		return nil, true
	}
	// Same resolution rules as the read endpoints: all matches collected,
	// ambiguous id → 409 with ?team= qualifier. Writing through a silent
	// first-match would let an id collision mutate the wrong team's project.
	matches, err := h.resolveProjectMeta(r.Context(), projectID, prefixes, teamFilter, caller, crToEffective)
	if err != nil {
		// resolveProjectMeta only touches object storage: map a store
		// availability fault to 503 storage_unavailable (state unknown,
		// retry later), keep the 500 for any other error.
		writeProjectStorageError(w, err, http.StatusInternalServerError, "resolve project meta: "+err.Error())
		return nil, true
	}
	meta, team, ok := h.resolveSingleProject(w, matches)
	if !ok {
		return nil, true
	}
	pwc := &projectWriteContext{meta: meta, team: team, crToEffective: crToEffective}
	for _, m := range matches {
		if m.meta == meta {
			pwc.key = m.key
			pwc.etag = m.etag
			break
		}
	}
	// hide project existence from scoped callers (L2 / team leader) who
	// do not own this project — same 404 semantics as GetProjectWorkflow.
	if err := h.checkProjectAccess(caller, team, crToEffective); err != nil {
		if _, ok := err.(*accessDeniedError); ok {
			writeError(w, http.StatusNotFound, "project not found")
			return nil, true
		}
		writeError(w, http.StatusForbidden, err.Error())
		return nil, true
	}
	return pwc, false
}

// writeError is a local alias helper for handlers in this file to keep the
// write endpoints readable.
func writeError(w http.ResponseWriter, status int, message string) {
	httputil.WriteError(w, status, message)
}

// isSafeTaskID mirrors TeamHarness _safe_id ([A-Za-z0-9][A-Za-z0-9._-]*).
// Task ids become segments of TaskMeta object keys
// (shared/tasks/{id}/meta.json) and are embedded in the GetTaskArtifact
// path allowlist, so separators and traversal characters must be rejected.
func isSafeTaskID(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '_' || r == '-'):
		default:
			return false
		}
	}
	return true
}
