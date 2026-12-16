package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

var errNativeReceiptMissing = errors.New("native execution receipt is missing")

func (h *CoordinationHandler) native(ctx context.Context, method, target string, body any) (map[string]any, error) {
	var input io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		input = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, input)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := h.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if method == http.MethodGet && response.StatusCode == http.StatusNotFound {
		return nil, errNativeReceiptMissing
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("native HTTP %d", response.StatusCode)
	}
	var result map[string]any
	err = json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(&result)
	return result, err
}
func coordinationScopeID(e coordinationEvent) string {
	if e.MainTaskID != "" {
		return e.MainTaskID
	}
	return e.ProjectID
}
func coordinationPlanPath(e coordinationEvent, file string) string {
	if e.MainTaskID != "" {
		return path.Join("teams", e.StorageTeam, "shared/tasks", e.MainTaskID, file)
	}
	return path.Join("teams", e.StorageTeam, "shared/projects", e.ProjectID, file)
}
func coordinationClosing(kind string) bool {
	return kind == "project_ready" || kind == "main_task_ready"
}
func coordinationCompleted(kind string) bool {
	return kind == "project_completed" || kind == "main_task_completed"
}

// A task may disappear between routing and any subsequent state read,
// including a closure check for an already delivered notification.
func (d *coordinationDelivery) recordStateReadError(err error, retryMessage string) {
	if errors.Is(err, errCoordinationTaskAbsent) {
		d.Status, d.Error = "ignored", "referenced task no longer exists"
		return
	}
	d.Error = retryMessage
}

