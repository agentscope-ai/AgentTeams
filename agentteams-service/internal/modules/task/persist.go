package task

// Persist (upstream #2095, controller task_persist*.go) on the service
// canonical store. The watch lives in tasks.persist_json (0063) mirroring
// the upstream meta.json `persist` sub-object. `paused` is a VIEW derivation
// only — the nine-state machine in state.go is untouched and the canonical
// `status` column never gains a tenth state.
//
// Fences ported from upstream:
//   - SetPersist: main tasks only, non-terminal (blocked+off excepted);
//     generation CAS; limits only with follow_up; future deadline;
//     maxTokens a positive safe integer above reported usage; a budget
//     requires Langfuse usage reporting (Store.LangfuseConfigured).
//   - persistPaused: main && non-terminal && persistStopped
//     (state==budget_reached or deadline passed/unparsable).
//   - Dispatch (assign/start/begin/rework) is refused while paused;
//     an in-flight submit stays allowed.
//   - Recovery: a future deadline or a budget raised above reported usage
//     rotates the generation and unpauses; `off` clears the watch. A
//     scheduled (Leader) `off` on a paused task is refused, as upstream.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// ErrPersistPaused marks a dispatch action on a Persist-paused main task.
var ErrPersistPaused = errors.New("task: main task paused at monitoring limit")

// ErrPersistConflict marks a Persist write rejected by the watch fences
// (generation CAS, limits, budget). Mapped to 409 by writeTaskError.
var ErrPersistConflict = errors.New("task: persist conflict")

type persistConflictError struct{ msg string }

func (e *persistConflictError) Error() string { return e.msg }
func (e *persistConflictError) Unwrap() error { return ErrPersistConflict }

func persistConflict(msg string) error { return &persistConflictError{msg: msg} }

const maxPersistTokens int64 = 9007199254740991 // 2^53-1

var persistLabelPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// PersistWatch is the tasks.persist_json document (upstream field names).
type PersistWatch struct {
	Mode         string          `json:"mode,omitempty"`
	Goal         string          `json:"goal,omitempty"`
	Generation   string          `json:"generation,omitempty"`
	State        string          `json:"state,omitempty"`
	StartedAt    string          `json:"startedAt,omitempty"`
	Actor        string          `json:"actor,omitempty"`
	Deadline     string          `json:"deadline,omitempty"`
	MaxTokens    *int64          `json:"maxTokens,omitempty"`
	MeterFrom    string          `json:"meterFrom,omitempty"`
	TokensUsed   *int64          `json:"tokensUsed,omitempty"`
	Fingerprint  string          `json:"fingerprint,omitempty"`
	Details      json.RawMessage `json:"details,omitempty"`
	CheckedAt    string          `json:"checkedAt,omitempty"`
	NextProbe    string          `json:"nextProbe,omitempty"`
	Delivery     string          `json:"delivery,omitempty"`
	LastWake     string          `json:"lastWake,omitempty"`
	PauseEventID string          `json:"pauseEventId,omitempty"`
}

// PersistInput is the POST /tasks/{id}/persist body (upstream persistInput,
// deadline carried as an RFC3339Nano string for the service JSON decoder).
type PersistInput struct {
	Deadline    *string         `json:"deadline,omitempty"`
	MaxTokens   *int64          `json:"maxTokens,omitempty"`
	Mode        string          `json:"mode"`
	Goal        string          `json:"goal"`
	Generation  string          `json:"generation"`
	State       string          `json:"state"`
	Fingerprint string          `json:"fingerprint"`
	Details     json.RawMessage `json:"details"`
	Previous    string          `json:"previous"`
}

func parsePersistWatch(raw json.RawMessage) (*PersistWatch, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var w PersistWatch
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("task: persist watch: %w", err)
	}
	return &w, nil
}

func (w *PersistWatch) marshal() ([]byte, error) {
	if w == nil {
		return nil, nil
	}
	return json.Marshal(w)
}

func persistDeadlineExpired(value string, now time.Time) bool {
	end, err := time.Parse(time.RFC3339Nano, value)
	return err != nil || !now.Before(end)
}

// persistStopped reports whether a watch has hit a monitoring limit
// (upstream persistStopped): budget_reached, or a deadline that has passed
// (an unparsable deadline counts as expired).
func persistStopped(w *PersistWatch, now time.Time) bool {
	if w == nil {
		return false
	}
	return w.State == "budget_reached" || (w.Deadline != "" && persistDeadlineExpired(w.Deadline, now))
}

// persistPausedTask is the upstream persistPaused derivation: main task,
// non-terminal, and stopped. `paused` is not a stored state.
func persistPausedTask(t *Task, now time.Time) bool {
	if t == nil || t.TaskKind != TaskKindMain || IsTerminal(t.Status) {
		return false
	}
	w, err := parsePersistWatch(t.PersistJSON)
	if err != nil {
		return false
	}
	return persistStopped(w, now)
}

