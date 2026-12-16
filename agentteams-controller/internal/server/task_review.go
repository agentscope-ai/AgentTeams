package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type taskReviewRequest struct {
	ResumeInput      string         `json:"resumeInput,omitempty"`
	ReplacementNodes []taskPlanNode `json:"replacementNodes,omitempty"`
	ReplacementSpec  string         `json:"replacementSpec,omitempty"`
	SubmissionID     string         `json:"submissionId"`
	Note             string         `json:"note"`
}

type taskReview struct {
	ResumeRound       string         `json:"resumeRound,omitempty"`
	ResumeInput       string         `json:"resumeInput,omitempty"`
	ResumeVersion     string         `json:"resumeVersion,omitempty"`
	RetryInstructions string         `json:"retryInstructions,omitempty"`
	RetryExecution    bool           `json:"retryExecution,omitempty"`
	Remove            bool           `json:"remove,omitempty"`
	RunID             string         `json:"run_id,omitempty"`
	ReplacementNodes  []taskPlanNode `json:"replacementNodes,omitempty"`
	ReplacementSpec   string         `json:"replacementSpec,omitempty"`
	ID                string         `json:"id"`
	SubmissionID      string         `json:"submissionId"`
	Note              string         `json:"note"`
	Accepted          bool           `json:"accepted"`
	Status            string         `json:"status"`
	Actor             string         `json:"actor"`
}

func taskReviewCanAcceptResult(status string) bool {
	return status == "SUCCESS" || status == "SUCCESS_WITH_NOTES"
}

