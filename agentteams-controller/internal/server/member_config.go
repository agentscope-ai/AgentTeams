// Package server — per-runtime member config surface (P8, controller-side).
//
// The controller exposes each runtime's OWN native config surface. The
// surface description is a runtime-level static resource (released with the
// binary, strongly cached, instance-independent). The member config
// read/write is either a thin file plane INSIDE the worker container
// (openclaw, hermes — embedded docker mode only, same exec capability as
// coding-cli) or a storage-object plane on the controller's own
// runtime.yaml projection (deepseek-harness, pi — no worker exec; the
// headless runtimes re-read the document every turn). The controller
// never translates fields between runtimes (v5.2): the surface is the
// runtime's own schema description, and OpenClaw's zod strict validation
// is the final arbiter for opaque object containers.
//
// Routes (fixed, per the P8 design §4):
//
//	GET  /api/runtimes/{runtime}/surface            static surface (immutable cache + ETag)
//	GET  /api/members/{name}/config                 current values + rev + reconcile state
//	PUT  /api/members/{name}/config?if-rev=...      merge declared keys (422 unknown_field / 409 stale)
//	POST /api/members/{name}/config/rollback?rev=... restore a pre-write snapshot
//
// Discipline (mirrors coding-cli / channels):
//   - embedded-mode gate (uniform 503 in kube mode — the exec capability is
//     docker-backend only; uniform so worker existence cannot be probed);
//   - team scope via the same findTeamMember predicate; hidden resources ->
//
// 404, never 403 ;
//   - team leaders are read-only (403 on writes);
//   - permissions come from the standing authorizer (ActionGet/ActionUpdate
//     on kind "worker") — no authorization logic invented here;
//   - every mutation is audit-logged.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/deepseek"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/hermes"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/openclaw"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/pi"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// MemberConfigHandler serves the per-runtime member config surface.
type MemberConfigHandler struct {
	resourceReader *ServiceResourceReader
	client         client.Client
	namespace      string
	kubeMode       string
	audit          *audit.Client

	// execBackend resolves the worker's exec-capable backend (docker in
	// embedded mode). Injectable for tests; default reads from the
	// backend registry.
	execBackend func(ctx context.Context, name string) (runtimeconfig.ExecBackend, error)

	store           runtimeconfig.KeyStore
	reg             *runtimeconfig.Registry
	defaultRuntime  string
	openclawAdapter *openclaw.Adapter
	hermesAdapter   *hermes.Adapter

	// deepseekAdapter and piAdapter serve the headless runtimes whose
	// configuration is the controller's own runtime.yaml projection in
	// shared storage (no worker exec involved).
	deepseekAdapter *deepseek.Adapter
	piAdapter       *pi.Adapter

	// nativeConfigPolicy is the model-access policy seam for native config
	// writes. The production constructor always installs the grant policy.
	nativeConfigPolicy NativeConfigPolicy

	// modelAccessTables resolves a caller's table-scoped model grant from the
	// service-owned rows (R3-1); nil keeps the ModelAccessTable CRD fallback.
	modelAccessTables authpkg.ModelAccessTableLookup
}

// NewMemberConfigHandler creates the handler. runtimes is the registry of
// compiled-in runtime adapters (openclaw, hermes, deepseek-harness and
// pi); each registered adapter doubles as the concrete write-plane adapter
// for workers whose resolved runtime is that adapter's. The openclaw and
// hermes managers run on the worker-local file plane (exec + storage);
// the deepseek-harness and pi managers run on the controller's own
// runtime.yaml projection in shared storage (no exec).
func NewMemberConfigHandler(c client.Client, namespace, kubeMode string, ac *audit.Client, reg *backend.Registry, store runtimeconfig.KeyStore, runtimes *runtimeconfig.Registry, defaultRuntime string) *MemberConfigHandler {
	h := &MemberConfigHandler{
		client:         c,
		namespace:      namespace,
		kubeMode:       kubeMode,
		audit:          ac,
		store:          store,
		reg:            runtimes,
		defaultRuntime: defaultRuntime,
	}
	if a, ok := runtimes.Lookup("openclaw"); ok {
		if ad, ok := a.(*openclaw.Adapter); ok {
			h.openclawAdapter = ad
		}
	}
	if a, ok := runtimes.Lookup("hermes"); ok {
		if ad, ok := a.(*hermes.Adapter); ok {
			h.hermesAdapter = ad
		}
	}
	if a, ok := runtimes.Lookup("deepseek-harness"); ok {
		if ad, ok := a.(*deepseek.Adapter); ok {
			h.deepseekAdapter = ad
		}
	}
	if a, ok := runtimes.Lookup("pi"); ok {
		if ad, ok := a.(*pi.Adapter); ok {
			h.piAdapter = ad
		}
	}
	h.execBackend = func(ctx context.Context, _ string) (runtimeconfig.ExecBackend, error) {
		if reg == nil {
			return nil, errors.New("no worker backend available")
		}
		b := reg.DetectWorkerBackend(ctx)
		if b == nil {
			return nil, errors.New("no worker backend available")
		}
		eb, ok := b.(runtimeconfig.ExecBackend)
		if !ok {
			return nil, fmt.Errorf("worker backend %q does not support container exec", b.Name())
		}
		return eb, nil
	}
	h.nativeConfigPolicy = h
	return h
}

