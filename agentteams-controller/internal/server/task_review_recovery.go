package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// Only successful candidates can be accepted. Failed work must still be
// reviewable immediately, even when its assignment required human approval.
func humanReviewState(task map[string]any) string {
	if task["status"] != "submitted" || !taskReviewCanAcceptResult(coordinationString(task, "result_status")) ||
		(task["decision_class"] != "r1" && task["decisionClass"] != "r1") {
		return ""
	}
	encoded, _ := json.Marshal(task)
	var raw map[string]json.RawMessage
	if json.Unmarshal(encoded, &raw) == nil && taskReviewApproval(raw, nil) {
		return "approved"
	}
	return "pending"
}

// A managed approval is bound to one immutable submission. Older records may
// also contain unrelated requests for input.
func ensureReviewRequest(task map[string]any) (map[string]any, error) {
	records, ok := task["attention"].([]any)
	if !ok && task["attention"] != nil {
		return nil, errors.New("invalid task attention")
	}
	attempt := 1
	for _, item := range records {
		record, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("invalid attention record")
		}
		if record["kind"] != "approval" {
			continue
		}
		if record["submissionId"] == task["submission_id"] {
			return record, nil
		}
		if n, ok := record["attempt"].(float64); ok && int(n) >= attempt {
			attempt = int(n) + 1
		}
	}
	record := map[string]any{"kind": "approval", "attempt": attempt, "submissionId": task["submission_id"],
		"requestedAt": time.Now().UTC().Format(time.RFC3339Nano), "resolved": false,
		"question": "请确认是否允许队长验收这次提交并继续后续步骤。"}
	task["attention"] = append(records, record)
	return record, nil
}