// ReviewTask commits the Leader's business decision against an exact immutable
// candidate. Parent projection is retriable from this durable child decision.
func (h *ProjectHandler) ReviewTask(accepted bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !isSafeTaskID(id) {
			writeError(w, 400, "invalid task id")
			return
		}
		var input taskReviewRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
		decoder.DisallowUnknownFields()
		var extra any
		if decoder.Decode(&input) != nil || decoder.Decode(&extra) != io.EOF {
			writeError(w, 400, "invalid review")
			return
		}
		input.Note = strings.TrimSpace(input.Note)
		input.ReplacementSpec = strings.TrimSpace(input.ReplacementSpec)
		if input.ResumeInput != "" && (accepted || input.ReplacementSpec != "" || !validTaskFileName(input.ResumeInput) || artifactSensitiveName.MatchString(input.ResumeInput)) {
			writeError(w, 400, "input continuation requires a non-sensitive main input and a blocked rejection")
			return
		}
		if accepted && (input.ReplacementSpec != "" || len(input.ReplacementNodes) > 0) {
			writeError(w, 400, "acceptance cannot request replacement work")
			return
		}
		if len(input.ReplacementNodes) > 0 {
			plan := taskPlanRequest{Nodes: input.ReplacementNodes}
			if input.ReplacementSpec == "" {
				writeError(w, 400, "replacement nodes require explicit correction requirements")
				return
			}
			if err := normalizeTaskPlan(&plan); err != nil {
				writeError(w, 400, err.Error())
				return
			}
			input.ReplacementNodes = plan.Nodes
		} else {
			input.ReplacementNodes = nil
		}
		if input.SubmissionID == "" || input.Note == "" {
			writeError(w, 400, "exact submission identity and business review note required")
			return
		}
		key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
		if !ok {
			return
		}
		for attempt := 0; attempt < 3; attempt++ {
			body, bodyVersion, err := h.taskState.ReadTask(r.Context(), key)
			var task map[string]any
			var raw map[string]json.RawMessage
			if err != nil || json.Unmarshal(body, &task) != nil || json.Unmarshal(body, &raw) != nil {
				writeError(w, 503, "candidate snapshot unavailable")
				return
			}
			mainID := coordinationString(task, "main_task_id")
			if coordinationString(task, "task_id") != id || coordinationString(task, "task_kind") == "main" || !isSafeTaskID(mainID) {
				writeError(w, 409, "review requires an execution task in a coordinating main task")
				return
			}
			mainKey := path.Join(path.Dir(path.Dir(key)), mainID, "meta.json")
			mainBody, _, err := h.taskState.ReadTask(r.Context(), mainKey)
			var main map[string]any
			if err != nil || json.Unmarshal(mainBody, &main) != nil || coordinationString(main, "task_id") != mainID || coordinationString(main, "task_kind") != "main" {
				writeError(w, 503, "main task snapshot unavailable")
				return
			}
			if !h.ownsMainTask(w, r, main) {
				return
			}
			if !taskReviewMembership(main, task) && !taskReviewArchived(main, task) {
				writeError(w, 409, "candidate does not match the main task plan")
				return
			}
			caller := authpkg.CallerFromContext(r.Context())
			if len(input.ReplacementNodes) > 0 {
				if h.coordination == nil {
					writeError(w, 503, "task coordination unavailable")
					return
				}
				leader, err := h.coordination.worker(r.Context(), caller.Username)
				if err != nil {
					writeError(w, 403, "registered Leader required")
					return
				}
				if !h.validatePlanAssignees(w, r, input.ReplacementNodes, leader.Name) {
					return
				}
			}
			if input.ResumeInput != "" && (task["result_status"] != "BLOCKED" || main["task_plan"] == nil || mainInputPrefix(mainBody, candidateTeam(mainKey), mainID) == "") {
				writeError(w, 409, "input continuation requires a blocked execution with a managed attachment source")
				return
			}
			actor := "leader:" + caller.Username
			previousStatus := coordinationString(task, "status")
			var saved taskReview
			if len(raw["task_review"]) > 0 {
				if json.Unmarshal(raw["task_review"], &saved) != nil || saved.ID == "" {
					writeError(w, 503, "review receipt unavailable")
					return
				}
				savedNodes, _ := json.Marshal(saved.ReplacementNodes)
				inputNodes, _ := json.Marshal(input.ReplacementNodes)
				sameSpec := saved.ReplacementSpec == input.ReplacementSpec || (saved.ResumeVersion != "" && input.ReplacementSpec == "")
				if saved.ResumeInput == input.ResumeInput && saved.SubmissionID == input.SubmissionID && saved.Note == input.Note && saved.Accepted == accepted && saved.Actor == actor && sameSpec && sameJSONValue(savedNodes, inputNodes) {
					h.writeTaskReview(w, r, key, id, team, task, saved)
					return
				}
				// A blocked review may be followed once by explicit continuation
				// instructions when its external prerequisite has been resolved.
				if accepted || previousStatus != "blocked" || saved.Accepted || saved.Status != "blocked" || saved.ReplacementSpec != "" || input.ReplacementSpec == "" || saved.SubmissionID != input.SubmissionID {
					writeError(w, 409, "candidate already has a different review decision")
					return
				}
				task["blocked_review"] = task["task_review"]
			}
			if (previousStatus != "submitted" && saved.ID == "") || coordinationString(task, "submission_id") != input.SubmissionID || coordinationString(main, "status") != "in_progress" {
				writeError(w, 409, "review requires the current submitted candidate and active main task")
				return
			}
			if input.ReplacementSpec != "" {
				if !h.taskExecutionAdmission(w, r, mainKey, main) || !h.taskExecutionAdmission(w, r, key, task) {
					return
				}
				if err := validateTaskReplacement(main, task); err != nil {
					writeError(w, 409, err.Error())
					return
				}
			}
			// Rejection remains possible while a decision/approval is outstanding.
			if accepted {
				if !h.taskExecutionAdmission(w, r, mainKey, main) || !h.taskExecutionAdmission(w, r, key, task) {
					return
				}
				if !taskReviewCanAcceptResult(coordinationString(task, "result_status")) {
					writeError(w, 409, "non-success candidate cannot be accepted as completed")
					return
				}
				routing := NewCoordinationHandler(ServerDeps{Client: h.client, APIReader: h.configReader, Namespace: h.namespace})
				assignedRef := coordinationString(task, "assigned_to")
				assignee, err := routing.worker(r.Context(), assignedRef)
				var assigneeAliases []string
				if err == nil {
					assigneeAliases = []string{assignee.Name, assignee.Spec.EffectiveWorkerName(assignee.Name), assignee.Status.MatrixUserID}
				} else {
					// An external worker-capable assignee is not a Worker CR.
					// The assigning Team Leader remains the independent
					// reviewer; identity lookup does not require current
					// binding so submitted in-flight work can still be
					// accepted after an unbind/revoke.
					reader := client.Reader(h.configReader)
					if reader == nil {
						reader = h.client
					}
					agent, aerr := externalAgentByRef(r.Context(), reader, h.namespace, assignedRef)
					if aerr != nil || agent == nil {
						writeError(w, 403, "a registered independent Leader must review this candidate")
						return
					}
					assigneeAliases = []string{agent.Name, agent.Status.MatrixUserID}
				}
				leader, leaderErr := routing.worker(r.Context(), caller.Username)
				if leaderErr != nil || (err == nil && assignee.Name == leader.Name) {
					writeError(w, 403, "a registered independent Leader must review this candidate")
					return
				}
				// Never self-approval: the external assignee identity and all
				// its aliases are excluded from naming the human approver.
				if !taskReviewApproval(raw, assigneeAliases) {
					writeError(w, 409, "r1 acceptance requires an independently resolved human approval")
					return
				}
				if err := h.verifyTaskReviewCandidate(r, key, id, raw); err != nil {
					writeError(w, 409, err.Error())
					return
				}
			}
			status := "revision"
			if accepted {
				status = "completed"
			} else if result := coordinationString(task, "result_status"); result == "BLOCKED" || result == "INTERRUPTED" {
				status = "blocked"
			}
			identity, _ := json.Marshal([]any{team, id, input, accepted, actor})
			sum := sha256.Sum256(identity)
			review := taskReview{ResumeInput: input.ResumeInput, RunID: r.Header.Get("X-AgentTeams-Run-ID"), ReplacementSpec: input.ReplacementSpec, ReplacementNodes: input.ReplacementNodes, ID: hex.EncodeToString(sum[:]), SubmissionID: input.SubmissionID, Note: input.Note, Accepted: accepted, Status: status, Actor: actor}
			if review.ResumeInput != "" {
				review.ResumeRound = coordinationString(main, "task_correction_id")
			}
			if review.ReplacementSpec != "" {
				var preview map[string]any
				_ = json.Unmarshal(mainBody, &preview)
				if err := applyTaskReplacement(preview, task, review); err != nil {
					writeError(w, 409, err.Error())
					return
				}
				encoded, _ := json.Marshal(preview)
				if len(encoded) > taskMetaCommitMaxBytes {
					writeError(w, 413, "replacement exceeds main task record limit")
					return
				}
			}
			task["task_review"], task["status"] = review, status
			verdict := "fail"
			if accepted {
				verdict = "pass"
			}
			task["review"] = map[string]any{"verdict": verdict, "reviewer": review.Actor, "note": review.Note, "submission_id": review.SubmissionID, "review_id": review.ID}
			task["reviewed_at"] = time.Now().UTC().Format(time.RFC3339)
			appendTaskOperationHistory(task, previousStatus, status, "review_task", review.Actor)
			next, _ := json.Marshal(task)
			if len(next) > taskMetaCommitMaxBytes {
				writeError(w, 413, "review exceeds task record limit")
				return
			}
			if _, err := h.taskState.CommitTaskMeta(r.Context(), key, next, bodyVersion); err != nil {
				if errors.Is(err, ErrTaskVersionConflict) {
					continue
				}
				writeError(w, 503, "review commit uncertain; retry unchanged decision")
				return
			}
			h.writeTaskReview(w, r, key, id, team, task, review)
			return
		}
		writeError(w, 409, "candidate changed during review; retry unchanged decision")
	}
}

