package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

type taskNotificationIntent struct {
	Combined           bool              `json:"combined,omitempty"`
	AwaitingReply      bool              `json:"awaiting_reply,omitempty"`
	ReviewStep         string            `json:"review_step,omitempty"`
	ReviewReceipt      string            `json:"review_receipt,omitempty"`
	ReviewSubmission   string            `json:"review_submission,omitempty"`
	EvidenceResults    []string          `json:"evidence_results,omitempty"`
	EvidenceStep       string            `json:"evidence_step,omitempty"`
	EvidenceSubmission string            `json:"evidence_submission,omitempty"`
	AdmissionStep      string            `json:"admission_step,omitempty"`
	RetryOf            string            `json:"retry_of,omitempty"`
	ProgressEvidence   string            `json:"progress_evidence,omitempty"`
	ReadyAt            string            `json:"ready_at,omitempty"`
	CheckedGeneration  uint64            `json:"checked_generation,omitempty"`
	CheckedReply       string            `json:"checked_reply,omitempty"`
	ReviewCard         *taskReviewCard   `json:"review_card,omitempty"`
	Event              coordinationEvent `json:"event"`
	ActorRole          string            `json:"actor_role"`
	ActorName          string            `json:"actor_name"`
	Team               string            `json:"team"`
	Status             string            `json:"status"`
	EventID            string            `json:"event_id,omitempty"`
	Recipient          string            `json:"recipient,omitempty"`
	Error              string            `json:"error,omitempty"`
	UpdatedAt          string            `json:"updated_at,omitempty"`
}

type taskNotificationStatus struct {
	Status        string `json:"status"`
	Recipient     string `json:"recipient,omitempty"`
	EventID       string `json:"eventId,omitempty"`
	Error         string `json:"error,omitempty"`
	RetryNativeID string `json:"retryNativeId,omitempty"`
}

const maxSettledTaskVersions = 4096

func taskHasNoRecoveryWork(task map[string]json.RawMessage, intents map[string]taskNotificationIntent) bool {
	for _, field := range []string{"persist", "task_cancellation", "task_cancellation_applied", "task_plan", "task_handoff", "task_review", "task_revision"} {
		if len(task[field]) > 0 {
			return false
		}
	}
	for _, intent := range intents {
		if intent.Status == "pending" {
			return false
		}
	}
	return true
}