// --- scope ---------------------------------------------------------------

// memberScope validates the worker name, enforces embedded mode and team
// scope, and resolves the exec-capable backend. Mirrors codingCliScope:
// hidden resources are 404, never 403 .
func (h *MemberConfigHandler) memberScope(w http.ResponseWriter, r *http.Request, name string) (v1beta1.Worker, runtimeconfig.ExecBackend, bool) {
	var worker v1beta1.Worker
	if name == "" || !workerNamePattern.MatchString(name) {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required and must be a valid DNS label")
		return worker, nil, false
	}
	// Uniform 503 in non-embedded mode: the exec capability is
	// docker-backend only; a uniform answer keeps worker existence
	// unprobed.
	if h.kubeMode != "embedded" {
		httputil.WriteError(w, http.StatusServiceUnavailable, "worker config management requires embedded mode")
		return worker, nil, false
	}
	if err := h.getWorkerCR(r.Context(), name, &worker); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return worker, nil, false
		}
		writeK8sError(w, "get worker config", err)
		return worker, nil, false
	}
	// Standalone workers (no team) resolve to "" which TeamMatches rejects,
	// hiding them from team-scoped callers as 404.
	teamObj, _, _, err := findTeamMember(r.Context(), h.client, h.namespace, name)
	if err != nil {
		writeK8sError(w, "get worker config", err)
		return worker, nil, false
	}
	teamName := ""
	if teamObj != nil {
		teamName = teamObj.Name
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil &&
		(caller.Role == authpkg.RoleTeamLeader || caller.Role == authpkg.RoleHuman) {
		allowed := caller.TeamMatches(teamName)
		if !allowed && r.Method == http.MethodGet {
			allowed = caller.WorkerReadable(teamName, name)
		}
		if !allowed {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return worker, nil, false
		}
	}
	eb, err := h.execBackend(r.Context(), name)
	if err != nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "worker exec backend unavailable: "+err.Error())
		return worker, nil, false
	}
	return worker, eb, true
}

// managerFor resolves the worker's runtime through the controller's
// standard runtime resolution (backend.ResolveRuntime: an empty
// spec.runtime means the install default, normally qwenpaw — the same
// helper worker_controller uses, so a legacy worker whose container
// actually runs openclaw stays configurable) and returns the config
// manager of the registered adapter for that runtime. A resolved runtime
// with no wired manager is 409 runtime_unknown with the list of runtimes
// this handler actually serves — never a fallback adapter (writing to the
// wrong runtime is worse than refusing).
func (h *MemberConfigHandler) managerFor(w http.ResponseWriter, runtime string, eb runtimeconfig.ExecBackend) runtimeconfig.Manager {
	switch {
	case h.openclawAdapter != nil && runtime == h.openclawAdapter.Surface().Runtime:
		return openclaw.NewConfigManager(h.openclawAdapter, eb, h.store)
	case h.hermesAdapter != nil && runtime == h.hermesAdapter.Surface().Runtime:
		return hermes.NewConfigManager(h.hermesAdapter, eb, h.store)
	case h.deepseekAdapter != nil && runtime == h.deepseekAdapter.Surface().Runtime:
		// The runtime.yaml plane does not exec into the worker; the eb
		// parameter exists only for the shared Manager interface call
		// sites and is unused here.
		return deepseek.NewConfigManager(h.deepseekAdapter, h.store)
	case h.piAdapter != nil && runtime == h.piAdapter.Surface().Runtime:
		return pi.NewConfigManager(h.piAdapter, h.store)
	}
	httputil.WriteJSON(w, http.StatusConflict, map[string]any{
		"error":     "runtime_unknown",
		"runtime":   runtime,
		"supported": h.supportedRuntimes(),
	})
	return nil
}

// supportedRuntimes lists exactly the runtimes this handler can construct
// a config manager for. A 409 runtime_unknown response must offer what
// the write plane accepts — no more (the maintainer's original bug:
// hermes was listed while managerFor refused it) and no less.
func (h *MemberConfigHandler) supportedRuntimes() []string {
	var out []string
	if h.openclawAdapter != nil {
		out = append(out, h.openclawAdapter.Surface().Runtime)
	}
	if h.hermesAdapter != nil {
		out = append(out, h.hermesAdapter.Surface().Runtime)
	}
	if h.deepseekAdapter != nil {
		out = append(out, h.deepseekAdapter.Surface().Runtime)
	}
	if h.piAdapter != nil {
		out = append(out, h.piAdapter.Surface().Runtime)
	}
	sort.Strings(out)
	return out
}

// --- surface ---------------------------------------------------------------

// getSurface serves the runtime's static surface description. It is a
// runtime-level resource with no instance data: login only (no team
// scope), strongly cached with an ETag. The optional ?version= query is
// informational only — the surface ships with the binary, so the content
// is always this binary's.
func (h *MemberConfigHandler) getSurface(w http.ResponseWriter, r *http.Request) {
	runtime := r.PathValue("runtime")
	adapter, ok := h.reg.Lookup(runtime)
	if !ok {
		httputil.WriteJSON(w, http.StatusNotFound, map[string]any{
			"error":     "unknown runtime",
			"runtime":   runtime,
			"supported": h.reg.Runtimes(),
		})
		return
	}
	surface := adapter.Surface()
	etag := "\"" + surface.Runtime + "-" + surface.RuntimeVersion + "-" + surface.SurfaceVersion + "\""
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", etag)
	if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, surface)
}