func taskReviewMembership(main, child map[string]any) bool {
	if coordinationString(child, "project_id") != coordinationString(main, "project_id") {
		return false
	}
	nodes, _ := main["tasks"].([]any)
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		if node["task_id"] == child["task_id"] && node["assigned_to"] == child["assigned_to"] {
			return true
		}
	}
	return false
}

func taskReviewApproval(raw map[string]json.RawMessage, assigneeAliases []string) bool {
	var class string
	_ = json.Unmarshal(raw["decision_class"], &class)
	if class == "" {
		_ = json.Unmarshal(raw["decisionClass"], &class)
	}
	if class != "r1" {
		return true
	}
	var submission string
	_ = json.Unmarshal(raw["submission_id"], &submission)
	records, _ := attentionRecords(raw)
	// Once a candidate has a dedicated approval request, a legacy approval
	// from another round cannot satisfy it.
	hasRequest := false
	for _, record := range records {
		kind, _ := recordStringField(record, "kind")
		bound, _ := recordStringField(record, "submissionId")
		if kind == "approval" && bound != "" && bound == submission {
			hasRequest = true
			decision, _ := recordStringField(record, "decision")
			if decision != "" && decision != "approved" {
				return false
			}
			// An earlier draft marked both IM outcomes resolved.
			if via, _ := recordStringField(record, "resolvedVia"); decision == "" && via == "im_reply" {
				var old map[string]any
				if json.Unmarshal(raw["task_notifications"], &old) != nil {
					return false
				}
				card := coordinationMap(coordinationMap(old, "submitted"), "review_card")
				if card["submission_id"] != submission || card["decision"] != "approved" {
					return false
				}
			}
		}
	}
	assignees := assigneeAccounts(raw)
	for _, name := range assigneeAliases {
		if name != "" {
			assignees[canonicalAccount(name)] = struct{}{}
		}
	}
	for _, record := range records {
		kind, _ := recordStringField(record, "kind")
		role, _ := recordStringField(record, "resolvedRole")
		via, _ := recordStringField(record, "resolvedVia")
		actor, _ := recordStringField(record, "resolvedActor")
		_, account := parseActor(actor)
		_, self := assignees[canonicalAccount(account)]
		_, humanChannel := humanResolveChannels[via]
		bound, _ := recordStringField(record, "submissionId")
		if (hasRequest || bound != "") && bound != submission {
			continue
		}
		// task_api is written only by the authenticated approval endpoint.
		// Generic metadata commits cannot supply this provenance.
		if via == "task_api" && bound != "" && bound == submission {
			humanChannel = true
		}
		if kind == "approval" && jsonBoolTrue(record["resolved"]) && role == "human" && humanChannel && account != "" && !self {
			return true
		}
	}
	return false
}

