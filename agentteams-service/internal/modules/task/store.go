package task

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/audit"
)

var (
	// ErrNotFound marks a missing task row.
	ErrNotFound = errors.New("task: not found")
	// ErrVersionConflict marks a stale If-Match / expected version.
	ErrVersionConflict = errors.New("task: version conflict")
	// ErrMissingSubmission marks a submit without a submission id.
	ErrMissingSubmission = errors.New("task: submit requires a submission id")
	// ErrMissingReason marks a block without a reason.
	ErrMissingReason = errors.New("task: block requires a reason")
	// ErrCancelReasonRequired marks a cancel without a reason (upstream
	// cancel_task always carries a durable, audited reason).
	ErrCancelReasonRequired = errors.New("task: cancel requires a reason")
	// ErrCancellationConflict marks a retry that does not match the
	// committed cancellation (upstream cancellation_conflict).
	ErrCancellationConflict = errors.New("task: cancellation conflicts with existing cancellation")
	// ErrLeaseHeld marks a claim on a live lease held by another holder.
	ErrLeaseHeld = errors.New("task: lease held by another holder")
	// ErrLeaseExpired marks a submit from an expired lease.
	ErrLeaseExpired = errors.New("task: lease expired")
	// ErrApprovalSettled marks a decision on an approval node that is not
	// pending/in_progress: the node is missing, not an approval node, or
	// already settled (completed/blocked/cancelled) (C5, L582).
	ErrApprovalSettled = errors.New("task: approval node already settled")
	// ErrApprovalDuplicate marks a repeated decision on the same request:
	// 0054 uk_workflow_approval(instance_id, node_key, reviewer_uid,
	// request_id) rejects the second insert (1062) (C5, .
	ErrApprovalDuplicate = errors.New("task: duplicate workflow approval decision")
)

// Task is the business row read and written by the store.
type Task struct {
	ID              string
	ProjectUID      string
	ParentTaskID    string
	ExecutingTeamID string
	// A1 (13/30 §3/§12.2, upstream #1646): dispatch team, main/execution kind,
	// and the access scope for project-less tasks ('' project + scope fields).
	TaskKind   string // main|execution (default main)
	TeamID     string // dispatch team (backfilled from project owner team)
	MainTaskID string // main task for execution children
	ScopeType  string // team|agent|principal (default team)
	ScopeID    string // team uid / agent uid / principal uid
	// Standalone is create-time context only (not a tasks column): the task
	// belongs to a standalone (owner_scope=global) project and its access
	// scope resolves from the caller instead of the project's team.
	Standalone bool
	// A5 (13/30 §7): review gate — reviewer list, round budget, gate status
	// (none|in_review|approved|rejected|escalated) and current round.
	ReviewersJSON   json.RawMessage
	MaxReviewRounds int
	ReviewStatus    string
	ReviewRound     int
	// A1 , follow-up): the workflow node this task belongs to —
	// its workstream instance for team-scoped tasks. Set by the Create hook
	// in the same transaction (U6) and kept in lockstep by Transition
	// L578: node state and task state update in the same tx).
	WorkflowInstanceID string
	WorkflowNodeKey    string
	Title              string
	Description        string
	Status             State
	Priority           int
	AssigneeType       string
	AssigneeID         string
	CreatorType        string
	CreatorID          string
	BlockedReason      string
	SubmissionID       string
	AcceptanceRef      string
	LeaseID            string
	LeaseHolderType    string
	LeaseHolderID      string
	LeaseUntil         time.Time
	Attempt            int64
	Version            int64
	DecisionClass      string
	SubmittedByType    string
	SubmittedByID      string
	SubmittedAt        time.Time
	CancelReason       string
	ReplacementTaskID  string
	CancelledAt        time.Time
	DecisionStatus     string
	ResultStatus       string
	ResultJSON         json.RawMessage
	ResultDigest       string
	// Checklist (P2 checklist A+): the entry list plus denormalized done/total
	// counters. A checklist exists only when ChecklistTotal > 0.
	ChecklistJSON  json.RawMessage
	ChecklistDone  int
	ChecklistTotal int
	CreatedAt      time.Time
	UpdatedAt      time.Time
	// (c), DECISION-BATCH-20261121-NIGHT): retry lineage pointer
	// (column since 0053-tasks-retry-of.sql, wired into the row here). The
	// multi-round new-row creation site stays controller-side
	// (task_plan_dispatch.go revision_of -> CreateTaskMeta); the service
	// keeps the column writable and accepts it on create only.
	RetryOfTaskID string
	// (b)): origin-family columns (0059-tasks-s4-columns.sql).
	// App-level immutability: only the create path may write them — no
	// UPDATE statement in the module sets them, so the guarantee is
	// structural. Server-owned; the meta-commit endpoints never write them.
	SourceEventID      string
	FinalRecipientType string
	FinalRecipientID   string
	DispatchAgentID    string
	// rooms (16-数据模型 §4.4 rule 5): the Matrix room this task is
	// discussed in (the leader-pulled group, 先项目再房间). Written ONLY on
	// the create path (origin-family immutability); the L1 rooms
	// endpoint surfaces it via ListProjectTaskRooms.
	OriginRoomID string
	// the opaque residual task meta document (tasks.metadata_json).
	// Read and written by the meta-commit endpoint only.
	MetadataJSON json.RawMessage
}

// Actor carries the caller identity written to events and audit rows.
type Actor struct {
	Type           string
	ID             string
	OnBehalfOfType string
	OnBehalfOfID   string
	RequestID      string
	TokenJTI       string
	Client         string
	// Human is the controller's privileged-human attestation (Human CR
	// permissionLevel 1, signed in the claims). Human-gated writes accept
	// Type=="human" or (Type=="system" && Human).
	Human bool
}

// ListQuery filters List.
type ListQuery struct {
	ProjectUID string
	Status     State
	AssigneeID string
	// ParentTaskID filters the subtasks of one main task; RootsOnly keeps
	// only tasks without a parent (the board's main-task view).
	ParentTaskID string
	// TeamID filters tasks by dispatch team (A1 scope tasks).
	TeamID string
	// SelfActorID/SelfActorType narrow the list to tasks "related to" that
	// actor (D11, TaskForge Worker list): created by, assigned to, or leased
	// by the actor. Actor types are matched when the task has one, so a
	// human/worker id collision cannot widen the list; an empty task actor
	// type stays compatible with legacy rows.
	SelfActorID   string
	SelfActorType string
	RootsOnly     bool
	Limit         int
	// Offset skips rows for the same stable ordering used by List.
	// The handler emits next_offset when a page may be truncated so
	// clients can walk all task rows without relying on the 200-row cap.
	Offset int
}

// TransitionOpts are the action-specific inputs of Transition.
type TransitionOpts struct {
	ExpectedVersion int64
	SubmissionID    string
	Reason          string
	ApprovalID      string
	IdempotencyKey  string
	// ResultStatus/ResultJSON/AcceptanceRef carry the submission/acceptance
	// payloads (upstream result fences).
	ResultStatus  string
	ResultJSON    json.RawMessage
	AcceptanceRef string
	// ReplacementTaskID is the optional replacement for a cancelled task
	// (upstream cancel_task replacementTaskId).
	ReplacementTaskID string
	// ProtocolEnforce toggles the upstream review/decision gates and
	// submission-identity fences on cancellation.
	ProtocolEnforce bool
	// EnforceWorkerSubmitOwnership makes the HTTP submit route require a
	// Worker actor to be the task's current lease holder or assignee. The
	// direct store path leaves it off so internal/system transitions keep
	// their existing contract.
	EnforceWorkerSubmitOwnership bool
	// UnblockKind/UnblockRef/UnblockAt are recorded when a task is blocked
	// with an L1 unblock condition (dependency|approval|attention|time).
	UnblockKind string
	UnblockRef  string
	UnblockAt   string
	// the complete action's final report (required) and artifact
	// references (each must resolve to a registered task_artifacts row).
	Report    string
	Artifacts []string
}

