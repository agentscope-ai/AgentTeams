package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

// taskResource is the public task view. Storage records and notification routes
// stay behind the API; callers use task/submission identities rather than keys.
type taskResource struct {
	Workbenches            *[]string                         `json:"workbenches,omitempty"`
	Recovery               *executionRecoveryView            `json:"recovery,omitempty"`
	Persist                map[string]any                    `json:"persist,omitempty"`
	ExecutionGeneration    uint64                            `json:"executionGeneration,omitempty"`
	HumanApproval          string                            `json:"humanApproval,omitempty"`
	Cancellation           *mainTaskCancellation             `json:"cancellation,omitempty"`
	CancellationProjection string                            `json:"cancellationProjection,omitempty"`
	AcceptedResults        []taskResource                    `json:"acceptedResults,omitempty"`
	RevisionOf             string                            `json:"revisionOf,omitempty"`
	PlanID                 string                            `json:"planId,omitempty"`
	Nodes                  []taskPlanNodeResource            `json:"nodes,omitempty"`
	ID                     string                            `json:"id"`
	RoomID                 string                            `json:"roomId,omitempty"`
	Team                   string                            `json:"team"`
	Kind                   string                            `json:"kind,omitempty"`
	Title                  string                            `json:"title,omitempty"`
	Status                 string                            `json:"status"`
	AssignedTo             string                            `json:"assignedTo,omitempty"`
	AssignmentID           string                            `json:"assignmentId,omitempty"`
	ParentTaskID           string                            `json:"parentTaskId,omitempty"`
	MainTaskID             string                            `json:"mainTaskId,omitempty"`
	ProjectID              string                            `json:"projectId,omitempty"`
	Spec                   string                            `json:"spec,omitempty"`
	Summary                string                            `json:"summary,omitempty"`
	SubmissionID           string                            `json:"submissionId,omitempty"`
	Candidate              *taskCandidateResource            `json:"candidate,omitempty"`
	ForceFinishReason      string                            `json:"forceFinishReason,omitempty"`
	CompletionID           string                            `json:"completionId,omitempty"`
	Review                 *taskReview                       `json:"review,omitempty"`
	Handoff                *taskHandoff                      `json:"handoff,omitempty"`
	ResultStatus           string                            `json:"resultStatus,omitempty"`
	Artifacts              []taskFinalArtifact               `json:"artifacts,omitempty"`
	OriginEventID          string                            `json:"originEventId,omitempty"`
	Notifications          map[string]taskNotificationStatus `json:"notifications,omitempty"`
}

type taskCandidateResource struct {
	ID              string             `json:"id"`
	Summary         string             `json:"summary"`
	Status          string             `json:"status"`
	Report          string             `json:"report,omitempty"`
	ReportTruncated bool               `json:"reportTruncated,omitempty"`
	ReportFile      taskFileResource   `json:"reportFile"`
	Artifacts       []taskFileResource `json:"artifacts"`
}

func taskSubmissionReport(submission taskSubmission) (taskFileResource, string) {
	report := submission.Request.Report
	if report == "" {
		report = submission.Request.Summary
	}
	sum := sha256.Sum256([]byte(report))
	digest := hex.EncodeToString(sum[:])
	return taskFileResource{ArtifactID: "report-" + submission.ID, Name: "submission-report.md", Kind: "report", Version: digest, SHA256: digest, Size: int64(len(report))}, report
}

func publicTaskCandidate(record map[string]any) *taskCandidateResource {
	var submission taskSubmission
	data, _ := json.Marshal(record["task_submission"])
	if json.Unmarshal(data, &submission) != nil || submission.ID == "" || submission.ID != coordinationString(record, "submission_id") {
		return nil
	}
	var index taskFileIndex
	data, _ = json.Marshal(record["task_files"])
	_ = json.Unmarshal(data, &index)
	reportFile, report := taskSubmissionReport(submission)
	candidate := &taskCandidateResource{ID: submission.ID, Summary: submission.Request.Summary, Status: submission.Request.Status, Report: coordinationClip(report, 4096), ReportTruncated: utf8.RuneCountInString(report) > 4096, ReportFile: reportFile, Artifacts: []taskFileResource{}}
	for _, id := range submission.Request.Artifacts {
		file, exists := index.Artifacts[id]
		if !exists || file.ArtifactID != id || file.Kind != "output" || !validTaskFileName(file.Name) || !validArtifactDigest(file.SHA256) || file.Version != file.SHA256 {
			return nil
		}
		candidate.Artifacts = append(candidate.Artifacts, taskFileResource{ArtifactID: id, Name: file.Name, Kind: file.Kind, Version: file.Version, SHA256: file.SHA256, Size: file.Size})
	}
	return candidate
}