func (h *ProjectHandler) verifyTaskReviewCandidate(r *http.Request, key, id string, raw map[string]json.RawMessage) error {
	var submission taskSubmission
	var identity string
	_ = json.Unmarshal(raw["submission_id"], &identity)
	if json.Unmarshal(raw["task_submission"], &submission) != nil || submission.ID == "" || submission.ID != identity {
		return fmt.Errorf("registered immutable candidate required")
	}
	canonical, _ := json.Marshal(submission.Request)
	sum := sha256.Sum256(canonical)
	if hex.EncodeToString(sum[:]) != submission.Digest {
		return fmt.Errorf("candidate digest mismatch")
	}
	files, err := h.acceptedTaskFileResources(r, key, id, raw)
	if err != nil {
		return err
	}
	var index taskFileIndex
	_ = json.Unmarshal(raw["task_files"], &index)
	for _, file := range files {
		if err := h.verifyTaskFileContent(r.Context(), key, index.Artifacts[file.ArtifactID]); err != nil {
			return fmt.Errorf("candidate artifact unavailable or changed")
		}
	}
	report := submission.Request.Report
	if report == "" {
		report = submission.Request.Summary
	}
	reportSum := sha256.Sum256([]byte(report))
	reportDigest := hex.EncodeToString(reportSum[:])
	var resultPath, summary, resultStatus string
	_ = json.Unmarshal(raw["result_path"], &resultPath)
	_ = json.Unmarshal(raw["summary"], &summary)
	_ = json.Unmarshal(raw["result_status"], &resultStatus)
	if resultPath != "shared/tasks/"+id+"/artifacts/"+reportDigest || summary != submission.Request.Summary || resultStatus != submission.Request.Status {
		return fmt.Errorf("candidate projections do not match the immutable submission")
	}
	stored, err := h.taskState.ReadBlob(r.Context(), path.Dir(key)+"/artifacts/"+reportDigest)
	if err != nil || sha256.Sum256(stored) != reportSum {
		return fmt.Errorf("candidate report unavailable or changed")
	}
	return nil
}

