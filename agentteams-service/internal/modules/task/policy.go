package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrRateLimited marks a create rejected by a quota policy
// (config.policy kind=quota). The HTTP layer maps it to 429 rate_limited.
var ErrRateLimited = errors.New("task: rate_limited (quota exceeded)")

// QuotaPolicySource resolves the configured task quota for a project scope.
// A nil source (or ok=false) means no quota enforcement.
type QuotaPolicySource interface {
	QuotaFor(ctx context.Context, projectUID string) (maxTasks int, ok bool, err error)
}

// ApprovalRule is the effective config.policy approval rule for one action:
// whether approval is required at all, plus the required role/quorum/TTL.
type ApprovalRule struct {
	RequireApproval bool
	Policy          ApprovalPolicy
}

// ErrNotAllowlisted marks a create/reassign rejected by a config.policy
// allowlist (kind=allowlist).
var ErrNotAllowlisted = errors.New("task: assignee or team is not in the allowlist")

// TaskAllowlistSource resolves the configured allowlist for a project scope.
// A nil source (or configured=false) means no allowlist enforcement.
type TaskAllowlistSource interface {
	TaskAllowed(ctx context.Context, projectUID, teamID, assigneeID string) (allowed bool, configured bool, err error)
}

// checkAllowlist enforces the configured assignee/team allowlist.
func (s *Store) checkAllowlist(ctx context.Context, projectUID, teamID, assigneeID string) error {
	if s.Allowlists == nil || (teamID == "" && assigneeID == "") {
		return nil
	}
	allowed, configured, err := s.Allowlists.TaskAllowed(ctx, projectUID, teamID, assigneeID)
	if err != nil {
		return fmt.Errorf("task: allowlist policy: %w", err)
	}
	if configured && !allowed {
		return fmt.Errorf("%w: assignee=%q team=%q", ErrNotAllowlisted, assigneeID, teamID)
	}
	return nil
}

// ApprovalPolicySource resolves the configured approval policy for
// (project, action). A nil source (or ok=false) keeps the built-in defaults.
type ApprovalPolicySource interface {
	ApprovalRuleFor(ctx context.Context, projectUID, action string) (ApprovalRule, bool, error)
}

// approvalRule resolves the effective rule, falling back to the v1 default.
func (s *Store) approvalRule(ctx context.Context, projectUID, action string) (ApprovalRule, error) {
	if s.ApprovalPolicies != nil {
		if rule, ok, err := s.ApprovalPolicies.ApprovalRuleFor(ctx, projectUID, action); err != nil {
			return ApprovalRule{}, fmt.Errorf("task: approval policy: %w", err)
		} else if ok {
			if rule.Policy.Quorum <= 0 {
				rule.Policy.Quorum = 1
			}
			if rule.Policy.TTL <= 0 {
				rule.Policy.TTL = 24 * time.Hour
			}
			return rule, nil
		}
	}
	return ApprovalRule{RequireApproval: ApprovalRequired(action), Policy: DefaultApprovalPolicy(action)}, nil
}

// checkQuotaTx enforces the configured task quota inside the create
// transaction so concurrent creates cannot overshoot the limit.
func (s *Store) checkQuotaTx(ctx context.Context, tx *sql.Tx, projectUID string) error {
	if s.Policies == nil {
		return nil
	}
	maxTasks, ok, err := s.Policies.QuotaFor(ctx, projectUID)
	if err != nil {
		return fmt.Errorf("task: quota policy: %w", err)
	}
	if !ok {
		return nil
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE project_uid = ?", projectUID).Scan(&count); err != nil {
		return fmt.Errorf("task: quota count: %w", err)
	}
	if count >= maxTasks {
		return fmt.Errorf("%w: project %s already has %d task(s), max %d", ErrRateLimited, projectUID, count, maxTasks)
	}
	return nil
}