func (h *CoordinationHandler) state(ctx context.Context, e coordinationEvent) (map[string]any, map[string]any, error) {
	if e.Kind == "handoff" {
		return map[string]any{}, map[string]any{}, nil
	}
	p, err := h.readPlanDocument(ctx, e)
	if err != nil {
		return nil, nil, err
	}
	t := map[string]any{}
	if e.TaskID != "" {
		t, err = h.readTaskDocument(ctx, e.StorageTeam, e.TaskID)
	}
	return p, t, err
}
func coordinationSession(e coordinationEvent) string {
	suffix := ""
	if e.MainTaskID != "" && e.ID != "" {
		suffix = ":" + e.ID
	}
	switch e.Kind {
	case "assistant_digest":
		return "coordination-assistant:" + e.ID
	case "task_persist":
		return "coordination-persist:" + e.ID
	case "handoff":
		return "coordination-handoff:" + e.ID
	case "task_assigned":
		return "coordination-task:" + e.TaskID + ":" + e.DeliveryID + suffix
	case "project_ready":
		return "coordination-close:" + e.ProjectID
	case "main_task_ready":
		return "coordination-close-task:" + e.MainTaskID + suffix
	case "task_submitted":
		return "coordination-review:" + e.TaskID + ":" + e.SubmissionID + suffix
	default:
		return "coordination-result:" + coordinationScopeID(e)
	}
}
func coordinationPayload(e coordinationEvent) map[string]any {
	original := e.RequesterRoute
	if e.Kind == "handoff" {
		original = e.SourceRoute
	}
	meta := map[string]any{"room_id": e.RoomID, "sender_id": e.Actor, "agent_matrix_user_id": e.Recipient, "event_id": e.ID, "api_projection": true, "task_id": e.TaskID, "main_task_id": e.MainTaskID, "project_id": e.ProjectID, "teamharness_requester_route": original,
		"teamharness_coordination": map[string]any{"id": e.ID, "kind": e.Kind, "task_id": e.TaskID, "main_task_id": e.MainTaskID, "project_id": e.ProjectID, "delivery_id": e.DeliveryID, "submission_id": e.SubmissionID, "plan_type": e.PlanType, "dispatch_mode": e.DispatchMode}}
	if e.Kind == "assistant_digest" {
		meta["assistant_team"] = coordinationString(e.SourceRoute, "team")
		meta["assistant_manager"] = coordinationString(e.SourceRoute, "manager")
		meta["assistant_user"] = coordinationString(e.SourceRoute, "user")
		meta["assistant_request_id"] = e.OriginEventID
	}
	text := e.Text
	switch e.Kind {
	case "handoff":
		meta["teamharness_coordinator_route"] = map[string]any{"channel": "matrix", "target_user": e.Actor, "target_session": e.RoomID}
		if len(e.Tasks) > 0 {
			requests, _ := json.Marshal(e.Tasks)
			text += "\nThese main Tasks are already assigned to you in planned (pending analysis) state. Preserve each taskId, original spec and requester; use start_task on the SAME taskId to attach your execution plan, never create replacement main Tasks: " + string(requests)
			meta["teamharness_main_tasks"] = e.Tasks
		}
		text += "\nUse taskflow start_task to create one main Task with complete execution subtasks, owners and dependencies. Do not create a Project unless the user explicitly requested a Project. A task may optionally join an existing Project; do not invent one. End after dispatch; do not poll or send duplicate assignments."
		roster, _ := json.Marshal(e.EligibleAssignees)
		text += "\nRegistered assignees with native notification support: " + string(roster) + ". Select execution owners from this list; other team members cannot receive this transport yet."
	case "task_assigned":
		text = "TASK_ASSIGNED: " + e.TaskID + "\nUse a synchronized runtime ACK receipt when supplied; otherwise first call taskflow ack_task after checking the current assignee and execution identity. Write outputs only in this task. Use a fresh isolated test directory instead of pre-deleting an old directory. Upstream inputs are read-only: disable test caches beside imported inputs or copy inputs to your own workspace; do not clean upstream task directories.\n" + text
	case "task_submitted":
		guidance := "After acceptance, continue your existing manual DAG or Loop iteration/delegation protocol. Do not wait for a finite project_ready event for a Loop."
		if e.DispatchMode == "automatic" && e.PlanType != "loop" {
			guidance = "After acceptance, the task system dispatches stored downstream specs. Do not redelegate or poll."
		}
		text = "TASK_COMPLETED: " + e.TaskID + "\nCandidate result only. Validate the current submission with check_task or its synchronized runtime-prepared receipt before accepting. " + guidance + "\n" + text
	case "main_task_ready":
		text = "MAIN_TASK_READY_TO_CLOSE: " + e.MainTaskID + "\nEvery execution subtask has completed. Verify the whole request and call taskflow complete_task with taskId and report. Do not complete an optional Project or wait for its other main tasks.\n" + text
	case "project_ready":
		text = "PROJECT_READY_TO_CLOSE: " + e.ProjectID + "\nEvery execution leaf has been accepted. Verify the complete request from these accepted results, then call projectflow complete_project with projectId and report (your concise final user report). That single operation closes coordinating parents, saves the report, completes the project and notifies the original coordinator. Do not modify accepted artifacts, repeat QA or end with a pending parent.\n" + text
	case "main_task_completed":
		meta["teamharness_workflow"] = map[string]any{"type": "MAIN_TASK_COMPLETED", "task_id": e.MainTaskID}
		meta["teamharness_final_report"] = e.FinalReport
		text = "MAIN_TASK_COMPLETED: " + e.MainTaskID + "\nReturn the saved accepted final report to the original conversation. Do not poll the optional Project.\n" + text
	case "project_completed":
		meta["teamharness_workflow"] = map[string]any{"type": "PROJECT_COMPLETED", "project_id": e.ProjectID}
		meta["teamharness_final_report"] = e.FinalReport
		text = "PROJECT_COMPLETED: " + e.ProjectID + "\nThe final state is accepted. Reply with the concise final report; the dispatcher returns it to the original Matrix conversation. Do not send another message or poll.\n" + text
	}
	if e.Protocol == "task/v1" {
		switch e.Kind {
		case "handoff":
			requests, _ := json.Marshal(e.Tasks)
			roster, _ := json.Marshal(e.EligibleAssignees)
			text = "These main tasks are already registered. Preserve their IDs and original requirements. Use the exact registered Task tool name including its namespace. For each pending taskId, call action=plan with that taskId, an overview of the goal, acceptance criteria, responsibilities and deliverables, and the full nodes JSON array. Each node needs id, assignedTo (registered assignee), spec and dependsOn (local IDs). Encode all required ordering in dependsOn. Plan in the current Task room when supplied. Verify the plan receipt before finishing. The system dispatches ready steps. Do not send assignments or poll. Tasks: " + string(requests) + "\nRegistered assignees: " + string(roster)
		case "task_assigned":
			text = "TASK_ASSIGNED: " + e.TaskID + "\nUse the framework-prepared task begin receipt. Execute only this task, keep inputs read-only, and submit files relative to its prepared output directory through the common task tool. Do not repeat begin when already prepared.\n" + e.Text
		case "task_submitted":
			text = "TASK_SUBMITTED: " + e.TaskID + "\nReview the exact candidate and its artifacts using the common task tool. Accept or reject this submission ID with independent business evidence; the task system advances dependencies. End after review; do not dispatch or poll.\n" + e.Text
		case "main_task_ready":
			text = "MAIN_TASK_READY_TO_CLOSE: " + e.MainTaskID + "\n"
			if e.DeliveryID != "" {
				text += "This task was reopened. Earlier acceptance does not cover the updated work. Use task action get on the main task now and follow nextOffset through every page to review the current results.\n"
			}
			text += "Verify the whole original request against accepted results and use the common task tool action complete with your final report. The task system returns the report and accepted artifacts to the original Human conversation using the first dispatch Agent identity. Do not send another notification or return NO_REPLY in place of completing the task."
		}
	}
	user := coordinationString(original, "target_user")
	if user == "" {
		user = e.Actor
	}
	return map[string]any{"user_id": user, "session_id": coordinationSession(e), "input": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": text}}}}, "channel_meta": meta, "request_context": map[string]any{"teamharness_coordination": meta}}
}

// coordinationRecipientIdentity returns the durable canonical recipient name of
// a queued coordination event: the persisted recipient_name, or - for events
// queued before recipient_name existed - the Matrix localpart of the recipient.
// It returns "" when neither form names a worker safely.
func coordinationRecipientIdentity(e coordinationEvent) string {
	if e.RecipientName != "" {
		return e.RecipientName
	}
	if !strings.HasPrefix(e.Recipient, "@") {
		return ""
	}
	body := strings.TrimPrefix(e.Recipient, "@")
	name, _, ok := strings.Cut(body, ":")
	if !ok || name == "" || strings.ContainsAny(name, "@/\\ ") {
		return ""
	}
	return name
}

// recipientIdentityDrifted reports whether the queued event's full Matrix user
// id is stale for the same registered worker: the durable identity (persisted
// recipient_name, or for legacy events the Matrix localpart) still resolves to
// a registered Worker whose current Status.MatrixUserID differs from the
// queued full id. @worker-a:old-server and @worker-a:new-server are different
// Matrix accounts even when the registered name stays the same, so such a
// delivery is stopped and surfaced instead of being replayed onto the new
// account. It returns the Worker's current Matrix user id when drifted.
func (h *CoordinationHandler) recipientIdentityDrifted(ctx context.Context, queued coordinationEvent) (string, bool) {
	if queued.RecipientKind != "" && queued.RecipientKind != "worker" {
		return "", false
	}
	identity := coordinationRecipientIdentity(queued)
	if identity == "" || identity == queued.Recipient {
		return "", false
	}
	w, err := h.worker(ctx, identity)
	if err != nil {
		return "", false
	}
	if w.Status.MatrixUserID == "" || w.Status.MatrixUserID == queued.Recipient {
		return "", false
	}
	return w.Status.MatrixUserID, true
}

// Wait for a fresh dispatch pass after waking. The optimistic writes use the
// exact recipient validated by resolve, so a concurrent stop or reassignment
// cannot be overwritten. Never admit a native operation before the wake.
func (h *CoordinationHandler) waitForTaskWake(ctx context.Context, e coordinationEvent, d *coordinationDelivery) bool {
	if e.RecipientKind != "worker" {
		return false
	}
	wait, err := service.WakeForTask(ctx, h.deps.Client, e.recipientWorker, time.Now())
	if err != nil {
		d.Error = "could not wake task recipient"
	} else if wait {
		d.Error = ""
	}
	return wait
}

func (h *CoordinationHandler) advance(ctx context.Context, d *coordinationDelivery, persist func() error) {
	if d.Event.Kind == "assistant_digest" {
		h.advanceAssistant(ctx, d)
		return
	}
	if d.NativeID != "" && coordinationClosing(d.Event.Kind) {
		p, _, err := h.state(ctx, d.Event)
		if err != nil {
			d.recordStateReadError(err, "closure state unavailable")
			return
		}
		if coordinationString(p, "status") == "completed" {
			d.Status = "completed"
			d.Error = ""
			return
		}
	}
	caller := &authpkg.CallerIdentity{Role: d.Event.ActorRole, Username: d.Event.ActorName, Team: d.Event.Team}
	e, err := h.resolve(ctx, d.Event, caller)
	if err != nil {
		if errors.Is(err, errCoordinationRejected) {
			// A Worker's Matrix user id can change while its registered name
			// stays the same (domain migration, Worker CR recreation). The
			// queued event stays bound to the old full Matrix user id, and
			// @worker-a:old-server and @worker-a:new-server are different
			// Matrix accounts: replaying the delivery onto the new account
			// could hand an existing assignment to an account that was
			// never assigned that task. Stop the old delivery and surface
			// the failure (the outbox projects it into the room) so the
			// Team Leader can reassign the affected execution node through
			// the amendment flow; only that new dispatch may target the
			// new account.
			if current, drifted := h.recipientIdentityDrifted(ctx, d.Event); drifted {
				d.Status = "failed"
				d.Error = fmt.Sprintf("recipient Matrix user identity changed from %s to %s; delivery stopped pending Team Leader reassignment", d.Event.Recipient, current)
			} else {
				d.Status = "ignored"
				d.Error = "recipient or execution identity changed"
			}
		} else {
			d.recordStateReadError(err, "canonical routing unavailable")
		}
		return
	}
	if e.Recipient != d.Event.Recipient {
		// resolve() rewrites the recipient from the registered worker's
		// current Status.MatrixUserID. A queued full Matrix user id that no
		// longer matches is identity drift, not a refresh: stop it and
		// surface it for the Team Leader instead of auto-redelivering to a
		// different Matrix account. A durable recipient given as a plain
		// name still canonicalizes to the registered full id.
		if strings.HasPrefix(d.Event.Recipient, "@") {
			if current, drifted := h.recipientIdentityDrifted(ctx, d.Event); drifted {
				d.Status = "failed"
				d.Error = fmt.Sprintf("recipient Matrix user identity changed from %s to %s; delivery stopped pending Team Leader reassignment", d.Event.Recipient, current)
			} else {
				d.Status = "ignored"
				d.Error = "recipient or execution identity changed"
			}
			return
		}
		d.Event.Recipient = e.Recipient
	}
	d.Event.RecipientName = e.RecipientName
	d.Event.ActorName = e.ActorName
	p, t, err := h.state(ctx, e)
	if err != nil {
		d.recordStateReadError(err, "canonical state unavailable")
		return
	}
	if e.Kind == "task_persist" && h.taskNotifications != nil {
		if code, _ := h.taskNotifications.taskExecutionAdmissionFailure(ctx, coordinationPlanPath(e, "meta.json"), p); code != 0 {
			return
		}
	}
	if e.Protocol == "task/v1" && e.Kind == "main_task_ready" && (d.NativeID != "" || d.Replays > 0) && d.Transport == "matrix" {
		if p["task_cancellation"] != nil || !coordinationReady(p) {
			d.Status, d.Error = "ignored", ""
			return
		}
		operation, err := h.completionOperationState(ctx, e)
		if err != nil {
			d.Error = "completion operation ledger unavailable"
			return
		}
		if operation == "started" {
			return
		}
		if operation == "unknown" {
			d.Status = "failed"
			d.Error = "Task completion outcome requires verification before continuing"
			return
		}
	}
	if d.NativeStart != nil {
		recovered, err := h.recoverChangedNativeStart(ctx, d)
		if err != nil {
			d.Error = "native phase start unavailable"
			return
		}
		if recovered {
			return
		}
	}
	if d.Transport == "matrix" && e.Kind == "handoff" && e.Protocol == "task/v1" && (d.NativeID != "" || d.Replays > 0) {
		// Delivery alone is not a plan. Check again before sending a queued retry.
		pending, err := h.handoffNeedsPlan(ctx, e)
		if err != nil {
			d.Error = "handoff task state unavailable"
			return
		}
		if !pending {
			d.Status, d.Error = "completed", ""
			return
		}
		if d.NativeID != "" {
			d.Error = ""
			h.recoverUnfinishedPhase(ctx, d, e)
			return
		}
	}
	if d.NativeID == "" {
		status := coordinationString(p, "status")
		if status == "paused" || len(coordinationMap(p, "loop")) > 0 && lenAny(coordinationMap(p, "loop")["pause_sources"]) > 0 {
			return
		}
		if status == "cancelled" || status == "blocked" {
			d.Status = "ignored"
			return
		}
		taskStatus := coordinationString(t, "status")
		if e.Kind == "task_assigned" {
			if taskStatus == "prepared" {
				return
			}
			if taskStatus != "assigned" && taskStatus != "in_progress" {
				d.Status = "ignored"
				return
			}
			if h.taskNotifications != nil {
				mainKey := coordinationPlanPath(e, "meta.json")
				childKey := path.Join("teams", e.StorageTeam, "shared/tasks", e.TaskID, "meta.json")
				if code, _ := h.taskNotifications.taskExecutionAdmissionFailure(ctx, mainKey, p); code != 0 {
					d.Error = "main task execution is gated"
					return
				}
				if code, _ := h.taskNotifications.taskExecutionAdmissionFailure(ctx, childKey, t); code != 0 {
					d.Error = "task execution is gated"
					return
				}
			}
		}
		if e.Kind == "task_submitted" && taskStatus != "submitted" {
			d.Status = "ignored"
			return
		}
		if !coordinationCompleted(e.Kind) && h.waitForTaskWake(ctx, e, d) {
			return
		}
		if d.Transport == "matrix" {
			// The task and its delivery identity were revalidated above.
			// A chat reply can arrive later or be absent after recovery.
			if h.deps.TaskDispatchRequireMatrixReady && coordinationDispatchGatedKind(e.Kind) {
				recipient, lookupErr := h.worker(ctx, e.RecipientName)
				if lookupErr != nil || !matrixSyncReadyForWorker(ctx, h.deps.OSS, recipient) {
					// Keep the delivery queued until the recipient Harness reports
					// Matrix sync readiness for its current runtime start.
					d.Error = ""
					return
				}
			}
			if coordinationCompleted(e.Kind) {
				// The canonical completed state/report was re-read by resolve above.
				// Relay as the registered Manager without opening another Agent turn.
				if strings.TrimSpace(e.FinalReport) == "" {
					d.Status = "failed"
					d.Error = "no saved final user report"
					return
				}
				if err := h.projectFinalReport(ctx, e, d, e.FinalReport, persist); err != nil {
					d.Error = err.Error()
					return
				}
				if err := h.projectFinalArtifacts(ctx, e, d, persist); err != nil {
					d.Error = err.Error()
					return
				}

				d.Status, d.Error = "completed", ""
				return
			}
			if !h.continuationAnnounced(ctx, e, p, t, d.Created) {
				return
			}
			// Matrix transaction IDs make an uncertain send safe to retry.
			// The wire payload carries only the receipt pointer; the full
			// payload is served by GET /api/v1/coordination/events/{id}. This
			// keeps handoffs below the 65,535-byte Matrix PDU limit regardless
			// of task-spec size.
			content := fitMatrixNotification(e, coordinationMatrixNotification(e, p))
			pduBytes := matrixContentBytes(content)
			id, sendErr := h.sendMatrixEvent(ctx, e.ActorRole, e.ActorName, e.RoomID, d.matrixTransactionID(), d.notificationEventType(e), content, false)
			if sendErr != nil {
				if me, ok := sendErr.(*matrixSendError); ok && (me.StatusCode == http.StatusRequestEntityTooLarge || me.ErrCode == "M_TOO_LARGE") {
					// A 413 can still occur on a large descriptor; compact once
					// and retry instead of retrying the same oversized PDU.
					compact := compactMatrixNotification(e)
					compactBytes := matrixContentBytes(compact)
					if id2, err2 := h.sendMatrixEvent(ctx, e.ActorRole, e.ActorName, e.RoomID, d.matrixTransactionID(), d.notificationEventType(e), compact, false); err2 == nil {
						id, sendErr, content, pduBytes = id2, nil, compact, compactBytes
					} else {
						sendErr, pduBytes = err2, compactBytes
					}
				}
			}
			if sendErr != nil && matrixAuthRefreshable(sendErr, e.ActorRole) && h.deps.Provisioner != nil {
				// A manager token can be revoked/expired: refresh it
				// once and retry the same transaction id. Deactivated accounts
				// still fail and are reported with their real status below.
				if _, refreshErr := h.deps.Provisioner.ForceRefreshManagerMatrixToken(ctx, e.ActorName); refreshErr == nil {
					if id2, err2 := h.sendMatrixEvent(ctx, e.ActorRole, e.ActorName, e.RoomID, d.matrixTransactionID(), d.notificationEventType(e), content, false); err2 == nil {
						id, sendErr = id2, nil
					} else {
						sendErr = err2
					}
				}
			}
			if sendErr != nil {
				d.PDUBytes = pduBytes
				d.LastErrorDetail = sendErr.Error()
				if me, ok := sendErr.(*matrixSendError); ok {
					d.HTTPStatus = me.StatusCode
				}
				d.Error = "Matrix coordination notification failed: " + sendErr.Error()
				// A failed intent is terminal. Leave it queued while the outbox
				// can still deliver this same event on a later attempt.
				if matrixSendFailurePermanent(sendErr) {
					if h.taskNotifications != nil {
						h.taskNotifications.updateTaskNotificationState(ctx, e, "failed", d.Error)
					}
					d.FailureKind = "permanent"
					d.Status = "failed"
				} else {
					d.FailureKind = "retry"
				}
				return
			}
			d.PDUBytes = pduBytes
			d.HTTPStatus = http.StatusOK
			d.FailureKind, d.LastErrorDetail = "", ""
			d.SentAt = time.Now().UTC()
			d.NativeID, d.MatrixEventID = "matrix:"+id, id
			if e.Protocol == "task/v1" && (e.Kind == "handoff" || e.Kind == "main_task_ready" || e.Kind == "task_submitted") {
				d.HandoffCheckAt = time.Now().UTC().Add(handoffReceiptTimeout)
				if e.Kind == "main_task_ready" {
					d.CompletionCheckAt = time.Now().UTC().Add(time.Minute)
				}
				if e.Kind == "handoff" && h.taskNotifications != nil {
					h.taskNotifications.updateTaskNotificationState(ctx, e, "delivered", "")
				}
			}
			d.Status, d.Error = "running", ""
			return
		}
		// Persist before admission. An ambiguous response cannot safely be retried
		// against a runtime that lacks an idempotent admission-receipt API.
		d.Status = "dispatching"
		if persist() != nil {
			return
		}
		response, err := h.native(ctx, "POST", e.TargetURL+"/api/console/chat/task", coordinationPayload(e))
		if err != nil {
			d.Status = "failed"
			d.Error = "native admission outcome unknown; operator recovery required"
			return
		}
		d.NativeID = coordinationString(response, "task_id")
		if d.NativeID == "" {
			d.Status = "failed"
			d.Error = "native admission returned no receipt"
			return
		}
		d.Status = "running"
		d.Error = ""
		return
	}
	if d.Transport == "matrix" {
		switch e.Kind {
		case "task_assigned":
			h.projectApprovals(ctx, e, d)
			status := coordinationString(t, "status")
			if status == "cancelled" || status == "revision" || status == "blocked" {
				d.Status, d.Error = "ignored", "assignment no longer executable"
				return
			}
			if status == "in_progress" || status == "submitted" || status == "completed" {
				d.Error = "" // Execution ACK is internal state, not another chat message.
				if status != "in_progress" {
					d.Status = "completed"
				}
			}
			if !matrixAssignmentAcknowledged(t) && d.requeueUnackedMatrix(time.Now().UTC()) {
				return
			}
		case "main_task_ready":
			h.recoverUnfinishedPhase(ctx, d, e)
		case "handoff", "task_persist":
			d.Status, d.Error = "completed", ""
		case "task_submitted":
			if coordinationString(t, "status") == "submitted" {
				h.recoverUnfinishedPhase(ctx, d, e)
				return
			}
			if coordinationString(t, "status") == "completed" {
				if err := h.queueClosure(ctx, e, p); err != nil {
					d.Error = err.Error()
					return
				}
			}
			d.Status, d.Error = "completed", ""
		}
		return // Business state, not delivery or a model response, proves acceptance/closure.
	}

	if d.MatrixEventID == "" {
		label := map[string]string{"handoff": "已交接", "task_assigned": "已派发", "task_submitted": "已提交，待验收", "main_task_ready": "执行环节已完成，开始总体验收", "main_task_completed": "主任务已完成，正在回报", "project_ready": "执行任务已验收，开始汇总", "project_completed": "已完成，正在回报"}[e.Kind]
		id, err := h.projectEvent(ctx, e, e.ActorRole, e.ActorName, e.RoomID, e.ID, label+" · "+coordinationLabel(e))
		if err == nil {
			d.MatrixEventID = id
		}
	}

	h.projectApprovals(ctx, e, d)
	result, err := h.native(ctx, "GET", e.TargetURL+"/api/console/chat/task/"+url.PathEscape(d.NativeID), nil)
	if err != nil {
		if errors.Is(err, errNativeReceiptMissing) {
			d.Status = "failed"
			d.Error = "native execution receipt no longer available; operator recovery required"
			return
		}
		d.Error = "native execution status unavailable"
		return
	}
	status := coordinationString(result, "status")
	if status != "finished" && status != "failed" && status != "cancelled" {
		d.Error = ""
		return
	}
	outcome := coordinationMap(result, "result")
	if coordinationString(outcome, "status") != "completed" {
		d.Status = "failed"
		d.Error = "native execution did not complete"
		return
	}
	// A native turn ending is not business acceptance.
	latestProject, latest, err := h.state(ctx, e)
	if err != nil {
		d.recordStateReadError(err, "canonical result unavailable")
		return
	}
	if e.Kind == "task_assigned" {
		state := coordinationString(latest, "status")
		if state != "submitted" && state != "completed" && state != "blocked" && state != "revision" && state != "cancelled" {
			d.Status = "failed"
			d.Error = "execution ended without durable task result"
			return
		}
	}
	if e.Kind == "task_submitted" && coordinationString(latest, "status") == "submitted" && humanReviewState(latest) != "pending" {
		d.Status = "failed"
		d.Error = "review ended without acceptance decision"
		return
	}
	if coordinationClosing(e.Kind) && coordinationString(latestProject, "status") != "completed" {
		d.Status = "failed"
		d.Error = "closure turn ended without completing the project"
		return
	}
	if coordinationCompleted(e.Kind) && d.UserEventID == "" {
		text := coordinationAssistantText(outcome)
		if text == "" || text == "NO_REPLY" {
			d.Status = "failed"
			d.Error = "no final user report"
			return
		}
		if err := h.projectFinalReport(ctx, e, d, text, persist); err != nil {
			d.Error = err.Error()
			return
		}
	}
	if coordinationCompleted(e.Kind) {
		if err := h.projectFinalArtifacts(ctx, e, d, persist); err != nil {
			d.Error = err.Error()
			return
		}
	}
	if d.MatrixEventID == "" {
		d.Error = "progress projection unavailable"
		return
	}
	if e.Kind == "task_submitted" {
		latestProject, _, readErr := h.state(ctx, e)
		if readErr != nil {
			d.recordStateReadError(readErr, "closure state unavailable")
			return
		}
		if err := h.queueClosure(ctx, e, latestProject); err != nil {
			d.Error = err.Error()
			return
		}
	}

	d.Status = "completed"
	d.Error = ""
}
func coordinationTransport(kind string, runtime ...string) string {
	if len(runtime) > 0 && coordinationRuntimeSupported(runtime[0]) {
		return "matrix"
	}
	if os.Getenv("AGENTTEAMS_COORDINATION_TRANSPORT") == "matrix" && kind != "handoff" {
		return "matrix"
	}
	return ""
}

func (h *CoordinationHandler) queueClosure(ctx context.Context, e coordinationEvent, p map[string]any) error {
	if !coordinationReady(p) {
		return nil
	}
	kind := "project_ready"
	if e.MainTaskID != "" {
		kind = "main_task_ready"
	}
	ready, err := h.resolve(ctx, coordinationEvent{Kind: kind, ProjectID: e.ProjectID, MainTaskID: e.MainTaskID, ProjectTasks: e.ProjectTasks, ProjectRoomID: e.ProjectRoomID}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: e.RecipientName, Team: e.Team})
	if err != nil {
		log.Printf("closure resolve %s project=%s leader=%s: %v", kind, e.ProjectID, e.RecipientName, err)
		return fmt.Errorf("closure recipient unavailable")
	}
	if _, err = h.deps.OSS.GetObject(ctx, coordinationDone+ready.ID+".json"); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("closure receipt unavailable")
	}
	next := coordinationDelivery{Event: ready, Transport: coordinationTransport(ready.Kind, ready.RecipientRuntime), Status: "queued", Created: time.Now().UTC()}
	body, _ := json.Marshal(next)
	if err = h.deps.OSS.PutObjectIfAbsent(ctx, coordinationPending+ready.ID+".json", body); err != nil && !errors.Is(err, oss.ErrPreconditionFailed) {
		return fmt.Errorf("closure notification not durable")
	}
	h.wakeRunner()
	return nil
}

