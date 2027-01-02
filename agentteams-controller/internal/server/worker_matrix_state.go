package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/cache"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// WorkerMatrixHandler exposes only the authenticated Worker's own consumption
// state. It grants no Project or cross-Worker listing/read capability.
type WorkerMatrixHandler struct {
	deps          ServerDeps
	recovery      *TaskRecoveryHandler
	store         *service.WorkerMatrixStore
	historySweeps sync.Map
	starts        *cache.LRUExpireCache
	probes        *cache.LRUExpireCache
}

func NewWorkerMatrixHandler(deps ServerDeps, recovery *TaskRecoveryHandler) *WorkerMatrixHandler {
	return &WorkerMatrixHandler{
		deps: deps, recovery: recovery,
		store:  &service.WorkerMatrixStore{Storage: deps.OSS},
		starts: cache.NewLRUExpireCache(1000),
		probes: cache.NewLRUExpireCache(8192),
	}
}

func (h *WorkerMatrixHandler) self(w http.ResponseWriter, r *http.Request) *authpkg.CallerIdentity {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || (caller.Role != authpkg.RoleWorker && caller.Role != authpkg.RoleTeamLeader) {
		writeError(w, 403, "Worker self-state identity required")
		return nil
	}
	if caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.deps.Namespace {
		writeError(w, 403, "Worker belongs to another Controller namespace")
		return nil
	}
	return caller
}

// Immutable input and run lookups need the authenticated storage name only.
func (h *WorkerMatrixHandler) readName(w http.ResponseWriter, r *http.Request) (string, bool) {
	caller := h.self(w, r)
	if caller == nil {
		return "", false
	}
	if caller.WorkerResourceVersion != "" {
		return caller.WorkerName, true
	}
	worker, err := h.recovery.worker(r.Context(), caller)
	if err != nil {
		writeError(w, 403, "Worker identity unavailable")
		return "", false
	}
	return worker.Spec.EffectiveWorkerName(worker.Name), true
}

type verifiedWorkerStart struct {
	start            service.WorkerStart
	version, account string
}

func (h *WorkerMatrixHandler) identity(w http.ResponseWriter, r *http.Request) (string, string, string, string, bool) {
	caller := h.self(w, r)
	if caller == nil {
		return "", "", "", "", false
	}
	// Cache one verified start per Worker. A new process or a changed
	// informer version must resolve its actual backend again.
	process := r.Header.Get("X-AgentTeams-Process-ID")
	reuse := process != "" && len(process) <= 256 && caller.WorkerResourceVersion != ""
	if reuse {
		if value, ok := h.starts.Get(caller.Username); ok {
			v := value.(verifiedWorkerStart)
			if v.version == caller.WorkerResourceVersion && v.start.ProcessID == process {
				return caller.WorkerName, v.start.InstanceID, v.start.Runtime, v.account, true
			}
		}
	}
	worker, err := h.recovery.worker(r.Context(), caller)
	if err != nil {
		writeError(w, 403, "Worker identity unavailable")
		return "", "", "", "", false
	}
	instance, runtime, err := h.recovery.resolveInstance(r.Context(), caller, worker)
	if err != nil {
		writeError(w, 503, "actual Worker start unavailable")
		return "", "", "", "", false
	}
	if reuse && worker.ResourceVersion == caller.WorkerResourceVersion {
		h.starts.Add(caller.Username, verifiedWorkerStart{
			start:   service.WorkerStart{InstanceID: instance, Runtime: runtime, ProcessID: process},
			version: worker.ResourceVersion, account: worker.Status.MatrixUserID,
		}, time.Minute)
	}
	return worker.Spec.EffectiveWorkerName(worker.Name), instance, runtime, worker.Status.MatrixUserID, true
}

func (h *WorkerMatrixHandler) Get(w http.ResponseWriter, r *http.Request) {
	name, instance, runtime, _, ok := h.identity(w, r)
	if !ok {
		return
	}
	state, etag, err := h.store.Load(r.Context(), name)
	if err != nil {
		h.writeError(w, err)
		return
	}
	h.filterPending(r.Context(), name, state)
	w.Header().Set("ETag", etag)
	httputil.WriteJSON(w, 200, map[string]any{"state": state, "etag": etag, "instance_id": instance, "runtime": runtime, "group_control_version": 1, "group_control_recovery": true, "intake_quarantine": 1, "input_batch": true, "task_supplements": true})
}

