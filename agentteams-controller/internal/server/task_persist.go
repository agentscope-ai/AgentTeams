package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

var persistLabel = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func clearPersist(task map[string]any) {
	delete(task, "persist")
	delete(coordinationMap(task, "task_notifications"), "persist")
}

func persistRunnable(task map[string]any) bool {
	if persistStopped(coordinationMap(task, "persist"), time.Now()) {
		return false
	}
	return task["task_kind"] == "main" && task["task_plan"] != nil && task["persist"] != nil &&
		(task["status"] == "assigned" || task["status"] == "in_progress" || task["status"] == "submitted") && task["task_cancellation"] == nil
}

// Recovery rebuilds this hint set from OSS. Always re-read the actual record
// before returning a watch, including after cancellation or reassignment.
func (h *TaskHandler) ActivePersist(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || caller.Role != authpkg.RoleTeamLeader || caller.Team == "" || h.coordination == nil || (caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.namespace) {
		writeError(w, 403, "registered Team Leader required")
		return
	}
	h.settledTaskMu.Lock()
	idle := len(h.persistKeys) == 0
	h.settledTaskMu.Unlock()
	if idle {
		httputil.WriteJSON(w, 200, map[string]any{"tasks": []any{}})
		return
	}
	worker, err := h.coordination.worker(r.Context(), caller.Username)
	if err != nil {
		writeError(w, 403, "unknown leader")
		return
	}
	team, err := h.coordination.memberTeam(r.Context(), worker.Name, "team_leader", caller.Team)
	if err != nil {
		writeError(w, 403, "unknown team")
		return
	}
	name := team.Spec.EffectiveTeamName(team.Name)
	prefix := "teams/" + name + "/shared/tasks/"
	h.settledTaskMu.Lock()
	var keys []string
	for key := range h.persistKeys {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	h.settledTaskMu.Unlock()
	watches := []map[string]any{}
	for _, key := range keys {
		task, err := h.coordination.read(r.Context(), key)
		if err != nil || !persistRunnable(task) || task["task_id"] != path.Base(path.Dir(key)) || (task["team_id"] != name && task["team_id"] != team.Name) {
			continue
		}
		owner := coordinationString(task, "assigned_to")
		if !matchesTaskWorker(worker, owner) {
			continue
		}
		if code, _ := h.taskExecutionAdmissionFailure(r.Context(), key, task); code != 0 {
			continue
		}
		watch := coordinationMap(task, "persist")
		if due, err := time.Parse(time.RFC3339Nano, coordinationString(watch, "nextProbe")); err == nil && time.Now().Before(due) {
			continue
		}
		watches = append(watches, map[string]any{"id": task["task_id"], "persist": task["persist"], "ready": coordinationReady(task), "steps": persistSteps(task)})
	}
	httputil.WriteJSON(w, 200, map[string]any{"tasks": watches})
}

// A normal review wake already owns the first look. Only defer while
// there is a recent ready notice or all actionable steps await a human.
// A missing card, failed result or parallel running step needs the Leader.
func (h *TaskHandler) deferPersistWake(ctx context.Context, key string, task map[string]any, now time.Time) bool {
	if coordinationReady(task) {
		ready := coordinationMap(coordinationMap(task, "task_notifications"), "ready")
		at, err := time.Parse(time.RFC3339Nano, coordinationString(ready, "ready_at"))
		return err == nil && (ready["status"] == "queued" || ready["status"] == "pending") && now.Before(at.Add(2*time.Minute))
	}
	waiting := false
	for _, step := range persistSteps(task) {
		switch step[1] {
		case "completed", "planned":
			continue
		case "in_progress", "assigned", "submitted":
		default:
			return false
		}
		if !isSafeTaskID(step[0]) {
			return false
		}
		child, err := h.coordination.read(ctx, path.Join(path.Dir(path.Dir(key)), step[0], "meta.json"))
		if err != nil || child["task_id"] != step[0] || child["main_task_id"] != task["task_id"] || humanReviewState(child) != "pending" {
			return false
		}
		card := coordinationMap(coordinationMap(coordinationMap(child, "task_notifications"), "submitted"), "review_card")
		if coordinationString(card, "event_id") == "" || card["submission_id"] != child["submission_id"] {
			return false
		}
		waiting = true
	}
	return waiting
}

func persistSteps(task map[string]any) [][]string {
	nodes, _ := task["tasks"].([]any)
	var steps [][]string
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		steps = append(steps, []string{coordinationString(n, "task_id"), coordinationString(n, "status"), coordinationString(n, "submission_id")})
	}
	return steps
}