func lenAny(value any) int { list, _ := value.([]any); return len(list) }
func coordinationLabel(e coordinationEvent) string {
	if e.TaskID != "" {
		return e.TaskID
	}
	if e.ProjectID != "" {
		return e.ProjectID
	}
	return e.RecipientName
}

func coordinationTaskTitle(e coordinationEvent, p map[string]any) string {
	nodes, _ := p["tasks"].([]any)
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		if coordinationString(n, "task_id") == e.TaskID && coordinationString(n, "title") != "" {
			return coordinationString(n, "title")
		}
	}
	return e.TaskID
}

func coordinationMatrixAssignment(e coordinationEvent, p map[string]any) map[string]any {
	nodes, _ := p["tasks"].([]any)
	title := coordinationTaskTitle(e, p)
	caption := "请开始「" + title + "」。"
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		if coordinationString(n, "task_id") != e.TaskID {
			continue
		}
		if coordinationString(n, "revision_of") != "" && e.ActorRole == authpkg.RoleTeamLeader {
			caption = "请按审核意见修改「" + title + "」。"
		} else if lenAny(n["depends_on"]) > 0 {
			caption = "接下来请你负责「" + title + "」。"
		}
		break
	}
	if e.Protocol == "task/v1" && strings.TrimSpace(e.Handoff) != "" {
		caption = strings.TrimSpace(e.Handoff)
		// One prerequisite may unlock several different downstream assignments.
		// Preserve the destination even when they inherit the same handoff.
		if e.Kind == "task_assigned" && title != e.TaskID && strings.TrimSpace(title) != "" {
			caption = "「" + title + "」" + caption
		}
	}
	body := e.Recipient + " " + caption
	formatted := strings.ReplaceAll(html.EscapeString(body), html.EscapeString(e.Recipient), `<a href="https://matrix.to/#/`+url.PathEscape(e.Recipient)+`">`+html.EscapeString(strings.Split(e.Recipient, ":")[0])+`</a>`)
	// The Matrix message carries only the compact receipt pointer; the runtime
	// fetches the full payload (task specs, model-visible text) from the
	// controller receipt. This keeps every handoff well under the 65,535-byte
	// Matrix PDU limit.
	return map[string]any{"msgtype": "m.text", "body": body, "format": "org.matrix.custom.html", "formatted_body": formatted, "m.mentions": map[string]any{"user_ids": []string{e.Recipient}}, "org.agentteams.coordination": matrixCoordinationPayload(e)}
}
func coordinationHandoffTaskIDs(e coordinationEvent) string {
	ids := make([]string, 0, len(e.Tasks))
	for _, task := range e.Tasks {
		if task.TaskID != "" {
			ids = append(ids, task.TaskID)
		}
	}
	if len(ids) == 0 && e.MainTaskID != "" {
		ids = append(ids, e.MainTaskID)
	}
	return strings.Join(ids, ", ")
}