// Store is the work-schema task store.
type Store struct {
	DB *sql.DB
	// Ops is the ops pool used for the task-write Idempotency-Key ledger
	// (ops.idempotency_keys). nil disables replay.
	Ops *sql.DB
	// Res is the resources-schema pool (L1 rooms endpoint reads the
	// res.project_rooms bindings). nil keeps single-schema test stores
	// (ListResProjectRooms then returns an empty list).
	Res *sql.DB
	// ResSchema is the resources schema name parsed from the Res DSN.
	// Project create binds project_rooms inside the work transaction with a
	// schema-qualified INSERT, so the project row and its primary room
	// binding commit together on the shared v1 database instance. Empty
	// keeps the legacy separate-transaction fallback (tests / split
	// deployments) where the binding runs after the project commit.
	ResSchema string
	// Policies, when set, enforces config.policy quota (kind=quota) on task
	// creation. nil disables enforcement.
	Policies QuotaPolicySource
	// ApprovalPolicies, when set, overrides the built-in approval policy for
	// approval requests and the r1 accept gate (config.policy kind=approval).
	ApprovalPolicies ApprovalPolicySource
	// Allowlists, when set, restricts task creates/reassigns to the configured
	// assignee/team allowlist (config.policy kind=allowlist).
	Allowlists TaskAllowlistSource
	Now        func() time.Time
}

// NewStore returns a Store backed by db (the work pool).
func NewStore(db *sql.DB) *Store { return &Store{DB: db} }

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

const taskColumns = "id, project_uid, parent_task_id, executing_team_id, title, description, status, priority, assignee_type, assignee_id, creator_type, creator_id, blocked_reason, submission_id, attempt, version, COALESCE(decision_class,''), COALESCE(submitted_by_type,''), COALESCE(submitted_by_id,''), submitted_at, COALESCE(result_status,''), COALESCE(result_json,'null'), COALESCE(result_digest,''), COALESCE(cancel_reason,''), COALESCE(replacement_task_id,''), cancelled_at, COALESCE(decision_status,''), created_at, updated_at, lease_id, lease_holder_type, lease_holder_id, lease_until, checklist_json, checklist_done, checklist_total, COALESCE(task_kind,'main'), COALESCE(team_id,''), COALESCE(main_task_id,''), COALESCE(scope_type,'team'), COALESCE(scope_id,''), COALESCE(reviewers_json,'[]'), max_review_rounds, COALESCE(review_status,'none'), review_round, COALESCE(workflow_instance_id,''), COALESCE(workflow_node_key,''), COALESCE(metadata_json,'null'), COALESCE(retry_of_task_id,''), COALESCE(source_event_id,''), COALESCE(final_recipient_type,''), COALESCE(final_recipient_id,''), COALESCE(dispatch_agent_id,''), COALESCE(acceptance_ref,'')"

// Create inserts a planned task and its first event in one transaction.
func (s *Store) Create(ctx context.Context, t *Task, a Actor) (*Task, error) {
	if t == nil || strings.TrimSpace(t.ID) == "" || strings.TrimSpace(t.Title) == "" {
		return nil, invalidRequest("task: create: id and title are required")
	}
	// A1: the project is optional; scope fields resolve access for
	// project-less tasks (see scope.go).
	if err := validateTaskKind(t.TaskKind); err != nil {
		return nil, err
	}
	if t.TaskKind == "" {
		t.TaskKind = TaskKindMain
	}
	if err := validateScopeType(t.ScopeType); err != nil {
		return nil, err
	}
	if t.ScopeType == "" {
		t.ScopeType = ScopeTeam
	}
	if err := validateDecisionClass(t.DecisionClass); err != nil {
		return nil, err
	}
	if t.DecisionClass == "" {
		t.DecisionClass = DefaultDecisionClass
	}
	s.resolveProjectForTask(ctx, t)
	now := s.now()
	t.Status = StatePlanned
	t.Version = 1
	t.CreatedAt, t.UpdatedAt = now, now
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateParentTx(ctx, tx, t.ID, t.ProjectUID, t.ParentTaskID); err != nil {
			return fmt.Errorf("task: create %q: %w", t.ID, err)
		}
		if t.MainTaskID != "" {
			if err := validateMainTaskTx(ctx, tx, t.ID, t.MainTaskID); err != nil {
				return fmt.Errorf("task: create %q: %w", t.ID, err)
			}
		}
		if t.ProjectUID != "" {
			if err := s.checkQuotaTx(ctx, tx, t.ProjectUID); err != nil {
				return err
			}
		}
		if err := s.checkAllowlist(ctx, t.ProjectUID, t.ExecutingTeamID, t.AssigneeID); err != nil {
			return err
		}
		if externalActor(a) && strings.EqualFold(strings.TrimSpace(t.AssigneeType), "external") {
			// External workers are execution identities; they may not assign
			// work (including to themselves or other external workers).
			return ErrForbidden
		}
		// (c)/(b)): the retry lineage pointer and the four
		// origin-family columns are written ONLY here — the create path is
		// the only write authority for them (app-level immutability).
		// (lossless-migration pin): the initial metadata_json residual is
		// written ONLY here (create path = the only write authority, same
		// app-level immutability as the origin-family columns above). Empty
		// residual stores NULL (scanTask maps NULL back to nil).
		var metaArg any
		if len(t.MetadataJSON) > 0 && string(t.MetadataJSON) != "null" {
			metaArg = string(t.MetadataJSON)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO tasks (id, project_uid, parent_task_id, executing_team_id, task_kind, team_id, main_task_id, scope_type, scope_id, title, description, status, priority, assignee_type, assignee_id, creator_type, creator_id, decision_class, version, created_at, updated_at, retry_of_task_id, source_event_id, final_recipient_type, final_recipient_id, dispatch_agent_id, origin_room_id, metadata_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.ID, nullStr(t.ProjectUID), nullStr(t.ParentTaskID), nullStr(t.ExecutingTeamID), t.TaskKind,
			nullStr(t.TeamID), nullStr(t.MainTaskID), t.ScopeType, nullStr(t.ScopeID), t.Title, nullStr(t.Description), string(t.Status), t.Priority,
			nullStr(t.AssigneeType), nullStr(t.AssigneeID), nullStr(t.CreatorType), nullStr(t.CreatorID), t.DecisionClass, now, now,
			nullStr(t.RetryOfTaskID), nullStr(t.SourceEventID), nullStr(t.FinalRecipientType), nullStr(t.FinalRecipientID), nullStr(t.DispatchAgentID), nullStr(t.OriginRoomID), metaArg)
		if err != nil {
			return fmt.Errorf("task: create %q: %w", t.ID, err)
		}

		// F2 (U6 lazy generation): the first task created for a project
		// dispatch team gets its workstream instance in the same
		// transaction (C9: the partition key is the A1 team_id field).
		if t.ProjectUID != "" && t.TeamID != "" {
			instID, nodeKey, err := linkTaskToWorkstreamTx(ctx, tx, t.ProjectUID, t.TeamID, t.ID, t.Title, string(t.Status), a, now)
			if err != nil {
				return fmt.Errorf("task: create %q: %w", t.ID, err)
			}
			t.WorkflowInstanceID, t.WorkflowNodeKey = instID, nodeKey
		}
		if err := insertEvent(ctx, tx, t, "", t.Status, "task.created", Action("create"), a, "", now); err != nil {
			return err
		}
		return auditRecord(ctx, tx, t, a, "task.create", now)
	})
	if err != nil {
		return nil, err
	}
	// A5: the DB defaults for the review gate (applied on insert) — mirror
	// them on the returned in-memory row so the create view is accurate.
	t.ReviewersJSON = json.RawMessage("[]")
	t.MaxReviewRounds = 3
	t.ReviewStatus = ReviewNone
	t.ReviewRound = 0
	return t, nil
}

