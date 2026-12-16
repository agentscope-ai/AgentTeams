package server

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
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
	// requireMatrixReady gates task handoff creation on the Team Leader
	// Harness having reported matrixSyncReady for its current runtime start.
	requireMatrixReady  bool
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
	// The file backend resolves its storage client at call time (h.oss) so
	// the task-state path and the handler's direct h.oss surface always
	// address the same store — including fault-injection tests that swap
	// h.oss after construction. In production h.oss never changes.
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
	if strings.HasSuffix(child, "/") {
		return prefix + child + "meta.json", true
	}
	if strings.HasSuffix(child, "/meta.json") {
		return prefix + child, true
	}
	return "", false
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

func writeProjectStorageError(w http.ResponseWriter, err error, status int, message string) {
	if errors.Is(err, oss.ErrStorageUnavailable) {
		writeStorageUnavailable(w)
		return
	}
	httputil.WriteError(w, status, message)
}

// projectPrefixesForTeams derives the project storage prefixes and the
// Team CR name -> effective storage name mapping from an already-read Team
// list. It is shared with the knowledge-hierarchy endpoint so that endpoint
// can list teams once per request instead of paying a second Team List for
// prefix resolution.
func projectPrefixesForTeams(teams []v1beta1.Team) ([]string, map[string]string) {
	prefixes := make([]string, 0, len(teams)+1)
	crToEffective := make(map[string]string, len(teams))
	seen := map[string]bool{}
	for i := range teams {
		effective := teams[i].Spec.EffectiveTeamName(teams[i].Name)
		crToEffective[teams[i].Name] = effective
		for _, name := range []string{effective, teams[i].Name} {
			prefix := "teams/" + name + "/shared/projects/"
			if !seen[prefix] {
				seen[prefix] = true
				prefixes = append(prefixes, prefix)
			}
		}
	}
	prefixes = append(prefixes, "shared/projects/")
	return prefixes, crToEffective
}