// coordinationHandoffTaskTitles lists the handoff task titles alongside the
// IDs from coordinationHandoffTaskIDs so a handoff notification names both
// the task id and the human-readable title.
func coordinationHandoffTaskTitles(e coordinationEvent) string {
	titles := make([]string, 0, len(e.Tasks))
	for _, task := range e.Tasks {
		if title := strings.TrimSpace(task.Title); title != "" {
			titles = append(titles, title)
		}
	}
	return strings.Join(titles, ", ")
}

func coordinationMatrixNotification(e coordinationEvent, p map[string]any) map[string]any {
	content := coordinationMatrixAssignment(e, p)
	if e.Kind == "handoff" && e.Protocol == "task/v1" && e.Actor == e.Recipient {
		content["msgtype"] = "m.notice"
		content["body"] = "任务房间已创建，请在这里规划并执行已受理的需求。"
		if len(e.Tasks) > 0 && e.Tasks[0].TaskID != "" {
			content["body"] = "任务房间已创建（taskId: " + e.Tasks[0].TaskID + "），请在这里规划并执行已受理的需求。"
		}
		content["m.mentions"] = map[string]any{"user_ids": []string{}}
		delete(content, "formatted_body")
		return content
	}
	caption := ""
	switch e.Kind {
	case "task_persist":
		caption = "持续模式 · 请检查异步进展并继续当前任务。"
	case "assistant_digest":
		caption = "请整理关注信息，并通过公共助手接口提交本期提醒。"
	case "handoff":
		caption = "请接收这项需求，创建主任务并安排执行。"
		if ids := coordinationHandoffTaskIDs(e); ids != "" {
			caption = "任务 " + ids + " 已交接；完整要求见任务元数据（task get），请接收并规划执行。"
			if titles := coordinationHandoffTaskTitles(e); titles != "" {
				caption = "任务 " + ids + "（" + titles + "）已交接；完整要求见任务元数据（task get），请接收并规划执行。"
			}
		}
	case "task_submitted":
		caption = "「" + coordinationTaskTitle(e, p) + "」已提交结果，请检查本次提交并验收。"
	case "project_ready", "main_task_ready":
		caption = "各项结果都已提交，请核对最终交付。"
		if e.Protocol == "task/v1" && strings.TrimSpace(e.Handoff) != "" {
			caption = strings.TrimSpace(e.Handoff)
		}
	}
	if caption != "" {
		body := e.Recipient + " " + caption
		content["body"] = body
		content["formatted_body"] = strings.ReplaceAll(html.EscapeString(body), html.EscapeString(e.Recipient), `<a href="https://matrix.to/#/`+url.PathEscape(e.Recipient)+`">`+html.EscapeString(strings.Split(e.Recipient, ":")[0])+`</a>`)
	}
	return content
}