// Get reads one task by id.
func (s *Store) Get(ctx context.Context, id string) (*Task, error) {
	row := s.DB.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ?", id)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task: get %q: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("task: get %q: %w", id, err)
	}
	return t, nil
}

// EffectiveListLimit applies the service list bounds (default 50, max 200).
func EffectiveListLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 200 {
		return 200
	}
	return limit
}

// List returns tasks matching q (newest first, limit default 50/max 200).
func (s *Store) List(ctx context.Context, q ListQuery) ([]*Task, error) {
	limit := EffectiveListLimit(q.Limit)
	sqlStr := "SELECT " + taskColumns + " FROM tasks WHERE 1=1"
	args := make([]any, 0, 4)
	if q.ProjectUID != "" {
		sqlStr += " AND project_uid = ?"
		args = append(args, q.ProjectUID)
	}
	if q.Status != "" {
		sqlStr += " AND status = ?"
		args = append(args, string(q.Status))
	}
	if q.AssigneeID != "" {
		sqlStr += " AND assignee_id = ?"
		args = append(args, q.AssigneeID)
	}
	if q.ParentTaskID != "" {
		sqlStr += " AND parent_task_id = ?"
		args = append(args, q.ParentTaskID)
	}
	if q.TeamID != "" {
		sqlStr += " AND team_id = ?"
		args = append(args, q.TeamID)
	}
	if q.SelfActorID != "" {
		actorType := strings.TrimSpace(q.SelfActorType)
		if actorType == "" {
			actorType = "worker"
		}
		sqlStr += " AND ((creator_id = ? AND COALESCE(creator_type,'') IN ('', ?)) OR (assignee_id = ? AND COALESCE(assignee_type,'') IN ('', ?)) OR (lease_holder_id = ? AND COALESCE(lease_holder_type,'') IN ('', ?)))"
		args = append(args, q.SelfActorID, actorType, q.SelfActorID, actorType, q.SelfActorID, actorType)
	}
	if q.RootsOnly {
		sqlStr += " AND parent_task_id IS NULL"
	}
	sqlStr += " ORDER BY updated_at DESC, id DESC LIMIT ?"
	args = append(args, limit)
	if q.Offset > 0 {
		sqlStr += " OFFSET ?"
		args = append(args, q.Offset)
	}
	rows, err := s.DB.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, fmt.Errorf("task: list: %w", err)
	}
	defer rows.Close()
	out := make([]*Task, 0, limit)
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("task: list scan: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("task: list rows: %w", err)
	}
	return out, nil
}

