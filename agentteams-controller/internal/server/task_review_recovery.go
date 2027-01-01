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
	if submissionDecision(task) == "rejected" {
		return "rejected"
	}
	encoded, _ := json.Marshal(task)
	var raw map[string]json.RawMessage
	if json.Unmarshal(encoded, &raw) == nil && taskReviewApproval(raw, nil) {
		return "approved"
	}
	return "pending"
}

// The submission-bound attention record belongs to the node. Its decision
// survives task completion, notification retries and chat history deletion.
func submissionDecision(task map[string]any) string {
	records, _ := task["attention"].([]any)
	for _, item := range records {
		rec, _ := item.(map[string]any)
		if rec["kind"] == "approval" && rec["submissionId"] == task["submission_id"] && rec["resolved"] == true {
			if decision := coordinationString(rec, "decision"); decision != "" {
				return decision
			}
			// Read-only compatibility for decisions persisted by the earlier draft.
			if rec["resolvedVia"] == "im_reply" {
				card := coordinationMap(coordinationMap(coordinationMap(task, "task_notifications"), "submitted"), "review_card")
				if card["submission_id"] == task["submission_id"] {
					return coordinationString(card, "decision")
				}
			}
		}
	}
	return ""
}

const reviewApprovalQuestion = "请确认是否允许队长验收这次提交并继续后续步骤。"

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
		"question": reviewApprovalQuestion}
	task["attention"] = append(records, record)
	return record, nil
}

// Review intervention never changes a candidate or decides its business review.
// The task CAS rotates the notification identity, leaving exhausted deliveries
// intact. Retried requests cannot enqueue a second wake for the same round.
func (h *TaskHandler) ReviewIntervention(mode string) http.HandlerFunc {
	human := mode == "approve" || mode == "review-decision"
	return func(w http.ResponseWriter, r *http.Request) {
		caller := authpkg.CallerFromContext(r.Context())
		if caller == nil || (human && caller.Role != authpkg.RoleHuman && caller.Role != authpkg.RoleAdmin) ||
			(!human && caller.Role != authpkg.RoleTeamLeader) {
			writeError(w, 403, "human approval or owning Leader recovery required")
			return
		}
		var input struct {
			SubmissionID string `json:"submissionId"`
			EventID      string `json:"eventId"`
			RequestID    string `json:"requestId"`
			Decision     string `json:"decision"`
		}
		id := r.PathValue("id")
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if !isSafeTaskID(id) || dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF || input.SubmissionID == "" ||
			(mode == "recover-review" && !isSafeTaskID(input.EventID)) || (mode == "approve" && input.EventID != "") ||
			(mode != "review-decision" && (input.RequestID != "" || input.Decision != "")) ||
			(mode == "review-decision" && (input.RequestID == "" || input.EventID == "" || (input.Decision != "approved" && input.Decision != "rejected"))) {
			writeError(w, 400, "invalid submission, decision or event binding")
			return
		}
		if mode == "approve" {
			input.Decision = "approved"
		}
		key, team, ok := h.resolveTaskRecord(w, r, id, mode == "review-decision")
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
			if !human && !h.ownsMainTask(w, r, main) {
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
			if human {
				action = "approve_submission"
				if input.Decision == "rejected" {
					action = "decline_submission"
				}
				if coordinatorTask(main) && mode != "review-decision" {
					writeError(w, 403, "shared review requires the bound card")
					return
				}
				if mode == "review-decision" {
					card := coordinationMap(notice, "review_card")
					requester := coordinationString(coordinationMap(main, "task_origin"), "requester")
					if card["request_id"] != input.RequestID || card["event_id"] != input.EventID ||
						card["submission_id"] != input.SubmissionID || card["room_id"] != main["room_id"] ||
						card["agent_id"] != main["assigned_to"] || card["requester"] != requester {
						writeError(w, 409, "approval card has changed")
						return
					}
					if coordinatorTask(main) {
						expected := "task-review-v1:" + canonicalNativeHash([]string{coordinationString(main, "room_id"), id, input.SubmissionID})[:32]
						if input.RequestID != expected || card["leader"] != coordinationMap(main, "task_origin")["leader_name"] || main["team_id"] != team {
							writeError(w, 409, "shared approval binding changed")
							return
						}
						// Re-read both roles on every CAS attempt, including idempotent retries.
						a, err := h.coordination.mainAudience(ctx, main)
						if err != nil || !a.allows(caller.MatrixUserID, caller.Username) {
							writeError(w, 403, "current coordinator requester or team admin required")
							return
						}
					} else {
						roster, err := h.coordination.memberTeam(ctx, coordinationString(card, "leader"), "team_leader", coordinationString(main, "team_id"))
						if err != nil || caller.Username == "" || caller.MatrixUserID != requester || h.reviewRequester(ctx, roster, requester) != caller.Username {
							writeError(w, 403, "only the current requester can decide this card")
							return
						}
					}
				}
			}
			round := canonicalNativeHash([]string{action, id, input.SubmissionID, input.EventID})
			if human {
				state := humanReviewState(task)
				if strings.TrimSpace(caller.Username) == "" || state == "" {
					writeError(w, 409, "human-gated successful submission required")
					return
				}
				if state == input.Decision {
					h.writeReviewIntervention(w, r, key)
					return
				}
				if state != "pending" {
					writeError(w, 409, "this submission already has a different decision")
					return
				}
				if !h.authorizeApprovalClose(w, ctx, caller, team, caller.Username, nil) {
					return
				}
				if err := h.recordReviewDecision(ctx, task, caller.Username, caller.MatrixUserID, input.Decision); err != nil {
					writeError(w, 403, "independent approval of an open request required")
					return
				}
				if humanReviewState(task) != input.Decision {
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
			queueReviewRound(task, action, authzActor(caller), input.EventID)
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

func (h *TaskHandler) writeReviewIntervention(w http.ResponseWriter, r *http.Request, key string) {
	notice := h.flushTaskNotification(r.Context(), key, "submitted")
	httputil.WriteJSON(w, http.StatusAccepted, map[string]any{"notification": notice, "status": "submitted"})
}