// GetInputs resolves the storage name once for up to ten immutable event keys.
// Only a missing object is a cache miss. Never admit new work on storage failure.
func (h *WorkerMatrixHandler) GetInputs(w http.ResponseWriter, r *http.Request) {
	name, ok := h.readName(w, r)
	if !ok {
		return
	}
	keys := r.URL.Query()["key"]
	if len(keys) == 0 || len(keys) > 10 {
		writeError(w, http.StatusBadRequest, "expected 1 to 10 Matrix input keys")
		return
	}
	rows := make(map[string]*service.WorkerMatrixInput, len(keys))
	for _, key := range keys {
		if _, found := rows[key]; found {
			continue
		}
		input, err := h.store.Input(r.Context(), name, key)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			h.writeError(w, err)
			return
		}
		rows[key] = input
	}
	httputil.WriteJSON(w, http.StatusOK, rows)
}

func (h *WorkerMatrixHandler) GetInput(w http.ResponseWriter, r *http.Request) {
	name, ok := h.readName(w, r)
	if !ok {
		return
	}
	input, err := h.store.Input(r.Context(), name, r.PathValue("key"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	httputil.WriteJSON(w, 200, input)
}

func (h *WorkerMatrixHandler) Update(w http.ResponseWriter, r *http.Request) {
	name, instance, runtime, account, ok := h.identity(w, r)
	if !ok {
		return
	}
	var input struct {
		Action     string                              `json:"action"`
		InstanceID string                              `json:"instance_id"`
		ProcessID  string                              `json:"process_id"`
		Consumer   *service.WorkerMatrixConsumer       `json:"consumer,omitempty"`
		Quarantine []service.WorkerMatrixQuarantine    `json:"quarantine,omitempty"`
		Inputs     []service.WorkerMatrixInput         `json:"inputs,omitempty"`
		Rooms      map[string]service.WorkerMatrixRoom `json:"rooms,omitempty"`
		Backfill   *service.WorkerMatrixBackfill       `json:"backfill,omitempty"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.ProcessID == "" || len(input.ProcessID) > 256 || input.ProcessID != r.Header.Get("X-AgentTeams-Process-ID") {
		writeError(w, 400, "current process identity and valid Matrix request required")
		return
	}
	if input.InstanceID != instance {
		writeError(w, 409, "Worker instance changed")
		return
	}
	create := r.Header.Get("If-None-Match")
	expected := strings.Trim(r.Header.Get("If-Match"), `"`)
	if expected == "" && create == "" {
		writeError(w, 428, "read the Worker state ETag first")
		return
	}
	decoded, decodeErr := hex.DecodeString(expected)
	if (create != "" && (create != "*" || expected != "")) || (create == "" && (decodeErr != nil || len(decoded) != 16)) {
		writeError(w, 400, "one exact ETag or create-if-absent condition required")
		return
	}
	start := service.WorkerStart{InstanceID: instance, ProcessID: input.ProcessID, Runtime: runtime}
	var state *service.WorkerMatrixState
	var etag string
	var err error
	switch input.Action {
	case "start":
		if input.Consumer != nil || len(input.Inputs) != 0 || len(input.Rooms) != 0 || len(input.Quarantine) != 0 || input.Backfill != nil {
			writeError(w, 400, "start cannot commit a Matrix batch")
			return
		}
		state, etag, err = h.store.Start(r.Context(), name, start, expected)
	case "ingest":
		if input.Backfill != nil {
			writeError(w, 400, "use the explicit backfill action for history pages")
			return
		}
		if create != "" {
			writeError(w, 400, "ingest requires a registered start and native consumer")
			return
		}
		if input.Consumer != nil && account == "" {
			writeError(w, 503, "current Worker Matrix identity unavailable")
			return
		}
		if input.Consumer != nil && input.Consumer.Account != account {
			writeError(w, 403, "Matrix consumer must belong to this Worker identity")
			return
		}
		if len(input.Quarantine) != 0 && input.Consumer == nil {
			writeError(w, 400, "Matrix quarantine requires a registered native consumer")
			return
		}
		var consumer service.WorkerMatrixConsumer
		if input.Consumer != nil {
			consumer = *input.Consumer
		}
		state, etag, err = h.store.IngestWithQuarantine(r.Context(), name, start, expected, consumer, input.Inputs, input.Rooms, input.Quarantine)
	case "backfill":
		if create != "" || input.Backfill == nil || input.Consumer != nil || len(input.Inputs) != 0 || len(input.Rooms) != 0 || len(input.Quarantine) != 0 {
			writeError(w, 400, "registered start and one explicit history page required")
			return
		}
		state, etag, err = h.store.Backfill(r.Context(), name, start, expected, *input.Backfill)
	default:
		writeError(w, 400, "unsupported Matrix state action")
		return
	}
	if err == nil && input.Action == "start" {
		_, _, err = (service.WorkerRuntimeStore{Storage: h.deps.OSS}).SyncRegisteredStart(r.Context(), name, instance, runtime)
	}
	if err != nil {
		h.writeError(w, err)
		return
	}
	h.filterPending(r.Context(), name, state)
	w.Header().Set("ETag", etag)
	httputil.WriteJSON(w, 200, map[string]any{"state": state, "etag": etag})
}

// retirePending invalidates the dispatch verdict even if backfill needs the
// entry as an insertion anchor or a concurrent index update prevents removal.
func (h *WorkerMatrixHandler) retirePending(ctx context.Context, name string, start service.WorkerStart, key string) error {
	h.probes.Remove(name + "/" + key)
	return h.store.Retire(ctx, name, start, key)
}

// filterPending hides settled inbox entries and deleted Task work.
// A task notification stays pending until its Task is settled; when the Task is
// deleted first, the Worker runtime keeps re-reading work it can never
// acknowledge. Only a definitive absence (task state backend and object store
// both report no task document) settles the entry; unreadable inputs and
// transient storage errors keep it pending so a later sync can still succeed.
// The persisted index is left untouched: this is a read-side view, matching
// how a missing Task already surfaces as "definitively absent" in coordination.
func (h *WorkerMatrixHandler) filterPending(ctx context.Context, name string, state *service.WorkerMatrixState) {
	if state == nil || len(state.Pending) == 0 {
		return
	}
	kept := make([]string, 0, len(state.Pending))
	hidden := make(map[string]bool)
	for _, key := range state.Pending {
		// One room event can have different work and receipts per Worker.
		probeKey := name + "/" + key
		verdict, cached := h.probes.Get(probeKey)
		if !cached {
			hide, ttl := h.probePending(ctx, name, key)
			h.probes.Add(probeKey, hide, ttl)
			verdict = hide
		}
		if !verdict.(bool) {
			kept = append(kept, key)
		} else if len(state.GroupControls) != 0 {
			hidden[key] = true
		}
	}
	if len(kept) != len(state.Pending) {
		state.Pending = kept
		state.GroupControls = slices.DeleteFunc(state.GroupControls, func(key string) bool { return hidden[key] })
	}
}

func (h *WorkerMatrixHandler) probePending(ctx context.Context, name, key string) (bool, time.Duration) {
	input, err := h.store.Input(ctx, name, key)
	if err != nil || input == nil {
		return false, pendingRecheck
	}
	if input.Work == nil || input.Work.Kind != "task" {
		// Use the same evidence as retirement. Native receipt alone cannot
		// settle message work, and unreadable execution stays visible.
		pending, err := input.NeedsPending()
		return err == nil && !pending, pendingRecheck
	}
	absent, err := h.taskAbsent(ctx, input.Work)
	if err != nil || !absent {
		return false, pendingRecheck
	}
	return true, pendingAbsentTTL
}

const (
	// Receipts, executions and Task existence can change on another
	// Controller independently of the queue ETag.
	pendingRecheck = 30 * time.Second
	// pendingAbsentTTL bounds how long a deleted Task keeps its pending
	// entry hidden. A settled entry is only re-probed when its Task
	// reappears, which does not happen for one Task identity.
	pendingAbsentTTL = 5 * time.Minute
)

// taskAbsent reports whether the Task referenced by work has no task document.
// The object store is the task authority here: a missing document is the
// definitive absence, while any other storage error keeps the entry pending.
func (h *WorkerMatrixHandler) taskAbsent(ctx context.Context, work *service.WorkerMatrixWork) (bool, error) {
	for _, key := range taskMetaKeys(work.TaskID, work.TeamID) {
		if _, err := h.deps.OSS.GetObject(ctx, key); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return false, err
		}
		return false, nil
	}
	return true, nil
}

func (h *WorkerMatrixHandler) writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrWorkerStateConflict):
		writeError(w, 409, err.Error())
	case errors.Is(err, service.ErrWorkerStateInvalid):
		writeError(w, 400, err.Error())
	case errors.Is(err, os.ErrNotExist):
		writeError(w, 404, "Worker Matrix input not found")
	default:
		writeError(w, 503, "Worker Matrix state unavailable")
	}
}