// flushTaskNotification can be retried after either queue admission or the Task
// receipt update becomes uncertain. The existing outbox deduplicates admission.
func (h *TaskHandler) flushTaskNotification(ctx context.Context, key, kind string) taskNotificationStatus {
	if h.coordination == nil {
		return taskNotificationStatus{Status: "pending", Error: "automatic notification is pending; the task system will retry"}
	}
	for attempt := 0; attempt < 3; attempt++ {
		body, err := h.oss.GetObject(ctx, key)
		var task map[string]json.RawMessage
		var intents map[string]taskNotificationIntent
		if err != nil || json.Unmarshal(body, &task) != nil || json.Unmarshal(task["task_notifications"], &intents) != nil {
			return taskNotificationStatus{Status: "pending", Error: "notification intent unavailable"}
		}
		intent, exists := intents[kind]
		if !exists {
			return taskNotificationStatus{Status: "pending", Error: "notification intent missing"}
		}
		if intent.AwaitingReply {
			return taskNotificationStatus{Status: "pending"}
		}
		if intent.Status == "queued" {
			return taskNotificationStatus{Status: "queued", EventID: intent.EventID, Recipient: intent.Recipient}
		}
		if kind == "ready" || kind == "persist" {
			var main map[string]any
			if json.Unmarshal(body, &main) == nil && persistPaused(main) {
				return taskNotificationStatus{Status: "pending", Error: "main task paused"}
			}
		}
		if intent.Status == "delivered" || intent.Status == "failed" {
			return taskNotificationStatus{Status: intent.Status, EventID: intent.EventID, Recipient: intent.Recipient, Error: intent.Error}
		}
		if intent.Status == "superseded" {
			return taskNotificationStatus{Status: "superseded"}
		}
		supersede := func() *taskNotificationStatus {
			intent.Status = "superseded"
			intents[kind] = intent
			task["task_notifications"], _ = json.Marshal(intents)
			next, _ := json.Marshal(task)
			strict, ok := h.oss.(conditionalWriter)
			if !ok {
				return &taskNotificationStatus{Status: "pending", Error: "conditional task storage required"}
			}
			if err := strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)); err != nil && !errors.Is(err, oss.ErrPreconditionFailed) {
				return &taskNotificationStatus{Status: "pending", Error: err.Error()}
			}
			return nil
		}
		if len(task["task_plan_id"]) > 0 && (kind == "assigned" || kind == "submitted" || strings.HasPrefix(kind, "amended-")) {
			var latest, status string
			_ = json.Unmarshal(task["amend_notification"], &latest)
			_ = json.Unmarshal(task["status"], &status)
			retired, err := h.checkTaskExecution(ctx, key, task, true)
			if err != nil {
				return taskNotificationStatus{Status: "pending", Error: err.Error()}
			}
			if retired || status == "revision" || (strings.HasPrefix(kind, "amended-") && latest != "" && latest != kind) {
				if result := supersede(); result != nil {
					return *result
				}
				continue
			}
		}
		// Normal dispatch and pending-intent recovery both pass here before
		// admitting the assignment to the outbox.
		if kind == "assigned" && len(task["task_plan_id"]) > 0 {
			var execution map[string]any
			if json.Unmarshal(body, &execution) != nil || !isSafeTaskID(intent.Event.MainTaskID) {
				return taskNotificationStatus{Status: "pending", Error: "assignment task snapshot unavailable"}
			}
			mainKey := path.Join(path.Dir(path.Dir(key)), intent.Event.MainTaskID, "meta.json")
			main, plan, _, err := h.readTaskPlan(ctx, mainKey, coordinationString(execution, "task_plan_id"))
			if err != nil || persistPaused(main) || execution["room_id"] != plan.RoomID || taskStatusIsTerminal(coordinationString(main, "status")) {
				return taskNotificationStatus{Status: "pending", Error: "assignment task room unavailable"}
			}
			if err := h.coordination.ensureTaskPlanWorkerInRoom(ctx, main, plan, coordinationString(execution, "assigned_to")); err != nil {
				if execution["status"] == "prepared" && intent.Status == "pending" {
					if intent.Error != roomAdmissionError || intent.UpdatedAt == "" {
						intent.Error = roomAdmissionError
						intent.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
						intents[kind] = intent
						task["task_notifications"], _ = json.Marshal(intents)
						next, _ := json.Marshal(task)
						if strict, ok := h.oss.(conditionalWriter); ok {
							_ = strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body))
						}
					} else if progressDue(intent.UpdatedAt, time.Now(), followupGrace) {
						if raw, err := h.oss.GetObject(ctx, mainKey); err == nil {
							h.inspectPlan(ctx, mainKey, raw, time.Now(), intent.Event.TaskID)
						}
					}
				}
				return taskNotificationStatus{Status: "pending", Error: err.Error()}
			}
		}
		// A direct Leader intake keeps the original reply route but moves planning
		// to a durable Task room before admitting its internal wake-up.
		if kind == "handoff" && intent.ActorRole == authpkg.RoleTeamLeader && intent.Event.Actor == intent.Event.Recipient {
			var main map[string]any
			if json.Unmarshal(body, &main) != nil {
				return taskNotificationStatus{Status: "pending", Error: "task snapshot unavailable"}
			}
			room := coordinationString(main, "room_id")
			if room == "" {
				room, err = h.coordination.ensureTaskPlanRoom(ctx, main, taskPlan{ActorName: intent.ActorName})
				if err != nil {
					return taskNotificationStatus{Status: "pending", Error: err.Error()}
				}
			}
			if intent.Event.RoomID != room {
				intent.Event.RoomID = room
				intents[kind] = intent
				task["room_id"], _ = json.Marshal(room)
				task["task_notifications"], _ = json.Marshal(intents)
				next, _ := json.Marshal(task)
				strict, ok := h.oss.(conditionalWriter)
				if !ok {
					return taskNotificationStatus{Status: "pending", Error: "conditional task storage required"}
				}
				if err := strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)); err != nil && !errors.Is(err, oss.ErrPreconditionFailed) {
					return taskNotificationStatus{Status: "pending", Error: err.Error()}
				}
				continue
			}
		}
		caller := &authpkg.CallerIdentity{Role: intent.ActorRole, Username: intent.ActorName, Team: intent.Team}
		var admitted coordinationAdmission
		if strings.HasPrefix(kind, followupPrefix) {
			var main map[string]any
			if json.Unmarshal(body, &main) != nil || !currentInspection(main, kind) {
				if result := supersede(); result != nil {
					return *result
				}
				continue
			}
		}
		if strings.HasPrefix(kind, "blocker-check-") {
			var main map[string]any
			if json.Unmarshal(body, &main) != nil {
				return taskNotificationStatus{Status: "pending", Error: "invalid plan"}
			}
			admitted, err = h.sendBlockerCheck(ctx, key, main, intent)
			if errors.Is(err, errCoordinationRejected) {
				if result := supersede(); result != nil {
					return *result
				}
				continue
			}
		} else if strings.HasPrefix(kind, "amended-") {
			// Reuse canonical assignment routing solely to authenticate the sender
			// and recipient. Deliver ordinary directed text so the common room
			// supplement path steers an active run or resumes the existing task.
			var event coordinationEvent
			event, err = h.coordination.resolve(ctx, intent.Event, caller)
			if err == nil {
				var main, execution map[string]any
				main, execution, err = h.coordination.state(ctx, event)
				if err == nil && (taskStatusIsTerminal(coordinationString(main, "status")) || coordinationString(execution, "status") == "submitted" || taskStatusIsTerminal(coordinationString(execution, "status"))) {
					if result := supersede(); result != nil {
						return *result
					}
					continue
				}
				if err == nil && !h.publishAssignmentContext(ctx, event, main) {
					return taskNotificationStatus{Status: "pending"}
				}
			}
			if err == nil {
				content := map[string]any{"msgtype": "m.text", "body": event.Recipient + " 任务 " + event.TaskID + " 的要求已更新：" + event.Text + "。请读取当前任务要求，在原执行节点继续；不要重新创建任务或重复已完成的外部操作。", "m.mentions": map[string]any{"user_ids": []string{event.Recipient}}}
				admitted.EventID, err = h.coordination.sendMatrixContent(ctx, intent.ActorRole, intent.ActorName, event.RoomID, kind, content, false)
				admitted.Accepted, admitted.Recipient = err == nil, event.Recipient
			}
		} else {
			admitted, err = h.coordination.enqueue(ctx, intent.Event, caller)
		}
		if err != nil {
			return taskNotificationStatus{Status: "pending", Error: err.Error()}
		}
		if !admitted.Accepted || admitted.EventID == "" {
			return taskNotificationStatus{Status: "pending", Error: "native notification not admitted"}
		}
		result := taskNotificationStatus{Status: "queued", EventID: admitted.EventID, Recipient: admitted.Recipient}
		intent.Error = ""
		intent.Status, intent.EventID, intent.Recipient = "queued", admitted.EventID, admitted.Recipient
		if kind == "assigned" {
			intent.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		}
		intents[kind] = intent
		task["task_notifications"], _ = json.Marshal(intents)
		next, _ := json.Marshal(task)
		strict, ok := h.oss.(conditionalWriter)
		if !ok {
			return result
		}
		if err := strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			}
			return result // Queue admission is durable even if this marker lags.
		}
		return result
	}
	return taskNotificationStatus{Status: "pending", Error: "notification receipt update raced; recovery will retry"}
}

