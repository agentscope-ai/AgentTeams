package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskbranch"
)

type branchRecord struct {
	taskbranch.Snapshot
	Execution string `json:"executionId"`
	Worker    string `json:"worker"`
	Status    string `json:"status"`
}

// ReportTaskBranch derives the destination and identity from the active
// execution. Preserve other repositories and publisher-owned fields verbatim.
func (h *TaskHandler) ReportTaskBranch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isSafeTaskID(id) {
		writeError(w, 400, "invalid task")
		return
	}
	key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	if team == "" || team != candidateTeam(key) {
		writeError(w, 403, "team task required")
		return
	}
	var rec branchRecord
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskbranch.MaxBytes))
	d.DisallowUnknownFields()
	if d.Decode(&rec.Snapshot) != nil || d.Decode(new(any)) != io.EOF || !rec.Valid() {
		writeError(w, 400, "invalid branch snapshot")
		return
	}
	ctx := r.Context()
	body, err := h.oss.GetObject(ctx, key)
	var task map[string]any
	var raw map[string]json.RawMessage
	if err != nil || json.Unmarshal(body, &task) != nil || json.Unmarshal(body, &raw) != nil {
		writeError(w, 503, "task unavailable")
		return
	}
	main := coordinationString(task, "main_task_id")
	if !isSafeTaskID(main) || main == id || task["task_id"] != id || task["status"] != "in_progress" || task["task_kind"] == "main" {
		writeError(w, 409, "active plan execution required")
		return
	}
	if !h.taskExecutionAdmission(w, r, key, task) {
		return
	}
	execution, ok := h.ownedTaskExecution(w, r, raw, true)
	if !ok {
		return
	}
	// A shell command reporting its own checkout has a started operation.
	// This observation must never resolve an interrupted or unknown effect.
	if execution.State == "needs_verification" {
		cp := execution.Checkpoint
		if execution.Verification != nil || execution.Interrupted != nil || cp == nil ||
			cp.Operation == nil || cp.Operation.State != "started" || cp.Operation.ID == "" {
			writeError(w, 409, "branch report requires an active operation")
			return
		}
	}
	if stale, e := h.taskExecutionSuperseded(ctx, key, raw); e != nil || stale {
		writeError(w, 409, "execution no longer current")
		return
	}
	rec.Worker = coordinationString(task, "assigned_to")
	rec.Execution = id
	rec.Status = "local"
	parent, e := h.oss.GetObject(ctx, path.Join(path.Dir(path.Dir(key)), main, "meta.json"))
	var plan struct {
		ID     string            `json:"task_id"`
		Kind   string            `json:"task_kind"`
		Status string            `json:"status"`
		Tasks  []taskIndexNode `json:"tasks"`
	}
	if e != nil || json.Unmarshal(parent, &plan) != nil || plan.ID != main || plan.Kind != "main" || (plan.Status != "in_progress" && plan.Status != "assigned") {
		writeError(w, 409, "inactive main task")
		return
	}
	matched := false
	for _, node := range plan.Tasks {
		if node.TaskID == id && node.AssignedTo == rec.Worker {
			matched = true
		}
	}
	if !matched {
		writeError(w, 409, "assignment changed")
		return
	}
	dst := path.Join("teams", team, "shared/development", main+".json")
	old, err := h.oss.GetObject(ctx, dst)
	create := errors.Is(err, os.ErrNotExist)
	var doc struct {
		Version int               `json:"version"`
		Task    string            `json:"taskId"`
		Repos   []json.RawMessage `json:"repositories"`
	}
	doc.Version, doc.Task = 1, main
	if !create {
		if err != nil {
			writeError(w, 503, "branch store unavailable")
			return
		}
		dec := json.NewDecoder(bytes.NewReader(old))
		dec.DisallowUnknownFields()
		doc.Version, doc.Task = 0, ""
		if dec.Decode(&doc) != nil || dec.Decode(new(any)) != io.EOF || doc.Version != 1 || doc.Task != main || doc.Repos == nil {
			writeError(w, 409, "unexpected branch document")
			return
		}
	}
	slot := -1
	for i, item := range doc.Repos {
		var prior branchRecord
		if json.Unmarshal(item, &prior) != nil {
			writeError(w, 409, "invalid prior record")
			return
		}
		if prior.Execution != id || prior.Repo != rec.Repo {
			continue
		}
		strict := json.NewDecoder(bytes.NewReader(item))
		strict.DisallowUnknownFields()
		if slot >= 0 || strict.Decode(&prior) != nil || prior.Worker != rec.Worker || prior.Directory != rec.Directory || prior.Base != rec.Base || prior.BaseSHA != rec.BaseSHA || prior.Branch != rec.Branch || prior.Status != "local" {
			writeError(w, 409, "branch identity or publication changed")
			return
		}
		slot = i
	}
	entry, _ := json.Marshal(rec)
	if slot < 0 {
		doc.Repos = append(doc.Repos, entry)
	} else {
		doc.Repos[slot] = entry
	}
	next, _ := json.Marshal(doc)
	if len(next) > taskbranch.MaxBytes {
		writeError(w, 413, "report without inline diffs")
		return
	}
	if create {
		err = h.oss.PutObjectIfAbsent(ctx, dst, next)
	} else if strict, ok := h.oss.(conditionalWriter); ok {
		err = strict.PutObjectIfMatchStrict(ctx, dst, next, contentETag(old))
	} else {
		writeError(w, 503, "conditional update unavailable")
		return
	}
	if err != nil {
		writeError(w, 409, "branch update failed; refresh and retry")
		return
	}
	saved, err := h.oss.GetObject(ctx, dst)
	if err != nil || !bytes.Equal(saved, next) {
		writeError(w, 409, "branch readback failed")
		return
	}
	httputil.WriteJSON(w, 200, map[string]any{"taskId": main, "executionId": id, "worker": rec.Worker, "repo": rec.Repo, "branch": rec.Branch, "head": rec.Head, "dirty": rec.Dirty, "files": len(rec.Files)})
}
