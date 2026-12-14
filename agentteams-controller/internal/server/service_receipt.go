package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// The R1 cutover routes accept/submit/complete straight to the TaskForge
// service, whose response is the flat snake_case task view. The canonical
// TeamHarness task tool (task_canonical.confirmed / task_receipt) confirms an
// effect only from the legacy controller envelope ({task, review, mainProjection}
// for decisions, {task, notification} for submit/complete). Without this adapter
// every applied mutation was reported as effect=unknown and then fenced the
// native operation ledger. This boundary reconstructs the legacy envelope from
// the authoritative R1 view; absent protocol residuals are omitted so the
// client stays fail-closed rather than receiving invented state.

// serviceReceiptResponse buffers one gateway response so the successful
// transition body can be adapted; errors and non-JSON bodies pass through
// byte-for-byte.
type serviceReceiptResponse struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *serviceReceiptResponse) WriteHeader(status int) { w.status = status }

func (w *serviceReceiptResponse) Write(data []byte) (int, error) { return w.body.Write(data) }

func (w *serviceReceiptResponse) flush() {
	w.ResponseWriter.WriteHeader(w.status)
	_, _ = w.ResponseWriter.Write(w.body.Bytes())
}

// canonicalReceiptRoute wraps one transition gateway route with the legacy
// receipt adapter.
func canonicalReceiptRoute(next http.Handler, project *ProjectHandler, action string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The completion projection must persist the leader-submitted final report;
		// the R1 service row exposes no result_json, so the request body is the
		// authoritative copy available at this boundary.
		var requestBody []byte
		if action == "complete" && r.Body != nil {
			requestBody, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
			r = r.Clone(r.Context())
			r.Body = io.NopCloser(bytes.NewReader(requestBody))
		}
		capture := &serviceReceiptResponse{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(capture, r)
		envelope, ok := legacyReceiptEnvelope(r.Context(), project, action, capture.status, capture.body.Bytes(), requestBody, authpkg.CallerFromContext(r.Context()))
		if !ok {
			capture.flush()
			return
		}
		encoded, err := json.Marshal(envelope)
		if err != nil {
			capture.flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
		w.WriteHeader(capture.status)
		_, _ = w.Write(encoded)
	})
}

// serviceCompletionID is the canonical receipt identity of an R1 service-side
// completion. The service row has no protocol completionId residual, so the
// identity is derived from the authoritative Task identity (stable per Task;
// it is a receipt key, not business state).
func serviceCompletionID(taskID string) string { return "service-complete:" + taskID }

// legacyReceiptEnvelope builds the legacy canonical receipt from the
// authoritative service task view of one applied transition. It returns false
// when the view cannot honestly prove the effect (fail closed: the raw service
// response is passed through and the client keeps its verification fence).
func legacyReceiptEnvelope(ctx context.Context, project *ProjectHandler, action string, status int, raw, requestBody []byte, caller *authpkg.CallerIdentity) (map[string]any, bool) {
	if status < 200 || status >= 300 || len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	var view map[string]any
	if json.Unmarshal(raw, &view) != nil || view == nil {
		return nil, false
	}
	id, taskStatus := notificationString(view, "id"), notificationString(view, "status")
	if id == "" || taskStatus == "" {
		return nil, false
	}
	task := map[string]any{"id": id, "status": taskStatus}
	if kind := notificationString(view, "task_kind"); kind != "" {
		task["kind"] = kind
	}
	submissionID := notificationString(view, "submission_id")
	switch action {
	case "accept", "reject":
		// The decision identity is the projected acceptance receipt already used
		// by ProjectServiceAccept (review_id "service-accept:<submission>"); it
		// names the authoritative service decision without fabricating a review
		// residual. The main-plan projection is asynchronous (service webhook), so
		// pending is the only truthful projection value at response time.
		if submissionID == "" {
			return nil, false
		}
		task["submissionId"] = submissionID
		return map[string]any{
			"task": task,
			"review": map[string]any{
				"id":           "service-" + action + ":" + submissionID,
				"submissionId": submissionID,
				"accepted":     action == "accept",
				"status":       taskStatus,
			},
			"mainProjection": "pending",
			"nextAction":     "Task system saved your exact submission decision. Do not repeat the review or reopen this execution; main-task synchronization is retriable.",
		}, true
	case "submit":
		// The completed-handoff submit variant needs the protocol handoff
		// residual, which the R1 reconstruction does not carry: fail closed.
		if taskStatus != "submitted" || submissionID == "" {
			return nil, false
		}
		task["submissionId"] = submissionID
		return map[string]any{
			"task":         task,
			"notification": map[string]any{"status": "pending"},
			"nextAction":   "Task system has taken responsibility for automatically notifying your Team Leader; notification is still pending.",
		}, true
	case "complete":
		if taskStatus != "completed" || notificationString(view, "task_kind") != "main" {
			return nil, false
		}
		if project == nil {
			return nil, false
		}
		// The final report is the completion contract. It is not exposed by the
		// service task view, so read it from the transition body the service just
		// accepted; without it the report cannot be persisted and no honest
		// receipt exists (fail closed).
		report := ""
		if len(requestBody) > 0 {
			var payload struct {
				Report string `json:"report"`
			}
			if json.Unmarshal(requestBody, &payload) == nil {
				report = strings.TrimSpace(payload.Report)
			}
		}
		if report == "" {
			return nil, false
		}
		projected, ok := project.projectServiceCompletion(ctx, view, caller, report)
		if !ok {
			// No durable completion notification: the final report return is not
			// owned by the Task system on this stack. Fail closed rather than
			// promise a delivery that will not happen.
			return nil, false
		}
		// H-7 B: after the authoritative main completion, an explicit project
		// (one that owns a project room) whose tasks are all completed gets a
		// project_ready notification so the leader can complete the project.
		projectID := notificationString(view, "project_id")
		if projectID == "" {
			projectID = notificationString(view, "project_uid")
		}
		if projectID != "" && project.coordination != nil {
			team := notificationString(view, "team_id")
			if team == "" && caller != nil {
				team = caller.Team
			}
			leader := callerDisplayName(caller)
			if leader == "" {
				leader = notificationString(view, "assignee_id")
			}
			if leader == "" {
				leader = notificationString(view, "assigned_to")
			}
			if leader != "" {
				log.Printf("H7B service complete project=%s team=%s leader=%s", projectID, team, leader)
				if err := project.coordination.queueExplicitProjectClosure(ctx, team, projectID, leader); err != nil {
					log.Printf("H7B closure project=%s: %v", projectID, err)
				}
			}
		}
		notification := map[string]any{"status": "pending"}
		if projected.Status == "queued" {
			notification = map[string]any{"status": "queued", "recipient": projected.Recipient, "eventId": projected.EventID}
		}
		task["completionId"] = serviceCompletionID(id)
		return map[string]any{
			"task":         task,
			"notification": notification,
			"nextAction":   "Task system has taken responsibility for returning the saved final report to the original conversation. Do not send another completion message.",
		}, true
	}
	return nil, false
}