// Transition applies a named action under a row lock, bumps the version, and
// writes the event and audit row in the same transaction.
func (s *Store) Transition(ctx context.Context, id string, action Action, a Actor, o TransitionOpts) (*Task, error) {
	var result *Task
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", id)
		t, err := scanTask(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task: transition %q: %w", id, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("task: transition %q: %w", id, err)
		}
		// Frozen is absorbing: only the attention approval close may release
		// it (upstream attention.json); every other transition is refused.
		if t.DecisionStatus == "frozen" {
			return fmt.Errorf("task: transition %q: %w", id, ErrTaskFrozen)
		}
		if externalActor(a) {
			if !externalTaskActionAllowed(action) {
				return ErrForbidden
			}
			if !externalCanExecuteTask(t, a) {
				return ErrForbidden
			}
		}
		if err := externalAssigneeAcceptance(t, action, a); err != nil {
			return err
		}
		// Submission fence: an exact resubmission (same id + same canonical
		// result digest) returns the original result; anything else conflicts
		// (upstream submission_conflict).
		submittedDuplicate := false
		if action == ActionSubmit && t.Status == StateSubmitted {
			digest := ResultDigest(o.ResultJSON)
			if len(o.ResultJSON) == 0 {
				digest = ResultDigest([]byte(`{}`))
			}
			if t.SubmissionID != "" && t.SubmissionID == o.SubmissionID && (t.ResultDigest == "" || digest == t.ResultDigest) {
				result = t
				return nil
			}
			submittedDuplicate = true
		}
		// Committed-cancellation retry: the exact same reason + replacement
		// is an idempotent success; anything else is a conflict (upstream
		// cancellation_conflict).
		if action == ActionCancel && t.Status == StateCancelled {
			if strings.TrimSpace(o.Reason) == t.CancelReason && strings.TrimSpace(o.ReplacementTaskID) == t.ReplacementTaskID {
				result = t
				return nil
			}
			return ErrCancellationConflict
		}
		if o.ExpectedVersion != 0 && t.Version != o.ExpectedVersion {
			return fmt.Errorf("task: transition %q: %w", id, ErrVersionConflict)
		}
		if submittedDuplicate {
			return ErrSubmissionConflict
		}
		// Worker ownership: a Worker submit is only valid while it holds
		// the current lease or is the task assignee. Exact idempotent
		// resubmissions were already handled above; any new submission from
		// another holder/assignee is refused before it can record a result.
		if action == ActionSubmit && o.EnforceWorkerSubmitOwnership && a.Type == "worker" && !workerSubmitAllowed(t, a) {
			return fmt.Errorf("task: transition %q: %w", id, ErrForbidden)
		}
		if err := guardTaskTransitionTx(ctx, tx, t, action); err != nil {
			return err
		}
		if action == ActionSubmit && t.Status == StateInProgress && !t.LeaseUntil.IsZero() && t.LeaseUntil.Before(s.now()) {
			return fmt.Errorf("task: transition %q: %w", id, ErrLeaseExpired)
		}
		var next State
		if action == ActionSubmit {
			if o.ResultStatus, err = ValidateResultStatus(o.ResultStatus); err != nil {
				return err
			}
			if len(o.ResultJSON) == 0 {
				o.ResultJSON = json.RawMessage(`{}`)
			}
			t.ResultStatus, t.ResultJSON, t.ResultDigest = o.ResultStatus, o.ResultJSON, ResultDigest(o.ResultJSON)
			t.SubmittedByType, t.SubmittedByID, t.SubmittedAt = a.Type, a.ID, s.now()
		}
		if action == ActionAccept {
			if err := s.protocolAcceptGate(ctx, t, o); err != nil {
				return err
			}
			o.AcceptanceRef = strings.TrimSpace(o.AcceptanceRef)
			if utf8.RuneCountInString(o.AcceptanceRef) > 1024 {
				return invalidRequest("task: accept: acceptance_ref must be at most 1024 characters")
			}
		}
		if action == ActionCancel {
			o.Reason = strings.TrimSpace(o.Reason)
			if o.Reason == "" {
				return ErrCancelReasonRequired
			}
			o.ReplacementTaskID = strings.TrimSpace(o.ReplacementTaskID)
			if len(o.ReplacementTaskID) > 64 || strings.ContainsAny(o.ReplacementTaskID, " \t\n") {
				return fmt.Errorf("task: cancel: invalid replacement_task_id")
			}
			if o.ProtocolEnforce && t.SubmissionID != "" {
				if o.SubmissionID == "" {
					return ErrSubmissionIdentityRequired
				}
				if o.SubmissionID != t.SubmissionID {
					return ErrSubmissionIdentityMismatch
				}
			}
		}
		// the final report is the contract of complete — a task
		// without one is an invalid request, not a state conflict.
		if action == ActionComplete && strings.TrimSpace(o.Report) == "" {
			return invalidRequest("task: complete requires a final report")
		}
		switch action {
		case ActionRestore:
			approvalErr := checkRestoreApproval(ctx, tx, id, o.ApprovalID)
			approved := approvalErr == nil
			next, err = Restore(t.Status, approved)
			if err != nil {
				if errors.Is(err, ErrApprovalRequired) && errors.Is(approvalErr, ErrApprovalRejected) {
					return ErrApprovalRejected
				}
				return fmt.Errorf("task: transition %q: %w", id, err)
			}
		case ActionComplete:
			// in_progress -> completed, validated here (the action
			// is outside the contract transition table on purpose).
			if t.Status != StateInProgress {
				return fmt.Errorf("task: transition %q: %w", id, &TransitionError{From: t.Status, Action: action})
			}
			for _, ref := range o.Artifacts {
				ref = strings.TrimSpace(ref)
				if ref == "" {
					return invalidRequest("task: complete: artifact references must be non-empty")
				}
				var n int
				if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_artifacts WHERE task_id = ? AND (artifact_id = ? OR name = ?)", id, ref, ref).Scan(&n); err != nil {
					return fmt.Errorf("task: complete artifact check %q: %w", ref, err)
				}
				if n == 0 {
					return fmt.Errorf("%w: %q is not registered for this task", ErrArtifactInvalid, ref)
				}
			}
			// Upstream complete semantics (agentteams-controller
			// task_complete.go): the final report is the result and the
			// task completes with result_status SUCCESS.
			next = StateCompleted
			t.ResultStatus = "SUCCESS"
			resultDoc := map[string]any{"report": strings.TrimSpace(o.Report)}
			if len(o.Artifacts) > 0 {
				resultDoc["artifacts"] = o.Artifacts
			}
			raw, err := json.Marshal(resultDoc)
			if err != nil {
				return fmt.Errorf("task: complete result doc: %w", err)
			}
			t.ResultJSON, t.ResultDigest = raw, ResultDigest(raw)
		default:
			next, err = Apply(t.Status, action)
			if err != nil {
				return fmt.Errorf("task: transition %q: %w", id, err)
			}
		}
		if action == ActionSubmit {
			if strings.TrimSpace(o.SubmissionID) == "" {
				return ErrMissingSubmission
			}
		}
		if action == ActionBlock && strings.TrimSpace(o.Reason) == "" {
			return ErrMissingReason
		}
		now := s.now()
		before := t.Status
		if action == ActionAccept {
			var pending int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_dependencies WHERE task_id = ? AND state <> 'satisfied'", id).Scan(&pending); err != nil {
				return fmt.Errorf("task: accept dependency gate: %w", err)
			}
			if pending > 0 {
				return ErrDependencyNotSatisfied
			}
		}
		blockedReasonArg := nullStr(o.Reason)
		if action == ActionCancel {
			blockedReasonArg = nil
		}
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET status = ?, version = version + 1, updated_at = ?, submission_id = COALESCE(?, submission_id), blocked_reason = COALESCE(?, blocked_reason), lease_id = NULL, lease_holder_type = NULL, lease_holder_id = NULL, lease_until = NULL WHERE id = ? AND version = ?`,
			string(next), now, nullStr(o.SubmissionID), blockedReasonArg, id, t.Version)
		if err != nil {
			return fmt.Errorf("task: transition %q update: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("task: transition %q rows: %w", id, err)
		}
		if n == 0 {
			return fmt.Errorf("task: transition %q: %w", id, ErrVersionConflict)
		}
		if action == ActionSubmit {
			// A new submission invalidates any review of the previous result.
			if _, err := tx.ExecContext(ctx, "DELETE FROM task_reviews WHERE task_id = ?", id); err != nil {
				return fmt.Errorf("task: transition %q review fence: %w", id, err)
			}
		}
		if action == ActionCancel {
			if _, err := tx.ExecContext(ctx, "UPDATE tasks SET cancel_reason = ?, replacement_task_id = ?, cancelled_at = ? WHERE id = ?", o.Reason, nullStr(o.ReplacementTaskID), now, id); err != nil {
				return fmt.Errorf("task: transition %q cancel fields: %w", id, err)
			}
			t.CancelReason, t.ReplacementTaskID, t.CancelledAt = o.Reason, o.ReplacementTaskID, now
			if err := s.propagateCancellation(ctx, tx, t, a, now); err != nil {
				return err
			}
		}
		if action == ActionSubmit {
			if _, err := tx.ExecContext(ctx, "UPDATE tasks SET result_status = ?, result_json = ?, result_digest = ?, submitted_by_type = ?, submitted_by_id = ?, submitted_at = ? WHERE id = ?",
				t.ResultStatus, []byte(t.ResultJSON), t.ResultDigest, nullStr(t.SubmittedByType), nullStr(t.SubmittedByID), t.SubmittedAt, id); err != nil {
				return fmt.Errorf("task: transition %q result fence: %w", id, err)
			}
		}
		if action == ActionComplete {
			// persist the final result the same way submit does.
			if _, err := tx.ExecContext(ctx, "UPDATE tasks SET result_status = ?, result_json = ?, result_digest = ? WHERE id = ?",
				t.ResultStatus, []byte(t.ResultJSON), t.ResultDigest, id); err != nil {
				return fmt.Errorf("task: transition %q result fence: %w", id, err)
			}
		}
		if action == ActionAccept {
			if _, err := tx.ExecContext(ctx, `UPDATE task_dependencies SET state = 'satisfied', updated_at = ? WHERE depends_on_task_id = ? AND state = 'pending'`, now, id); err != nil {
				return fmt.Errorf("task: accept release deps: %w", err)
			}
		}
		if action == ActionAccept && o.AcceptanceRef != "" {
			if _, err := tx.ExecContext(ctx, "UPDATE tasks SET acceptance_ref = ? WHERE id = ?", o.AcceptanceRef, id); err != nil {
				return fmt.Errorf("task: transition %q acceptance ref: %w", id, err)
			}
			t.AcceptanceRef = o.AcceptanceRef
		}
		t.Status = next
		t.Version++
		t.UpdatedAt = now
		if o.SubmissionID != "" {
			t.SubmissionID = o.SubmissionID
		}
		if o.Reason != "" {
			t.BlockedReason = o.Reason
		}
		// A1 L578): the linked workflow node mirrors the task status
		// in the same transaction. Unlinked tasks (no workstream) are
		// untouched; a sync failure rolls the transition back (fail-closed).
		if t.WorkflowInstanceID != "" && t.WorkflowNodeKey != "" {
			if _, err := tx.ExecContext(ctx, "UPDATE workflow_nodes SET status = ?, updated_at = ?, version = version + 1 WHERE instance_id = ? AND node_key = ?", string(next), now, t.WorkflowInstanceID, t.WorkflowNodeKey); err != nil {
				return fmt.Errorf("task: transition %q node sync: %w", id, err)
			}
		}
		if err := insertEvent(ctx, tx, t, before, next, "task."+string(action), action, a, o.IdempotencyKey, now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task."+string(action), now); err != nil {
			return err
		}
		if err := insertTaskOutbox(ctx, tx, t, "task."+string(action), map[string]any{"action": string(action), "from": string(before)}, now); err != nil {
			return err
		}
		// A4 (13/30 section 6): a terminal task ends its task-bound loops and
		// answers the occurrences dispatched as this execution task.
		if err := s.onTaskTerminal(ctx, tx, t, now); err != nil {
			return err
		}
		if _, err := insertCheckpoint(ctx, tx, t, "auto", "", "", a, now); err != nil {
			return err
		}
		if err := trimAutoCheckpoints(ctx, tx, t.ID); err != nil {
			return err
		}
		if action == ActionBlock {
			if err := insertConditionOnBlock(ctx, tx, t, o, now); err != nil {
				return err
			}
		}
		result = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// workerSubmitAllowed reports whether the Worker actor is the current lease
// holder or assignee. Task-side actor types are matched when set (legacy rows
// with an empty type stay compatible) so a human/worker id collision cannot
// authorize a submit.
func workerSubmitAllowed(t *Task, a Actor) bool {
	if t == nil || a.ID == "" {
		return false
	}
	typeMatches := func(got string) bool { return got == "" || got == a.Type }
	if t.LeaseHolderID == a.ID && typeMatches(t.LeaseHolderType) {
		return true
	}
	if t.AssigneeID == a.ID && typeMatches(t.AssigneeType) {
		return true
	}
	return false
}

// withTx runs fn in a transaction and commits on success.
func (s *Store) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("task: begin transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("task: commit transaction: %w", err)
	}
	return nil
}

func insertEvent(ctx context.Context, tx *sql.Tx, t *Task, from, to State, kind string, action Action, a Actor, idem string, now time.Time) error {
	var seq int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?", t.ID).Scan(&seq); err != nil {
		return fmt.Errorf("task: next event seq: %w", err)
	}
	payload, _ := json.Marshal(map[string]any{"status": string(to), "action": string(action)})
	res, err := tx.ExecContext(ctx, `INSERT INTO task_events (event_id, seq, task_id, project_uid, kind, from_status, to_status, actor_type, actor_id, on_behalf_of_type, on_behalf_of_id, action, payload_json, idempotency_key, source, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'live', ?)`,
		NewID(), seq, t.ID, t.ProjectUID, kind, nullStr(string(from)), string(to),
		nullStr(a.Type), nullStr(a.ID), nullStr(a.OnBehalfOfType), nullStr(a.OnBehalfOfID), string(action), payload, nullStr(idem), now)
	if err != nil {
		return fmt.Errorf("task: insert event: %w", err)
	}
	// 任务状态转换与 workflow_events 关联写（task_event_id 关联）。
	// 默认关闭，由 AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS=1 启用；只写状态变化
	// 的事件（from != to），避免 checklist/attention 等非拓扑事件污染工作流时间线。
	if string(from) != string(to) {
		taskEventID, _ := res.LastInsertId()
		if werr := insertWorkflowEventForTask(ctx, tx, t, from, to, kind, action, a, taskEventID, now); werr != nil {
			return fmt.Errorf("task: insert workflow event: %w", werr)
		}
	}
	return nil
}

// insertWorkflowEventForTask 把一次任务状态转换写入项目工作流实例的
// workflow_events（ 关联：task_event_id 指向 task_events.id）。
// 环境开关关闭或项目没有 workflow 实例时跳过（legacy 项目不阻塞）。
func insertWorkflowEventForTask(ctx context.Context, tx *sql.Tx, t *Task, from, to State, kind string, action Action, a Actor, taskEventID int64, now time.Time) error {
	if os.Getenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS") != "1" {
		return nil
	}
	var instanceID, teamUID string
	err := tx.QueryRowContext(ctx,
		"SELECT instance_id, COALESCE(team_uid, '') FROM workflow_instances WHERE project_uid = ? AND status = 'active' ORDER BY (scope = 'project') DESC, created_at ASC LIMIT 1",
		t.ProjectUID).Scan(&instanceID, &teamUID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{"task_id": t.ID, "kind": kind, "action": string(action), "status": string(to)})
	for attempt := 0; attempt < 3; attempt++ {
		var seq int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) + 1 FROM workflow_events WHERE instance_id = ?", instanceID).Scan(&seq); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO workflow_events (event_id, project_uid, team_uid, instance_id, seq, event_type, node_key, from_status, to_status, actor_type, actor_id, on_behalf_of_type, on_behalf_of_id, task_event_id, payload_json, source, created_at) VALUES (?, ?, ?, ?, ?, 'node_status_changed', ?, ?, ?, ?, ?, ?, ?, ?, ?, 'live', ?)`,
			NewID(), t.ProjectUID, nullStr(teamUID), instanceID, seq, t.ID, nullStr(string(from)), string(to),
			nullStr(a.Type), nullStr(a.ID), nullStr(a.OnBehalfOfType), nullStr(a.OnBehalfOfID), taskEventID, payload, now)
		if err == nil {
			return nil
		}
		if !strings.Contains(err.Error(), "Duplicate entry") {
			return err
		}
	}
	return fmt.Errorf("workflow event seq conflict")
}

