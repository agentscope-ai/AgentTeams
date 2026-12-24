package task

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Upstream attention contract (contracts/attention.json): kinds, stall
// thresholds and the decision_status overlay.
var ErrAttentionNotFound = errors.New("task: no attention record of that kind")
var ErrAttentionKindInvalid = errors.New("task: attention kind must be approval|decision|escalation|other")
var ErrAttentionOptionsInvalid = errors.New("task: attention options are invalid")
var ErrFrozenUnfreezeRequiresApproval = errors.New("task: frozen is released only by a resolved approval record")
var ErrApprovalRequiresHuman = errors.New("task: closing an approval record requires a trusted human actor")
var ErrTaskFrozen = errors.New("task: task is frozen; only an approval record can unfreeze it")
var ErrAttentionNotPending = errors.New("task: no pending attention request on this task")
var ErrAttentionAlreadyResolved = errors.New("task: attention already resolved with different content")
var ErrResolutionNotAnOption = errors.New("task: resolution must be one of the option ids (or declare evidence.freeform)")
var ErrAttentionResolveRequiresHuman = errors.New("task: resolving an attention request requires a human actor")

const (
	AttentionKindApproval   = "approval"
	AttentionKindDecision   = "decision"
	AttentionKindEscalation = "escalation"
	AttentionKindOther      = "other"
	AttentionStallBlocked   = 2
	AttentionStallFrozen    = 3
	// AttentionNMHQuestionKind is the canonical kind carried INSIDE the
	// optional nmh envelope (contracts/attention.json nmh.kind); the
	// attention kind itself stays one of the four above.
	AttentionNMHQuestionKind = "nmh_question"
)

var attentionKinds = map[string]bool{AttentionKindApproval: true, AttentionKindDecision: true, AttentionKindEscalation: true, AttentionKindOther: true}
var decisionStatuses = map[string]bool{"open": true, "blocked": true, "frozen": true, "paused": true, "spec_conflict": true}

// AttentionOption is one structured choice on an attention record.
type AttentionOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// AttentionNMH is the optional machine-readable NMH envelope carried by
// request_attention (contracts/attention.json nmh). The record persists the
// canonical kind plus the keys the caller provided (unknown keys are
// tolerated and dropped, mirroring the Python writer). Nested aliases
// (options / suggested / expires_at) merge into the record's top-level
// fields at raise time and are not echoed inside nmh.
type AttentionNMH struct {
	Kind        string          `json:"kind"`
	Node        string          `json:"node,omitempty"`
	Index       *int            `json:"index,omitempty"`
	Total       *int            `json:"total,omitempty"`
	Phase       string          `json:"phase,omitempty"`
	OptionsEcho json.RawMessage `json:"options_echo,omitempty"`
}