func coordinationAssistantText(result map[string]any) string {
	var texts []string
	messages, _ := result["output"].([]any)
	for _, item := range messages {
		m, _ := item.(map[string]any)
		if coordinationString(m, "type") != "message" || coordinationString(m, "role") != "assistant" {
			continue
		}
		content, _ := m["content"].([]any)
		for _, item := range content {
			b, _ := item.(map[string]any)
			if coordinationString(b, "type") == "text" {
				texts = append(texts, coordinationString(b, "text"))
			}
		}
	}
	return strings.TrimSpace(strings.Join(texts, "\n"))
}
func (h *CoordinationHandler) project(ctx context.Context, e coordinationEvent, kind, name, room, txn, text string) (string, error) {
	content := map[string]any{"msgtype": "m.text", "body": text}
	if coordinationCompleted(e.Kind) {
		if user := coordinationString(e.RequesterRoute, "target_user"); strings.HasPrefix(user, "@") {
			content["m.mentions"] = map[string]any{"user_ids": []string{user}}
		}
	}
	return h.projectContent(ctx, kind, name, room, txn, content)
}
func (h *CoordinationHandler) projectContent(ctx context.Context, kind, name, room, txn string, content map[string]any) (string, error) {
	return h.sendMatrixContent(ctx, kind, name, room, txn, content, true)
}
func supportsInternalTaskWake(runtime string) bool {
	return runtime == "codex" || runtime == "qwenpaw" || runtime == "claudecode" || runtime == "deepseek-harness" || runtime == "hermes" || runtime == "openhuman" || runtime == "antigravity" || runtime == "codex-chatgpt" || runtime == "qwenpaw-chatgpt" || runtime == "deepseek-harness-chatgpt"
}