// etagMatches implements the subset of RFC 9110 If-None-Match the
// controller needs: a comma-separated list compared against one ETag,
// plus the weak-comparison wildcard "*".
func etagMatches(ifNoneMatch, etag string) bool {
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		c := strings.TrimSpace(candidate)
		if c == "*" || c == etag {
			return true
		}
	}
	return false
}

// --- read / write / rollback -----------------------------------------------

func (h *MemberConfigHandler) getConfig(w http.ResponseWriter, r *http.Request) {
	worker, eb, ok := h.memberScope(w, r, r.PathValue("name"))
	if !ok {
		return
	}
	runtime := backend.ResolveRuntime(worker.Spec.Runtime, h.defaultRuntime)
	mgr := h.managerFor(w, runtime, eb)
	if mgr == nil {
		return
	}
	st, err := mgr.Read(r.Context(), worker.Name)
	if err != nil {
		writeConfigStoreError(w, "read worker config", err)
		return
	}
	normalizeConfigState(&st)
	applyConfigPendingRestart(&worker, &st)
	httputil.WriteJSON(w, http.StatusOK, st)
}

func (h *MemberConfigHandler) putConfig(w http.ResponseWriter, r *http.Request) {
	worker, eb, ok := h.memberScope(w, r, r.PathValue("name"))
	if !ok {
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	if caller != nil && caller.Role == authpkg.RoleTeamLeader {
		httputil.WriteError(w, http.StatusForbidden, "team leaders have read-only access to worker config")
		return
	}
	runtime := backend.ResolveRuntime(worker.Spec.Runtime, h.defaultRuntime)
	mgr := h.managerFor(w, runtime, eb)
	if mgr == nil {
		return
	}
	body, ok := readCodingCliBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Patch map[string]any `json:"patch"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "request body must be an object with a \"patch\" field: "+err.Error())
		return
	}
	if req.Patch == nil {
		httputil.WriteError(w, http.StatusBadRequest, `the "patch" object is required`)
		return
	}
	h.bindNativePolicy(mgr, caller, worker.Name, runtime)
	res, err := mgr.Write(r.Context(), worker.Name, req.Patch, r.URL.Query().Get("if-rev"))
	if err != nil {
		writeConfigStoreError(w, "write worker config", err)
		return
	}
	h.auditConfigWrite(r.Context(), worker.Name, "member_config_write", caller)
	log.FromContext(r.Context()).Info("worker member config updated",
		"worker", worker.Name, "rev", res.Rev, "actor", authzActor(caller))
	normalizeWriteResult(&res)
	if err := h.mirrorHeadlessRuntimeConfig(r.Context(), &worker, runtime, mgr, res.PendingRestart, req.Patch); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "config stored but worker projection mirror failed: "+err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, res)
}

func (h *MemberConfigHandler) rollbackConfig(w http.ResponseWriter, r *http.Request) {
	worker, eb, ok := h.memberScope(w, r, r.PathValue("name"))
	if !ok {
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	if caller != nil && caller.Role == authpkg.RoleTeamLeader {
		httputil.WriteError(w, http.StatusForbidden, "team leaders have read-only access to worker config")
		return
	}
	rev := r.URL.Query().Get("rev")
	if !openclaw.ValidRev(rev) {
		httputil.WriteError(w, http.StatusBadRequest, "rev must be a 64-char sha256 hex string")
		return
	}
	runtime := backend.ResolveRuntime(worker.Spec.Runtime, h.defaultRuntime)
	mgr := h.managerFor(w, runtime, eb)
	if mgr == nil {
		return
	}
	h.bindNativePolicy(mgr, caller, worker.Name, runtime)
	res, err := mgr.Rollback(r.Context(), worker.Name, rev)
	if err != nil {
		writeConfigStoreError(w, "rollback worker config", err)
		return
	}
	h.auditConfigWrite(r.Context(), worker.Name, "member_config_rollback", caller)
	log.FromContext(r.Context()).Info("worker member config rolled back",
		"worker", worker.Name, "rev", res.Rev, "actor", authzActor(caller))
	normalizeWriteResult(&res)
	if err := h.mirrorHeadlessRuntimeConfig(r.Context(), &worker, runtime, mgr, res.PendingRestart, nil); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "config restored but worker projection mirror failed: "+err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, res)
}

// --- native config policy seam ------------------------------------------------

// bindNativePolicy runs against the exact current/restored native documents,
// inside the manager's mutation lock, for both writes and rollback.
func (h *MemberConfigHandler) bindNativePolicy(mgr runtimeconfig.Manager, caller *authpkg.CallerIdentity, worker, runtime string) {
	if h.nativeConfigPolicy == nil {
		return
	}
	mgr.SetChangeValidator(func(ctx context.Context, current, next map[string]any) error {
		read := func(context.Context) (map[string]any, error) {
			if current == nil {
				return nil, errors.New("current native configuration cannot be parsed")
			}
			return current, nil
		}
		err := h.nativeConfigPolicy.CheckNativeWrite(ctx, caller, worker, runtime, next, read)
		if err == nil {
			return nil
		}
		var pe *NativeConfigPolicyError
		if errors.As(err, &pe) {
			return err
		}
		return &NativeConfigPolicyError{Code: "native_config_not_allowed", Message: err.Error()}
	})
}

// NativeConfigPolicy decides whether a caller may write a runtime's native
// configuration. The proposed document and current-value reader refer to
// the same locked mutation, including rollback. The production constructor installs the model-access policy.
type NativeConfigPolicy interface {
	CheckNativeWrite(ctx context.Context, caller *authpkg.CallerIdentity, worker, runtime string,
		patch map[string]any, readCurrent func(context.Context) (map[string]any, error)) error
}

// NativeConfigPolicyError carries a machine-readable code for 403 responses.
type NativeConfigPolicyError struct {
	Code    string
	Message string
	Status  int
}

func (e *NativeConfigPolicyError) Error() string { return e.Code + ": " + e.Message }

// --- errors / audit ---------------------------------------------------------

// writeConfigStoreError maps config-store errors to HTTP statuses
// (fail-closed: anything unexpected is an opaque 502, never a guessed
// success).
// normalizeConfigState enforces the JSON contract of the config responses:
// pendingRestart is declared string[] in the workbench types and is
// dereferenced unconditionally there, so a plane that never tracks
// restart-pending keys (deepseek-harness, pi) must yield [] rather than
// null. Applied server-side so every plane is covered.
func normalizeConfigState(st *runtimeconfig.ConfigState) {
	if st.PendingRestart == nil {
		st.PendingRestart = []string{}
	}
}

// normalizeWriteResult is the WriteResult-side half of normalizeConfigState.
func normalizeWriteResult(res *runtimeconfig.WriteResult) {
	if res.PendingRestart == nil {
		res.PendingRestart = []string{}
	}
}

func writeConfigStoreError(w http.ResponseWriter, op string, err error) {
	var (
		missing  *openclaw.ConfigFileMissingError
		stale    *openclaw.StaleRevisionError
		hStale   *hermes.StaleRevisionError
		unknown  *openclaw.UnknownFieldsError
		hUnknown *hermes.UnknownFieldsError
		nokeys   *openclaw.NoWritableKeysError
		hNoKeys  *hermes.NoWritableKeysError
		runtime  *openclaw.UnknownRuntimeError
		verr     *openclaw.ValidationError
		hVerr    *hermes.ValidationError
		policy   *NativeConfigPolicyError

		// Shared object-plane error types (deepseek-harness and pi
		// write the controller's runtime.yaml projection).
		sharedMissing *runtimeconfig.ConfigFileMissingError
		sharedStale   *runtimeconfig.StaleRevisionError
		sharedUnknown *runtimeconfig.UnknownFieldsError
		sharedNoKeys  *runtimeconfig.NoWritableKeysError
		sharedVerErr  *runtimeconfig.ValidationError
	)
	switch {
	case errors.As(err, &policy):
		status := policy.Status
		if status == 0 {
			status = http.StatusForbidden
		}
		httputil.WriteJSON(w, status, map[string]any{"error": policy.Code, "message": policy.Message})
	case errors.As(err, &missing):
		httputil.WriteError(w, http.StatusBadGateway, op+": "+err.Error())
	case errors.As(err, &stale):
		httputil.WriteJSON(w, http.StatusConflict, map[string]any{
			"error":    "stale_rev",
			"current":  stale.Current,
			"expected": stale.Expected,
		})
	case errors.As(err, &hStale):
		httputil.WriteJSON(w, http.StatusConflict, map[string]any{
			"error":    "stale_rev",
			"current":  hStale.Current,
			"expected": hStale.Expected,
		})
	case errors.As(err, &unknown):
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":  "unknown_field",
			"fields": unknown.Fields,
		})
	case errors.As(err, &hUnknown):
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":  "unknown_field",
			"fields": hUnknown.Fields,
		})
	case errors.As(err, &nokeys):
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":       "no_writable_keys",
			"unsupported": nokeys.Unsupported,
		})
	case errors.As(err, &hNoKeys):
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":       "no_writable_keys",
			"unsupported": hNoKeys.Unsupported,
		})
	case errors.As(err, &verr):
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":  "invalid_value",
			"key":    verr.Key,
			"detail": verr.Err.Error(),
		})
	case errors.As(err, &sharedMissing):
		httputil.WriteError(w, http.StatusBadGateway, op+": "+err.Error())
	case errors.As(err, &sharedStale):
		httputil.WriteJSON(w, http.StatusConflict, map[string]any{
			"error":    "stale_rev",
			"current":  sharedStale.Current,
			"expected": sharedStale.Expected,
		})
	case errors.As(err, &sharedUnknown):
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":  "unknown_field",
			"fields": sharedUnknown.Fields,
		})
	case errors.As(err, &sharedNoKeys):
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":       "no_writable_keys",
			"unsupported": sharedNoKeys.Unsupported,
		})
	case errors.As(err, &sharedVerErr):
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":  "invalid_value",
			"key":    sharedVerErr.Key,
			"detail": sharedVerErr.Err.Error(),
		})
	case errors.As(err, &hVerr):
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":  "invalid_value",
			"key":    hVerr.Key,
			"detail": hVerr.Err.Error(),
		})
	case errors.As(err, &runtime):
		httputil.WriteJSON(w, http.StatusConflict, map[string]any{
			"error":     "runtime_unknown",
			"runtime":   runtime.Runtime,
			"supported": runtime.Supported,
		})
	default:
		httputil.WriteError(w, http.StatusBadGateway, op+": "+err.Error())
	}
}

func (h *MemberConfigHandler) auditConfigWrite(ctx context.Context, worker, action string, caller *authpkg.CallerIdentity) {
	if h.audit == nil || caller == nil {
		return
	}
	h.audit.Record(ctx, audit.Event{
		Who:    caller.Username,
		Role:   caller.Role,
		Target: worker + "/config",
		Action: action,
	})
}

// --- headless runtime projection mirror -------------------------------------

// headlessRuntime reports whether the runtime's member config is the
// controller's own runtime.yaml projection (no worker exec). Those runtimes
// co-own the projection with the member/team reconcilers, which re-render it
// from the Worker spec: a config write has to be mirrored onto the Worker
// resource or the next reconcile silently restores the pre-write values.
func headlessRuntime(runtime string) bool {
	return runtime == backend.RuntimeDeepSeekHarness || runtime == backend.RuntimePI
}

// configPendingRestart is the persisted form of a write's applies=restart
// keys. The config GET surfaces them (as pendingRestart + applied=pending)
// until the restart endpoint clears the marker: container start is the point
// where the runtime re-reads runtime.yaml.
type configPendingRestart struct {
	Keys []string `json:"keys"`
	At   string   `json:"at"`
}

// applyConfigPendingRestart overlays the persisted marker on a config read.
func applyConfigPendingRestart(worker *v1beta1.Worker, st *runtimeconfig.ConfigState) {
	if worker == nil || st == nil {
		return
	}
	raw := strings.TrimSpace(worker.GetAnnotations()[v1beta1.AnnotationConfigPendingRestart])
	if raw == "" {
		return
	}
	var marker configPendingRestart
	if err := json.Unmarshal([]byte(raw), &marker); err != nil || len(marker.Keys) == 0 {
		return
	}
	st.PendingRestart = mergePendingRestartKeys(st.PendingRestart, marker.Keys)
	if st.Applied == runtimeconfig.StateApplied {
		st.Applied = runtimeconfig.StatePending
	}
}

func mergePendingRestartKeys(existing, extra []string) []string {
	seen := make(map[string]bool, len(existing)+len(extra))
	out := make([]string, 0, len(existing)+len(extra))
	for _, key := range append(append([]string{}, existing...), extra...) {
		key = strings.TrimSpace(key)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// mirrorHeadlessRuntimeConfig projects a headless-runtime config write onto
// the Worker resource: model.model -> spec.model, an explicitly written
// model.baseUrl -> the model-gateway-url annotation (honoured by the
// member/team config render; unrelated writes leave it alone), MCP servers ->
// spec.mcpServers, runtime/model env mirrors, and the pending-restart marker
// for the keys the running container has not consumed yet. Runtimes whose
// config lives inside the worker are untouched.
func (h *MemberConfigHandler) mirrorHeadlessRuntimeConfig(ctx context.Context, worker *v1beta1.Worker, runtime string, mgr runtimeconfig.Manager, pending []string, patch map[string]any) error {
	if !headlessRuntime(runtime) || worker == nil || mgr == nil {
		return nil
	}
	st, err := mgr.Read(ctx, worker.Name)
	if err != nil {
		return fmt.Errorf("read back worker config: %w", err)
	}
	model := nestedConfigString(st.Values, "model", "model")
	annotations := make(map[string]string, len(worker.GetAnnotations())+2)
	for k, v := range worker.GetAnnotations() {
		annotations[k] = v
	}
	changed := false
	if model != "" && worker.Spec.Model != model {
		worker.Spec.Model = model
		changed = true
	}
	// The model-gateway-url annotation is an explicit per-worker override on
	// top of the provider route the Controller resolves for the member. Only a
	// patch that actually touches model.baseUrl may set or clear it: an
	// unrelated runtime-config write must not pin the current gateway URL or a
	// later provider change in the unified model selector stops working. On
	// rollback (patch nil) the restored document is authoritative.
	baseURL := annotations[v1beta1.AnnotationModelGatewayURL]
	if patch == nil {
		baseURL = nestedConfigString(st.Values, "model", "baseUrl")
	} else if value, ok := configPatchString(patch, "model.baseUrl"); ok {
		baseURL = value
	}
	if baseURL != annotations[v1beta1.AnnotationModelGatewayURL] {
		if baseURL == "" {
			delete(annotations, v1beta1.AnnotationModelGatewayURL)
		} else {
			annotations[v1beta1.AnnotationModelGatewayURL] = baseURL
		}
		changed = true
	}
	// DSH prompt overlay: reconcile renders desired.inlineConfig from the Worker
	// spec identity/soul/agents, so mirror the written values there.
	if runtime == backend.RuntimeDeepSeekHarness {
		// The read-back drops empty strings, so an explicit clear can only be
		// seen in the submitted patch; fall back to the stored projection.
		prompt := []struct {
			key   string
			apply func(string)
			spec  string
		}{
			{"prompt.identity", func(v string) { worker.Spec.Identity = v }, worker.Spec.Identity},
			{"prompt.soul", func(v string) { worker.Spec.Soul = v }, worker.Spec.Soul},
			{"prompt.agents", func(v string) { worker.Spec.Agents = v }, worker.Spec.Agents},
		}
		for _, field := range prompt {
			value := field.spec
			if v, ok := configPatchString(patch, field.key); ok {
				value = v
			} else {
				value = nestedConfigString(st.Values, "prompt", strings.TrimPrefix(field.key, "prompt."))
			}
			if value != field.spec {
				field.apply(value)
				changed = true
			}
		}
		// Heartbeat / autonomous checks: the worker health loop reads the
		// controller fields, so mirror the written flag onto the Worker spec.
		hb := false
		if worker.Spec.LlmHeartbeatEnabled != nil {
			hb = *worker.Spec.LlmHeartbeatEnabled
		}
		next := hb
		if v, ok := configPatchBool(patch, "heartbeat.enabled"); ok {
			next = v
		} else if v, ok := nestedConfigBool(st.Values, "heartbeat", "enabled"); ok {
			next = v
		}
		if worker.Spec.LlmHeartbeatEnabled == nil || *worker.Spec.LlmHeartbeatEnabled != next {
			value := next
			worker.Spec.LlmHeartbeatEnabled = &value
			changed = true
		}
		// DSH turn timeout: the Matrix bridge enforces a timeout only when the
		// Worker env carries it (scripts/matrix_bridge.py reads
		// AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS). Mirror the stored runtime value so
		// it survives reconciles; documents written before this field existed get
		// the 1800s default instead of running without a timeout.
		timeoutSeconds := 1800
		if v, ok := nestedConfigNumber(st.Values, "runtime", "turnTimeoutSeconds"); ok {
			timeoutSeconds = v
		}
		if timeoutSeconds < 60 {
			timeoutSeconds = 60
		}
		env := worker.Spec.Env
		if env == nil {
			env = map[string]string{}
		}
		timeoutValue := strconv.Itoa(timeoutSeconds)
		if env["AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS"] != timeoutValue {
			env["AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS"] = timeoutValue
			changed = true
		}
		// v11: output budget and wire family are consumed by the adapter patch
		// layer from the container env; mirror the written values so a reconcile
		// cannot drop them.
		maxTokens := runtimeconfig.DefaultModelMaxTokens
		if v, ok := nestedConfigNumber(st.Values, "model", "maxTokens"); ok {
			maxTokens = v
		}
		if maxTokens < 1 {
			maxTokens = 1
		}
		maxTokensValue := strconv.Itoa(maxTokens)
		if env["AGENTTEAMS_MODEL_MAX_TOKENS"] != maxTokensValue {
			env["AGENTTEAMS_MODEL_MAX_TOKENS"] = maxTokensValue
			changed = true
		}
		wire := normalizeDSHModelWire(nestedConfigString(st.Values, "model", "wire"))
		if env["DSH_MODEL_API"] != wire {
			env["DSH_MODEL_API"] = wire
			changed = true
		}
		worker.Spec.Env = env
	}
	// Pi runtime limits: the bridge environment is the durable carrier (the
	// bridge also reads desired.pi from runtime.yaml at start; the env entries
	// survive a reconcile that re-renders the document from the Worker spec).
	if runtime == backend.RuntimePI {
		limits := []struct {
			env     string
			key     string
			minimum int
		}{
			{"AGENTTEAMS_PI_MAX_ROOM_PROCESSES", "maxRoomProcesses", 1},
			{"AGENTTEAMS_PI_IDLE_REAP_MINUTES", "idleReapMinutes", 1},
			{"AGENTTEAMS_PI_TURN_TIMEOUT_SECONDS", "turnTimeoutSeconds", 60},
			{"AGENTTEAMS_PI_MIRROR_INTERVAL_SECONDS", "mirrorIntervalSeconds", 5},
		}
		env := worker.Spec.Env
		if env == nil {
			env = map[string]string{}
		}
		for _, limit := range limits {
			number, ok := nestedConfigNumber(st.Values, "runtime", limit.key)
			if !ok {
				continue
			}
			if number < limit.minimum {
				number = limit.minimum
			}
			value := strconv.Itoa(number)
			if env[limit.env] != value {
				env[limit.env] = value
				changed = true
			}
		}
		// v8: model wire and output budget are read back from the Worker env so
		// reconcile can rebuild desired.model without relying on the previous
		// document. The model catalog carries the context-window default, and
		// the surface override/reasoning flag survive through the document.
		wire := runtimeconfig.DefaultModelWire
		if raw := nestedConfigString(st.Values, "model", "wire"); raw == "openai-responses" {
			wire = raw
		}
		if env["AGENTTEAMS_PI_MODEL_WIRE"] != wire {
			env["AGENTTEAMS_PI_MODEL_WIRE"] = wire
			changed = true
		}
		maxTokens := runtimeconfig.DefaultModelMaxTokens
		if number, ok := nestedConfigNumber(st.Values, "model", "maxTokens"); ok && number > 0 {
			maxTokens = number
		}
		maxTokensValue := strconv.Itoa(maxTokens)
		if env["AGENTTEAMS_MODEL_MAX_TOKENS"] != maxTokensValue {
			env["AGENTTEAMS_MODEL_MAX_TOKENS"] = maxTokensValue
			changed = true
		}
		if number, ok := nestedConfigNumber(st.Values, "runtime", "packageOpTimeoutSeconds"); ok && number > 0 {
			value := strconv.Itoa(number)
			if env["AGENTTEAMS_PI_PACKAGE_OP_TIMEOUT_SECONDS"] != value {
				env["AGENTTEAMS_PI_PACKAGE_OP_TIMEOUT_SECONDS"] = value
				changed = true
			}
		} else if _, exists := env["AGENTTEAMS_PI_PACKAGE_OP_TIMEOUT_SECONDS"]; exists {
			delete(env, "AGENTTEAMS_PI_PACKAGE_OP_TIMEOUT_SECONDS")
			changed = true
		}
		worker.Spec.Env = env
	}
	// DSH assigned MCP servers: the image adapter registers desired.mcpServers at
	// worker start, and the reconcile renders that projection from the Worker
	// spec, so mirror the written object onto spec.mcpServers (durable).
	if runtime == backend.RuntimeDeepSeekHarness || runtime == backend.RuntimePI {
		servers, ok := mcpServersFromPatch(patch)
		if !ok && patch == nil {
			// Rollback: the restored document is authoritative, so refresh the
			// Worker spec from the projected values; an absent mcp.servers in the
			// restored document means the servers were cleared.
			servers, ok = mcpServersFromValues(st.Values)
			if !ok {
				servers, ok = []v1beta1.MCPServer{}, true
			}
		}
		if ok && !mcpServersEqual(worker.Spec.McpServers, servers) {
			worker.Spec.McpServers = servers
			changed = true
		}
	}
	// DSH enabled skills: the image installs the assigned skills at worker start
	// (prepare-skills.js reads desired.skills, rendered from the Worker spec), so
	// mirror the written list onto spec.skills and refresh it on rollback.
	if runtime == backend.RuntimeDeepSeekHarness {
		names, ok := skillNamesFromPatch(patch)
		if !ok && patch == nil {
			names, ok = skillNamesFromValues(st.Values)
			if !ok {
				names, ok = []string{}, true
			}
		}
		if ok && !stringSlicesEqual(worker.Spec.Skills, names) {
			worker.Spec.Skills = names
			changed = true
		}
	}
	payload, err := json.Marshal(configPendingRestart{
		Keys: mergePendingRestartKeys(nil, pending),
		At:   time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return fmt.Errorf("encode pending-restart marker: %w", err)
	}
	if annotations[v1beta1.AnnotationConfigPendingRestart] != string(payload) {
		annotations[v1beta1.AnnotationConfigPendingRestart] = string(payload)
		changed = true
	}
	if !changed {
		return nil
	}
	worker.SetAnnotations(annotations)
	if err := h.client.Update(ctx, worker); err != nil {
		return fmt.Errorf("update worker projection: %w", err)
	}
	return nil
}

// nestedConfigString resolves a dotted path inside the projected values map.
func nestedConfigString(values map[string]any, path ...string) string {
	var current any = values
	for _, segment := range path {
		m, ok := current.(map[string]any)
		if !ok {
			return ""
		}
		current = m[segment]
	}
	s, _ := current.(string)
	return strings.TrimSpace(s)
}

// nestedConfigNumber resolves an integer at a dotted path inside the projected
// values map (JSON decoding yields float64; YAML ints stay int).
func nestedConfigNumber(values map[string]any, path ...string) (int, bool) {
	var current any = values
	for _, segment := range path {
		m, ok := current.(map[string]any)
		if !ok {
			return 0, false
		}
		current = m[segment]
	}
	switch v := current.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		number := int(v)
		return number, true
	default:
		return 0, false
	}
}

// mcpServersFromPatch extracts an explicitly submitted mcp.servers value
// (object keyed by name, or a list) from the patch. ok=false means the patch
// does not touch the key.
func mcpServersFromPatch(patch map[string]any) ([]v1beta1.MCPServer, bool) {
	if patch == nil {
		return nil, false
	}
	value, present := patch["mcp.servers"]
	if !present {
		if mcp, ok := patch["mcp"].(map[string]any); ok {
			value, present = mcp["servers"]
		}
	}
	if !present {
		return nil, false
	}
	servers := make([]v1beta1.MCPServer, 0)
	switch v := value.(type) {
	case map[string]any:
		names := make([]string, 0, len(v))
		for name := range v {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			entry, ok := v[name].(map[string]any)
			if !ok {
				continue
			}
			server, ok := mcpServerFromEntry(name, entry)
			if !ok {
				continue
			}
			servers = append(servers, server)
		}
	case []any:
		for _, item := range v {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := entry["name"].(string)
			server, ok := mcpServerFromEntry(name, entry)
			if !ok {
				continue
			}
			servers = append(servers, server)
		}
	case nil:
		// explicit clear
	default:
		return nil, false
	}
	return servers, true
}

// mcpServersFromValues converts the projected values object
// (values.mcp.servers keyed by name) to the Worker spec shape. ok=false means
// the projection does not carry an mcp.servers value at all.
func mcpServersFromValues(values map[string]any) ([]v1beta1.MCPServer, bool) {
	mcp, ok := values["mcp"].(map[string]any)
	if !ok {
		return nil, false
	}
	raw, present := mcp["servers"]
	if !present {
		return nil, false
	}
	servers := make([]v1beta1.MCPServer, 0)
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	names := make([]string, 0, len(object))
	for name := range object {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entry, ok := object[name].(map[string]any)
		if !ok {
			continue
		}
		server, ok := mcpServerFromEntry(name, entry)
		if !ok {
			continue
		}
		servers = append(servers, server)
	}
	return servers, true
}

// mcpServerFromEntry converts one projected mcp.servers entry
// (name -> {url, transport?, approvals?}) into the Worker spec shape.
func mcpServerFromEntry(name string, entry map[string]any) (v1beta1.MCPServer, bool) {
	rawURL, _ := entry["url"].(string)
	if strings.TrimSpace(name) == "" || strings.TrimSpace(rawURL) == "" {
		return v1beta1.MCPServer{}, false
	}
	server := v1beta1.MCPServer{Name: name, URL: rawURL}
	if transport, ok := entry["transport"].(string); ok && strings.TrimSpace(transport) != "" {
		server.Transport = transport
	}
	if approvals, ok := entry["approvals"].(map[string]any); ok {
		tools, _ := approvals["tools"].(string)
		mode, _ := approvals["mode"].(string)
		if tools != "" || mode != "" {
			server.Approvals = &v1beta1.MCPApprovals{Tools: tools, Mode: mode}
		}
	}
	return server, true
}

// skillNamesFromPatch extracts an explicitly submitted skills list. ok=false
// means the patch does not touch the key.
func skillNamesFromPatch(patch map[string]any) ([]string, bool) {
	if patch == nil {
		return nil, false
	}
	value, present := patch["skills"]
	if !present {
		return nil, false
	}
	return stringListFromValue(value)
}

// skillNamesFromValues reads the projected skills list (values.skills).
func skillNamesFromValues(values map[string]any) ([]string, bool) {
	raw, present := values["skills"]
	if !present {
		return nil, false
	}
	return stringListFromValue(raw)
}

// stringListFromValue converts a JSON/YAML string list to the Worker spec shape.
func stringListFromValue(value any) ([]string, bool) {
	items, ok := value.([]any)
	if !ok {
		if list, ok := value.([]string); ok {
			return list, true
		}
		return nil, false
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		name, ok := item.(string)
		if !ok {
			continue
		}
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			names = append(names, trimmed)
		}
	}
	return names, true
}

// stringSlicesEqual compares two string lists element-wise.
func stringSlicesEqual(current, next []string) bool {
	if len(current) != len(next) {
		return false
	}
	for i := range current {
		if current[i] != next[i] {
			return false
		}
	}
	return true
}

// mcpServersEqual compares the projected Worker list with a submitted one.
func mcpServersEqual(current, next []v1beta1.MCPServer) bool {
	if len(current) != len(next) {
		return false
	}
	for i := range current {
		if current[i].Name != next[i].Name || current[i].URL != next[i].URL || current[i].Transport != next[i].Transport {
			return false
		}
		if (current[i].Approvals == nil) != (next[i].Approvals == nil) {
			return false
		}
		if current[i].Approvals != nil && *current[i].Approvals != *next[i].Approvals {
			return false
		}
	}
	return true
}

// configPatchString resolves a dotted key from the submitted patch (dotted or
// nested form). present=false means the patch does not touch the key, so the
// caller falls back to the stored projection.
func configPatchString(patch map[string]any, dotted string) (string, bool) {
	if patch == nil {
		return "", false
	}
	if v, ok := patch[dotted].(string); ok {
		return strings.TrimSpace(v), true
	}
	var current any = patch
	for _, segment := range strings.Split(dotted, ".") {
		m, ok := current.(map[string]any)
		if !ok {
			return "", false
		}
		current, ok = m[segment]
		if !ok {
			return "", false
		}
	}
	v, ok := current.(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(v), true
}

// nestedConfigBool resolves a bool at a dotted path inside the projected values map.
func nestedConfigBool(values map[string]any, path ...string) (bool, bool) {
	var current any = values
	for _, segment := range path {
		m, ok := current.(map[string]any)
		if !ok {
			return false, false
		}
		current = m[segment]
	}
	v, ok := current.(bool)
	return v, ok
}

// configPatchBool resolves a dotted bool key from the submitted patch.
func configPatchBool(patch map[string]any, dotted string) (bool, bool) {
	if patch == nil {
		return false, false
	}
	var current any = patch
	for _, segment := range strings.Split(dotted, ".") {
		m, ok := current.(map[string]any)
		if !ok {
			return false, false
		}
		current, ok = m[segment]
		if !ok {
			return false, false
		}
	}
	v, ok := current.(bool)
	return v, ok
}

// normalizeDSHModelWire maps the canonical wire family onto the env value the
// DSH adapter patch compares against: openai-responses selects the Responses
// path; every completions/legacy value selects chat-completions.
func normalizeDSHModelWire(raw string) string {
	switch strings.TrimSpace(raw) {
	case "openai-responses":
		return "openai-responses"
	default:
		return runtimeconfig.DefaultModelWire
	}
}