// updateTaskNotificationState records the outbox delivery outcome on the Task
// metadata so "queued" is not reported forever after a Matrix send succeeded or
// failed (for example a PDU M_TOO_LARGE rejection). Best-effort and fenced by
// the handoff event id; the outbox receipt remains authoritative.
func (h *TaskHandler) updateTaskNotificationState(ctx context.Context, e coordinationEvent, status, errMsg string) {
	if h == nil || h.oss == nil || e.StorageTeam == "" || e.Kind != "handoff" {
		return
	}
	taskID := e.MainTaskID
	if taskID == "" && len(e.Tasks) > 0 {
		taskID = e.Tasks[0].TaskID
	}
	if taskID == "" {
		return
	}
	key := path.Join("teams", e.StorageTeam, "shared/tasks", taskID, "meta.json")
	strict, ok := h.oss.(conditionalWriter)
	if !ok {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		body, err := h.oss.GetObject(ctx, key)
		if err != nil {
			return
		}
		var task map[string]json.RawMessage
		var intents map[string]taskNotificationIntent
		if json.Unmarshal(body, &task) != nil || json.Unmarshal(task["task_notifications"], &intents) != nil {
			return
		}
		intent, exists := intents["handoff"]
		if !exists {
			return
		}
		if intent.EventID != "" && e.ID != "" && intent.EventID != e.ID {
			return
		}
		if intent.Status == "superseded" || (intent.Status == "failed" && status == "delivered") {
			return
		}
		if intent.Status == status && intent.Error == errMsg {
			return
		}
		intent.Status = status
		intent.Error = errMsg
		intent.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		intents["handoff"] = intent
		raw, _ := json.Marshal(intents)
		task["task_notifications"] = raw
		next, _ := json.Marshal(task)
		if err := strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			}
			return
		}
		return
	}
}