// AttentionRecord is one work.attention_records row.
type AttentionRecord struct {
	AttentionID   string
	TaskID        string
	ProjectUID    string
	Kind          string
	Question      string
	Attempt       int
	Options       []AttentionOption
	Suggested     string
	TimeoutAt     time.Time
	NMH           json.RawMessage
	Resolved      bool
	ResolvedVia   string
	ResolvedBy    string
	ResolvedActor string
	ResolvedRole  string
	ResolvedAt    time.Time
	// Resolution / Comment / Evidence are the structured human answer
	// (dashboard resolve). Legacy IM closes leave them empty (NULL columns).
	Resolution   string
	Comment      string
	EvidenceJSON []byte
	StallCount   int
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// ResolveAttentionRequest is the structured human answer body
// (POST /tasks/{id}/attention/resolve, mirroring the dashboard resolve
// contract): the option id or free text, an optional <=500-char comment and
// an optional <=4KB evidence object ({"freeform": true} declares a free-form
// answer for a decision kind).
type ResolveAttentionRequest struct {
	Kind        string          `json:"kind"`
	Resolution  string          `json:"resolution"`
	Comment     string          `json:"comment"`
	Evidence    json.RawMessage `json:"evidence"`
	ResolvedVia string          `json:"resolved_via"`
}

// AttentionRequest is the upstream request_attention payload.
type AttentionRequest struct {
	Kind        string            `json:"kind"`
	Question    string            `json:"question"`
	Options     []AttentionOption `json:"options"`
	Suggested   string            `json:"suggested"`
	NMH         json.RawMessage   `json:"nmh"`
	TimeoutAt   string            `json:"timeout_at"`
	ExpiresAt   string            `json:"expires_at"`
	Resolved    bool              `json:"resolved"`
	ResolvedVia string            `json:"resolved_via"`
	ResolvedBy  string            `json:"resolved_by"`
}

// AttentionResult is the request/reuse/close outcome.
type AttentionResult struct {
	Record *AttentionRecord
	Task   *Task
	Reused bool
}

const attentionColumns = "attention_id, task_id, COALESCE(project_uid,''), kind, question, attempt, COALESCE(options_json,'null'), COALESCE(suggested,''), timeout_at, resolved, COALESCE(resolved_via,''), COALESCE(resolved_by,''), COALESCE(resolved_actor,''), COALESCE(resolved_role,''), resolved_at, COALESCE(resolution,''), COALESCE(comment,''), COALESCE(evidence_json,'null'), stall_count, created_at, updated_at, COALESCE(nmh_json,'null')"

func scanAttention(r rowScanner) (*AttentionRecord, error) {
	var a AttentionRecord
	var options []byte
	var nmh []byte
	var timeoutAt, resolvedAt sql.NullTime
	var resolved sql.NullBool
	var evidence []byte
	if err := r.Scan(&a.AttentionID, &a.TaskID, &a.ProjectUID, &a.Kind, &a.Question, &a.Attempt, &options, &a.Suggested, &timeoutAt, &resolved, &a.ResolvedVia, &a.ResolvedBy, &a.ResolvedActor, &a.ResolvedRole, &resolvedAt, &a.Resolution, &a.Comment, &evidence, &a.StallCount, &a.CreatedAt, &a.UpdatedAt, &nmh); err != nil {
		return nil, err
	}
	if len(evidence) > 0 && string(evidence) != "null" {
		a.EvidenceJSON = evidence
	}
	if len(nmh) > 0 && string(nmh) != "null" {
		a.NMH = nmh
	}
	a.Resolved = resolved.Bool
	if len(options) > 0 && string(options) != "null" {
		_ = json.Unmarshal(options, &a.Options)
	}
	if timeoutAt.Valid {
		a.TimeoutAt = timeoutAt.Time
	}
	if resolvedAt.Valid {
		a.ResolvedAt = resolvedAt.Time
	}
	return &a, nil
}

func attentionActor(a Actor) string {
	if a.Type == "" && a.ID == "" {
		return "system"
	}
	return a.Type + ":" + a.ID
}

// ListAttention returns the task's attention records, newest first.
func (s *Store) ListAttention(ctx context.Context, taskID string) ([]*AttentionRecord, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT "+attentionColumns+" FROM attention_records WHERE task_id = ? ORDER BY created_at DESC", taskID)
	if err != nil {
		return nil, fmt.Errorf("task: list attention: %w", err)
	}
	defer rows.Close()
	var out []*AttentionRecord
	for rows.Next() {
		a, err := scanAttention(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// jsonNull reports whether a raw JSON token is the null literal.
func jsonNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// nmhPositiveInt parses one positive JSON integer for nmh.index / nmh.total.
// JSON booleans and fractional numbers are rejected, matching the Python
// validator (which accepts only real ints).
func nmhPositiveInt(raw json.RawMessage, field string) (int, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, fmt.Errorf("%w: %s must be a positive integer", ErrAttentionOptionsInvalid, field)
	}
	n, ok := v.(json.Number)
	if !ok || strings.ContainsAny(n.String(), ".eE") {
		return 0, fmt.Errorf("%w: %s must be a positive integer", ErrAttentionOptionsInvalid, field)
	}
	i, err := strconv.Atoi(n.String())
	if err != nil || i < 1 {
		return 0, fmt.Errorf("%w: %s must be a positive integer", ErrAttentionOptionsInvalid, field)
	}
	return i, nil
}

// normalizeAttentionOptions applies the S0 options[] validation shared by the
// top-level list and the NMH envelope's nested alias: at most 10 entries,
// each a {id,label} pair with non-empty unique ids. It returns the trimmed
// list; a nil input stays nil (absent), an explicit [] stays an empty list.
func normalizeAttentionOptions(raw []AttentionOption) ([]AttentionOption, error) {
	if raw == nil {
		return nil, nil
	}
	if len(raw) > 10 {
		return nil, fmt.Errorf("%w: options must be a list of {id, label} objects with at most 10 entries", ErrAttentionOptionsInvalid)
	}
	out := make([]AttentionOption, 0, len(raw))
	seen := map[string]bool{}
	for _, o := range raw {
		o.ID, o.Label = strings.TrimSpace(o.ID), strings.TrimSpace(o.Label)
		if o.ID == "" || o.Label == "" {
			return nil, fmt.Errorf("%w: options entries require non-empty string id and label", ErrAttentionOptionsInvalid)
		}
		if seen[o.ID] {
			return nil, fmt.Errorf("%w: options ids must be unique", ErrAttentionOptionsInvalid)
		}
		seen[o.ID] = true
		out = append(out, o)
	}
	return out, nil
}

// attentionOptionsEqual compares two normalized option lists.
func attentionOptionsEqual(a, b []AttentionOption) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// nmhRequest is one validated NMH envelope plus the nested aliases a
// self-contained NMH caller may put inside it. raw is the canonical envelope
// persisted as attention[].nmh.
type nmhRequest struct {
	raw        json.RawMessage
	options    []AttentionOption
	hasOptions bool
	suggested  string
	deadline   string
}

// parseAttentionNMH validates the optional request_attention nmh payload
// against contracts/attention.json nmh. It returns nil when the envelope is
// absent or null. Malformed known keys fail closed with
// ErrAttentionOptionsInvalid; unknown keys are tolerated and dropped, and the
// nested options / suggested / expires_at aliases are returned for merging
// with the top-level fields (mirroring the Python writer).
func parseAttentionNMH(raw json.RawMessage) (*nmhRequest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, fmt.Errorf("%w: nmh must be an object", ErrAttentionOptionsInvalid)
	}
	out := &nmhRequest{}
	env := AttentionNMH{Kind: AttentionNMHQuestionKind}
	if rawKind, ok := fields["kind"]; ok && !jsonNull(rawKind) {
		var kind string
		if err := json.Unmarshal(rawKind, &kind); err != nil || strings.TrimSpace(kind) != AttentionNMHQuestionKind {
			return nil, fmt.Errorf("%w: nmh.kind must be '%s'", ErrAttentionOptionsInvalid, AttentionNMHQuestionKind)
		}
	}
	if rawNode, ok := fields["node"]; ok && !jsonNull(rawNode) {
		var node string
		if err := json.Unmarshal(rawNode, &node); err != nil {
			return nil, fmt.Errorf("%w: nmh.node must be a string", ErrAttentionOptionsInvalid)
		}
		node = strings.TrimSpace(node)
		if node == "" {
			return nil, fmt.Errorf("%w: nmh.node must be non-empty", ErrAttentionOptionsInvalid)
		}
		if utf8.RuneCountInString(node) > 64 || strings.ContainsAny(node, "[]/\\") || strings.IndexFunc(node, unicode.IsSpace) >= 0 {
			return nil, fmt.Errorf("%w: nmh.node must be at most 64 chars without whitespace, brackets or slashes", ErrAttentionOptionsInvalid)
		}
		env.Node = node
	}
	if rawIndex, ok := fields["index"]; ok && !jsonNull(rawIndex) {
		v, err := nmhPositiveInt(rawIndex, "nmh.index")
		if err != nil {
			return nil, err
		}
		env.Index = &v
	}
	if rawTotal, ok := fields["total"]; ok && !jsonNull(rawTotal) {
		v, err := nmhPositiveInt(rawTotal, "nmh.total")
		if err != nil {
			return nil, err
		}
		env.Total = &v
	}
	if env.Index != nil && env.Total != nil && *env.Index > *env.Total {
		return nil, fmt.Errorf("%w: nmh.index must be less than or equal to nmh.total", ErrAttentionOptionsInvalid)
	}
	if rawPhase, ok := fields["phase"]; ok && !jsonNull(rawPhase) {
		var phase string
		if err := json.Unmarshal(rawPhase, &phase); err != nil {
			return nil, fmt.Errorf("%w: nmh.phase must be one of explore, lock", ErrAttentionOptionsInvalid)
		}
		phase = strings.ToLower(strings.TrimSpace(phase))
		if phase != "explore" && phase != "lock" {
			return nil, fmt.Errorf("%w: nmh.phase must be one of explore, lock", ErrAttentionOptionsInvalid)
		}
		env.Phase = phase
	}
	if rawEcho, ok := fields["options_echo"]; ok && !jsonNull(rawEcho) {
		var echoedBool bool
		if err := json.Unmarshal(rawEcho, &echoedBool); err == nil {
			env.OptionsEcho, _ = json.Marshal(echoedBool)
		} else {
			var echoed []string
			if err := json.Unmarshal(rawEcho, &echoed); err != nil {
				return nil, fmt.Errorf("%w: nmh.options_echo must be a boolean or a list of option ids", ErrAttentionOptionsInvalid)
			}
			seen := map[string]bool{}
			normalized := make([]string, 0, len(echoed))
			for _, item := range echoed {
				id := strings.TrimSpace(item)
				if id == "" {
					return nil, fmt.Errorf("%w: nmh.options_echo entries must be non-empty strings", ErrAttentionOptionsInvalid)
				}
				if seen[id] {
					return nil, fmt.Errorf("%w: nmh.options_echo ids must be unique", ErrAttentionOptionsInvalid)
				}
				seen[id] = true
				normalized = append(normalized, id)
			}
			env.OptionsEcho, _ = json.Marshal(normalized)
		}
	}
	if rawSuggested, ok := fields["suggested"]; ok && !jsonNull(rawSuggested) {
		var s string
		if err := json.Unmarshal(rawSuggested, &s); err != nil {
			return nil, fmt.Errorf("%w: nmh.suggested must be a string", ErrAttentionOptionsInvalid)
		}
		if s = strings.TrimSpace(s); s != "" {
			out.suggested = s
		}
	}
	// expires_at wins over the expiresAt alias when both keys exist (the same
	// precedence as the Python writer's dict.get).
	rawExpires, hasExpires := fields["expires_at"]
	if !hasExpires {
		rawExpires, hasExpires = fields["expiresAt"]
	}
	if hasExpires && !jsonNull(rawExpires) {
		var expires string
		if err := json.Unmarshal(rawExpires, &expires); err != nil {
			return nil, fmt.Errorf("%w: nmh.expires_at must be a string", ErrAttentionOptionsInvalid)
		}
		expires = strings.TrimSpace(expires)
		if expires != "" {
			if _, err := time.Parse(time.RFC3339, expires); err != nil {
				return nil, fmt.Errorf("%w: nmh.expires_at must be an ISO-8601 timestamp", ErrAttentionOptionsInvalid)
			}
			out.deadline = expires
		}
	}
	if rawOptions, ok := fields["options"]; ok && !jsonNull(rawOptions) {
		var opts []AttentionOption
		if err := json.Unmarshal(rawOptions, &opts); err != nil {
			return nil, fmt.Errorf("%w: options must be a list of {id, label} objects with at most 10 entries", ErrAttentionOptionsInvalid)
		}
		if opts == nil {
			opts = []AttentionOption{}
		}
		normalized, err := normalizeAttentionOptions(opts)
		if err != nil {
			return nil, err
		}
		out.options = normalized
		out.hasOptions = true
	}
	encoded, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("%w: nmh: %v", ErrAttentionOptionsInvalid, err)
	}
	out.raw = encoded
	return out, nil
}

// RequestAttention implements the upstream request_attention loop: one open
// record per kind, idempotent reuse with a stall increment, explicit
// resolved=true close with the frozen-approval invariant.
func (s *Store) RequestAttention(ctx context.Context, taskID string, req AttentionRequest, a Actor, enforce bool) (*AttentionResult, error) {
	req.Kind = strings.TrimSpace(strings.ToLower(req.Kind))
	if !attentionKinds[req.Kind] {
		return nil, ErrAttentionKindInvalid
	}
	// Optional NMH envelope (contracts/attention.json nmh): validate it and
	// merge its nested aliases before the guard, so a self-contained NMH
	// raise (options nested in nmh) is answerable instead of being rejected
	// as option-less. A top-level value always wins; a conflicting nested
	// alias fails closed.
	nmh, err := parseAttentionNMH(req.NMH)
	if err != nil {
		return nil, err
	}
	topOptionsProvided := req.Options != nil
	options, err := normalizeAttentionOptions(req.Options)
	if err != nil {
		return nil, err
	}
	if nmh != nil && nmh.hasOptions {
		if !topOptionsProvided {
			options = nmh.options
		} else if !attentionOptionsEqual(nmh.options, options) {
			return nil, fmt.Errorf("%w: nmh.options must match the top-level options when both are provided", ErrAttentionOptionsInvalid)
		}
	}
	seen := map[string]bool{}
	for _, o := range options {
		seen[o.ID] = true
	}
	suggested := strings.TrimSpace(req.Suggested)
	if nmh != nil && nmh.suggested != "" {
		if suggested != "" && suggested != nmh.suggested {
			return nil, fmt.Errorf("%w: nmh.suggested must match the top-level suggested when both are provided", ErrAttentionOptionsInvalid)
		}
		if suggested == "" {
			suggested = nmh.suggested
		}
	}
	if suggested != "" && !seen[suggested] {
		return nil, fmt.Errorf("%w: suggested must be the id of one of the provided options", ErrAttentionOptionsInvalid)
	}
	deadline := req.TimeoutAt
	if deadline == "" {
		deadline = req.ExpiresAt
	} else if req.ExpiresAt != "" && req.ExpiresAt != req.TimeoutAt {
		return nil, fmt.Errorf("%w: timeout_at and expires_at must match", ErrAttentionOptionsInvalid)
	}
	if nmh != nil && nmh.deadline != "" {
		if deadline != "" && deadline != nmh.deadline {
			return nil, fmt.Errorf("%w: nmh.expires_at must match the top-level deadline when both are provided", ErrAttentionOptionsInvalid)
		}
		if deadline == "" {
			deadline = nmh.deadline
		}
	}
	// W2 decision answerability (#1506, contracts/attention.json
	// decision_options): while protocol enforcement is on, a new
	// kind=decision raise must carry options[] so a human answer can echo a
	// choice. The check runs before any write, event or outbox row, so no
	// half record is persisted. An explicit resolved=true close is exempt in
	// both switch states: it answers the record it closes, and a legacy
	// decision record without options stays answerable. With the switch off
	// a decision without options keeps its pre-W2 behaviour. The option set
	// checked here is the merged one: nmh.options counts exactly like
	// top-level options.
	if enforce && req.Kind == AttentionKindDecision && !req.Resolved && len(options) == 0 {
		return nil, fmt.Errorf("%w: request_attention kind=decision requires options[] (a decision without options cannot be answered); pass at least one {id,label} entry", ErrAttentionOptionsInvalid)
	}
	var timeoutAt time.Time
	if deadline != "" {
		v, err := time.Parse(time.RFC3339, deadline)
		if err != nil {
			return nil, fmt.Errorf("%w: timeout_at must be RFC3339", ErrAttentionOptionsInvalid)
		}
		timeoutAt = v.UTC()
	}
	via := strings.TrimSpace(strings.ToLower(req.ResolvedVia))
	if via == "" {
		via = "tool"
	}
	switch via {
	case "tool", "dashboard", "im_reply", "im_command", "api":
	default:
		return nil, fmt.Errorf("%w: invalid resolved_via", ErrAttentionOptionsInvalid)
	}
	var result *AttentionResult
	var frozenErr error
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", taskID))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task: attention %q: %w", taskID, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("task: attention %q: %w", taskID, err)
		}
		if IsTerminal(t.Status) {
			return fmt.Errorf("task: attention %q: terminal task %s: %w", taskID, t.Status, ErrTerminalTask)
		}
		now := s.now()
		var rec *AttentionRecord
		row := tx.QueryRowContext(ctx, "SELECT "+attentionColumns+" FROM attention_records WHERE task_id = ? AND kind = ? ORDER BY created_at DESC LIMIT 1 FOR UPDATE", taskID, req.Kind)
		rec, err = scanAttention(row)
		if errors.Is(err, sql.ErrNoRows) {
			rec = nil
		} else if err != nil {
			return fmt.Errorf("task: attention load: %w", err)
		}
		if req.Resolved {
			if rec == nil {
				return ErrAttentionNotFound
			}
			if rec.Resolved {
				result = &AttentionResult{Record: rec, Task: t, Reused: true}
				return nil
			}
			if t.DecisionStatus == "frozen" && req.Kind != AttentionKindApproval {
				if err := insertDecisionHistory(ctx, tx, t, "frozen", "frozen", "open", "frozen is released only by an approval record", "attention:"+req.Kind, attentionActor(a), now); err != nil {
					return err
				}
				frozenErr = ErrFrozenUnfreezeRequiresApproval
				return nil
			}
			if req.Kind == AttentionKindApproval {
				if a.Type != "human" || (t.AssigneeID != "" && (a.ID == t.AssigneeID || a.OnBehalfOfID == t.AssigneeID)) {
					return ErrApprovalRequiresHuman
				}
			}
			resolvedActor := attentionActor(a)
			role := ""
			if req.Kind == AttentionKindApproval {
				role = "human"
			}
			if _, err := tx.ExecContext(ctx, "UPDATE attention_records SET resolved = 1, resolved_via = ?, resolved_by = ?, resolved_actor = ?, resolved_role = ?, resolved_at = ?, stall_count = 0, updated_at = ? WHERE attention_id = ?",
				via, nullStr(req.ResolvedBy), resolvedActor, nullStr(role), now, now, rec.AttentionID); err != nil {
				return fmt.Errorf("task: attention resolve: %w", err)
			}
			rec.Resolved, rec.ResolvedVia, rec.ResolvedBy, rec.ResolvedActor, rec.ResolvedRole, rec.ResolvedAt, rec.StallCount = true, via, req.ResolvedBy, resolvedActor, role, now, 0
			unfreeze := t.DecisionStatus == "frozen"
			if (enforce && t.DecisionStatus == "blocked") || unfreeze {
				authority := ""
				if req.Kind == AttentionKindApproval {
					authority = "approval"
				}
				if err := s.setDecisionStatus(ctx, tx, t, "open", "attention answer received", "attention:"+req.Kind, resolvedActor, authority, now); err != nil {
					return err
				}
			}
			if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.attention_resolved", Action("attention_resolve"), a, "", now); err != nil {
				return err
			}
			if err := insertTaskOutbox(ctx, tx, t, "task.attention_resolved", map[string]any{"attention_id": rec.AttentionID, "kind": rec.Kind}, now); err != nil {
				return err
			}
			if err := auditRecord(ctx, tx, t, a, "task.attention_resolve", now); err != nil {
				return err
			}
			result = &AttentionResult{Record: rec, Task: t}
			return nil
		}
		if rec != nil && !rec.Resolved {
			if enforce {
				rec.StallCount++
				if err := s.escalateAttentionStall(ctx, tx, t, rec, now); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "UPDATE attention_records SET stall_count = ?, updated_at = ? WHERE attention_id = ?", rec.StallCount, now, rec.AttentionID); err != nil {
				return fmt.Errorf("task: attention reuse: %w", err)
			}
			result = &AttentionResult{Record: rec, Task: t, Reused: true}
			return nil
		}
		attempt := 1
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*)+1 FROM attention_records WHERE task_id = ? AND kind = ?", taskID, req.Kind).Scan(&attempt); err != nil {
			return err
		}
		question := strings.TrimSpace(req.Question)
		if question == "" {
			question = "attention requested"
		}
		if len(question) > 500 {
			question = question[:500]
		}
		opts, _ := json.Marshal(options)
		var nmhRaw json.RawMessage
		if nmh != nil {
			nmhRaw = nmh.raw
		}
		rec = &AttentionRecord{AttentionID: NewID(), TaskID: taskID, ProjectUID: t.ProjectUID, Kind: req.Kind, Question: question, Attempt: attempt, Options: options, Suggested: suggested, TimeoutAt: timeoutAt, NMH: nmhRaw, CreatedAt: now, UpdatedAt: now}
		var nmhArg any
		if len(nmhRaw) > 0 {
			nmhArg = []byte(nmhRaw)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO attention_records (attention_id, task_id, project_uid, kind, question, attempt, options_json, suggested, timeout_at, nmh_json, resolved, stall_count, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?)",
			rec.AttentionID, taskID, nullStr(t.ProjectUID), rec.Kind, question, attempt, []byte(opts), nullStr(suggested), nullTime(timeoutAt), nmhArg, now, now); err != nil {
			return fmt.Errorf("task: attention create: %w", err)
		}
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.attention_requested", Action("attention_request"), a, "", now); err != nil {
			return err
		}
		if err := insertTaskOutbox(ctx, tx, t, "task.attention_requested", map[string]any{"attention_id": rec.AttentionID, "kind": rec.Kind}, now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task.attention_request", now); err != nil {
			return err
		}
		result = &AttentionResult{Record: rec, Task: t}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if frozenErr != nil {
		return nil, frozenErr
	}
	return result, nil
}