// taskPublicStatus derives the view status (upstream taskPublicStatus).
func taskPublicStatus(t *Task, now time.Time) string {
	if persistPausedTask(t, now) {
		return "paused"
	}
	return string(t.Status)
}

// persistView derives the exposed watch: an expired deadline surfaces as
// state=expired without rewriting the stored document (upstream persistView).
func persistView(w *PersistWatch, now time.Time) *PersistWatch {
	if w == nil {
		return nil
	}
	if w.State != "budget_reached" && persistStopped(w, now) {
		cp := *w
		cp.State = "expired"
		return &cp
	}
	return w
}

// persistViewRaw renders the view watch for taskView.Persist.
func persistViewRaw(raw json.RawMessage, now time.Time) json.RawMessage {
	w, err := parsePersistWatch(raw)
	if err != nil || w == nil {
		return nil
	}
	b, err := persistView(w, now).marshal()
	if err != nil {
		return nil
	}
	return json.RawMessage(b)
}

func newPersistGeneration() (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(nonce[:]), nil
}

// persistPausedFor resolves the main task governing t (t itself when main,
// else its MainTaskID) and reports whether it is Persist-paused. Used by
// the Transition dispatch fence and the scheduler skip.
func (s *Store) persistPausedFor(ctx context.Context, tx *sql.Tx, t *Task) (bool, error) {
	if t == nil {
		return false, nil
	}
	if t.TaskKind == TaskKindMain || t.MainTaskID == "" || t.MainTaskID == t.ID {
		return persistPausedTask(t, s.now()), nil
	}
	var row rowScanner
	if tx != nil {
		row = tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ?", t.MainTaskID)
	} else {
		row = s.DB.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ?", t.MainTaskID)
	}
	main, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("task: persist fence lookup %q: %w", t.MainTaskID, err)
	}
	return persistPausedTask(main, s.now()), nil
}

// taskPersistPaused reports whether the task with the given id is a paused
// main task. A missing task is not paused (callers keep their own handling).
func (s *Store) taskPersistPaused(ctx context.Context, id string) (bool, error) {
	if id == "" || s == nil || s.DB == nil {
		return false, nil
	}
	t, err := s.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return persistPausedTask(t, s.now()), nil
}