type persistInput struct {
	Delivery    string         `json:"delivery,omitempty"`
	PRReport    string         `json:"prReport,omitempty"`
	Deadline    *time.Time     `json:"deadline,omitempty"`
	MaxTokens   *int64         `json:"maxTokens,omitempty"`
	Mode        string         `json:"mode"`
	Goal        string         `json:"goal"`
	Generation  string         `json:"generation"`
	State       string         `json:"state"`
	Fingerprint string         `json:"fingerprint"`
	Details     map[string]any `json:"details"`
	Previous    string         `json:"previous"`
}

func (h *TaskHandler) SetPersist(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in persistInput
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
	d.DisallowUnknownFields()
	if !isSafeTaskID(id) || d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF {
		writeError(w, 400, "invalid persist request")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || (caller.Role != authpkg.RoleTeamLeader && caller.Role != authpkg.RoleHuman && caller.Role != authpkg.RoleAdmin) || (in.Mode == "observe" && caller.Role != authpkg.RoleTeamLeader) {
		writeError(w, 403, "human or owning leader required")
		return
	}
	key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	strict, ok := h.oss.(conditionalWriter)
	if !ok {
		writeError(w, 503, "conditional storage required")
		return
	}
	body, err := h.oss.GetObject(r.Context(), key)
	var task map[string]any
	if err != nil || json.Unmarshal(body, &task) != nil {
		writeError(w, 503, "task unavailable")
		return
	}
	if task["task_kind"] != "main" || task["task_id"] != id || (taskStatusIsTerminal(coordinationString(task, "status")) && !(task["status"] == "blocked" && in.Mode == "off")) {
		writeError(w, 409, "active main task required")
		return
	}
	if caller.Role == authpkg.RoleTeamLeader && !h.ownsMainTask(w, r, task) {
		return
	}
	p := coordinationMap(task, "persist")
	paused := persistPaused(task)
	if in.Generation != "" && p["generation"] != in.Generation {
		writeError(w, 409, "watch changed")
		return
	}
	now := time.Now().UTC()
	if (in.Deadline != nil || in.MaxTokens != nil) && in.Mode != "follow_up" {
		writeError(w, 400, "limits require follow_up")
		return
	}
	if in.Mode != "wait_for_pr_change" && (in.Delivery != "" || in.PRReport != "") {
		writeError(w, 400, "PR receipt requires wait_for_pr_change")
		return
	}
	wake := false
	switch {
	case in.Mode == "wait_for_pr_change":
		if caller.Role != authpkg.RoleTeamLeader || in.Goal != "" || in.Generation == "" || !validPRReport(in.PRReport) {
			writeError(w, 400, "owning Leader, generation and PR report preference required")
			return
		}
		if !h.taskExecutionAdmission(w, r, key, task) {
			return
		}
		if !acknowledgePRWatch(task, in.Delivery, in.PRReport) {
			writeError(w, 409, "PR observation changed or incomplete")
			return
		}
	case in.Mode == "off":
		if paused && caller.Role == authpkg.RoleTeamLeader && in.Generation != "" {
			writeError(w, 409, "scheduled checks cannot resume paused tasks")
			return
		}
		clearPersist(task)
	case in.Mode != "observe":
		if h.coordination == nil {
			writeError(w, 503, "leader routing unavailable")
			return
		}
		leader, err := h.coordination.worker(r.Context(), coordinationString(task, "assigned_to"))
		if err != nil || !supportsInternalTaskWake(leader.Spec.DeploymentRuntime()) {
			writeError(w, 409, "Persist requires a Leader with internal task wake support")
			return
		}
		if !persistLabel.MatchString(in.Mode) || len(in.Goal) > 8192 || strings.Contains(in.Goal, "\x00") {
			writeError(w, 400, "invalid persist configuration")
			return
		}
		if strings.TrimSpace(in.Goal) == "" && paused {
			in.Goal = coordinationString(p, "goal")
		}
		if strings.TrimSpace(in.Goal) == "" {
			in.Goal = coordinationString(task, "title")
		}
		deadline, _ := p["deadline"].(string)
		budget, _ := nonnegativeMetric(p, "maxTokens")
		if in.Deadline != nil {
			deadline = in.Deadline.UTC().Format(time.RFC3339Nano)
		}
		if deadline != "" && deadlineExpired(deadline, now) {
			writeError(w, 400, "provide a future deadline or turn monitoring off first")
			return
		}
		if in.MaxTokens != nil {
			budget = *in.MaxTokens
			if budget <= 0 || budget > 9007199254740991 {
				writeError(w, 400, "maxTokens must be a positive safe integer")
				return
			}
		}
		if used, ok := nonnegativeMetric(p, "tokensUsed"); ok && budget > 0 && budget <= used {
			writeError(w, 409, "increase the total budget above reported usage")
			return
		}
		if budget > 0 {
			if _, err := h.langfuseConfiguration(r.Context()); err != nil {
				writeError(w, 409, "maxTokens requires Langfuse usage reporting")
				return
			}
		}
		oldBudget, _ := nonnegativeMetric(p, "maxTokens")
		if p["mode"] != in.Mode || p["goal"] != in.Goal || coordinationString(p, "deadline") != deadline || budget != oldBudget {
			clearPersist(task)
			var nonce [16]byte
			if _, err := rand.Read(nonce[:]); err != nil {
				writeError(w, 503, "generation unavailable")
				return
			}
			watch := map[string]any{"mode": in.Mode, "goal": in.Goal, "generation": hex.EncodeToString(nonce[:]), "state": "pending", "startedAt": now.Format(time.RFC3339Nano), "actor": authzActor(caller)}
			if deadline != "" {
				watch["deadline"] = deadline
			}
			if budget > 0 {
				watch["maxTokens"] = budget
				watch["meterFrom"] = watch["startedAt"]
				if oldBudget > 0 {
					watch["meterFrom"] = p["meterFrom"]
					watch["tokensUsed"] = p["tokensUsed"]
				}
			}
			task["persist"] = watch
		}
	default:
		if !persistRunnable(task) || in.Generation == "" || in.Generation != p["generation"] || in.Previous != coordinationString(p, "fingerprint") {
			writeError(w, 409, "watch changed")
			return
		}
		if !h.taskExecutionAdmission(w, r, key, task) {
			return
		}
		if !validArtifactDigest(in.Fingerprint) || !persistLabel.MatchString(in.State) ||
			in.State == "budget_reached" || in.State == "expired" || in.State == "usage_unavailable" {
			writeError(w, 400, "invalid observation")
			return
		}
		// Observation details are opaque to the task lifecycle.
		p["details"] = in.Details
		wake = p["fingerprint"] != in.Fingerprint || p["state"] != in.State
		delete(p, "nextProbe")
		if wake && h.deferPersistWake(r.Context(), key, task, now) {
			// Preserve the previous fingerprint so the next observation can
			// wake immediately once the approval or review window changes.
			p["nextProbe"] = now.Add(time.Minute).Format(time.RFC3339Nano)
			wake = false
			in.Fingerprint = coordinationString(p, "fingerprint")
		}
		if wake && coordinationMap(coordinationMap(task, "task_notifications"), "persist")["status"] == "pending" {
			writeError(w, 409, "previous notification pending")
			return
		}
		if wake && p["maxTokens"] != nil {
			h.checkPersistBudget(r.Context(), caller, task, p)
			if p["state"] == "usage_unavailable" || p["state"] == "budget_reached" {
				wake = false
				in.State = coordinationString(p, "state")
				in.Fingerprint = coordinationString(p, "fingerprint")
				p["nextProbe"] = now.Add(time.Minute).Format(time.RFC3339Nano)
			}
		}
		if wake && persistStopped(p, time.Now()) {
			writeError(w, 409, "watch expired")
			return
		}
		// Healthy assignments report their own submissions. Advance the probe
		// clock without scheduling a duplicate model turn. A stalled probe,
		// blocker, submission or completed plan still reaches the Leader.
		if wake && in.State == "tracking" && (quietProgress(task, in.Details) || h.progressSinceProbe(r.Context(), key, task, p, in.Details, now)) {
			delete(in.Details, "stalled")
			delete(in.Details, "statusDigest")
			p["lastWake"] = now.Format(time.RFC3339Nano)
			delete(p, "pullRequests")
			wake = false
		}
		if wake {
			notices := coordinationMap(task, "task_notifications")
			if notices == nil {
				notices = map[string]any{}
				task["task_notifications"] = notices
			}
			delivery := in.Generation + "-" + now.Format("20060102T150405.000000000")
			if coordinationReady(task) {
				h.observePRs(r.Context(), caller.Team, p, delivery)
				if snap := coordinationMap(p, "pullRequests"); snap["complete"] == true {
					snap["steps"] = prPlanDigest(task)
				}
				if persistStopped(p, time.Now()) {
					writeError(w, 409, "watch expired")
					return
				}
			} else {
				delete(p, "pullRequests")
			}
			p["delivery"], p["lastWake"] = delivery, now.Format(time.RFC3339Nano)
			notices["persist"] = taskNotificationIntent{Event: coordinationEvent{Kind: "task_persist", MainTaskID: id, DeliveryID: delivery}, ActorRole: caller.Role, ActorName: caller.Username, Team: caller.Team, Status: "pending"}
		}
		p["state"], p["fingerprint"], p["checkedAt"] = in.State, in.Fingerprint, now.Format(time.RFC3339)
	}
	// Record real configuration transitions only. A probe or an idempotent
	// retry must not evict useful history or copy the private goal text.
	if in.Mode != "observe" && coordinationString(p, "generation") != coordinationString(coordinationMap(task, "persist"), "generation") {
		status := coordinationString(task, "status")
		appendTaskOperationHistory(task, status, status, "persist "+in.Mode, authzActor(caller))
	}
	next, err := json.Marshal(task)
	if err != nil || len(next) > taskMetaCommitMaxBytes {
		writeError(w, 413, "task too large")
		return
	}
	if err = strict.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(body)); err != nil {
		if errors.Is(err, oss.ErrPreconditionFailed) {
			writeError(w, 409, "task changed; refresh and retry")
			return
		}
		writeError(w, 503, "persist update failed")
		return
	}
	h.settledTaskMu.Lock()
	// An in-flight recovery listing may predate this change.
	if in.Mode != "observe" {
		h.settledTaskScan++
	}
	if h.persistKeys == nil {
		h.persistKeys = map[string]bool{}
	}
	if task["persist"] != nil {
		h.persistKeys[key] = true
	} else {
		delete(h.persistKeys, key)
	}
	h.settledTaskMu.Unlock()
	if wake {
		h.flushTaskNotification(r.Context(), key, "persist")
	}
	if paused && !persistPaused(task) && task["task_plan"] != nil {
		_ = h.reconcileTaskPlan(r.Context(), key)
	}
	httputil.WriteJSON(w, 200, map[string]any{"ok": true, "task": publicTaskResource(id, team, task)})
}