// checkRestoreApproval classifies the approval for a restore: missing/pending
// -> approval_required, rejected/expired -> approval_rejected.
func checkRestoreApproval(ctx context.Context, tx *sql.Tx, taskID, approvalID string) error {
	if strings.TrimSpace(approvalID) == "" {
		return ErrApprovalRequired
	}
	a, err := getApprovalTx(ctx, tx, approvalID)
	if errors.Is(err, ErrNotFound) {
		return ErrApprovalRequired
	}
	if err != nil {
		return err
	}
	if a.SubjectType != "task" || a.SubjectID != taskID || a.Action != "restore" {
		return ErrApprovalRequired
	}
	switch a.Status {
	case "approved":
		return nil
	case "pending":
		return ErrApprovalRequired
	default:
		return ErrApprovalRejected
	}
}

// checkReopenApproval classifies the approval for a terminal reopen
// the approval must target this task with action "reopen", and the
// deciding side must have satisfied the reviewer/lead bucket (defense in
// depth — DecideApproval already gates the decision on the row's
// required_role). Missing or pending is approval_required; rejected,
// expired, or decided by a role below reviewer is approval_rejected.
func checkReopenApproval(ctx context.Context, tx *sql.Tx, taskID, approvalID string) error {
	if strings.TrimSpace(approvalID) == "" {
		return ErrApprovalRequired
	}
	a, err := getApprovalTx(ctx, tx, approvalID)
	if errors.Is(err, ErrNotFound) {
		return ErrApprovalRequired
	}
	if err != nil {
		return err
	}
	if a.SubjectType != "task" || a.SubjectID != taskID || a.Action != "reopen" {
		return ErrApprovalRequired
	}
	switch a.Status {
	case "approved":
		if !roleSatisfies(ReopenRequiredRole, a.ResolvedRole) && !roleSatisfies(ReopenRequiredRole, a.RequiredRole) {
			return ErrApprovalRejected
		}
		return nil
	case "pending":
		return ErrApprovalRequired
	default:
		return ErrApprovalRejected
	}
}

func auditRecord(ctx context.Context, tx *sql.Tx, t *Task, a Actor, action string, now time.Time) error {
	v := t.Version
	return audit.Record(ctx, tx, audit.Event{
		RequestID: a.RequestID, ActorType: a.Type, ActorID: a.ID,
		OnBehalfOfType: a.OnBehalfOfType, OnBehalfOfID: a.OnBehalfOfID,
		ProjectUID: t.ProjectUID, TaskID: t.ID, Action: action, Decision: "allow",
		TokenJTI: a.TokenJTI, Client: a.Client, ResourceVersion: &v,
	}, now)
}