func (d coordinationDelivery) notificationEventType(e coordinationEvent) string {
	// A previous dispatch already notified the room. Only wake the restarted recipient.
	if (d.Replays > 0 || e.Kind == "task_persist") && e.Protocol == "task/v1" && supportsInternalTaskWake(e.RecipientRuntime) {
		return "org.agentteams.coordination"
	}
	return "m.room.message"
}

func (h *CoordinationHandler) sendMatrixContent(ctx context.Context, kind, name, room, txn string, content map[string]any, progressOnly bool) (string, error) {
	return h.sendMatrixEvent(ctx, kind, name, room, txn, "m.room.message", content, progressOnly)
}

func (h *CoordinationHandler) sendMatrixEvent(ctx context.Context, kind, name, room, txn, eventType string, content map[string]any, progressOnly bool) (string, error) {
	if h.deps.Provisioner == nil || h.deps.MatrixConfig.ServerURL == "" || !strings.HasPrefix(room, "!") {
		return "", fmt.Errorf("Matrix projection unavailable")
	}
	token, err := h.deps.Provisioner.AgentMatrixToken(ctx, kind, name)
	if err != nil {
		// Reading the local credential can fail transiently; keep the outbox
		// retrying instead of reporting a remote 401 as permanent.
		return "", &matrixSendError{TokenFetch: true, ErrorText: err.Error()}
	}
	packet := coordinationMap(content, "org.agentteams.coordination")
	meta := coordinationMap(packet, "channel_meta")
	control := coordinationMap(meta, "teamharness_coordination")
	if content["msgtype"] == "m.notice" && control["kind"] == "handoff" && meta["agent_matrix_user_id"] == meta["sender_id"] && strings.HasPrefix(coordinationString(packet, "session_id"), "coordination-handoff:") {
		// Runtimes with native support consume this wake without a chat bubble.
		if worker, err := h.worker(ctx, name); err == nil && supportsInternalTaskWake(worker.Spec.Runtime) {
			eventType = "org.agentteams.coordination"
		}
	}
	target := strings.TrimRight(h.deps.MatrixConfig.ServerURL, "/") + "/_matrix/client/v3/rooms/" + url.PathEscape(room) + "/send/" + eventType + "/" + url.PathEscape(txn)
	if _, exists := content["m.mentions"]; !exists {
		content["m.mentions"] = map[string]any{"user_ids": []string{}}
	}
	content["org.agentteams.progress_only"] = progressOnly
	data, _ := json.Marshal(content)
	req, err := http.NewRequestWithContext(ctx, "PUT", target, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	response, err := h.http.Do(req)
	if err != nil {
		return "", &matrixSendError{StatusCode: 0, ErrorText: err.Error(), PDUBytes: len(data)}
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		sendErr := &matrixSendError{StatusCode: response.StatusCode, Body: strings.TrimSpace(string(body)), PDUBytes: len(data)}
		var payload struct {
			ErrCode string `json:"errcode"`
			Error   string `json:"error"`
		}
		if json.Unmarshal(body, &payload) == nil {
			sendErr.ErrCode, sendErr.ErrorText = payload.ErrCode, payload.Error
		}
		if sendErr.ErrorText == "" {
			sendErr.ErrorText = sendErr.Body
		}
		return "", sendErr
	}
	var result map[string]any
	if err = json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&result); err != nil {
		return "", err
	}
	id := coordinationString(result, "event_id")
	if id == "" {
		return "", fmt.Errorf("Matrix projection returned no receipt")
	}
	return id, nil
}