func quietProgress(task, details map[string]any) bool {
	if details["stalled"] == true {
		return false
	}
	running := false
	for _, s := range persistSteps(task) {
		switch s[1] {
		case "in_progress":
			running = true
		case "planned", "completed":
		default:
			return false
		}
	}
	return running
}

// The phase can stay in_progress throughout a long suite. Use the worker's
// durable checkpoint to distinguish tool progress from a silent assignment.
func (h *TaskHandler) progressSinceProbe(ctx context.Context, key string, task, watch, details map[string]any, now time.Time) bool {
	stalled := details["stalled"] == true
	last, err := time.Parse(time.RFC3339Nano, coordinationString(watch, "lastWake"))
	if err != nil {
		return false
	}
	observed := false
	for _, step := range persistSteps(task) {
		switch step[1] {
		case "planned", "completed":
			continue
		case "assigned":
			if stalled {
				return false
			}
		case "in_progress":
			if !stalled {
				continue
			}
		default:
			return false
		}
		if !isSafeTaskID(step[0]) {
			return false
		}
		child, err := h.coordination.read(ctx, path.Join(path.Dir(path.Dir(key)), step[0], "meta.json"))
		if err != nil || child["task_id"] != step[0] || child["main_task_id"] != task["task_id"] || child["status"] != step[1] {
			return false
		}
		observed = true
		if step[1] == "assigned" {
			// A just-delivered assignment is progress even before the Worker calls begin.
			notice := coordinationMap(coordinationMap(child, "task_notifications"), "assigned")
			sent, err := time.Parse(time.RFC3339Nano, coordinationString(notice, "updated_at"))
			if err != nil || notice["status"] != "queued" || !sent.After(last) || sent.After(now) {
				return false
			}
			continue
		}
		var run taskExecution
		data, _ := json.Marshal(child["execution"])
		if json.Unmarshal(data, &run) != nil || run.Checkpoint == nil || stalledIssue(child, run) != nil {
			return false
		}
		saved, err := time.Parse(time.RFC3339Nano, run.Checkpoint.SavedAt)
		if err != nil || !saved.After(last) || saved.After(now) {
			return false
		}
	}
	return observed
}
