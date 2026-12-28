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
	return task["task_kind"] == "main" && task["task_plan"] != nil && task["persist"] != nil &&
		(task["status"] == "assigned" || task["status"] == "in_progress" || task["status"] == "submitted") && task["task_cancellation"] == nil
}

// Recovery rebuilds this hint set from OSS. Always re-read the actual record
// before returning a watch, including after cancellation or reassignment.
func (h *ProjectHandler) ActivePersist(w http.ResponseWriter, r *http.Request) {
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
func (h *ProjectHandler) deferPersistWake(ctx context.Context, key string, task map[string]any, now time.Time) bool {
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
	Mode        string         `json:"mode"`
	Goal        string         `json:"goal"`
	Generation  string         `json:"generation"`
	State       string         `json:"state"`
	Fingerprint string         `json:"fingerprint"`
	Details     map[string]any `json:"details"`
	Previous    string         `json:"previous"`
}

func (h *ProjectHandler) SetPersist(w http.ResponseWriter, r *http.Request) {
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
	now := time.Now().UTC()
	wake := false
	switch {
	case in.Mode == "off":
		if in.Generation != "" && p["generation"] != in.Generation {
			writeError(w, 409, "watch changed")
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
		if strings.TrimSpace(in.Goal) == "" {
			in.Goal = coordinationString(task, "title")
		}
		if p["mode"] != in.Mode || p["goal"] != in.Goal {
			clearPersist(task)
			var nonce [16]byte
			if _, err := rand.Read(nonce[:]); err != nil {
				writeError(w, 503, "generation unavailable")
				return
			}
			task["persist"] = map[string]any{"mode": in.Mode, "goal": in.Goal, "generation": hex.EncodeToString(nonce[:]), "state": "pending", "startedAt": now.Format(time.RFC3339), "actor": authzActor(caller)}
		}
	default:
		if !persistRunnable(task) || in.Generation == "" || in.Generation != p["generation"] || in.Previous != coordinationString(p, "fingerprint") {
			writeError(w, 409, "watch changed")
			return
		}
		if !h.taskExecutionAdmission(w, r, key, task) {
			return
		}
		if !validArtifactDigest(in.Fingerprint) || !persistLabel.MatchString(in.State) {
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
		if wake {
			notices := coordinationMap(task, "task_notifications")
			if notices == nil {
				notices = map[string]any{}
				task["task_notifications"] = notices
			}
			if coordinationMap(notices, "persist")["status"] == "pending" {
				writeError(w, 409, "previous notification pending")
				return
			}
			delivery := in.Generation + "-" + now.Format("20060102T150405.000000000")
			p["delivery"], p["lastWake"] = delivery, now.Format(time.RFC3339)
			notices["persist"] = taskNotificationIntent{Event: coordinationEvent{Kind: "task_persist", MainTaskID: id, DeliveryID: delivery}, ActorRole: caller.Role, ActorName: caller.Username, Team: caller.Team, Status: "pending"}
		}
		p["state"], p["fingerprint"], p["checkedAt"] = in.State, in.Fingerprint, now.Format(time.RFC3339)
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
	if in.Mode != "observe" && (p["mode"] != in.Mode || p["goal"] != in.Goal) {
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
	httputil.WriteJSON(w, 200, map[string]any{"ok": true, "task": publicTaskResource(id, team, task)})
}
