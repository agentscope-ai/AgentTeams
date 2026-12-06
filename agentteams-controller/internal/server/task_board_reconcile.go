package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// boardStaleRunGrace bounds how long a non-terminal execution may sit with a
// retired run generation and no submission before the controller treats its run
// as gone. The recovery report (R4) requires such a state to surface as an
// explicit, actionable blocker instead of a silent "in_progress" board entry.
const boardStaleRunGrace = 30 * time.Minute

// boardNodeCorrection is the corrected board status for one plan node.
//
// SubmissionID carries the candidate identity the Leader decision uses. A node
// projected to "blocked" by a BLOCKED/INTERRUPTED result must keep that
// identity on the node, otherwise the review path cannot tell an already
// reconciled blocker from an unrelated terminal node and the decision/replacement
// flow is lost.
type boardNodeCorrection struct {
	Status       string
	Reason       string
	SubmissionID string
}

// blockedResultStatus reports whether a submission result status waits on an
// owner/Leader decision and must therefore be shown as the terminal node status
// "blocked" instead of the running "in_progress".
func blockedResultStatus(status string) bool {
	return status == "BLOCKED" || status == "INTERRUPTED"
}

// parseBoardTimestamp accepts the timestamp encodings the task records use.
func parseBoardTimestamp(value string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if ts, err := time.Parse(layout, value); err == nil {
			return ts
		}
	}
	return time.Time{}
}

// executionLastActivity returns the newest recorded progress timestamp for an
// execution task, covering the task history and the run checkpoint.
func executionLastActivity(child map[string]any) time.Time {
	latest := time.Time{}
	consider := func(value string) {
		if ts := parseBoardTimestamp(value); ts.After(latest) {
			latest = ts
		}
	}
	if history, ok := child["history"].([]any); ok {
		for _, item := range history {
			entry, _ := item.(map[string]any)
			consider(coordinationString(entry, "ts"))
		}
	}
	for _, field := range []string{"submitted_at", "started_at", "assigned_at", "created_at", "updated_at"} {
		consider(coordinationString(child, field))
	}
	if checkpoint := coordinationMap(coordinationMap(child, "execution"), "checkpoint"); checkpoint != nil {
		consider(coordinationString(checkpoint, "saved_at"))
	}
	return latest
}

// retiredRunWithoutSubmission reports the newest run generation that was
// retired as failed/quiet for a still non-terminal execution that never
// submitted. A retired generation means the previous run is gone; without a
// submission the execution has no active run left behind.
func retiredRunWithoutSubmission(execution map[string]any) (uint64, string, bool) {
	if execution == nil {
		return 0, "", false
	}
	state := coordinationString(execution, "state")
	if state != "active" && state != "needs_verification" {
		return 0, "", false
	}
	generation, _ := execution["generation"].(float64)
	if generation < 2 {
		return 0, "", false
	}
	runs, _ := execution["retired_runs"].([]any)
	if len(runs) == 0 {
		return 0, "", false
	}
	latest, _ := runs[len(runs)-1].(map[string]any)
	kind := coordinationString(latest, "kind")
	if kind != "failed" && kind != "quiet" {
		return 0, "", false
	}
	retiredGeneration, _ := latest["generation"].(float64)
	return uint64(retiredGeneration), kind, true
}

// supersededCopyReason reports whether an execution is a revision or rework
// copy created by a replacement. Such a copy is a superseded duplicate: its
// original attempt is already archived, so it must never linger on the board as
// planned/in_progress.
func supersededCopyReason(node, child map[string]any) (string, bool) {
	for _, field := range []string{"revision_of", "rework_of"} {
		original := coordinationString(child, field)
		if original == "" {
			original = coordinationString(node, field)
		}
		if original != "" {
			return "superseded " + strings.TrimSuffix(field, "_of") + " copy of " + original, true
		}
	}
	return "", false
}

// staleRun reports whether a non-terminal execution with a retired run
// generation has been quiet past the grace window.
func staleRun(now time.Time, child map[string]any) bool {
	last := executionLastActivity(child)
	return last.IsZero() || now.Sub(last) > boardStaleRunGrace
}