// ResolveAttention closes the task's latest pending attention record with a
// structured human answer (the service half of the dashboard resolve; the
// earlier project-scoped controller endpoint is retired, and the task-level
// resolve route forwards to the service, where this store method owns the
// TaskForge work.attention_records row).
//
// Validation order (mirrors the dashboard contract):
//
//  1. task missing                          -> ErrNotFound
//  2. no pending record, no exact replay    -> ErrAttentionNotPending
//     exact replay of the last answer        -> 200 idempotent
//     already resolved with other content    -> ErrAttentionAlreadyResolved
//  3. non-human actor                       -> ErrAttentionResolveRequiresHuman
//  4. decision resolution not an option id,
//     no freeform declaration                -> ErrResolutionNotAnOption
//  5. oversized comment / evidence           -> ErrInvalidRequest
//
// A frozen task is released only by the approval close (the same absorbing
// state invariant the request_attention close enforces).
func (s *Store) ResolveAttention(ctx context.Context, taskID string, req ResolveAttentionRequest, a Actor) (*AttentionResult, error) {
	// A privileged human (Human CR permissionLevel 1) is RoleAdmin in the
	// controller, so its claim arrives as Type=="system"; the signed Human
	// attestation marks it as a real human for this gate. Raw admin/system
	// tokens have Human==false and stay rejected.
	if a.Type != "human" && !(a.Type == "system" && a.Human) {
		return nil, ErrAttentionResolveRequiresHuman
	}
	resolution := strings.TrimSpace(req.Resolution)
	if resolution == "" {
		return nil, fmt.Errorf("%w: resolution is required", ErrInvalidRequest)
	}
	if utf8.RuneCountInString(resolution) > 500 {
		return nil, fmt.Errorf("%w: resolution must be at most 500 characters", ErrInvalidRequest)
	}
	comment := strings.TrimSpace(req.Comment)
	if utf8.RuneCountInString(comment) > 500 {
		return nil, fmt.Errorf("%w: comment must be at most 500 characters", ErrInvalidRequest)
	}
	var evidence map[string]any
	if len(req.Evidence) > 0 {
		if len(req.Evidence) > 4096 {
			return nil, fmt.Errorf("%w: evidence must be at most 4096 bytes", ErrInvalidRequest)
		}
		if err := json.Unmarshal(req.Evidence, &evidence); err != nil || evidence == nil {
			return nil, fmt.Errorf("%w: evidence must be a JSON object", ErrInvalidRequest)
		}
	}
	freeform := evidence != nil && evidence["freeform"] == true
	kind := strings.TrimSpace(strings.ToLower(req.Kind))
	if kind != "" && !attentionKinds[kind] {
		return nil, ErrAttentionKindInvalid
	}
	via := strings.TrimSpace(strings.ToLower(req.ResolvedVia))
	if via == "" {
		via = "dashboard"
	}
	switch via {
	case "dashboard", "im_command", "api":
	default:
		return nil, fmt.Errorf("%w: invalid resolved_via", ErrInvalidRequest)
	}
	evidenceBytes := []byte("null")
	if len(req.Evidence) > 0 {
		evidenceBytes = req.Evidence
	}
	var result *AttentionResult
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := scanTask(tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", taskID))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("task: attention resolve %q: %w", taskID, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("task: attention resolve %q: %w", taskID, err)
		}
		now := s.now()
		query := "SELECT " + attentionColumns + " FROM attention_records WHERE task_id = ? AND resolved = 0"
		args := []any{taskID}
		if kind != "" {
			query += " AND kind = ?"
			args = append(args, kind)
		}
		query += " ORDER BY created_at DESC LIMIT 1 FOR UPDATE"
		rec, err := scanAttention(tx.QueryRowContext(ctx, query, args...))
		if errors.Is(err, sql.ErrNoRows) {
			rec = nil
		} else if err != nil {
			return fmt.Errorf("task: attention resolve load: %w", err)
		}
		if rec == nil {
			// No pending record: distinguish the exact replay (idempotent
			// retry) from a conflicting second answer and from no request.
			last, lastErr := scanAttention(tx.QueryRowContext(ctx, "SELECT "+attentionColumns+" FROM attention_records WHERE task_id = ? ORDER BY created_at DESC LIMIT 1 FOR UPDATE", taskID))
			if lastErr != nil && !errors.Is(lastErr, sql.ErrNoRows) {
				return fmt.Errorf("task: attention resolve replay load: %w", lastErr)
			}
			if last == nil {
				return ErrAttentionNotPending
			}
			if last.Resolved && last.Resolution == resolution && last.ResolvedBy == a.ID {
				result = &AttentionResult{Record: last, Task: t, Reused: true}
				return nil
			}
			if last.Resolved {
				return ErrAttentionAlreadyResolved
			}
			return ErrAttentionNotPending
		}
		if rec.Kind == AttentionKindDecision && len(rec.Options) > 0 && !freeform && !attentionHasOption(rec, resolution) {
			return ErrResolutionNotAnOption
		}
		if t.DecisionStatus == "frozen" && rec.Kind != AttentionKindApproval {
			return ErrFrozenUnfreezeRequiresApproval
		}
		resolvedActor := attentionActor(a)
		if _, err := tx.ExecContext(ctx, "UPDATE attention_records SET resolved = 1, resolution = ?, comment = ?, evidence_json = ?, resolved_via = ?, resolved_by = ?, resolved_actor = ?, resolved_role = 'human', resolved_at = ?, stall_count = 0, updated_at = ? WHERE attention_id = ?",
			resolution, nullStr(comment), evidenceBytes, via, nullStr(a.ID), resolvedActor, now, now, rec.AttentionID); err != nil {
			return fmt.Errorf("task: attention resolve: %w", err)
		}
		rec.Resolved, rec.Resolution, rec.Comment = true, resolution, comment
		rec.ResolvedVia, rec.ResolvedBy, rec.ResolvedActor, rec.ResolvedRole, rec.ResolvedAt, rec.StallCount = via, a.ID, resolvedActor, "human", now, 0
		unfreeze := t.DecisionStatus == "frozen"
		if (t.DecisionStatus == "blocked") || unfreeze {
			authority := ""
			if rec.Kind == AttentionKindApproval {
				authority = "approval"
			}
			if err := s.setDecisionStatus(ctx, tx, t, "open", "attention answer received", "attention:"+rec.Kind, resolvedActor, authority, now); err != nil {
				return err
			}
		}
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.attention_resolved", Action("attention_resolve"), a, "", now); err != nil {
			return err
		}
		if err := insertTaskOutbox(ctx, tx, t, "task.attention_resolved", map[string]any{"attention_id": rec.AttentionID, "kind": rec.Kind, "resolution": resolution}, now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task.attention_resolve", now); err != nil {
			return err
		}
		result = &AttentionResult{Record: rec, Task: t}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// attentionHasOption reports whether resolution is one of the record's