type taskPlanNodeResource struct {
	ReworkOf    string   `json:"reworkOf,omitempty"`
	RevisionOf  string   `json:"revisionOf,omitempty"`
	ID          string   `json:"id"`
	TaskID      string   `json:"taskId"`
	Title       string   `json:"title"`
	AssignedTo  string   `json:"assignedTo"`
	Status      string   `json:"status"`
	AcceptedIDs []string `json:"acceptedInputIds,omitempty"`
	DependsOn   []string `json:"dependsOn"`
}

// GetTaskResource returns the storage-independent view used by `agt task get`.
// The legacy /meta endpoint remains available to existing conditional writers.
func (h *ProjectHandler) GetTaskResource(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isSafeTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task id")
		return
	}
	key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	body, err := h.oss.GetObject(r.Context(), key)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "task state unavailable")
		return
	}
	var record map[string]any
	if json.Unmarshal(body, &record) != nil || coordinationString(record, "task_id") != id || !canonicalTaskStatus(coordinationString(record, "status")) {
		writeError(w, http.StatusServiceUnavailable, "invalid task state")
		return
	}
	resource := publicTaskResource(id, team, record)
	if resource.Kind == "execution" && (resource.Status == "in_progress" || resource.Status == "assigned") {
		var execution taskExecution
		raw, _ := json.Marshal(record["execution"])
		if json.Unmarshal(raw, &execution) == nil {
			resource.ExecutionGeneration = execution.Generation
			if execution.Generation > 0 || stalledIssue(record, execution) != nil {
				resource.Recovery = executionRecoveryContext(record, execution)
			}
		}
	}
	version := contentETag(body)
	if resource.Kind == "main" {
		// The task records queue admission. Terminal delivery evidence lives
		// in the outbox and can arrive after the final task write.
		changed := false
		for _, kind := range []string{"ready", "completed"} {
			notice := resource.Notifications[kind]
			if notice.Status != "queued" || !isSafeTaskID(notice.EventID) {
				continue
			}
			data, err := h.oss.GetObject(r.Context(), coordinationDone+notice.EventID+".json")
			var d coordinationDelivery
			if err != nil || json.Unmarshal(data, &d) != nil || d.Event.ID != notice.EventID ||
				d.Event.Kind != "main_task_"+kind || d.Event.MainTaskID != id || d.Event.StorageTeam != team {
				continue
			}
			switch d.Status {
			case "ignored":
				// A retry can become obsolete after the Leader completes the task.
				// Require both the original Matrix send and a bound native start.
				if kind != "ready" || resource.Status != "completed" || resource.ForceFinishReason != "" ||
					d.Event.Protocol != "task/v1" || resource.RoomID == "" || d.Event.RoomID != resource.RoomID ||
					resource.AssignedTo == "" || d.Event.Recipient != resource.AssignedTo ||
					d.Transport != "matrix" || d.HTTPStatus != http.StatusOK ||
					!strings.HasPrefix(d.MatrixEventID, "$") || len(d.MatrixEventID) < 2 || d.NativeID != "matrix:"+d.MatrixEventID ||
					d.NativeStart == nil || d.NativeStart.InstanceID == "" || d.NativeStart.ProcessID == "" || d.NativeStart.Runtime == "" {
					continue
				}
				notice.Status = "delivered"
			case "failed":
				notice.Status = "failed"
			case "completed":
				if (kind == "completed" && d.UserEventID == "") || (kind == "ready" && d.MatrixEventID == "" && d.NativeID == "") {
					continue
				}
				notice.Status = "delivered"
			default:
				continue
			}
			resource.Notifications[kind] = notice
			changed = true
		}
		if changed {
			data, _ := json.Marshal(resource)
			version = contentETag(data)
		}
	}
	if notice, ok := resource.Notifications["submitted"]; ok && resource.Status == "submitted" && notice.Status == "queued" && isSafeTaskID(notice.EventID) {
		data, err := h.oss.GetObject(r.Context(), coordinationDone+notice.EventID+".json")
		var d coordinationDelivery
		if err == nil && json.Unmarshal(data, &d) == nil && d.Status == "failed" && d.Event.ID == notice.EventID && d.Event.Kind == "task_submitted" &&
			d.Event.TaskID == id && d.Event.StorageTeam == team && d.Event.SubmissionID == resource.SubmissionID {
			notice.Status = "failed"
			resource.Notifications["submitted"] = notice
			data, _ = json.Marshal(resource)
			version = contentETag(data)
		}
	}
	if notice, ok := h.taskHandoffDeliveryStatus(r.Context(), resource, record, r); ok {
		if resource.Notifications == nil {
			resource.Notifications = make(map[string]taskNotificationStatus)
		}
		resource.Notifications["handoff"] = notice
		data, _ := json.Marshal(resource)
		version = contentETag(data)
	}
	if resource.Kind == "main" && resource.PlanID != "" {
		// Closure consumes saved accepted evidence, never guessed task identities.
		storedNodes, _ := record["tasks"].([]any)
		for i, node := range resource.Nodes {
			if node.Status != "completed" {
				continue
			}
			if !isSafeTaskID(node.TaskID) || node.TaskID == id {
				writeError(w, 503, "accepted result identity unavailable")
				return
			}
			data, err := h.oss.GetObject(r.Context(), path.Join(path.Dir(path.Dir(key)), node.TaskID, "meta.json"))
			var child map[string]any
			if err != nil || json.Unmarshal(data, &child) != nil || coordinationString(child, "task_id") != node.TaskID || coordinationString(child, "main_task_id") != id || coordinationString(child, "project_id") != resource.ProjectID || coordinationString(child, "assigned_to") != node.AssignedTo || coordinationString(child, "task_kind") != "execution" || coordinationString(child, "status") != "completed" {
				if resource.ForceFinishReason != "" {
					// Preserve the final report without presenting unverifiable evidence.
					continue
				}
				writeError(w, 503, "accepted result snapshot unavailable or changed")
				return
			}
			accepted := publicTaskResource(node.TaskID, team, child)
			projection, _ := storedNodes[i].(map[string]any)
			if accepted.Candidate == nil || !taskResultCompleted(child) || (accepted.Handoff == nil && (accepted.Review == nil || accepted.Review.ID != coordinationString(projection, "review_id"))) || accepted.Candidate.ID != accepted.SubmissionID || accepted.SubmissionID != coordinationString(projection, "submission_id") {
				if resource.ForceFinishReason != "" {
					continue
				}
				writeError(w, 503, "accepted candidate or review identity unavailable")
				return
			}
			// Keep the verified submission and file identities. The execution
			// resource owns its instructions and full report.
			accepted.Spec, accepted.Summary = "", ""
			accepted.Candidate.Report, accepted.Candidate.ReportTruncated = "", false
			accepted.Candidate.Summary = coordinationClip(accepted.Candidate.Summary, 200)
			resource.AcceptedResults = append(resource.AcceptedResults, accepted)
		}
		data, _ := json.Marshal(resource)
		version = contentETag(data)
	}
	w.Header().Set("ETag", version)
	httputil.WriteJSON(w, http.StatusOK, struct {
		Version string       `json:"version"`
		Task    taskResource `json:"task"`
	}{Version: version, Task: resource})
}