// boardNodeCorrectionFor computes the board status a plan node must show. It
// covers the three execution leaks from the recovery report: a submitted
// BLOCKED/INTERRUPTED result, a superseded revision/replacement copy, and a run
// generation that died without a submission.
func boardNodeCorrectionFor(now time.Time, node, child map[string]any) (boardNodeCorrection, bool) {
	if node == nil || child == nil || taskStatusIsTerminal(coordinationString(node, "status")) {
		return boardNodeCorrection{}, false
	}
	if blockedResultStatus(coordinationString(child, "result_status")) {
		return boardNodeCorrection{
			Status: "blocked",
			Reason: "submitted result " + coordinationString(child, "result_status") + " awaits a Leader decision",
			// The submission identity is what projectTaskOutcome matches to allow
			// the Leader's accept/replace decision on this already-blocked node.
			SubmissionID: coordinationString(child, "submission_id"),
		}, true
	}
	generation, kind, dead := retiredRunWithoutSubmission(coordinationMap(child, "execution"))
	if !dead || !staleRun(now, child) {
		return boardNodeCorrection{}, false
	}
	if reason, ok := supersededCopyReason(node, child); ok {
		return boardNodeCorrection{
			Status: "cancelled",
			Reason: fmt.Sprintf("%s; run generation %d retired as %s without a submission", reason, generation, kind),
		}, true
	}
	return boardNodeCorrection{
		Status: "blocked",
		Reason: fmt.Sprintf("run generation %d retired as %s without a submission; no active run (amend or replace this node)", generation, kind),
	}, true
}

// reconcileBoardNodes corrects the plan nodes of one main task so the board
// never reports a dead, superseded or decision-blocked execution as running. It
// returns whether the main record changed.
func (h *ProjectHandler) reconcileBoardNodes(ctx context.Context, key string) (bool, error) {
	strict, supported := h.oss.(conditionalWriter)
	if !supported {
		return false, oss.ErrConditionalUnsupported
	}
	for attempt := 0; attempt < 3; attempt++ {
		body, err := h.oss.GetObject(ctx, key)
		if err != nil {
			return false, err
		}
		var main map[string]any
		if json.Unmarshal(body, &main) != nil {
			return false, fmt.Errorf("main task snapshot unavailable")
		}
		if coordinationString(main, "task_kind") != "main" || taskStatusIsTerminal(coordinationString(main, "status")) {
			return false, nil
		}
		now := time.Now().UTC()
		changed := false
		nodes, _ := main["tasks"].([]any)
		for _, item := range nodes {
			node, _ := item.(map[string]any)
			id := coordinationString(node, "task_id")
			if !isSafeTaskID(id) {
				continue
			}
			child := h.readBoardChild(ctx, key, id)
			if child == nil {
				continue
			}
			correction, ok := boardNodeCorrectionFor(now, node, child)
			if !ok {
				continue
			}
			node["status"], node["board_reason"], node["board_corrected_at"] = correction.Status, correction.Reason, now.Format(time.RFC3339)
			// A decision-blocked node keeps the candidate identity so the Leader
			// can still accept/replace it after this sweep (see projectTaskOutcome).
			if correction.SubmissionID != "" {
				node["submission_id"] = correction.SubmissionID
			}
			changed = true
		}
		if !changed {
			return false, nil
		}
		next, err := json.Marshal(main)
		if err != nil || len(next) > taskMetaCommitMaxBytes {
			return false, fmt.Errorf("board reconciliation exceeds the task record limit")
		}
		if err := strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			}
			return false, err
		}
		return true, nil
	}
	return false, oss.ErrPreconditionFailed
}

// readBoardChild loads the execution record referenced by a plan node.
func (h *ProjectHandler) readBoardChild(ctx context.Context, key, id string) map[string]any {
	body, err := h.oss.GetObject(ctx, path.Join(path.Dir(path.Dir(key)), id, "meta.json"))
	if err != nil {
		return nil
	}
	var child map[string]any
	if json.Unmarshal(body, &child) != nil || coordinationString(child, "task_id") != id {
		return nil
	}
	return child
}