// option ids (the structured answer must echo the displayed choice).
func attentionHasOption(rec *AttentionRecord, resolution string) bool {
	for _, option := range rec.Options {
		if option.ID == resolution {
			return true
		}
	}
	return false
}

func (s *Store) escalateAttentionStall(ctx context.Context, tx *sql.Tx, t *Task, rec *AttentionRecord, now time.Time) error {
	if t.DecisionStatus == "frozen" || t.DecisionStatus == "paused" || t.DecisionStatus == "spec_conflict" {
		return nil
	}
	target := ""
	if rec.StallCount >= AttentionStallFrozen {
		target = "frozen"
	} else if rec.StallCount >= AttentionStallBlocked {
		target = "blocked"
	}
	if target == "" || t.DecisionStatus == target {
		return nil
	}
	before := t.DecisionStatus
	if err := s.setDecisionStatus(ctx, tx, t, target, fmt.Sprintf("attention stalled %d times without an answer", rec.StallCount), "attention:"+rec.Kind, "", "", now); err != nil {
		return err
	}
	if t.DecisionStatus == before {
		return nil
	}
	if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.attention_overdue", Action("attention_stall"), Actor{Type: "system", ID: "attention-stall"}, "", now); err != nil {
		return err
	}
	if err := insertTaskOutbox(ctx, tx, t, "task.attention_overdue", map[string]any{"attention_id": rec.AttentionID, "kind": rec.Kind, "stall_count": rec.StallCount, "decision_status": target}, now); err != nil {
		return err
	}
	return auditRecord(ctx, tx, t, Actor{Type: "system", ID: "attention-stall"}, "task.attention_overdue", now)
}