func (h *CoordinationHandler) projectApprovals(ctx context.Context, e coordinationEvent, d *coordinationDelivery) {
	if e.RecipientRuntime != "qwenpaw" {
		return
	}
	data, err := h.native(ctx, "GET", e.TargetURL+"/api/teamharness/coordination/approvals", nil)
	if err != nil {
		return
	}
	records, _ := data["approvals"].([]any)
	if d.Approvals == nil {
		d.Approvals = map[string]string{}
	}
	for _, item := range records {
		record, _ := item.(map[string]any)
		if coordinationString(record, "session_id") != coordinationSession(e) {
			continue
		}
		id, status := coordinationString(record, "request_id"), coordinationString(record, "status")
		if id == "" || status == "" || d.Approvals[id] == status {
			continue
		}
		content := map[string]any{}
		for key, value := range record {
			if key != "session_id" {
				content[key] = value
			}
		}
		_, err = h.projectContent(ctx, e.RecipientKind, e.RecipientName, e.RoomID, "approval-"+id+"-"+status, map[string]any{"msgtype": "m.text", "body": "操作审批 · " + coordinationString(record, "tool_name") + " · " + status, "org.agentteams.approval": content})
		if err == nil {
			d.Approvals[id] = status
		}
	}
}

// A correction can be queued while the Leader is still composing its room
// reply. Wait for the actual business message, never a streaming preview.
// Unattended continuations and missing replies use a stable Matrix transaction.
func (h *CoordinationHandler) continuationAnnounced(ctx context.Context, e coordinationEvent, main, child map[string]any, created time.Time) bool {
	round := coordinationString(child, "continuation_id")
	if e.Kind != "task_assigned" || e.ActorRole != authpkg.RoleTeamLeader || e.MainTaskID == "" || round == "" {
		return true
	}
	run := coordinationString(coordinationMap(coordinationMap(main, "task_plan_amendments"), round), "run_id")
	if run == "" {
		run = coordinationString(child, "continuation_run")
	}
	if run != "" {
		for _, event := range h.recentTaskMessages(ctx, e.RoomID, e.ActorRole, e.ActorName, e.Actor) {
			c := event.Content
			if event.Sender == e.Actor && event.Type == "m.room.message" && strings.HasPrefix(event.ID, "$") && c.Msg == "m.text" && !c.Progress && c.Run == run {
				return true
			}
		}
		if time.Since(created) < 30*time.Second {
			return false
		}
	}
	text := "已安排续派「" + coordinationTaskTitle(e, main) + "」，由 " + e.RecipientName + " 继续处理。"
	_, err := h.sendMatrixContent(ctx, e.ActorRole, e.ActorName, e.RoomID, "continuation-"+e.ID, taskBusinessText(text, ""), true)
	return err == nil
}

