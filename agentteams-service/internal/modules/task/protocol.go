package task

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Upstream TeamHarness protocol errors (error-codes.json).
var (
	ErrReviewMissing              = errors.New("task: review record is required before accepting")
	ErrReviewNotPassed            = errors.New("task: review verdict is not pass")
	ErrSelfReview                 = errors.New("task: reviewer must differ from submitted_by")
	ErrSubmissionIdentityRequired = errors.New("task: submission_id is required")
	ErrSubmissionIdentityMismatch = errors.New("task: submission_id does not match the current submission")
	ErrSubmissionConflict         = errors.New("task: submit_task conflicts with existing submission")
	ErrResultStatusMismatch       = errors.New("task: result_status does not match the submitted result")
	ErrResultDigestMismatch       = errors.New("task: persisted result digest does not match its result")
	ErrMissingDecisionClass       = errors.New("task: decision_class is required (r1..r6)")
	ErrUnknownDecisionClass       = errors.New("task: decision_class must be one of r1..r6")
)

var decisionClasses = map[string]bool{"r1": true, "r2": true, "r3": true, "r4": true, "r5": true, "r6": true}

// DefaultDecisionClass is the upstream rule: an absent class reads as r4.
const DefaultDecisionClass = "r4"

func validateDecisionClass(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	if !decisionClasses[v] {
		return ErrUnknownDecisionClass
	}
	return nil
}

func decisionClassOf(t *Task) string {
	if t.DecisionClass == "" {
		return DefaultDecisionClass
	}
	return t.DecisionClass
}

// INTERRUPTED is the fifth protocol result status
// (agentteams-controller task_submit.go L61-67; protocol spec L181 — an
// INTERRUPTED submit value routes to the blocked terminal handling). The
// service accepts it verbatim as the stored result_status.
var allowedResultStatuses = map[string]bool{"SUCCESS": true, "SUCCESS_WITH_NOTES": true, "REVISION_NEEDED": true, "BLOCKED": true, "INTERRUPTED": true}

// ValidateResultStatus defaults to SUCCESS and rejects unknown values.
func ValidateResultStatus(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		v = "SUCCESS"
	}
	if !allowedResultStatuses[v] {
		return "", fmt.Errorf("%w: %s", ErrResultStatusMismatch, v)
	}
	return v, nil
}

// ResultDigest is the stable sha256 of the canonical result JSON. It is
// canonicalized (unmarshal+marshal) because MySQL normalizes JSON column
// bytes, so a digest over raw request bytes would not survive a round trip.
func ResultDigest(raw json.RawMessage) string {
	canonical := raw
	var v any
	if err := json.Unmarshal(raw, &v); err == nil {
		if b, err := json.Marshal(v); err == nil {
			canonical = b
		}
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// TaskReview is one work.task_reviews row.
type TaskReview struct {
	ReviewID   string
	TaskID     string
	ProjectUID string
	Verdict    string
	Reviewer   string
	Note       string
	CreatedAt  time.Time
}

// SetReview records the reviewer verdict for a submitted task (upstream
// review_task): only submitted tasks, verdict pass|fail, reviewer must differ
// from the submitter.
func (s *Store) SetReview(ctx context.Context, taskID, verdict, note string, a Actor) (*TaskReview, error) {
	if externalActor(a) {
		return nil, ErrForbidden
	}
	verdict = strings.ToLower(strings.TrimSpace(verdict))
	if verdict != "pass" && verdict != "fail" {
		return nil, invalidRequest("task: verdict must be pass|fail")
	}
	t, err := s.Get(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if t.Status != StateSubmitted {
		return nil, stateConflict(fmt.Sprintf("task: review %q: invalid transition (status %s)", taskID, t.Status))
	}
	if t.SubmittedByID != "" && (a.ID == t.SubmittedByID || a.OnBehalfOfID == t.SubmittedByID) {
		return nil, ErrSelfReview
	}
	reviewer := a.Type + ":" + a.ID
	if reviewer == ":" {
		reviewer = NewID()
	}
	r := &TaskReview{ReviewID: NewID(), TaskID: taskID, ProjectUID: t.ProjectUID, Verdict: verdict, Reviewer: reviewer, Note: note, CreatedAt: s.now()}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO task_reviews (review_id, task_id, project_uid, verdict, reviewer, reviewer_source, reviewer_team, note, scorecard_json, created_at) VALUES (?, ?, ?, ?, ?, 'runtime', NULL, ?, NULL, ?) ON DUPLICATE KEY UPDATE verdict = VALUES(verdict), reviewer = VALUES(reviewer), reviewer_source = VALUES(reviewer_source), note = VALUES(note), created_at = VALUES(created_at)",
			r.ReviewID, taskID, nullStr(t.ProjectUID), verdict, reviewer, nullStr(note), r.CreatedAt); err != nil {
			return fmt.Errorf("task: set review: %w", err)
		}
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.reviewed", Action("review"), a, "", r.CreatedAt); err != nil {
			return err
		}
		return auditRecord(ctx, tx, t, a, "task.review", r.CreatedAt)
	})
	if err != nil {
		return nil, err
	}
	return r, nil
}