type taskOutcome struct {
	Status       string
	SubmissionID string
	ReviewID     string
	Review       *taskReview
}

func (h *ProjectHandler) projectTaskReview(ctx context.Context, key string, child map[string]any, review taskReview) (map[string]any, error) {
	main, err := h.projectTaskOutcome(ctx, key, child, taskOutcome{Status: review.Status, SubmissionID: review.SubmissionID, ReviewID: review.ID, Review: &review})
	if err == nil {
		h.publishTaskReview(ctx, path.Join(path.Dir(path.Dir(key)), coordinationString(child, "main_task_id"), "meta.json"), main, child, review)
	}
	return main, err
}

func (h *ProjectHandler) projectTaskOutcome(ctx context.Context, key string, child map[string]any, outcome taskOutcome) (map[string]any, error) {
	review := outcome.Review
	mainID := coordinationString(child, "main_task_id")
	if !isSafeTaskID(mainID) || coordinationString(child, "status") != outcome.Status || coordinationString(child, "submission_id") != outcome.SubmissionID {
		return nil, fmt.Errorf("review snapshot no longer matches candidate")
	}
	mainKey := path.Join(path.Dir(path.Dir(key)), mainID, "meta.json")
	for attempt := 0; attempt < 3; attempt++ {
		body, bodyVersion, err := h.taskState.ReadTask(ctx, mainKey)
		var main map[string]any
		if err != nil || json.Unmarshal(body, &main) != nil {
			return nil, fmt.Errorf("main task snapshot unavailable")
		}
		if main["task_id"] == mainID && main["task_kind"] == "main" && review != nil && taskReviewArchived(main, child) {
			return main, nil
		}
		if main["task_id"] != mainID || main["task_kind"] != "main" || !taskReviewMembership(main, child) {
			return nil, fmt.Errorf("main task plan changed")
		}
		if outcome.Status == "completed" || (review != nil && (review.Remove || review.ReplacementSpec != "")) {
			if status, message := h.taskExecutionAdmissionFailure(ctx, mainKey, main); status != 0 {
				return nil, fmt.Errorf("%s", message)
			}
		}
		nodes, _ := main["tasks"].([]any)
		for _, item := range nodes {
			node, _ := item.(map[string]any)
			if node["task_id"] != child["task_id"] {
				continue
			}
			if coordinationString(node, "review_id") == outcome.ReviewID && node["status"] == outcome.Status && node["submission_id"] == outcome.SubmissionID {
				return main, nil
			}
			blockedReview := coordinationMap(child, "blocked_review")
			resuming := review != nil && (review.Remove || review.ReplacementSpec != "") && node["status"] == "blocked" &&
				blockedReview != nil && node["review_id"] == blockedReview["id"] && node["submission_id"] == review.SubmissionID
			if (main["status"] != "in_progress" && !((main["status"] == "planned" || main["status"] == "assigned") && child["task_revision"] != nil)) || (taskStatusIsTerminal(coordinationString(node, "status")) && !resuming) {
				return nil, fmt.Errorf("main task or node cannot accept this decision")
			}
			plan := coordinationMap(main, "task_plan")
			// An operator retry has no submission or Leader verdict. Its reason
			// belongs to the audit record, not a review message in the room.
			if review != nil && review.ResumeVersion == "" && !review.RetryExecution && !review.Remove && coordinationString(coordinationMap(plan, "request"), "overview") != "" {
				// Commit the display reference with the decision. A replacement
				// can archive the node, but its immutable review stays on the child.
				pending := coordinationMap(plan, "pending_reviews")
				if pending == nil {
					pending = map[string]any{}
					plan["pending_reviews"] = pending
				}
				pending[coordinationString(child, "task_id")] = review.ID
			}
			node["status"], node["review_id"], node["submission_id"] = outcome.Status, outcome.ReviewID, outcome.SubmissionID
		}
		if review != nil && (review.Remove || review.ReplacementSpec != "") {
			if err := applyTaskReplacement(main, child, *review); err != nil {
				return nil, err
			}
		}
		if coordinationReady(main) {
			recordReadyNotice(main, child, review)
		} else if outcome.Status == "completed" {
			recordBlockerCheck(main, child)
		}
		next, _ := json.Marshal(main)
		if len(next) > taskMetaCommitMaxBytes {
			return nil, fmt.Errorf("main task record limit exceeded")
		}
		if _, err := h.taskState.CommitTaskMeta(ctx, mainKey, next, bodyVersion); err != nil {
			if errors.Is(err, ErrTaskVersionConflict) {
				continue
			}
			return nil, err
		}
		return main, nil
	}
	return nil, ErrTaskVersionConflict
}