// auditRecordResource writes one allow row for a write whose subject is a
// project/team/loop/template rather than a task (task rows keep auditRecord).
// It runs in the caller transaction so the row is atomic with the write.
func auditRecordResource(ctx context.Context, tx *sql.Tx, a Actor, action, projectUID, teamUID string, version *int64, now time.Time) error {
	return audit.Record(ctx, tx, audit.Event{
		RequestID: a.RequestID, ActorType: a.Type, ActorID: a.ID,
		OnBehalfOfType: a.OnBehalfOfType, OnBehalfOfID: a.OnBehalfOfID,
		TeamUID: teamUID, ProjectUID: projectUID, Action: action, Decision: "allow",
		TokenJTI: a.TokenJTI, Client: a.Client, ResourceVersion: version,
	}, now)
}

// RecordAudit writes one standalone audit row (own transaction). The
// registration-layer guard uses it for deny rows and for the P2 manifest
// audit fallback; business writes must audit in their own tx instead.
func (s *Store) RecordAudit(ctx context.Context, e audit.Event) error {
	if s == nil || s.DB == nil {
		return errors.New("task: audit store unavailable")
	}
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error { return audit.Record(ctx, tx, e, now) })
}

type rowScanner interface{ Scan(dest ...any) error }

func scanTask(r rowScanner) (*Task, error) {
	var t Task
	var projectUID sql.NullString // A1: project-less tasks
	var parentID, execTeam, desc, at, aid, ct, cid, blocked, submission sql.NullString
	var leaseID, leaseHT, leaseHI sql.NullString
	var leaseUntil, submittedAt sql.NullTime
	var decisionClass, submittedByType, submittedByID, resultStatus, resultDigest sql.NullString
	var resultJSON []byte
	var cancelReason, replacementTaskID, decisionStatus sql.NullString
	var cancelledAt sql.NullTime
	var taskKind, teamID, mainTaskID, scopeType, scopeID sql.NullString
	var wfInstance, wfNodeKey sql.NullString
	// (c)/(b)/): lineage, origin-family and meta-residual columns.
	var retryOf, sourceEventID, finalRecipientType, finalRecipientID, dispatchAgentID sql.NullString
	var metadataJSON []byte
	var checklistJSON []byte
	var reviewersJSON []byte
	var maxRounds, reviewRound int
	var reviewStatus string
	var status string
	var acceptanceRef string
	err := r.Scan(&t.ID, &projectUID, &parentID, &execTeam, &t.Title, &desc, &status, &t.Priority, &at, &aid, &ct, &cid, &blocked, &submission, &t.Attempt, &t.Version, &decisionClass, &submittedByType, &submittedByID, &submittedAt, &resultStatus, &resultJSON, &resultDigest, &cancelReason, &replacementTaskID, &cancelledAt, &decisionStatus, &t.CreatedAt, &t.UpdatedAt, &leaseID, &leaseHT, &leaseHI, &leaseUntil, &checklistJSON, &t.ChecklistDone, &t.ChecklistTotal, &taskKind, &teamID, &mainTaskID, &scopeType, &scopeID, &reviewersJSON, &maxRounds, &reviewStatus, &reviewRound, &wfInstance, &wfNodeKey, &metadataJSON, &retryOf, &sourceEventID, &finalRecipientType, &finalRecipientID, &dispatchAgentID, &acceptanceRef)
	if err != nil {
		return nil, err
	}
	t.ProjectUID = projectUID.String
	t.ParentTaskID = parentID.String
	t.ExecutingTeamID, t.Description = execTeam.String, desc.String
	t.AssigneeType, t.AssigneeID = at.String, aid.String
	t.CreatorType, t.CreatorID = ct.String, cid.String
	t.BlockedReason, t.SubmissionID = blocked.String, submission.String
	t.DecisionClass, t.SubmittedByType, t.SubmittedByID = decisionClass.String, submittedByType.String, submittedByID.String
	t.ResultStatus, t.ResultDigest = resultStatus.String, resultDigest.String
	t.CancelReason, t.ReplacementTaskID = cancelReason.String, replacementTaskID.String
	t.DecisionStatus = decisionStatus.String
	if t.DecisionStatus == "" {
		t.DecisionStatus = "open"
	}
	if cancelledAt.Valid {
		t.CancelledAt = cancelledAt.Time
	}
	if len(resultJSON) > 0 && string(resultJSON) != "null" {
		t.ResultJSON = append(json.RawMessage(nil), resultJSON...)
	}
	if len(checklistJSON) > 0 && string(checklistJSON) != "null" {
		t.ChecklistJSON = append(json.RawMessage(nil), checklistJSON...)
	}
	if submittedAt.Valid {
		t.SubmittedAt = submittedAt.Time
	}
	t.TaskKind, t.TeamID, t.MainTaskID, t.ScopeType, t.ScopeID = taskKind.String, teamID.String, mainTaskID.String, scopeType.String, scopeID.String
	t.WorkflowInstanceID, t.WorkflowNodeKey = wfInstance.String, wfNodeKey.String
	if len(metadataJSON) > 0 && string(metadataJSON) != "null" {
		t.MetadataJSON = append(json.RawMessage(nil), metadataJSON...)
	}
	t.RetryOfTaskID, t.SourceEventID = retryOf.String, sourceEventID.String
	t.FinalRecipientType, t.FinalRecipientID, t.DispatchAgentID = finalRecipientType.String, finalRecipientID.String, dispatchAgentID.String
	if t.TaskKind == "" {
		t.TaskKind = "main"
	}
	if t.ScopeType == "" {
		t.ScopeType = "team"
	}
	t.ReviewersJSON = reviewersJSON
	if len(t.ReviewersJSON) == 0 {
		t.ReviewersJSON = json.RawMessage("[]")
	}
	t.MaxReviewRounds, t.ReviewStatus, t.ReviewRound = maxRounds, reviewStatus, reviewRound
	if t.ReviewStatus == "" {
		t.ReviewStatus = "none"
	}
	t.LeaseID, t.LeaseHolderType, t.LeaseHolderID = leaseID.String, leaseHT.String, leaseHI.String
	if leaseUntil.Valid {
		t.LeaseUntil = leaseUntil.Time
	}
	t.AcceptanceRef = acceptanceRef
	t.Status = State(status)
	return &t, nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewID returns a 26-character ULID (48-bit ms timestamp + 80-bit random).
func NewID() string {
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
	return string(b[:])
}

// Event is one row of the task timeline.
type Event struct {
	EventID    string
	Seq        int64
	Kind       string
	FromStatus string
	ToStatus   string
	ActorType  string
	ActorID    string
	Action     string
	CreatedAt  time.Time
}

// Timeline returns the newest events for a task (limit default 50).
func (s *Store) Timeline(ctx context.Context, id string, limit int) ([]Event, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT event_id, seq, kind, COALESCE(from_status, ''), to_status, COALESCE(actor_type, ''), COALESCE(actor_id, ''), COALESCE(action, ''), created_at FROM task_events WHERE task_id = ? ORDER BY seq DESC LIMIT ?", id, limit)
	if err != nil {
		return nil, fmt.Errorf("task: timeline: %w", err)
	}
	defer rows.Close()
	out := make([]Event, 0, limit)
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.EventID, &e.Seq, &e.Kind, &e.FromStatus, &e.ToStatus, &e.ActorType, &e.ActorID, &e.Action, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("task: timeline scan: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Checkpoint is one row of task_checkpoints.
type Checkpoint struct {
	CheckpointID string
	Seq          int64
	Kind         string
	Name         string
	StateHash    string
	Pinned       bool
	CreatedAt    time.Time
}

// Checkpoints lists checkpoints for a task (newest first).
func (s *Store) Checkpoints(ctx context.Context, id string, limit int) ([]Checkpoint, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT checkpoint_id, seq, kind, COALESCE(name, ''), state_hash, pinned, created_at FROM task_checkpoints WHERE task_id = ? ORDER BY seq DESC LIMIT ?", id, limit)
	if err != nil {
		return nil, fmt.Errorf("task: checkpoints: %w", err)
	}
	defer rows.Close()
	out := make([]Checkpoint, 0, limit)
	for rows.Next() {
		var c Checkpoint
		if err := rows.Scan(&c.CheckpointID, &c.Seq, &c.Kind, &c.Name, &c.StateHash, &c.Pinned, &c.CreatedAt); err != nil {
			return nil, fmt.Errorf("task: checkpoints scan: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Artifact is one row of task_artifacts, the artifact-declaration registry
// (0007 + 0041 storage refs + 0065 scope/kind/state/provenance).
//
// The first block keeps its historical Go field names and JSON encoding:
// GET /tasks/{id}/artifacts has always serialized those fields as
// ArtifactID / Name / ObjectKey / ... and the controller's completion
// flow decodes exactly those keys. The 0065 registry fields are additive
// snake_case fields; content_ref_json / provenance_json pass through as
// the raw JSON stored in the column (omitted while NULL).
type Artifact struct {
	ArtifactID string
	Name       string
	ObjectKey  string
	Provider   string `json:"provider,omitempty"`
	Bucket     string `json:"bucket,omitempty"`
	VersionID  string `json:"version_id,omitempty"`
	ETag       string `json:"etag,omitempty"`
	SnapshotID string `json:"snapshot_id,omitempty"`
	Size       int64
	Version    int64
	Sha256     string
	CreatedAt  time.Time

	// Registry extension (0065), additive and backward compatible. task_id /
	// project_uid / content_type / source are existing columns exposed for
	// the project aggregate (grouping by task) and provenance display.
	TaskID       string          `json:"task_id,omitempty"`
	ProjectUID   string          `json:"project_uid,omitempty"`
	ContentType  string          `json:"content_type,omitempty"`
	Source       string          `json:"source,omitempty"`
	ScopeKind    string          `json:"scope_kind,omitempty"`
	ScopeID      string          `json:"scope_id,omitempty"`
	Kind         string          `json:"kind,omitempty"`
	State        string          `json:"state,omitempty"`
	ContentRef   json.RawMessage `json:"content_ref_json,omitempty"`
	Provenance   json.RawMessage `json:"provenance_json,omitempty"`
	DeclaredFlag bool            `json:"declared_flag"`
}

// artifactColumns is the shared read projection for the registry. The
// leading columns keep the historical order; the 0065 fields follow.
const artifactColumns = "artifact_id, name, object_key, COALESCE(provider, ''), COALESCE(bucket, ''), COALESCE(version_id, ''), COALESCE(etag, ''), COALESCE(snapshot_id, ''), size, version, COALESCE(sha256, ''), created_at, COALESCE(task_id, ''), COALESCE(project_uid, ''), COALESCE(content_type, ''), COALESCE(source, ''), scope_kind, COALESCE(scope_id, ''), kind, state, content_ref_json, provenance_json, COALESCE(declared_flag, 0)"

// scanArtifact scans one artifactColumns row. JSON columns are read as
// bytes because MySQL returns NULL for rows without a content ref or
// provenance; nil stays nil (omitted from the API response).
func scanArtifact(row interface{ Scan(dest ...any) error }) (Artifact, error) {
	var a Artifact
	var contentRef, provenance []byte
	if err := row.Scan(&a.ArtifactID, &a.Name, &a.ObjectKey, &a.Provider, &a.Bucket, &a.VersionID, &a.ETag, &a.SnapshotID, &a.Size, &a.Version, &a.Sha256, &a.CreatedAt, &a.TaskID, &a.ProjectUID, &a.ContentType, &a.Source, &a.ScopeKind, &a.ScopeID, &a.Kind, &a.State, &contentRef, &provenance, &a.DeclaredFlag); err != nil {
		return Artifact{}, err
	}
	if len(contentRef) > 0 {
		a.ContentRef = json.RawMessage(append([]byte(nil), contentRef...))
	}
	if len(provenance) > 0 {
		a.Provenance = json.RawMessage(append([]byte(nil), provenance...))
	}
	return a, nil
}

// Artifacts lists artifacts for a task (newest first). Existing task-scope
// writers keep inserting with task_id and the 0065 defaults, so this query
// is unchanged apart from the added registry columns.
func (s *Store) Artifacts(ctx context.Context, id string) ([]Artifact, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT "+artifactColumns+" FROM task_artifacts WHERE task_id = ? ORDER BY created_at DESC, artifact_id DESC", id)
	if err != nil {
		return nil, fmt.Errorf("task: artifacts: %w", err)
	}
	defer rows.Close()
	out := make([]Artifact, 0, 8)
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, fmt.Errorf("task: artifacts scan: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ArtifactsByProject lists the artifacts declared in one project (newest
// first, limit/offset paginated, same 50/200 bounds as the task list):
// task-scope rows carried by project_uid plus project-scope rows
// (scope_kind='project', scope_id=project_uid). The caller resolves the
// project ref and enforces the project read ACL before calling this.
func (s *Store) ArtifactsByProject(ctx context.Context, projectUID string, limit, offset int) ([]Artifact, error) {
	limit = EffectiveListLimit(limit)
	if offset < 0 {
		offset = 0
	}
	rows, err := s.DB.QueryContext(ctx,
		"SELECT "+artifactColumns+" FROM task_artifacts WHERE project_uid = ? OR (scope_kind = 'project' AND scope_id = ?) ORDER BY created_at DESC, artifact_id DESC LIMIT ? OFFSET ?",
		projectUID, projectUID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("task: project artifacts: %w", err)
	}
	defer rows.Close()
	out := make([]Artifact, 0, limit)
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, fmt.Errorf("task: project artifacts scan: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Claim takes the task lease and moves the task to in_progress. A live lease
// held by another holder returns ErrLeaseHeld; an expired lease may be
// stolen. The same holder re-claiming a live lease is a no-op.
const (
	// Claim TTL contract (upstream claim-lease.json): 60s..3600s, default 300s.
	MinClaimTTL     = 60 * time.Second
	MaxClaimTTL     = 3600 * time.Second
	DefaultClaimTTL = 300 * time.Second
)

// ErrInvalidLeaseTTL marks a claim TTL outside the contract bounds.
var ErrInvalidLeaseTTL = errors.New("task: claim ttl must be between 60 and 3600 seconds")

func (s *Store) Claim(ctx context.Context, id, holderType, holderID string, ttl time.Duration, expectedVersion int64, a Actor) (*Task, error) {
	if ttl < MinClaimTTL || ttl > MaxClaimTTL {
		return nil, ErrInvalidLeaseTTL
	}
	// A Worker may only take the lease for itself. The HTTP handler already
	// derives the holder from signed claims; this store guard keeps every
	// other caller on the same invariant.
	if a.Type == "worker" && (a.ID == "" || holderType != "worker" || holderID != a.ID) {
		return nil, ErrForbidden
	}
	var result *Task
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", id)
		t, err := scanTask(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task: claim %q: %w", id, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("task: claim %q: %w", id, err)
		}
		if externalActor(a) && !externalCanExecuteTask(t, a) {
			return ErrForbidden
		}
		if total, _, err := childStatsTx(ctx, tx, id); err != nil {
			return err
		} else if total > 0 && t.TaskKind != "main" {
			return fmt.Errorf("task: claim %q: %w (%d subtask(s))", id, ErrCoordinatingParent, total)
		}
		if err := projectTerminalGuardTx(ctx, tx, t.ProjectUID); err != nil {
			return fmt.Errorf("task: claim %q: %w", id, err)
		}
		if t.Status == StateInProgress && t.LeaseUntil.After(now) {
			if t.LeaseHolderType == holderType && t.LeaseHolderID == holderID {
				result = t
				return nil
			}
			return fmt.Errorf("task: claim %q: %w", id, ErrLeaseHeld)
		}
		if expectedVersion != 0 && t.Version != expectedVersion {
			return fmt.Errorf("task: claim %q: %w", id, ErrVersionConflict)
		}
		next := StateInProgress
		if t.Status != StateInProgress {
			next, err = Apply(t.Status, ActionStart)
			if err != nil {
				return fmt.Errorf("task: claim %q: %w", id, err)
			}
		}
		leaseID := NewID()
		until := now.Add(ttl)
		res, err := tx.ExecContext(ctx, "UPDATE tasks SET status = ?, version = version + 1, updated_at = ?, attempt = attempt + 1, lease_id = ?, lease_holder_type = ?, lease_holder_id = ?, lease_until = ? WHERE id = ? AND version = ?",
			string(next), now, leaseID, holderType, holderID, until, id, t.Version)
		if err != nil {
			return fmt.Errorf("task: claim %q update: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("task: claim %q: %w", id, ErrVersionConflict)
		}
		before := t.Status
		t.Status, t.Version, t.UpdatedAt = next, t.Version+1, now
		t.LeaseID, t.LeaseHolderType, t.LeaseHolderID, t.LeaseUntil = leaseID, holderType, holderID, until
		t.Attempt++
		if err := insertEvent(ctx, tx, t, before, next, "task.claim", ActionStart, a, "", now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task.claim", now); err != nil {
			return err
		}
		result = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Renew extends the lease of the current holder from the renew time. The
// lease must be live and held by the caller (upstream claim-lease.json:
// renew extends from renew time, never beyond ttl, and fails after expiry).
func (s *Store) Renew(ctx context.Context, id, holderType, holderID string, ttl time.Duration) (*Task, error) {
	if ttl < MinClaimTTL || ttl > MaxClaimTTL {
		return nil, ErrInvalidLeaseTTL
	}
	var result *Task
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", id)
		t, err := scanTask(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task: renew %q: %w", id, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("task: renew %q: %w", id, err)
		}
		if t.Status != StateInProgress {
			return fmt.Errorf("task: renew %q: %w", id, ErrLeaseHeld)
		}
		if t.LeaseHolderType != holderType || t.LeaseHolderID != holderID {
			return fmt.Errorf("task: renew %q: %w", id, ErrLeaseHeld)
		}
		if !t.LeaseUntil.After(now) {
			return fmt.Errorf("task: renew %q: %w", id, ErrLeaseExpired)
		}
		until := now.Add(ttl)
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET lease_until = ?, version = version + 1, updated_at = ? WHERE id = ?", until, now, id); err != nil {
			return fmt.Errorf("task: renew %q: %w", id, err)
		}
		t.LeaseUntil, t.Version, t.UpdatedAt = until, t.Version+1, now
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.lease_renewed", Action("renew"), Actor{Type: holderType, ID: holderID}, "", now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, Actor{Type: holderType, ID: holderID}, "task.renew", now); err != nil {
			return err
		}
		result = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// propagateCancellation marks tasks that depend on a now-cancelled task:
// not-yet-started dependents become blocked (terminal, needs_reconcile),
// already-started dependents stay in their state but are flagged
// needs_reconcile; the dependency edges become blocked (upstream 1634).
func (s *Store) propagateCancellation(ctx context.Context, tx *sql.Tx, cancelled *Task, a Actor, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT t.id, t.status FROM tasks t JOIN task_dependencies d ON d.task_id = t.id WHERE d.depends_on_task_id = ? AND d.state = 'pending' FOR UPDATE`, cancelled.ID)
	if err != nil {
		return fmt.Errorf("task: cancel dependents: %w", err)
	}
	type dep struct {
		id     string
		status State
	}
	var deps []dep
	for rows.Next() {
		var d dep
		var st string
		if err := rows.Scan(&d.id, &st); err != nil {
			rows.Close()
			return fmt.Errorf("task: cancel dependents scan: %w", err)
		}
		d.status = State(st)
		deps = append(deps, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, d := range deps {
		next := d.status
		blockedReason := any(nil)
		needsReconcile := 1
		switch d.status {
		case StatePlanned, StatePrepared:
			next = StateBlocked
			blockedReason = "dependency cancelled"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = ?, blocked_reason = COALESCE(?, blocked_reason), needs_reconcile = ?, version = version + 1, updated_at = ?, lease_id = NULL, lease_holder_type = NULL, lease_holder_id = NULL, lease_until = NULL WHERE id = ?`, string(next), blockedReason, needsReconcile, now, d.id); err != nil {
			return fmt.Errorf("task: cancel dependent %s: %w", d.id, err)
		}
		depTask, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ?", d.id))
		if err != nil {
			return fmt.Errorf("task: cancel dependent reload: %w", err)
		}
		if err := insertEvent(ctx, tx, depTask, d.status, next, "task.dependency_cancelled", ActionCancel, a, "", now); err != nil {
			return err
		}
		if err := insertTaskOutbox(ctx, tx, depTask, "task.dependency_cancelled", map[string]any{"action": "cancel", "dependency_task_id": cancelled.ID}, now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_dependencies SET state = 'blocked', updated_at = ? WHERE depends_on_task_id = ? AND state = 'pending'`, now, cancelled.ID); err != nil {
		return fmt.Errorf("task: cancel dependency edges: %w", err)
	}
	return nil
}

// resolveProjectForTask fills a missing project linkage from the room
// bindings (res.project_rooms): intake tasks created by a Leader carry
// source_room_id/room_id in their metadata but no project_id, so without
// this fallback the task row (and its project feed) stays project-less.
// Nil Res keeps single-schema test stores on the old path.
func (s *Store) resolveProjectForTask(ctx context.Context, t *Task) {
	if t == nil || t.ProjectUID != "" || s.Res == nil || len(t.MetadataJSON) == 0 {
		return
	}
	var doc map[string]any
	if json.Unmarshal(t.MetadataJSON, &doc) != nil {
		return
	}
	rooms := make([]string, 0, 3)
	for _, key := range []string{"source_room_id", "room_id", "origin_room_id"} {
		if v, ok := doc[key].(string); ok && strings.TrimSpace(v) != "" {
			rooms = append(rooms, strings.TrimSpace(v))
		}
	}
	if t.OriginRoomID != "" {
		rooms = append(rooms, t.OriginRoomID)
	}
	for _, room := range rooms {
		var uid, team string
		if err := s.Res.QueryRowContext(ctx, "SELECT project_uid, COALESCE(team_uid, '') FROM res.project_rooms WHERE room_id = ?", room).Scan(&uid, &team); err == nil && uid != "" {
			t.ProjectUID = uid
			if t.TeamID == "" && team != "" {
				t.TeamID = team
			}
			return
		}
	}
}