// projectServiceCompletion restores the controller-side completion projection
// the R1 direct-to-service complete path skips: it records the
// main_task_completed notification intent on the authoritative main Task and
// admits it to the coordination outbox, so the saved final report actually
// returns to the original conversation. Best effort: the mutation already
// succeeded, and the caller fails closed when no durable notification exists.
func (p *ProjectHandler) projectServiceCompletion(ctx context.Context, view map[string]any, caller *authpkg.CallerIdentity, report string) (taskNotificationStatus, bool) {
	if p == nil || p.taskState == nil || p.coordination == nil {
		return taskNotificationStatus{}, false
	}
	report = strings.TrimSpace(report)
	if report == "" {
		return taskNotificationStatus{}, false
	}
	id, team := notificationString(view, "id"), notificationString(view, "team_id")
	if id == "" || notificationString(view, "status") != "completed" || notificationString(view, "task_kind") != "main" {
		return taskNotificationStatus{}, false
	}
	key := path.Join("teams", team, "shared/tasks", id, "meta.json")
	if team == "" {
		key = path.Join("shared/tasks", id, "meta.json")
	}
	// The direct-to-service complete path skips the legacy completion write, so
	// the coordination resolver (coordination_handler.go resolve) found no saved
	// final report and the main_task_completed event failed with "no saved final
	// user report". Persist the accepted report at exactly the location resolve
	// reads: planPath("result.md").
	reportKey := path.Dir(key) + "/result.md"
	created, _, err := p.taskState.StoreCandidateBlob(ctx, reportKey, []byte(report))
	if err != nil {
		slog.Warn("service completion report persistence failed", "task", id, "err", err)
		return taskNotificationStatus{}, false
	}
	if !created {
		saved, readErr := p.taskState.ReadBlob(ctx, reportKey)
		if readErr != nil || string(saved) != report {
			slog.Warn("service completion report content collision", "task", id, "err", readErr)
			return taskNotificationStatus{}, false
		}
	}
	for attempt := 0; attempt < 3; attempt++ {
		body, version, err := p.taskState.ReadTask(ctx, key)
		if err != nil {
			return taskNotificationStatus{}, false
		}
		var task map[string]any
		if json.Unmarshal(body, &task) != nil {
			return taskNotificationStatus{}, false
		}
		intents := map[string]taskNotificationIntent{}
		if existing, ok := task["task_notifications"]; ok && existing != nil {
			encoded, _ := json.Marshal(existing)
			_ = json.Unmarshal(encoded, &intents)
		}
		if intents["completed"].Status == "" {
			role, name, teamID := authpkg.RoleTeamLeader, "", team
			if caller != nil {
				role, name = caller.Role, caller.Username
				if caller.Team != "" {
					teamID = caller.Team
				}
			}
			intents["completed"] = taskNotificationIntent{
				Event:     coordinationEvent{Kind: "main_task_completed", MainTaskID: id, ProjectID: coordinationString(task, "project_id")},
				ActorRole: role, ActorName: name, Team: teamID, Status: "pending",
			}
			task["task_notifications"] = intents
			next, err := json.Marshal(task)
			if err != nil {
				return taskNotificationStatus{}, false
			}
			if _, err := p.taskState.CommitTaskMeta(ctx, key, next, version); err != nil {
				if err == ErrTaskVersionConflict {
					continue
				}
				slog.Warn("service completion projection failed", "task", id, "err", err)
				return taskNotificationStatus{}, false
			}
		}
		return p.flushTaskNotification(ctx, key, "completed"), true
	}
	return taskNotificationStatus{}, false
}