// SetPersist applies one Persist watch write under a row lock with a
// version CAS (If-Match). It returns the updated task.
func (s *Store) SetPersist(ctx context.Context, id string, in PersistInput, a Actor, expectedVersion int64) (*Task, error) {
	if in.Mode == "" {
		return nil, invalidRequest("task: persist: mode is required")
	}
	switch in.Mode {
	case "follow_up", "observe", "off":
	default:
		return nil, invalidRequest("task: persist: unsupported mode " + in.Mode)
	}
	if !persistLabelPattern.MatchString(in.Mode) {
		return nil, invalidRequest("task: persist: invalid mode")
	}
	if len(in.Goal) > 8192 || strings.Contains(in.Goal, "\x00") {
		return nil, invalidRequest("task: persist: invalid goal")
	}
	var deadline *time.Time
	if in.Deadline != nil {
		parsed, err := time.Parse(time.RFC3339Nano, *in.Deadline)
		if err != nil {
			return nil, invalidRequest("task: persist: invalid deadline")
		}
		deadline = &parsed
	}
	if (deadline != nil || in.MaxTokens != nil) && in.Mode != "follow_up" {
		return nil, invalidRequest("task: persist: limits require follow_up")
	}
	var out *Task
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", id)
		t, err := scanTask(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task: persist %q: %w", id, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("task: persist %q: %w", id, err)
		}
		if t.TaskKind != TaskKindMain || IsTerminal(t.Status) && !(t.Status == StateBlocked && in.Mode == "off") {
			return persistConflict("task: persist: active main task required")
		}
		if expectedVersion != 0 && t.Version != expectedVersion {
			return fmt.Errorf("task: persist %q: %w", id, ErrVersionConflict)
		}
		cur, err := parsePersistWatch(t.PersistJSON)
		if err != nil {
			return err
		}
		paused := persistPausedTask(t, s.now())
		if in.Generation != "" && (cur == nil || cur.Generation != in.Generation) {
			return persistConflict("task: persist: watch changed")
		}
		now := s.now()
		var next *PersistWatch
		switch in.Mode {
		case "off":
			if paused && a.Type == "team_leader" && in.Generation != "" {
				return persistConflict("task: persist: scheduled checks cannot resume paused tasks")
			}
			next = nil
		case "observe":
			if cur == nil || !persistRunnableTask(t, cur, now) || in.Generation == "" || in.Generation != cur.Generation || in.Previous != cur.Fingerprint {
				return persistConflict("task: persist: watch changed")
			}
			if !persistLabelPattern.MatchString(in.State) || in.State == "budget_reached" || in.State == "expired" || in.State == "usage_unavailable" {
				return invalidRequest("task: persist: invalid observation state")
			}
			if in.Fingerprint == "" || len(in.Fingerprint) > 128 {
				return invalidRequest("task: persist: invalid observation fingerprint")
			}
			cp := *cur
			next = &cp
			next.State = in.State
			next.Fingerprint = in.Fingerprint
			next.CheckedAt = now.Format(time.RFC3339Nano)
			next.NextProbe = ""
			if len(in.Details) > 0 {
				next.Details = in.Details
			}
		default: // follow_up
			if (deadline != nil || in.MaxTokens != nil) && in.Mode != "follow_up" {
				return invalidRequest("task: persist: limits require follow_up")
			}
			goal := strings.TrimSpace(in.Goal)
			if goal == "" && paused && cur != nil {
				goal = cur.Goal
			}
			if goal == "" {
				goal = t.Title
			}
			deadlineStr := ""
			if cur != nil {
				deadlineStr = cur.Deadline
			}
			if deadline != nil {
				deadlineStr = deadline.UTC().Format(time.RFC3339Nano)
			}
			if deadlineStr != "" && persistDeadlineExpired(deadlineStr, now) {
				return invalidRequest("task: persist: provide a future deadline or turn monitoring off first")
			}
			var budget int64
			if cur != nil && cur.MaxTokens != nil {
				budget = *cur.MaxTokens
			}
			if in.MaxTokens != nil {
				budget = *in.MaxTokens
				if budget <= 0 || budget > maxPersistTokens {
					return invalidRequest("task: persist: maxTokens must be a positive safe integer")
				}
			}
			if cur != nil && cur.TokensUsed != nil && budget > 0 && budget <= *cur.TokensUsed {
				return persistConflict("task: persist: increase the total budget above reported usage")
			}
			if budget > 0 && !s.LangfuseConfigured {
				return persistConflict("task: persist: maxTokens requires Langfuse usage reporting")
			}
			oldBudget := int64(0)
			if cur != nil && cur.MaxTokens != nil {
				oldBudget = *cur.MaxTokens
			}
			changed := cur == nil || cur.Mode != in.Mode || cur.Goal != goal || cur.Deadline != deadlineStr || oldBudget != budget
			if !changed {
				out = t
				return nil
			}
			gen, err := newPersistGeneration()
			if err != nil {
				return fmt.Errorf("task: persist generation: %w", err)
			}
			next = &PersistWatch{Mode: in.Mode, Goal: goal, Generation: gen, State: "pending", StartedAt: now.Format(time.RFC3339Nano), Actor: a.Type + ":" + a.ID}
			if deadlineStr != "" {
				next.Deadline = deadlineStr
			}
			if budget > 0 {
				next.MaxTokens = &budget
				next.MeterFrom = next.StartedAt
				if oldBudget > 0 && cur != nil {
					next.MeterFrom = cur.MeterFrom
					next.TokensUsed = cur.TokensUsed
				}
			}
		}
		raw, err := next.marshal()
		if err != nil {
			return err
		}
		var rawArg any
		if len(raw) > 0 {
			rawArg = string(raw)
		}
		res, err := tx.ExecContext(ctx, "UPDATE tasks SET persist_json = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?", rawArg, now, id, t.Version)
		if err != nil {
			return fmt.Errorf("task: persist %q update: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("task: persist %q: %w", id, ErrVersionConflict)
		}
		t.PersistJSON = raw
		t.Version++
		t.UpdatedAt = now
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.persist", Action("persist"), a, "", now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task.persist", now); err != nil {
			return err
		}
		if persistPausedTask(t, now) && (next == nil || next.PauseEventID == "") {
			// Record the pause once per watch (dedupe marker on the watch);
			// the service has no Matrix transport, so the event row is the
			// recovery notice anchor (upstream reconcilePersistPause).
			if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task_persist_pause", Action("persist"), a, "", now); err != nil {
				return err
			}
		}
		out = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// persistRunnableTask mirrors upstream persistRunnable for the service
// store: main, non-terminal, has a watch, and in an active status.
func persistRunnableTask(t *Task, w *PersistWatch, now time.Time) bool {
	if w == nil || persistStopped(w, now) {
		return false
	}
	if t.TaskKind != TaskKindMain || IsTerminal(t.Status) {
		return false
	}
	switch t.Status {
	case StateAssigned, StateInProgress, StateSubmitted:
		return true
	}
	return false
}