func publicTaskResource(id, team string, record map[string]any) taskResource {
	var plan taskPlan
	encodedPlan, _ := json.Marshal(record["task_plan"])
	_ = json.Unmarshal(encodedPlan, &plan)
	var nodes []taskPlanNodeResource
	if plan.ID != "" {
		items, _ := record["tasks"].([]any)
		for _, item := range items {
			node, _ := item.(map[string]any)
			var dependencies []string
			data, _ := json.Marshal(node["depends_on"])
			_ = json.Unmarshal(data, &dependencies)
			var inputs []string
			data, _ = json.Marshal(node["accepted_input_ids"])
			_ = json.Unmarshal(data, &inputs)
			nodes = append(nodes, taskPlanNodeResource{
				AcceptedIDs: inputs,
				ReworkOf:    coordinationString(node, "rework_of"), RevisionOf: coordinationString(node, "revision_of"),
				ID: coordinationString(node, "step_id"), TaskID: coordinationString(node, "task_id"),
				Title: coordinationString(node, "title"), AssignedTo: coordinationString(node, "assigned_to"),
				Status: coordinationString(node, "status"), DependsOn: dependencies,
			})
		}
	}
	var review *taskReview
	if record["task_review"] != nil {
		data, _ := json.Marshal(record["task_review"])
		_ = json.Unmarshal(data, &review)
	}
	var completion taskCompletion
	var cancellation *mainTaskCancellation
	cancellationProjection := ""
	if record["task_cancellation"] != nil {
		data, _ := json.Marshal(record["task_cancellation"])
		_ = json.Unmarshal(data, &cancellation)
		cancellationProjection = "pending"
		if record["task_cancellation_applied"] == true {
			cancellationProjection = "applied"
		}
	}
	data, _ := json.Marshal(record["task_completion"])
	_ = json.Unmarshal(data, &completion)
	var origin struct {
		EventID string `json:"event_id"`
	}
	data, _ = json.Marshal(record["task_origin"])
	_ = json.Unmarshal(data, &origin)
	var intents map[string]taskNotificationIntent
	data, _ = json.Marshal(record["task_notifications"])
	_ = json.Unmarshal(data, &intents)
	var notices map[string]taskNotificationStatus
	if len(intents) > 0 {
		notices = map[string]taskNotificationStatus{}
		for kind, intent := range intents {
			notices[kind] = taskNotificationStatus{Status: intent.Status, EventID: intent.EventID, Recipient: intent.Recipient}
		}
	}
	var workbenches *[]string
	if raw, ok := record["workbenches"]; ok {
		data, _ = json.Marshal(raw)
		_ = json.Unmarshal(data, &workbenches)
	}
	return taskResource{Workbenches: workbenches, Persist: coordinationMap(record, "persist"), HumanApproval: humanReviewState(record), RoomID: coordinationString(record, "room_id"),
		Cancellation: cancellation, CancellationProjection: cancellationProjection,
		RevisionOf: coordinationString(record, "revision_of"), Candidate: publicTaskCandidate(record),
		PlanID: plan.ID, Nodes: nodes,
		Review: review, Handoff: taskHandoffOf(record), ResultStatus: coordinationString(record, "result_status"),
		OriginEventID: origin.EventID, Notifications: notices,
		CompletionID: completion.ID, ForceFinishReason: completion.ForceFinishReason, Artifacts: completion.Artifacts,
		ID: id, Team: team,
		Kind: coordinationString(record, "task_kind"), Title: taskDisplayTitle(record),
		Status: coordinationString(record, "status"), AssignedTo: coordinationString(record, "assigned_to"),
		AssignmentID: coordinationString(record, "notifyTxn"), ParentTaskID: coordinationString(record, "parent_task_id"),
		MainTaskID: coordinationString(record, "main_task_id"), ProjectID: coordinationString(record, "project_id"),
		Spec: coordinationString(record, "spec"), Summary: coordinationString(record, "summary"),
		SubmissionID: coordinationString(record, "submission_id"),
	}
}