// GetReview reads the task review (nil when none).
func (s *Store) GetReview(ctx context.Context, taskID string) (*TaskReview, error) {
	var r TaskReview
	err := s.DB.QueryRowContext(ctx, "SELECT review_id, task_id, COALESCE(project_uid,''), verdict, reviewer, COALESCE(note,''), created_at FROM task_reviews WHERE task_id = ?", taskID).
		Scan(&r.ReviewID, &r.TaskID, &r.ProjectUID, &r.Verdict, &r.Reviewer, &r.Note, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// protocolAcceptGate enforces the upstream positive-acceptance gates.
func (s *Store) protocolAcceptGate(ctx context.Context, t *Task, o TransitionOpts) error {
	if !o.ProtocolEnforce {
		return nil
	}
	r, err := s.GetReview(ctx, t.ID)
	if err != nil {
		return err
	}
	if r == nil {
		return ErrReviewMissing
	}
	if r.Verdict != "pass" {
		return ErrReviewNotPassed
	}
	if decisionClassOf(t) == "r1" {
		// Upstream r1 gate: a resolved approval carrying trusted-human
		// authority; self-approval by the assignee never counts, and the
		// approver must differ from the requester. A config.policy approval
		// rule for this project/action can waive the gate or change the
		// required role/quorum.
		// Default (no config.policy rule): the upstream r1 gate requires one
		// trusted-human approval. A project/global approval rule can waive it
		// (require_approval=false) or change the role/quorum.
		requireApproval := true
		requiredRole := "human"
		quorum := 1
		if s.ApprovalPolicies != nil {
			rule, ok, err := s.ApprovalPolicies.ApprovalRuleFor(ctx, t.ProjectUID, "accept")
			if err != nil {
				return err
			}
			if ok {
				requireApproval = rule.RequireApproval
				if rule.Policy.RequiredRole != "" {
					requiredRole = rule.Policy.RequiredRole
				}
				if rule.Policy.Quorum > 0 {
					quorum = rule.Policy.Quorum
				}
			}
		}
		if requireApproval {
			var n int
			if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals a JOIN tasks t ON t.id = a.subject_id
				WHERE a.subject_type = 'task' AND a.subject_id = ? AND a.action = 'accept' AND a.status = 'approved'
				  AND a.resolved_role = ?
				  AND a.approver_uid <> a.requested_by_uid
				  AND (t.assignee_id IS NULL OR t.assignee_id = '' OR a.approver_uid <> t.assignee_id)`, t.ID, requiredRole).Scan(&n); err != nil {
				return err
			}
			if n < quorum {
				return ErrApprovalRequired
			}
		}
	}
	if strings.TrimSpace(o.SubmissionID) == "" {
		return ErrSubmissionIdentityRequired
	}
	if t.SubmissionID != "" && o.SubmissionID != t.SubmissionID {
		return ErrSubmissionIdentityMismatch
	}
	if o.ResultStatus != "" && t.ResultStatus != "" && o.ResultStatus != t.ResultStatus {
		return ErrResultStatusMismatch
	}
	if t.ResultDigest != "" {
		if len(t.ResultJSON) > 0 && ResultDigest(t.ResultJSON) != t.ResultDigest {
			return ErrResultDigestMismatch
		}
	}
	return nil
}