func (s *Store) setDecisionStatus(ctx context.Context, tx *sql.Tx, t *Task, next, reason, source, actor, unfreezeAuthority string, now time.Time) error {
	if !decisionStatuses[next] {
		return fmt.Errorf("task: unknown decision_status %q", next)
	}
	current := t.DecisionStatus
	if current == "" {
		current = "open"
	}
	if current == next {
		return nil
	}
	if current == "frozen" && (next != "open" || unfreezeAuthority != "approval") {
		if err := insertDecisionHistory(ctx, tx, t, current, current, next, reason, source, actor, now); err != nil {
			return err
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET decision_status = ?, version = version + 1, updated_at = ? WHERE id = ?", next, now, t.ID); err != nil {
		return fmt.Errorf("task: set decision_status: %w", err)
	}
	if next == "blocked" || next == "frozen" || (current == "blocked" || current == "frozen") {
		if err := insertDecisionHistory(ctx, tx, t, current, next, "", reason, source, actor, now); err != nil {
			return err
		}
	}
	t.DecisionStatus = next
	return nil
}

func insertDecisionHistory(ctx context.Context, tx *sql.Tx, t *Task, from, to, refused, reason, source, actor string, now time.Time) error {
	var refusedVal any
	if refused != "" {
		refusedVal = refused
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO decision_status_history (history_id, task_id, from_status, to_status, refused_status, reason, source, actor, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
		NewID(), t.ID, nullStr(from), to, refusedVal, nullStr(reason), nullStr(source), nullStr(actor), now)
	if err != nil {
		return fmt.Errorf("task: decision history: %w", err)
	}
	return nil
}
