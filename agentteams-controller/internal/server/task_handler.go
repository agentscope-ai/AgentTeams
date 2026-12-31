package server

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"k8s.io/utils/lru"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TaskHandler owns the team-scoped Task records and their execution lifecycle.
type TaskHandler struct {
	prRead              prRead
	archives            *TaskRoomArchiveHandler
	client              client.Client
	configReader        client.Reader
	namespace           string
	oss                 oss.StorageClient
	matrix              matrix.Client // for task notifications
	taskAssigned        func()        // local queue hint after a durable assignment commit
	recovery            *TaskRecoveryHandler
	coordination        *CoordinationHandler
	taskState           TaskStateBackend
	stopMetaWrites      bool
	taskForgeReader     TaskForgeReader
	taskForgeClaimsAudience string
	runFailures         *lru.Cache
	taskRooms           *lru.Cache
	settledTaskMu       sync.Mutex
	settledTaskScan     uint64
	persistKeys         map[string]bool
	settledTaskVersions map[string]string
}

// readTaskVersioned reads a task meta document through the task-state
// backend when wired, falling back to the object store otherwise.
func (h *TaskHandler) readTaskVersioned(ctx context.Context, key string) ([]byte, string, error) {
	if h.taskState != nil {
		return h.taskState.ReadTask(ctx, key)
	}
	data, err := h.oss.GetObject(ctx, key)
	if err != nil {
		return nil, "", err
	}
	return data, contentETag(data), nil
}

// commitTaskMetaVersioned commits a task meta document with a strict
// conditional write through the task-state backend when wired, falling
// back to the object store's strict write otherwise.
func (h *TaskHandler) commitTaskMetaVersioned(ctx context.Context, key string, next []byte, expectedVersion string) (string, error) {
	if h.taskState != nil {
		return h.taskState.CommitTaskMeta(ctx, key, next, expectedVersion)
	}
	strict, ok := h.oss.(conditionalWriter)
	if !ok {
		return "", oss.ErrConditionalUnsupported
	}
	if err := strict.PutObjectIfMatchStrict(ctx, key, next, expectedVersion); err != nil {
		if errors.Is(err, oss.ErrPreconditionFailed) {
			return "", ErrTaskVersionConflict
		}
		return "", err
	}
	return contentETag(next), nil
}

// createTaskMetaVersioned creates a task meta document with strict
// create-if-absent semantics through the task-state backend when wired,
// falling back to the object store otherwise.
func (h *TaskHandler) createTaskMetaVersioned(ctx context.Context, key string, next []byte) (string, error) {
	if h.taskState != nil {
		return h.taskState.CreateTaskMeta(ctx, key, next)
	}
	create, ok := h.oss.(createIfAbsentWriter)
	if !ok {
		return "", oss.ErrConditionalUnsupported
	}
	if err := create.PutObjectIfNoneMatchStrict(ctx, key, next); err != nil {
		if errors.Is(err, oss.ErrPreconditionFailed) {
			return "", ErrTaskVersionConflict
		}
		return "", err
	}
	return contentETag(next), nil
}

// SetTaskForgeReader installs the Meta-cutover reader (nil disables
// it). claimsAudience scopes the v1 claims derived from the caller.
func (h *TaskHandler) SetTaskForgeReader(r TaskForgeReader, claimsAudience string) {
	h.taskForgeReader = r
	h.taskForgeClaimsAudience = claimsAudience
}

// SetStopMetaWrites enables the stop window on task meta commits.
func (h *TaskHandler) SetStopMetaWrites(stop bool) { h.stopMetaWrites = stop }

// SetMetaWritePolicy sets the meta write policy (dualWriteRequired is
// currently a no-op; stopMetaWrites freezes task meta writes).
func (h *TaskHandler) SetMetaWritePolicy(dualWriteRequired, stopMetaWrites bool) {
	_ = dualWriteRequired
	h.stopMetaWrites = stopMetaWrites
}

func NewTaskHandler(c client.Client, namespace string, o oss.StorageClient, m ...matrix.Client) *TaskHandler {
	h := &TaskHandler{runFailures: lru.New(appserviceDedupMaxEntries), taskRooms: lru.New(4096), client: c, configReader: c, namespace: namespace, oss: o}
	if len(m) > 0 {
		h.matrix = m[0]
	}
	// Default to the file task-state backend bound to h.oss at call
	// time; the app wiring replaces it with the configured backend
	// (file or R1) when set.
	h.taskState = newLiveFileTaskStateBackend(func() oss.StorageClient { return h.oss })
	return h
}

type taskIndexNode struct {
	StepID       string                    `json:"step_id,omitempty"`
	ReworkOf     string                    `json:"rework_of,omitempty"`
	TaskID       string                    `json:"task_id"`
	RevisionOf   string                    `json:"revision_of,omitempty"`
	ParentTaskID string                    `json:"parent_task_id,omitempty"`
	Title        string                    `json:"title"`
	AssignedTo   string                    `json:"assigned_to"`
	Spec         string                    `json:"spec,omitempty"`
	SubmissionID string                    `json:"submission_id,omitempty"`
	AcceptedIDs  []string                  `json:"accepted_input_ids,omitempty"`
	DependsOn    []string                  `json:"depends_on"`
	Status       string                    `json:"status"`
	Cancellation *taskCancellationDecision `json:"cancellation,omitempty"`
}

