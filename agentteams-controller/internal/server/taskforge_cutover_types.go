package server

import "context"

// TaskForge cutover hook types. These were originally defined on the
// (retired) ProjectHandler; they live here so the cutover wiring in
// http.go / internal_api.go keeps compiling after the TaskHandler
// retirement.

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

// SignalOutboxFunc publishes one controller signal into the task module's
// transactional outbox.
type SignalOutboxFunc func(ctx context.Context, eventKind, projectUID, taskID string, payload map[string]any) error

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
	// Version is the service workflow_instances version counter
	// (consistency anchor; surfaced as X-Workflow-Version).
	Version int64
	Nodes   []DBWorkflowNode
	Edges   []DBWorkflowEdge
}

// WorkflowReadFunc reads the DB projection; an error means "fall back to
// meta" (keeps meta as the fallback path).
type WorkflowReadFunc func(ctx context.Context, projectUID string) (*DBWorkflowView, error)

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