// A rejected candidate is one actionable finding. Keep successful reviews
// as text when there are no issues to select in the review card.
func taskReviewContent(main, node map[string]any, review taskReview) map[string]any {
	content := taskBusinessText(review.Note, review.RunID)
	if review.Accepted {
		return content
	}
	verdict := "revision_needed"
	if review.Status == "blocked" {
		verdict = "blocked"
	}
	attempts := coordinationMap(main, "task_attempts")
	round := 1
	for previous := coordinationString(node, "revision_of"); previous != "" && round <= len(attempts); {
		ancestor := coordinationMap(attempts, previous)
		if ancestor == nil {
			break
		}
		round++
		previous = coordinationString(ancestor, "revision_of")
	}
	issue := map[string]any{
		"id": review.ID, "severity": "blocker", "anchor": review.Note,
		"owner_node": node["task_id"],
	}
	report := map[string]any{
		"type": "review.report", "round": round, "verdict": verdict,
		"issues": []any{issue},
	}
	if project := coordinationString(main, "project_id"); project != "" {
		report["project_id"] = project
	}
	run := coordinationMap(content, "org.agentteams.run")
	if run == nil {
		run = map[string]any{"version": "1"}
		content["org.agentteams.run"] = run
	}
	run["blocks"] = []any{report}
	return content
}

func (h *ProjectHandler) writeTaskReview(w http.ResponseWriter, r *http.Request, key, id, team string, child map[string]any, review taskReview) {
	main, err := h.projectTaskReview(r.Context(), key, child, review)
	projection := "applied"
	if err != nil {
		projection = "pending"
	}
	// Direct leader close prompt: the queued main_task_ready outbox event can
	// stay undelivered, leaving the main task in_progress after the last node
	// is accepted. Post the close instruction into the task room explicitly.
	if err == nil && review.Accepted && coordinationReady(main) && h.coordination != nil {
		if _, leader := parseActor(review.Actor); leader != "" {
			if room := coordinationString(main, "room_id"); room != "" {
				_, mainID := coordinationString(child, "main_task_id"), coordinationString(main, "task_id")
				domain := ""
				if idx := strings.LastIndex(room, ":"); idx >= 0 {
					domain = room[idx+1:]
				}
				mention := "@" + leader
				if domain != "" {
					mention += ":" + domain
				}
				body := mention + " MAIN_TASK_READY_TO_CLOSE: " + mainID + "\nAll execution subtasks are accepted. Run `agt task complete " + mainID + " --report \"SW-01 complete: accepted results verified; tests pass.\" --no-artifacts` now. Do not write memory, ask the user, or re-verify first."
				content := map[string]any{"msgtype": "m.text", "body": body, "m.mentions": map[string]any{"user_ids": []string{mention}}}
				_, _ = h.coordination.sendMatrixContent(r.Context(), authpkg.RoleTeamLeader, leader, room, "main-ready:"+review.ID, content, true)
			}
		}
	}
	var dispatch taskDispatch
	mainKey := path.Join(path.Dir(path.Dir(key)), coordinationString(child, "main_task_id"), "meta.json")

	if err == nil && (review.Accepted || review.ReplacementSpec != "") && main["task_plan"] != nil {
		dispatch = h.syncTaskDispatch(r.Context(), mainKey)
	}
	var notification *taskNotificationStatus
	if err == nil && coordinationReady(main) {
		notice := h.flushTaskNotification(r.Context(), mainKey, "ready")
		notification = &notice
	}
	replacementID := ""
	if review.ReplacementSpec != "" {
		replacementID = taskReplacementID(child, review)
	}
	message := "Decision saved for this submission. Do not repeat the review."
	if projection == "pending" {
		message += " Main task synchronization is pending and will retry automatically."
	}
	if dispatch.status == "pending" {
		message += " Check assignments for pending nodes. The task system will retry them."
	}
	if coordinationMap(coordinationMap(main, "task_plan"), "pending_reviews")[id] == review.ID {
		message += " The room update will retry independently."
	}
	httputil.WriteJSON(w, 200, struct {
		Task              taskResource            `json:"task"`
		Review            taskReview              `json:"review"`
		MainProjection    string                  `json:"mainProjection"`
		Notification      *taskNotificationStatus `json:"notification,omitempty"`
		NextAction        string                  `json:"nextAction"`
		ReplacementTaskID string                  `json:"replacementTaskId,omitempty"`
		DispatchStatus    string                  `json:"dispatchStatus,omitempty"`
		Assignments       []taskPlanAssignment    `json:"assignments,omitempty"`
	}{publicTaskResource(id, team, child), review, projection, notification, message, replacementID, dispatch.status, dispatch.assignments})
}