// ActivePersist lists runnable Persist watches (upstream ActivePersist):
// main tasks with a watch in an active status, excluding paused ones and
// watches deferred by nextProbe.
func (s *Store) ActivePersist(ctx context.Context) ([]*Task, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE task_kind = 'main' AND persist_json IS NOT NULL AND status IN ('assigned','in_progress','submitted') ORDER BY updated_at DESC")
	if err != nil {
		return nil, fmt.Errorf("task: active persist: %w", err)
	}
	defer rows.Close()
	now := s.now()
	out := make([]*Task, 0)
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("task: active persist scan: %w", err)
		}
		w, err := parsePersistWatch(t.PersistJSON)
		if err != nil || w == nil || persistPausedTask(t, now) {
			continue
		}
		if w.NextProbe != "" {
			if due, err := time.Parse(time.RFC3339Nano, w.NextProbe); err == nil && now.Before(due) {
				continue
			}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// --- task/v1 plan / amend (meta-commit semantics, If-Match version CAS) ---

// CommitTaskPlan stores a plan document under metadata_json.task_plan and
// bumps the version. It is the service-side `plan` action; plan-graph
// dispatch stays controller-side.
func (s *Store) CommitTaskPlan(ctx context.Context, id string, plan json.RawMessage, expectedVersion int64, a Actor) (*Task, error) {
	if len(plan) == 0 || string(plan) == "null" {
		return nil, invalidRequest("task: plan: plan document is required")
	}
	var probe map[string]any
	if err := json.Unmarshal(plan, &probe); err != nil || probe == nil {
		return nil, invalidRequest("task: plan: plan document must be a JSON object")
	}
	var out *Task
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", id)
		t, err := scanTask(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task: plan %q: %w", id, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("task: plan %q: %w", id, err)
		}
		if t.TaskKind != TaskKindMain || IsTerminal(t.Status) {
			return persistConflict("task: plan: active main task required")
		}
		if paused, perr := s.persistPausedFor(ctx, tx, t); perr != nil {
			return perr
		} else if paused {
			return fmt.Errorf("task: plan %q: %w", id, ErrPersistPaused)
		}
		if expectedVersion != 0 && t.Version != expectedVersion {
			return fmt.Errorf("task: plan %q: %w", id, ErrVersionConflict)
		}
		residual := map[string]json.RawMessage{}
		if len(t.MetadataJSON) > 0 && string(t.MetadataJSON) != "null" {
			_ = json.Unmarshal(t.MetadataJSON, &residual)
		}
		residual["task_plan"] = plan
		raw, err := json.Marshal(residual)
		if err != nil {
			return err
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, "UPDATE tasks SET metadata_json = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?", string(raw), now, id, t.Version)
		if err != nil {
			return fmt.Errorf("task: plan %q update: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("task: plan %q: %w", id, ErrVersionConflict)
		}
		t.MetadataJSON = raw
		t.Version++
		t.UpdatedAt = now
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.plan", Action("plan"), a, "", now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task.plan", now); err != nil {
			return err
		}
		out = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// AmendTask applies title/description/priority changes under a version CAS
// (the service-side `amend` action; no status edge).
func (s *Store) AmendTask(ctx context.Context, id string, title, description string, priority *int, expectedVersion int64, a Actor) (*Task, error) {
	var out *Task
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", id)
		t, err := scanTask(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task: amend %q: %w", id, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("task: amend %q: %w", id, err)
		}
		if IsTerminal(t.Status) {
			return stateConflict("task: amend: terminal task")
		}
		if expectedVersion != 0 && t.Version != expectedVersion {
			return fmt.Errorf("task: amend %q: %w", id, ErrVersionConflict)
		}
		nextTitle, nextDesc, nextPriority := t.Title, t.Description, t.Priority
		if strings.TrimSpace(title) != "" {
			nextTitle = strings.TrimSpace(title)
		}
		// An empty description means unchanged (the handler passes the
		// raw request value; amend has no explicit-clear signal).
		if description != "" {
			nextDesc = description
		}
		if priority != nil {
			if *priority < 0 {
				return invalidRequest("task: amend: priority must be non-negative")
			}
			nextPriority = *priority
		}
		if nextTitle == t.Title && nextDesc == t.Description && nextPriority == t.Priority {
			out = t
			return nil
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, "UPDATE tasks SET title = ?, description = ?, priority = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?", nextTitle, nullStr(nextDesc), nextPriority, now, id, t.Version)
		if err != nil {
			return fmt.Errorf("task: amend %q update: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("task: amend %q: %w", id, ErrVersionConflict)
		}
		t.Title, t.Description, t.Priority = nextTitle, nextDesc, nextPriority
		t.Version++
		t.UpdatedAt = now
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.amended", Action("amend"), a, "", now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task.amend", now); err != nil {
			return err
		}
		out = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