// accessibleTeamPrefixes expands one team-name set (CR names) into the
// project prefixes those teams may read. Both the CR name and its effective
// storage name are accepted because TeamSpec.TeamName may differ from the CR
// name.
func accessibleTeamPrefixes(teams []string, crToEffective map[string]string) map[string]bool {
	out := make(map[string]bool, len(teams))
	for _, t := range teams {
		eff := t
		if mapped, ok := crToEffective[t]; ok && mapped != "" {
			eff = mapped
		}
		out["teams/"+eff+"/shared/projects/"] = true
	}
	return out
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

// projectMeta is the subset of a project/task meta.json document read by
// scanProjectSummaries. Unknown fields are ignored.
type projectMeta struct {
	ProjectID string `json:"project_id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	PlanType  string `json:"plan_type"`
	TeamID    string `json:"team_id"`
	Mode      string `json:"mode"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

type projectSummary struct {
	ProjectID string `json:"project_id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	PlanType  string `json:"plan_type"`
	TeamID    string `json:"team_id"`
	Mode      string `json:"mode"`
	// UpdatedAt surfaces projectMeta.UpdatedAt (written by the lifecycle
	// write API) so list consumers can sort by real activity time. Empty
	// for projects never touched by a lifecycle write — consumers fall
	// back to their own heuristics (omitempty keeps the payload unchanged
	// for such projects).
	UpdatedAt string `json:"updated_at,omitempty"`
}

// projectScanResult is the shared project-meta scan output. storeDown means
// at least one object read did not receive a semantic response (the store
// was unavailable), so the caller must fail closed instead of returning a
// shorter list that reads as deletion.
type projectScanResult struct {
	projects  []projectSummary
	tasks     []teamTask
	skipped   int
	storeDown bool
}

// scanProjectSummaries reads project meta.json objects from the caller's
// accessible prefixes. It is the single implementation behind ListProjects,
// ListTasks and the knowledge-hierarchy endpoint: list callers reuse the same
// visibility boundary (accessibleTeamPrefixes) and the same bounded
// concurrency instead of re-implementing project discovery.
func (h *TaskHandler) scanProjectSummaries(ctx context.Context, prefixes []string, accessible map[string]bool, teamFilter string, tasksOnly bool) (*projectScanResult, error) {
	out := &projectScanResult{
		projects: make([]projectSummary, 0),
		tasks:    make([]teamTask, 0),
	}
	seen := map[string]bool{}

	// collect all candidate keys first, then fetch meta.json concurrently.
	// Each GetObject is a separate mc subprocess, so N projects would
	// otherwise pay N process spawns serially. A small worker pool collapses
	// that to ~ceil(N/concurrency) rounds.
	type candidate struct {
		prefix string
		key    string
	}
	var cands []candidate
	for _, prefix := range prefixes {
		if accessible != nil && !accessible[prefix] {
			continue
		}
		// ?team= filter: skip prefixes that cannot hold the requested team
		// before hitting OSS (O2). teamFromPrefix("shared/projects/") is ""
		// and standalone projects only match when no filter is set — identical
		// to the meta-level filter below, so this is a pure early-exit.
		if teamFilter != "" && teamFromPrefix(prefix) != teamFilter {
			continue
		}
		children, err := h.oss.ListObjects(ctx, prefix)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			key, ok := metaKeyFromListResult(prefix, child)
			if !ok {
				continue
			}
			cands = append(cands, candidate{prefix: prefix, key: key})
		}
	}

	const listConcurrency = 8
	type result struct {
		candidate
		data []byte
		err  error
	}
	results := make([]result, len(cands))
	sem := make(chan struct{}, listConcurrency)
	var wg sync.WaitGroup
	for i, c := range cands {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, c candidate) {
			defer wg.Done()
			defer func() { <-sem }()
			data, err := h.oss.GetObject(ctx, c.key)
			results[i] = result{candidate: c, data: data, err: err}
		}(i, c)
	}
	wg.Wait()

	for _, res := range results {
		if res.err != nil {
			out.skipped++
			if errors.Is(res.err, os.ErrNotExist) {
				continue // project dir without meta.json yet; skip, not 500
			}
			// A single project read failure must not fail the whole list (one
			// bad/transient object would 500 everything else); per-object data
			// failures are skipped like malformed meta. A store-availability
			// fault is different: the store did not answer at all, so every
			// unread meta.json's state is unknown, not absent. The caller
			// fails the whole list closed when storeDown is set.
			if errors.Is(res.err, oss.ErrStorageUnavailable) {
				out.storeDown = true
			}
			continue
		}
		var meta projectMeta
		if err := json.Unmarshal(res.data, &meta); err != nil {
			out.skipped++
			continue // skip malformed meta instead of failing the whole list
		}
		if meta.ProjectID == "" {
			out.skipped++
			continue
		}
		team := teamFromPrefix(res.prefix)
		if meta.TeamID == "" {
			meta.TeamID = team
		}
		// Project ids are only unique per worker workspace upstream; two teams
		// may hold the same id. Dedupe by (team, project_id) so both appear
		// (disambiguated by team_id) instead of one hiding the other.
		if seen[meta.TeamID+"\x00"+meta.ProjectID] {
			continue
		}
		seen[meta.TeamID+"\x00"+meta.ProjectID] = true
		// Optional ?team= filter (mirrors ListWorkers). Team leaders are
		// already scoped by their own prefix; standalone projects have an
		// empty team and are only matched when no filter is set.
		if teamFilter != "" && meta.TeamID != teamFilter {
			continue
		}
		_ = tasksOnly
		out.projects = append(out.projects, projectSummary{
			ProjectID: meta.ProjectID,
			Title:     meta.Title,
			Status:    meta.Status,
			PlanType:  meta.PlanType,
			TeamID:    meta.TeamID,
			Mode:      meta.Mode,
			UpdatedAt: meta.UpdatedAt,
		})
	}
	return out, nil
}
func teamFromPrefix(prefix string) string {
	if strings.HasPrefix(prefix, "teams/") {
		parts := strings.SplitN(prefix, "/", 3)
		if len(parts) == 3 {
			return parts[1]
		}
	}
	return ""
}