func validateTaskReviewCommit(w http.ResponseWriter, current, next []byte) bool {
	revisionBefore, revisionHad := rawJSONField(current, "task_revision")
	revisionAfter, revisionHas := rawJSONField(next, "task_revision")
	if revisionHad != revisionHas || (revisionHad && !sameJSONValue(revisionBefore, revisionAfter)) {
		writeError(w, 403, "execution revisions are server-owned; use task amend")
		return false
	}
	if revisionHad {
		a, had := rawJSONField(current, "status")
		b, has := rawJSONField(next, "status")
		if had != has || !sameJSONValue(a, b) {
			writeError(w, 403, "retired execution status is server-owned")
			return false
		}
	}
	before, had := rawJSONField(current, "task_review")
	after, has := rawJSONField(next, "task_review")
	if had != has || (had && !sameJSONValue(before, after)) {
		writeError(w, 403, "task reviews are server-owned; use task accept or reject")
		return false
	}
	if had {
		for _, field := range []string{"status", "review", "reviewed_at"} {
			a, okA := rawJSONField(current, field)
			b, okB := rawJSONField(next, field)
			if okA != okB || !sameJSONValue(a, b) {
				writeError(w, 403, "reviewed candidate projections are server-owned")
				return false
			}
		}
	}
	return true
}

func recordReadyNotice(main, child map[string]any, review *taskReview) {
	mainID := coordinationString(main, "task_id")
	var notices map[string]taskNotificationIntent
	encoded, _ := json.Marshal(main["task_notifications"])
	_ = json.Unmarshal(encoded, &notices)
	if notices == nil {
		notices = map[string]taskNotificationIntent{}
	}
	name := coordinationString(coordinationMap(main, "task_plan"), "actor_name")
	if name == "" && review != nil {
		_, name = parseActor(review.Actor)
	}
	role := authpkg.RoleTeamLeader
	handoffNote := ""
	if handoff := taskHandoffOf(child); handoff != nil {
		role, name = handoff.ActorRole, handoff.ActorName
		handoffNote = handoff.Note
	}
	notices["ready"] = taskNotificationIntent{ReadyAt: time.Now().UTC().Format(time.RFC3339Nano), Event: coordinationEvent{Kind: "main_task_ready", MainTaskID: mainID, ProjectID: coordinationString(main, "project_id"), DeliveryID: coordinationString(main, "task_rework_id"), Handoff: handoffNote}, ActorRole: role, ActorName: name, Team: coordinationString(main, "team_id"), Status: "pending"}
	main["task_notifications"] = notices
}