type taskCancellationDecision struct {
	SubmissionID      string `json:"submission_id,omitempty"`
	Reason            string `json:"reason"`
	ReplacementTaskID string `json:"replacement_task_id,omitempty"`
	CancelledAt       string `json:"cancelled_at"`
}

func metaKeyFromListResult(prefix, child string) (string, bool) {
	if !strings.HasSuffix(child, "/") {
		return "", false
	}
	return prefix + child + "meta.json", true
}
func (h *TaskHandler) checkTaskTeamAccess(caller *authpkg.CallerIdentity, team string, crToEffective map[string]string) error {
	if caller == nil || (caller.Role != authpkg.RoleTeamLeader && caller.Role != authpkg.RoleHuman) {
		return nil
	}
	teams := caller.Teams
	if len(teams) == 0 && caller.Team != "" {
		teams = []string{caller.Team}
	}
	for _, t := range teams {
		eff := t
		if mapped, ok := crToEffective[t]; ok && mapped != "" {
			eff = mapped
		}
		if eff == team {
			return nil
		}
	}
	return &accessDeniedError{msg: "cannot access task outside team " + caller.Team}
}

// Resolve the parent even on direct execution/file reads. Team membership alone
// is insufficient for tasks created with a coordinator grant.
func (h *TaskHandler) scopedHumanRecord(r *http.Request, key, team string, review bool) bool {
	caller := authpkg.CallerFromContext(r.Context())
	if !taskHumanCaller(caller) || review {
		return true
	}
	return h.humanRecordAccess(r.Context(), caller, key, team, r.Method != http.MethodGet)
}

func callerTaskPrefixes(caller *authpkg.CallerIdentity, crToEffective map[string]string) map[string]bool {
	if caller == nil || (caller.Role != authpkg.RoleTeamLeader && caller.Role != authpkg.RoleHuman) {
		return nil
	}
	teams := caller.Teams
	if len(teams) == 0 && caller.Team != "" {
		teams = []string{caller.Team}
	}
	out := make(map[string]bool, len(teams))
	for _, t := range teams {
		eff := t
		if mapped, ok := crToEffective[t]; ok && mapped != "" {
			eff = mapped
		}
		out["teams/"+eff+"/shared/tasks/"] = true
	}
	return out
}

// A worker's token carries Team CR names; storage uses EffectiveTeamName.
func callerMatchesStorageTeam(caller *authpkg.CallerIdentity, team string, crToEffective map[string]string) bool {
	if team == "" {
		return false
	}
	if caller.TeamMatches(team) {
		return true
	}
	for crName, effective := range crToEffective {
		if effective == team && caller.TeamMatches(crName) {
			return true
		}
	}
	return false
}

type accessDeniedError struct{ msg string }

func (e *accessDeniedError) Error() string { return e.msg }

// ListTasks enumerates Task storage only. Apply the caller's team scope before
// accessing object storage, including when no team filter was supplied.
func (h *TaskHandler) ListTasks(w http.ResponseWriter, r *http.Request) {
	prefixes, names, err := h.taskMetaPrefixes(r.Context())
	if err != nil {
		writeK8sError(w, "list tasks: resolve teams", err)
		return
	}
	team := r.URL.Query().Get("team")
	if effective := names[team]; effective != "" {
		team = effective
	}
	accessible := callerTaskPrefixes(authpkg.CallerFromContext(r.Context()), names)
	tasks, err := h.listMainTasks(r.Context(), prefixes, accessible, team)
	if err != nil {
		if errors.Is(err, oss.ErrStorageUnavailable) {
			writeStorageUnavailable(w)
			return
		}
		writeError(w, 503, "task index unavailable")
		return
	}
	sort.Slice(tasks, func(i, j int) bool {
		a, b := tasks[i], tasks[j]
		if a.TeamID != b.TeamID {
			return a.TeamID < b.TeamID
		}
		left, right := a.MainTaskID, b.MainTaskID
		if left == "" {
			left = a.TaskID
		}
		if right == "" {
			right = b.TaskID
		}
		if left != right {
			return left < right
		}
		if (left == a.TaskID) != (right == b.TaskID) {
			return left == a.TaskID
		}
		return a.TaskID < b.TaskID
	})
	h.writeTaskPage(w, r, tasks)
}

func taskMetaKeys(taskID, team string) []string {
	if team != "" {
		return []string{service.TeamTaskMetaKey(team, taskID)}
	}
	return []string{"shared/tasks/" + taskID + "/meta.json"}
}

func str(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func writeMetaConflict(w http.ResponseWriter) {
	httputil.WriteJSON(w, http.StatusConflict, struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{Code: "conflict", Message: "task meta changed since the read; re-read, merge and retry"})
}

func contentETag(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func authzActor(caller *authpkg.CallerIdentity) string {
	if caller == nil || caller.Username == "" {
		return "unknown"
	}
	if caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleManager {
		return caller.Username
	}
	return fmt.Sprintf("%s (%s)", caller.Username, caller.Role)
}

func writeError(w http.ResponseWriter, status int, message string) {
	httputil.WriteError(w, status, message)
}

func isSafeTaskID(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '_' || r == '-'):
		default:
			return false
		}
	}
	return true
}

type conditionalWriter interface {
	PutObjectIfMatchStrict(context.Context, string, []byte, string) error
}