// Task state and pending intents are committed in one CAS. This scan closes the
// crash gap between that commit and the separate, existing notification outbox.
func (h *TaskHandler) recoverTaskNotifications(ctx context.Context) {
	if h.oss == nil || h.configReader == nil {
		return
	}
	// Published maps are immutable. Build the next bounded set in listing
	// order so deleted tasks free their slots without evicting a live entry
	// on every miss when the listing is larger than the cache.
	h.settledTaskMu.Lock()
	h.settledTaskScan++
	scan, previous := h.settledTaskScan, h.settledTaskVersions
	h.settledTaskMu.Unlock()

	prefixes, _, err := h.taskMetaPrefixes(ctx)
	if err != nil {
		return
	}
	active := make(map[string]bool)
	settled := make(map[string]string, len(previous))
	complete := true
	for _, prefix := range prefixes {
		// Apply sibling outcomes first. A single dispatch pass per main task
		// also bounds retries of a missing overview to once per scan.
		plans := map[string]struct{}{}
		cursor := ""
		for ctx.Err() == nil {
			entries, next, err := h.oss.ListObjectsRecursive(ctx, prefix, cursor, 200)
			if err != nil {
				complete = false
				break
			}
			for _, entry := range entries {
				if !strings.HasSuffix(entry.Name, "/meta.json") || strings.Count(entry.Name, "/") != 1 {
					continue
				}
				key := path.Join(prefix, entry.Name)
				etag := strings.Trim(entry.ETag, `"`)
				if etag != "" && previous[key] == etag {
					if len(settled) < maxSettledTaskVersions {
						settled[key] = etag
					}
					continue
				}
				body, err := h.oss.GetObject(ctx, key)
				if err != nil {
					continue
				}
				var task map[string]json.RawMessage
				var intents map[string]taskNotificationIntent
				if json.Unmarshal(body, &task) != nil {
					continue
				}
				var origin struct {
					Authorization string `json:"authorization"`
				}
				sharedRoom := json.Unmarshal(task["task_origin"], &origin) == nil && origin.Authorization == "team_coordinator"
				if sharedRoom && h.coordination != nil {
					var main map[string]any
					if json.Unmarshal(body, &main) == nil && main["team_id"] == candidateTeam(prefix) && main["task_id"] == path.Base(path.Dir(key)) {
						h.coordination.syncCoordinatorRoom(ctx, main)
					}
				}
				if len(task["task_cancellation"]) > 0 || string(task["task_cancellation_applied"]) == "false" {
					_ = h.reconcileTaskCancellation(ctx, key)
				}
				if len(task["persist"]) > 0 {
					h.reconcilePersistWatch(ctx, key, body)
					active[key] = true
				}
				if len(task["task_plan"]) > 0 {
					if len(task["persist"]) == 0 && (string(task["status"]) == `"in_progress"` || string(task["status"]) == `"assigned"`) && (bytes.Contains(task["tasks"], []byte(`"blocked"`)) || (bytes.Contains(task["tasks"], []byte(`"r1"`)) && bytes.Contains(task["tasks"], []byte(`"completed"`)))) {
						h.recoverLeaderFollowup(ctx, key, body, time.Now())
					}
					plans[key] = struct{}{}
				}
				if len(task["task_handoff"]) > 0 {
					var child map[string]any
					if json.Unmarshal(body, &child) == nil {
						if _, err := h.projectTaskHandoff(ctx, key, child); err == nil {
							plans[path.Join(prefix, coordinationString(child, "main_task_id"), "meta.json")] = struct{}{}
						}
					}
				}
				var review taskReview
				reviewData := task["task_review"]
				if len(reviewData) == 0 {
					reviewData = task["task_revision"]
				}
				if json.Unmarshal(reviewData, &review) == nil && review.ID != "" {
					var child map[string]any
					if json.Unmarshal(body, &child) == nil {
						main, err := h.projectTaskReview(ctx, key, child, review)
						if err == nil && main["task_plan"] != nil {
							if review.ResumeInput != "" && review.ReplacementSpec == "" {
								h.resumeBlockedInput(ctx, key, body, child, review)
							}
							plans[path.Join(prefix, coordinationString(child, "main_task_id"), "meta.json")] = struct{}{}
						}
					}
				}
				if raw, exists := task["task_notifications"]; exists && (json.Unmarshal(raw, &intents) != nil || intents == nil) {
					continue
				}
				if h.reconcileVerification(ctx, key, body, task, time.Now().UTC()) {
					continue
				}
				if string(task["status"]) == `"submitted"` && intents["submitted"].Status == "queued" {
					h.inspectUnsettledReview(ctx, key, body, time.Now())
				}
				checked := h.checkTaskSubmission(ctx, key, body, task, intents)
				checked = h.checkStalledExecution(ctx, key, body, task, intents, time.Now()) && checked
				if submitted, ok := intents["submitted"]; ok && (submitted.ReviewCard != nil || string(task["status"]) == `"submitted"` && (string(task["decision_class"]) == `"r1"` || string(task["decisionClass"]) == `"r1"`)) {
					checked = h.reconcileReviewCard(ctx, key, body, submitted) && checked
				}
				if string(task["status"]) != `"submitted"` && !sharedRoom && checked && len(settled) < maxSettledTaskVersions && etag != "" &&
					strings.EqualFold(etag, contentETag(body)) && taskHasNoRecoveryWork(task, intents) {
					settled[key] = etag
				}
				for kind, intent := range intents {
					if intent.Status == "pending" {
						h.flushTaskNotification(ctx, key, kind)
					}
				}
			}
			if next == "" {
				break
			}
			cursor = next
		}
		for key := range plans {
			if ctx.Err() != nil {
				return
			}
			_ = h.reconcileTaskPlan(ctx, key)
		}
	}
	// A truncated listing cannot establish absence. A slower scan must
	// also leave a newer scan's view intact.
	h.settledTaskMu.Lock()
	defer h.settledTaskMu.Unlock()
	if complete && ctx.Err() == nil && scan == h.settledTaskScan {
		h.settledTaskVersions = settled
		h.persistKeys = active
	}
}

func validateTaskNotificationsCommit(w http.ResponseWriter, current, next []byte) bool {
	before, had := rawJSONField(current, "task_notifications")
	after, has := rawJSONField(next, "task_notifications")
	if had != has || (had && !sameJSONValue(before, after)) {
		writeError(w, 403, "task notifications are server-owned")
		return false
	}
	return true
}
