package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/audit"
)

// Approval is one row of the generic work.approvals table (21 §4.6, D132).
type Approval struct {
	ApprovalID    string
	SubjectType   string
	SubjectID     string
	Action        string
	RequestedBy   string
	Reason        string
	RequiredRole  string
	Quorum        int
	ApproverType  string
	Status        string
	ApproverUID   string
	Comment       string
	Decision      string
	ResolvedRole  string
	ResolvedVia   string
	ResolvedActor string
	Version       int64
	ExpiresAt     time.Time
	DecidedAt     time.Time
	CreatedAt     time.Time
}

const approvalColumns = "approval_id, subject_type, subject_id, action, requested_by_uid, COALESCE(reason,''), COALESCE(required_role,''), quorum, COALESCE(approver_type,''), status, COALESCE(approver_uid,''), COALESCE(comment,''), COALESCE(decision,''), COALESCE(resolved_role,''), COALESCE(resolved_via,''), COALESCE(resolved_actor,''), version, expires_at, decided_at, created_at"

func scanApproval(row interface{ Scan(...any) error }) (*Approval, error) {
	var a Approval
	var expires, decided sql.NullTime
	if err := row.Scan(&a.ApprovalID, &a.SubjectType, &a.SubjectID, &a.Action, &a.RequestedBy, &a.Reason, &a.RequiredRole, &a.Quorum, &a.ApproverType, &a.Status, &a.ApproverUID, &a.Comment, &a.Decision, &a.ResolvedRole, &a.ResolvedVia, &a.ResolvedActor, &a.Version, &expires, &decided, &a.CreatedAt); err != nil {
		return nil, err
	}
	if expires.Valid {
		a.ExpiresAt = expires.Time
	}
	if decided.Valid {
		a.DecidedAt = decided.Time
	}
	return &a, nil
}

// ApprovalPolicy is the v1 approval policy for one action.
type ApprovalPolicy struct {
	RequiredRole string
	Quorum       int
	ApproverType string
	TTL          time.Duration
}

var destructiveApprovalActions = map[string]bool{
	"restore": true, "delete": true, "rollback": true, "rotate": true,
	// B13-1: terminal reopen is destructive and approval-gated.
	"reopen": true,
}

// ApprovalRequired reports whether the action is approval-gated by default
// (destructive actions, D29/59).
func ApprovalRequired(action string) bool { return destructiveApprovalActions[action] }

// DefaultApprovalPolicy returns the v1 one-step approval policy. Quorum > 1
// is reserved for a later decision (21 §4.6: v1 has no double sign-off).
// B13-1: reopen requires a reviewer/lead decider (RequiredRole "reviewer").
func DefaultApprovalPolicy(action string) ApprovalPolicy {
	p := ApprovalPolicy{Quorum: 1, TTL: 24 * time.Hour}
	if action == "reopen" {
		p.RequiredRole = ReopenRequiredRole
	}
	return p
}

func actorRole(a Actor) string {
	switch a.Type {
	case "human", "manager", "leader", "team_leader", "worker", "system":
		return a.Type
	default:
		return a.Type
	}
}

func roleSatisfies(required, actual string) bool {
	if required == "" {
		return true
	}
	if required == actual {
		return true
	}
	// Human roles satisfy the human-only gate; manager/leader satisfy
	// admin-ish review roles in v1.
	switch required {
	case "human", "reviewer":
		return actual == "human" || actual == "manager" || actual == "leader" || actual == "team_leader"
	case "admin", "owner":
		return actual == "manager" || actual == "leader" || actual == "team_leader"
	case "leader":
		return actual == "leader" || actual == "team_leader" || actual == "manager"
	}
	return false
}