// matrixTaskAssignmentAckTimeout bounds how long a Matrix task assignment
// notification may stay "running" without the runtime claiming the task.
// Without it a send API success would be treated as delivery forever.
const matrixTaskAssignmentAckTimeout = 2 * time.Minute

// matrixAssignmentAcknowledged reports the runtime-side claim of an assigned
// task. The execution claim is written by POST /api/v1/tasks/{id}/execution
// before the runtime starts its model turn, so it is a stronger signal than
// the task status (which stays assigned until the first result).
func matrixAssignmentAcknowledged(task map[string]any) bool {
	if execution := coordinationMap(task, "execution"); len(execution) > 0 && coordinationString(execution, "process_id") != "" {
		return true
	}
	switch coordinationString(task, "status") {
	case "in_progress", "submitted", "completed", "revision", "cancelled", "blocked":
		return true
	}
	return false
}

// requeueUnackedMatrix resets a matrix delivery whose notification was sent
// but never acknowledged by the runtime, so the outbox re-sends it with a
// bounded attempt budget. It returns false while the delivery is still fresh.
func (d *coordinationDelivery) requeueUnackedMatrix(now time.Time) bool {
	if d.Status != "running" || d.NativeID == "" || d.SentAt.IsZero() || now.Sub(d.SentAt) < matrixTaskAssignmentAckTimeout {
		return false
	}
	if d.Attempts >= maxMatrixExecutionRetries {
		d.Status = "failed"
		d.Error = "task assignment was never acknowledged after repeated sends; operator recovery required"
		d.NativeStart = nil
		d.NextAttempt = time.Time{}
		return true
	}
	d.Attempts++
	d.Status = "queued"
	d.NativeID = ""
	d.MatrixEventID = ""
	d.SentAt = time.Time{}
	d.Error = ""
	d.NextAttempt = now.Add(time.Duration(d.Attempts) * 15 * time.Second)
	return true
}