// Review intervention never changes a candidate or decides its business review.
// The task CAS rotates the notification identity, leaving exhausted deliveries
// intact. Retried requests cannot enqueue a second wake for the same round.
func (h *ProjectHandler) ReviewIntervention(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller := authpkg.CallerFromContext(r.Context())
		if caller == nil || (approve && caller.Role != authpkg.RoleHuman && caller.Role != authpkg.RoleAdmin) ||
			(!approve && caller.Role != authpkg.RoleTeamLeader) {
			writeError(w, 403, "human approval or owning Leader recovery required")
			return
		}
		var input struct {
			SubmissionID string `json:"submissionId"`
			EventID      string `json:"eventId"`
		}
		id := r.PathValue("id")
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if !isSafeTaskID(id) || dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF || input.SubmissionID == "" ||
			(!approve && !isSafeTaskID(input.EventID)) || (approve && input.EventID != "") {
			writeError(w, 400, "exact submission and, for recovery, failed review event required")
			return
		}
		key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
		if !ok {
			return
		}
		strict, ok := h.oss.(conditionalWriter)
		if !ok || h.coordination == nil {
			writeError(w, 503, "review storage unavailable")
			return
		}
		ctx := r.Context()
		for range 4 {
			body, err := h.oss.GetObject(ctx, key)
			var task map[string]any
			if err != nil || json.Unmarshal(body, &task) != nil {
				writeError(w, 503, "task unavailable")
				return
			}
			mainID := coordinationString(task, "main_task_id")
			if task["task_id"] != id || task["task_kind"] != "execution" || task["status"] != "submitted" || task["task_review"] != nil ||
				task["submission_id"] != input.SubmissionID || coordinationMap(task, "task_submission")["id"] != input.SubmissionID || !isSafeTaskID(mainID) {
				writeError(w, 409, "current unreviewed submission required")
				return
			}
			mainKey := path.Join(path.Dir(path.Dir(key)), mainID, "meta.json")
			main, err := h.coordination.read(ctx, mainKey)
			if err != nil {
				writeError(w, 503, "main task unavailable")
				return
			}
			if main["task_id"] != mainID || main["task_kind"] != "main" || main["status"] != "in_progress" || !taskReviewMembership(main, task) ||
				main["room_id"] != task["room_id"] || main["team_id"] != task["team_id"] {
				writeError(w, 409, "current active task membership required")
				return
			}
			if !approve && !h.ownsMainTask(w, r, main) {
				return
			}
			notices := coordinationMap(task, "task_notifications")
			notice := coordinationMap(notices, "submitted")
			event := coordinationMap(notice, "event")
			if event["kind"] != "task_submitted" || event["task_id"] != id || event["main_task_id"] != mainID || event["submission_id"] != input.SubmissionID {
				writeError(w, 409, "submission notification does not match candidate")
				return
			}
			action := "recover_review"
			if approve {
				action = "approve_submission"
			}
			round := canonicalNativeHash([]string{action, id, input.SubmissionID, input.EventID})
			if approve {
				if strings.TrimSpace(caller.Username) == "" || humanReviewState(task) == "" {
					writeError(w, 409, "human-gated successful submission required")
					return
				}
				if humanReviewState(task) == "approved" {
					h.writeReviewIntervention(w, r, key)
					return
				}
				assignee, err := h.coordination.worker(ctx, coordinationString(task, "assigned_to"))
				if err != nil {
					writeError(w, 503, "assignee unavailable")
					return
				}
				aliases := map[string]struct{}{}
				for _, alias := range []string{assignee.Name, assignee.Spec.EffectiveWorkerName(assignee.Name), assignee.Status.MatrixUserID} {
					aliases[canonicalAccount(alias)] = struct{}{}
				}
				if !h.authorizeApprovalClose(w, ctx, caller, team, caller.Username, aliases) {
					return
				}
				record, err := ensureReviewRequest(task)
				if err != nil || record["resolved"] == true {
					writeError(w, 409, "open approval required")
					return
				}
				record["resolved"], record["resolvedActor"], record["resolvedRole"] = true, "human:"+caller.Username, "human"
				record["resolvedVia"], record["resolvedAt"] = "task_api", time.Now().UTC().Format(time.RFC3339Nano)
				if humanReviewState(task) != "approved" {
					writeError(w, 409, "approval could not be verified")
					return
				}
			} else {
				if event["delivery_id"] == round {
					h.writeReviewIntervention(w, r, key)
					return
				}
				if notice["event_id"] != input.EventID {
					writeError(w, 409, "review notification has changed")
					return
				}
				data, err := h.oss.GetObject(ctx, coordinationDone+input.EventID+".json")
				var d coordinationDelivery
				if err != nil || json.Unmarshal(data, &d) != nil || d.Status != "failed" || d.Event.Kind != "task_submitted" ||
					d.Event.ID != input.EventID || d.Event.TaskID != id || d.Event.MainTaskID != mainID || d.Event.StorageTeam != team ||
					d.Event.SubmissionID != input.SubmissionID {
					writeError(w, 409, "only the matching failed review can be recovered")
					return
				}
				if humanReviewState(task) == "pending" {
					if _, err := ensureReviewRequest(task); err != nil {
						writeError(w, 409, "approval request unavailable")
						return
					}
				}
			}
			event["delivery_id"] = round
			notice["status"] = "pending"
			delete(notice, "event_id")
			delete(notice, "recipient")
			appendTaskOperationHistory(task, "submitted", "submitted", action, authzActor(caller))
			next, err := json.Marshal(task)
			if err != nil || len(next) > taskMetaCommitMaxBytes {
				writeError(w, 413, "review record exceeds limit")
				return
			}
			if err := strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)); err != nil {
				if errors.Is(err, oss.ErrPreconditionFailed) {
					continue
				}
				writeError(w, 503, "review update uncertain; retry the same request")
				return
			}
			h.writeReviewIntervention(w, r, key)
			return
		}
		writeError(w, 409, "review changed; reread the candidate")
	}
}

func (h *ProjectHandler) writeReviewIntervention(w http.ResponseWriter, r *http.Request, key string) {
	notice := h.flushTaskNotification(r.Context(), key, "submitted")
	httputil.WriteJSON(w, http.StatusAccepted, map[string]any{"notification": notice, "status": "submitted"})
}