// RequestApproval creates (or returns the existing pending) approval for a
// subject+action. The requester is recorded for self-approval denial.
func (s *Store) RequestApproval(ctx context.Context, subjectType, subjectID, action string, a Actor, reason string) (*Approval, error) {
	if strings.TrimSpace(subjectType) == "" || strings.TrimSpace(subjectID) == "" {
		return nil, invalidRequest("task: approval subject_type and subject_id are required")
	}
	action = strings.TrimSpace(action)
	if action == "" {
		action = "restore"
	}
	projectUID := ""
	if subjectType == "task" {
		_ = s.DB.QueryRowContext(ctx, "SELECT project_uid FROM tasks WHERE id = ?", subjectID).Scan(&projectUID)
	}
	rule, err := s.approvalRule(ctx, projectUID, action)
	if err != nil {
		return nil, err
	}
	policy := rule.Policy
	if a.ID == "" {
		a.ID = NewID()
	}
	now := s.now()
	var out *Approval
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var existingID string
		err := tx.QueryRowContext(ctx, "SELECT approval_id FROM approvals WHERE subject_type = ? AND subject_id = ? AND action = ? AND requested_by_uid = ? AND status = 'pending' LIMIT 1", subjectType, subjectID, action, a.ID).Scan(&existingID)
		if err == nil {
			a2, err := getApprovalTx(ctx, tx, existingID)
			if err != nil {
				return err
			}
			out = a2
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		id := NewID()
		if _, err := tx.ExecContext(ctx, "INSERT INTO approvals (approval_id, subject_type, subject_id, action, requested_by_uid, reason, required_role, quorum, approver_type, status, version, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', 1, ?, ?)",
			id, subjectType, subjectID, action, a.ID, nullStr(reason), nullStr(policy.RequiredRole), policy.Quorum, nullStr(policy.ApproverType), now.Add(policy.TTL), now); err != nil {
			return fmt.Errorf("task: create approval: %w", err)
		}
		if err := auditApproval(ctx, tx, subjectType, subjectID, a, "approval.request", "allow", now); err != nil {
			return err
		}
		if err := outboxForApproval(ctx, tx, subjectType, subjectID, "task.approval_requested", id, action, "pending", now); err != nil {
			return err
		}
		a2, err := getApprovalTx(ctx, tx, id)
		if err != nil {
			return err
		}
		out = a2
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RequestTaskRestore is the task-scoped shorthand used by the restore flow.
func (s *Store) RequestTaskRestore(ctx context.Context, taskID, requestedBy string) (*Approval, error) {
	if requestedBy == "" {
		requestedBy = NewID()
	}
	return s.RequestApproval(ctx, "task", taskID, "restore", Actor{Type: "human", ID: requestedBy}, "")
}

func getApprovalTx(ctx context.Context, tx *sql.Tx, id string) (*Approval, error) {
	a, err := scanApproval(tx.QueryRowContext(ctx, "SELECT "+approvalColumns+" FROM approvals WHERE approval_id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get approval: %w", err)
	}
	return a, nil
}

// GetApproval reads one approval.
func (s *Store) GetApproval(ctx context.Context, approvalID string) (*Approval, error) {
	a, err := scanApproval(s.DB.QueryRowContext(ctx, "SELECT "+approvalColumns+" FROM approvals WHERE approval_id = ?", approvalID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get approval: %w", err)
	}
	return a, nil
}

// DecideApproval resolves a pending approval with the 21 semantics: only
// humans/leaders/managers decide, the requester cannot self-approve, a
// worker cannot decide, and an optional If-Match version guards races.
func (s *Store) DecideApproval(ctx context.Context, approvalID string, a Actor, decision, comment string, expectedVersion int64) (*Approval, error) {
	switch decision {
	case "approve", "approved":
		decision = "approved"
	case "reject", "rejected":
		decision = "rejected"
	default:
		return nil, invalidRequest("task: decision must be approve|reject")
	}
	if a.Type == "worker" {
		return nil, fmt.Errorf("%w: worker cannot decide approvals", ErrForbidden)
	}
	if a.ID == "" {
		a.ID = NewID()
	}
	now := s.now()
	var out *Approval
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT "+approvalColumns+" FROM approvals WHERE approval_id = ? FOR UPDATE", approvalID)
		cur, err := scanApproval(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if expectedVersion > 0 && cur.Version != expectedVersion {
			return ErrVersionConflict
		}
		if cur.Status != "pending" {
			return fmt.Errorf("task: approval is %s: %w", cur.Status, ErrVersionConflict)
		}
		if cur.ExpiresAt.IsZero() == false && cur.ExpiresAt.Before(now) {
			return ErrApprovalExpired
		}
		if cur.RequestedBy == a.ID || (a.OnBehalfOfID != "" && cur.RequestedBy == a.OnBehalfOfID) {
			return fmt.Errorf("%w: requester cannot approve their own request", ErrForbidden)
		}
		if !roleSatisfies(cur.RequiredRole, actorRole(a)) {
			return fmt.Errorf("%w: approval requires role %s", ErrForbidden, cur.RequiredRole)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE approvals SET status = ?, approver_uid = ?, comment = ?, decision = ?, resolved_role = ?, resolved_via = 'approval_api', resolved_actor = ?, version = version + 1, decided_at = ? WHERE approval_id = ?",
			decision, a.ID, nullStr(comment), decision, nullStr(actorRole(a)), a.ID, now, approvalID); err != nil {
			return fmt.Errorf("task: decide approval: %w", err)
		}
		if err := outboxForApproval(ctx, tx, cur.SubjectType, cur.SubjectID, "task.approval_decided", approvalID, cur.Action, decision, now); err != nil {
			return err
		}
		if err := auditApproval(ctx, tx, cur.SubjectType, cur.SubjectID, a, "approval.decide", decision, now); err != nil {
			return err
		}
		out, err = getApprovalTx(ctx, tx, approvalID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ExpireApprovals rejects pending approvals past their deadline (service-
// driven timeout, 21/SERVICE-LIFECYCLE §5) and audits each decision.
func (s *Store) ExpireApprovals(ctx context.Context, now time.Time) (int, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT approval_id FROM approvals WHERE status = 'pending' AND expires_at IS NOT NULL AND expires_at < ? LIMIT 200", now)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	expired := 0
	for _, id := range ids {
		err := s.withTx(ctx, func(tx *sql.Tx) error {
			cur, err := getApprovalTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if cur.Status != "pending" || cur.ExpiresAt.IsZero() || !cur.ExpiresAt.Before(now) {
				return nil
			}
			res, err := tx.ExecContext(ctx, "UPDATE approvals SET status = 'rejected', decision = 'expired', resolved_via = 'timeout', resolved_actor = 'system', version = version + 1, decided_at = ? WHERE approval_id = ? AND status = 'pending'", now, id)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil
			}
			expired++
			if err := outboxForApproval(ctx, tx, cur.SubjectType, cur.SubjectID, "task.approval_expired", id, cur.Action, "expired", now); err != nil {
				return err
			}
			return auditApproval(ctx, tx, cur.SubjectType, cur.SubjectID, Actor{Type: "system", ID: "scanner"}, "approval.expire", "rejected", now)
		})
		if err != nil {
			return expired, err
		}
	}
	return expired, nil
}

// outboxForApproval writes the approval event into work.task_outbox for the
// notification publisher; task subjects carry project_uid/task_id.
func outboxForApproval(ctx context.Context, tx *sql.Tx, subjectType, subjectID, kind, approvalID, action, status string, now time.Time) error {
	payload := map[string]any{"approval_id": approvalID, "action": action, "status": status, "subject_type": subjectType, "subject_id": subjectID}
	var projectUID, taskID string
	if subjectType == "task" {
		if err := tx.QueryRowContext(ctx, "SELECT project_uid FROM tasks WHERE id = ?", subjectID).Scan(&projectUID); err != nil {
			return fmt.Errorf("task: approval subject %s: %w", subjectID, err)
		}
		taskID = subjectID
	}
	return insertTaskOutboxRow(ctx, tx, projectUID, taskID, kind, payload, now)
}

func auditApproval(ctx context.Context, tx *sql.Tx, subjectType, subjectID string, a Actor, action, decision string, now time.Time) error {
	e := audit.Event{RequestID: a.RequestID, ActorType: a.Type, ActorID: a.ID, OnBehalfOfType: a.OnBehalfOfType, OnBehalfOfID: a.OnBehalfOfID, TokenJTI: a.TokenJTI, Client: a.Client, Action: action, Decision: decision}
	if subjectType == "task" {
		var projectUID string
		if err := tx.QueryRowContext(ctx, "SELECT project_uid FROM tasks WHERE id = ?", subjectID).Scan(&projectUID); err == nil {
			e.ProjectUID, e.TaskID = projectUID, subjectID
		}
	}
	return audit.Record(ctx, tx, e, now)
}

// ListApprovals lists approvals (optional subject/status filters).
func (s *Store) ListApprovals(ctx context.Context, subjectType, subjectID, status string, limit int) ([]*Approval, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	q := "SELECT " + approvalColumns + " FROM approvals WHERE 1=1"
	args := []any{}
	if subjectType != "" {
		q += " AND subject_type = ?"
		args = append(args, subjectType)
	}
	if subjectID != "" {
		q += " AND subject_id = ?"
		args = append(args, subjectID)
	}
	if status != "" {
		q += " AND status = ?"
		args = append(args, status)
	}
	q += " ORDER BY created_at DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("task: list approvals: %w", err)
	}
	defer rows.Close()
	var out []*Approval
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