// Expose task-level facts without native process IDs, tool arguments, storage
// keys or checkpoint contents. Evidence is a snapshot of this generation only.
type executionRecoveryView struct {
	Issue               *executionIssue `json:"issue,omitempty"`
	ReviewToken         string          `json:"reviewToken,omitempty"`
	Interrupted         bool            `json:"interrupted,omitempty"`
	State               string          `json:"state"`
	ClaimedAt           string          `json:"claimedAt,omitempty"`
	CheckpointAt        string          `json:"checkpointAt,omitempty"`
	OperationPending    bool            `json:"operationPending"`
	ResultSaved         bool            `json:"resultSaved"`
	Delivery            string          `json:"delivery,omitempty"`
	ObservedProgress    string          `json:"observedProgress,omitempty"`
	PreviousGenerations int             `json:"previousGenerations"`
}

func executionRecoveryContext(record map[string]any, execution taskExecution) *executionRecoveryView {
	view := &executionRecoveryView{State: execution.State, ClaimedAt: execution.ClaimedAt, PreviousGenerations: len(execution.RetiredRuns), OperationPending: unresolvedOperation(execution.Checkpoint) || execution.Interrupted != nil || execution.Verification != nil}
	view.Interrupted = execution.Interrupted != nil
	if execution.Generation == 0 && record["status"] == "assigned" {
		view.State = "unclaimed"
	}
	view.Issue = stalledIssue(record, execution)
	view.ReviewToken = blockerReviewToken(record, execution)
	if cp := execution.Checkpoint; cp != nil {
		view.CheckpointAt = cp.SavedAt
		view.ResultSaved = cp.Result != nil
		view.Delivery = cp.Delivery
	}
	var notice taskNotificationIntent
	raw, _ := json.Marshal(coordinationMap(record, "task_notifications")[stallCheckKind])
	if json.Unmarshal(raw, &notice) == nil && notice.CheckedGeneration == execution.Generation {
		view.ObservedProgress = notice.ProgressEvidence
	}
	return view
}

// Keep a Leader's display name separate from the immutable task request.
func taskDisplayTitle(record map[string]any) string {
	if coordinationString(record, "task_kind") == "main" {
		if title := coordinationString(record, "task_display_title"); title != "" {
			return title
		}
	}
	return coordinationString(record, "title")
}
