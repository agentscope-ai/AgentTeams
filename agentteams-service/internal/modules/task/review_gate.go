// A5 review gate (13/30 §7): reviewer list + round budget + first-cast
// decides settlement + escalation when the budget runs out. Additive to the
// upstream single review (0034 task_reviews / POST /tasks/{id}/reviews),
// which is untouched. Settlement rule: the first valid cast of a round
// settles it (Jiuwen shape); a reject does not consume the round budget —
// the next StartReviewGate advances the round until rounds are exhausted,
// then the gate escalates to an admin decision.
package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	ReviewNone      = "none"
	ReviewInReview  = "in_review"
	ReviewApproved  = "approved"
	ReviewRejected  = "rejected"
	ReviewEscalated = "escalated"

	VerdictApprove = "approve"
	VerdictReject  = "reject"

	maxReviewRoundBudget = 10
)

var (
	ErrReviewNotConfigured = errors.New("task: review gate not configured")
	ErrReviewSettled       = errors.New("task: review gate round already settled")
	ErrReviewVoter         = errors.New("task: caller is not a gate reviewer")
	ErrReviewDuplicate     = errors.New("task: voter already voted this round")
	ErrReviewEscalated     = errors.New("task: review gate is escalated; only an admin may decide")
)

// ReviewTarget is one entry of the gate's reviewer list.
type ReviewTarget struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// ReviewVote is one per-round cast.
type ReviewVote struct {
	ID        string    `json:"id"`
	TaskID    string    `json:"task_id"`
	Round     int       `json:"round"`
	VoterType string    `json:"voter_type"`
	VoterID   string    `json:"voter_id"`
	Verdict   string    `json:"verdict"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// SetReviewGate configures the reviewer list and round budget. Only while
// the gate is not in_review; the budget is 1..10 and the list non-empty.
func (s *Store) SetReviewGate(ctx context.Context, taskID string, reviewers []ReviewTarget, maxRounds int, a Actor) (*Task, error) {
	if len(reviewers) == 0 {
		return nil, invalidRequest("task: reviewers must be non-empty")
	}
	if maxRounds < 1 || maxRounds > maxReviewRoundBudget {
		return nil, invalidRequest(fmt.Sprintf("task: max_review_rounds must be 1..%d", maxReviewRoundBudget))
	}
	enc, err := json.Marshal(reviewers)
	if err != nil {
		return nil, invalidRequest("task: bad reviewers json")
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", taskID))
		if err != nil {
			return err
		}
		if t.ReviewStatus == ReviewInReview {
			return stateConflict("task: review gate round in progress; settle it first")
		}
		now := s.now()
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET reviewers_json = ?, max_review_rounds = ? WHERE id = ?", enc, maxRounds, taskID); err != nil {
			return fmt.Errorf("task: set review gate: %w", err)
		}
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.review_gate_configured", Action("review_configure"), a, "", now); err != nil {
			return err
		}
		return auditRecord(ctx, tx, t, a, "task.review_gate.configure", now)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, taskID)
}

// StartReviewGate opens the next review round. When opening would exceed
// the round budget the gate escalates (admin decision required) instead of
// starting a new round.
func (s *Store) StartReviewGate(ctx context.Context, taskID string, a Actor) (*Task, error) {
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", taskID))
		if err != nil {
			return err
		}
		var list []ReviewTarget
		if err := json.Unmarshal(t.ReviewersJSON, &list); err != nil || len(list) == 0 {
			return ErrReviewNotConfigured
		}
		if t.Status == StateCompleted || t.Status == StateCancelled {
			return stateConflict(fmt.Sprintf("task: review gate on terminal task %s", t.Status))
		}
		now := s.now()
		next, status := nextGateStatus(t.ReviewRound, t.MaxReviewRounds)
		kind := "task.review_gate_started"
		if status == ReviewEscalated {
			kind = "task.review_gate_escalated"
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET review_status = ?, review_round = ? WHERE id = ?", status, next, taskID); err != nil {
			return fmt.Errorf("task: start review gate: %w", err)
		}
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, kind, Action("review_start"), a, "", now); err != nil {
			return err
		}
		return auditRecord(ctx, tx, t, a, "task.review_gate.start", now)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, taskID)
}

// CastReviewVote records one reviewer's cast for the open round. The first
// valid cast settles the round (approve -> approved, reject -> rejected).
// allowBypass covers admin callers who settle without being on the list.
func (s *Store) CastReviewVote(ctx context.Context, taskID, verdict, note string, a Actor, allowBypass bool) (*Task, error) {
	verdict = strings.ToLower(strings.TrimSpace(verdict))
	if verdict != VerdictApprove && verdict != VerdictReject {
		return nil, invalidRequest("task: verdict must be approve|reject")
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", taskID))
		if err != nil {
			return err
		}
		if t.ReviewStatus != ReviewInReview {
			if t.ReviewStatus == ReviewEscalated {
				return ErrReviewEscalated
			}
			return ErrReviewSettled
		}
		if !allowBypass && !inReviewerList(t.ReviewersJSON, a.Type, a.ID) {
			return ErrReviewVoter
		}
		var dummy string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM task_review_votes WHERE task_id = ? AND review_round = ? AND voter_id = ?", taskID, t.ReviewRound, a.ID).Scan(&dummy); err == nil {
			return ErrReviewDuplicate
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task: vote check: %w", err)
		}
		now := s.now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_review_votes (id, task_id, review_round, voter_type, voter_id, verdict, note, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			NewID(), taskID, t.ReviewRound, nullStr(a.Type), a.ID, verdict, nullStr(note), now); err != nil {
			return fmt.Errorf("task: cast vote: %w", err)
		}
		settled := ReviewApproved
		if verdict == VerdictReject {
			settled = ReviewRejected
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET review_status = ? WHERE id = ?", settled, taskID); err != nil {
			return fmt.Errorf("task: settle review: %w", err)
		}
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.review_gate_settled", Action("review_vote"), a, "", now); err != nil {
			return err
		}
		return auditRecord(ctx, tx, t, a, "task.review_gate.vote", now)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, taskID)
}

// DecideReviewGate is the admin settlement of an escalated gate.
func (s *Store) DecideReviewGate(ctx context.Context, taskID, verdict string, a Actor) (*Task, error) {
	verdict = strings.ToLower(strings.TrimSpace(verdict))
	if verdict != VerdictApprove && verdict != VerdictReject {
		return nil, invalidRequest("task: verdict must be approve|reject")
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", taskID))
		if err != nil {
			return err
		}
		if t.ReviewStatus != ReviewEscalated {
			return stateConflict("task: only an escalated gate may be decided by an admin")
		}
		settled := ReviewApproved
		if verdict == VerdictReject {
			settled = ReviewRejected
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET review_status = ? WHERE id = ?", settled, taskID); err != nil {
			return fmt.Errorf("task: decide review gate: %w", err)
		}
		now := s.now()
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.review_gate_decided", Action("review_decide"), a, "", now); err != nil {
			return err
		}
		return auditRecord(ctx, tx, t, a, "task.review_gate.decide", now)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, taskID)
}

// GetReviewGate returns the gate state plus all casts, ordered by round.
func (s *Store) GetReviewGate(ctx context.Context, taskID string) (*Task, []*ReviewVote, error) {
	t, err := s.Get(ctx, taskID)
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT id, task_id, review_round, voter_type, voter_id, verdict, note, created_at FROM task_review_votes WHERE task_id = ? ORDER BY review_round, created_at, id", taskID)
	if err != nil {
		return nil, nil, fmt.Errorf("task: list votes: %w", err)
	}
	defer rows.Close()
	votes := make([]*ReviewVote, 0, 4)
	for rows.Next() {
		var v ReviewVote
		var note sql.NullString
		if err := rows.Scan(&v.ID, &v.TaskID, &v.Round, &v.VoterType, &v.VoterID, &v.Verdict, &note, &v.CreatedAt); err != nil {
			return nil, nil, fmt.Errorf("task: scan vote: %w", err)
		}
		v.Note = note.String
		votes = append(votes, &v)
	}
	return t, votes, rows.Err()
}

// nextGateStatus is the pure escalation rule (13/30 §7): opening round+1
// beyond the budget escalates to admin instead of starting a new round.
func nextGateStatus(round, maxRounds int) (next int, status string) {
	next = round + 1
	if next > maxRounds {
		return next, ReviewEscalated
	}
	return next, ReviewInReview
}

// inReviewerList checks the gate's reviewer list for a (type, id) pair.
func inReviewerList(raw json.RawMessage, typ, id string) bool {
	if id == "" {
		return false
	}
	var list []ReviewTarget
	if err := json.Unmarshal(raw, &list); err != nil {
		return false
	}
	for _, r := range list {
		if r.ID == id && (typ == "" || r.Type == typ) {
			return true
		}
	}
	return false
}
