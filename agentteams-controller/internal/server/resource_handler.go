package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/secureenv"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// k8sUpdateMaxRetries is the max attempts for Get→patch spec→Update against
// optimistic locking conflicts when the controller updates status between Get and Update.
const k8sUpdateMaxRetries = 3

// ResourceHandler handles declarative CRUD operations on CRs.
//
// Team CRs reference independently managed Worker CRs. Worker CRUD always
// operates on Worker CRs; Team CRUD only owns membership and coordination.
type ResourceHandler struct {
	workerEnvBuilder     *service.WorkerEnvBuilder
	client               client.Client
	namespace            string
	backend              *backend.Registry
	passwordResetter     humanPasswordResetter
	passwordResetEnabled bool
	authCache            interface{ InvalidateCache() }
	// oss backs object-storage-backed read surfaces (the shared MCP
	// registry). Nil in embedded mode without MinIO: the affected endpoints
	// then report the shared half as unavailable instead of failing.
	oss oss.StorageClient

	// remeReplayer wires new DSH workers to their platform ReMe agent
	// endpoint at creation time (doc 10 §5.3); nil when the deployment
	// has no service URL + internal token + object store.
	remeReplayer *ReMeReplayer

	defaultWorkerRuntime  string
	defaultManagerRuntime string
	defaultWorkerModel    string
	modelBindingValidator gateway.ModelBindingValidator
	promptOrigin          promptOriginVerifier

	// controllerName is stamped as agentteams.io/controller on every CR this
	// handler creates, overwriting any value supplied by the client. This
	// enforces that HTTP-created resources always belong to the serving
	// controller instance, regardless of what the caller attempts to set.
	// Empty string means no enforcement (embedded mode).
	controllerName string

	// apiReader reads CRs straight from the API server rather than the
	// informer cache. Write-path reference validation must use it: an
	// `agt apply` can create a Worker and then the Team naming it in
	// immediate succession, and the cache — label-scoped and populated by a
	// watch round-trip — may not hold the new Worker yet, which would fail
	// the Team with "referenced Worker ... does not exist". Nil falls back to
	// the cached client (embedded mode / tests).
	apiReader client.Reader

	// audit records sensitive-surface events (#1220 §8); nil disables the
	// durable layer (tests).
	audit *audit.Client

	// externalAgents is the R3 ExternalAgent persistence/scope backend shared
	// with the server (nil keeps the CR-backed lookup over apiReader/client).
	externalAgents authpkg.ExternalAgentLookup

	// modelAccessTables is the service-owned ModelAccessTable read face used
	// by the controller's indirect grant resolution (R3-1). Non-nil while
	// AGENTTEAMS_SERVICE_MODEL_ACCESS_TABLE_CUTOVER is on; nil keeps the
	// legacy ModelAccessTable CRD read (rollback path).
	modelAccessTables authpkg.ModelAccessTableLookup

	// matReader is the R3-2 P5 service-first read face for the
	// List/GetModelAccessTable handlers. Non-nil when ServiceURL +
	// internal token are set (independent of the cutover flag); nil keeps
	// the CRD read. Writes (Create/Update/Delete) stay on the CRD.
	matReader authpkg.ModelAccessTableLookup

	// serviceResourceReader reads res.* documents from the service
	// internal face (R3-2 P5). Non-nil while AGENTTEAMS_SERVICE_URL +
	// AGENTTEAMS_INTERNAL_TOKEN are set; nil keeps the CR read fallback.
	serviceResourceReader *ServiceResourceReader
}

// NewResourceHandler creates a handler. backend may be nil, in which case
// runtime status is omitted from synthetic team member responses.
// controllerName, when non-empty, is force-stamped as agentteams.io/controller
// on every CR this handler creates so HTTP-created resources cannot escape
// the serving controller instance's cache scope.
func NewResourceHandler(c client.Client, namespace string, b *backend.Registry, controllerName string, a *audit.Client) *ResourceHandler {
	return &ResourceHandler{
		client:         c,
		namespace:      namespace,
		backend:        b,
		controllerName: controllerName,
		audit:          a,
	}
}

// WithOSS attaches the object-storage client used by object-storage-backed
// read surfaces (the shared MCP registry in ListMCPServers). Returns the
// receiver for chaining; a nil argument leaves the shared half unavailable.
func (h *ResourceHandler) WithOSS(store oss.StorageClient) *ResourceHandler {
	h.oss = store
	return h
}

// WithAPIReader attaches the direct (uncached) reader the write-path
// reference validators use — see the apiReader field. Returns the receiver
// for chaining; nil keeps the cached client.
func (h *ResourceHandler) WithAPIReader(reader client.Reader) *ResourceHandler {
	h.apiReader = reader
	return h
}

// referenceReader is the read path for references validated while writing:
// the API server (authoritative for a create the same request chain just
// completed) rather than the lagging informer cache. It deliberately does
// not go through the service internal read face (R3-2 P5): write-precondition
// reads need API-server freshness plus the controller-label scope guard in
// referenceOutOfScope, and the service Worker projection omits labels.
func (h *ResourceHandler) referenceReader() client.Reader {
	if h.apiReader != nil {
		return h.apiReader
	}
	return h.client
}

// externalAgentLookup returns the configured EA lookup (service-backed in R3)
// or a CR-backed lookup over this handler's reference reader.
func (h *ResourceHandler) externalAgentLookup() authpkg.ExternalAgentLookup {
	if h.externalAgents != nil {
		return h.externalAgents
	}
	return authpkg.NewCRExternalAgentLookup(h.referenceReader(), h.namespace)
}

// referenceOutOfScope reports whether a reference read through the DIRECT
// reader must still count as missing. The informer caches are built with an
// agentteams.io/controller=<controllerName> selector (incluster mode), so a
// cached read cannot see another controller instance's object; the direct
// reader bypasses that selector, so the scope is re-applied here. Only the
// direct path needs the guard — a cached read already carries the selector —
// and embedded mode (empty controllerName) has no scope at all.
func (h *ResourceHandler) referenceOutOfScope(labels map[string]string) bool {
	if h.apiReader == nil || h.controllerName == "" {
		return false
	}
	return labels[v1beta1.LabelController] != h.controllerName
}

// stampControllerLabel force-writes the controller ownership label on meta.
// Callers invoke this on every Create path so the HTTP API cannot be used
// to produce CRs that escape the owning controller's cache scope.
func (h *ResourceHandler) stampControllerLabel(meta *metav1.ObjectMeta) {
	if h.controllerName == "" {
		return
	}
	if meta.Labels == nil {
		meta.Labels = map[string]string{}
	}
	meta.Labels[v1beta1.LabelController] = h.controllerName
}

// --- Workers ---

func (h *ResourceHandler) CreateWorker(w http.ResponseWriter, r *http.Request) {
	var req CreateWorkerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}

	if req.IdleTimeout != nil && !validateWorkerIdleTimeout(w, r, *req.IdleTimeout) {
		return
	}
	if !h.validateWorkerEnvRequest(w, r, req.Env) {
		return
	}
	if req.AutonomousChecksEnabled != nil {
		if req.LlmHeartbeatEnabled != nil && *req.AutonomousChecksEnabled != *req.LlmHeartbeatEnabled {
			httputil.WriteError(w, http.StatusBadRequest, "autonomousChecksEnabled and llmHeartbeatEnabled disagree")
			return
		}
		req.LlmHeartbeatEnabled = req.AutonomousChecksEnabled
	}
	if req.LlmHeartbeatEnabled != nil && !canManageWorkerEnv(r) {
		httputil.WriteError(w, http.StatusForbidden, "only Manager or platform Admin can change autonomous checks")
		return
	}

	// containerManaged default is true (controller manages container).
	containerManaged := true
	if req.ContainerManaged != nil {
		containerManaged = *req.ContainerManaged
	}
	runtime := backend.ResolveRuntime(req.Runtime, h.defaultWorkerRuntime)
	if strings.EqualFold(runtime, backend.RuntimeCopaw) {
		httputil.WriteError(w, http.StatusBadRequest,
			"runtime \"copaw\" is deprecated and no longer offered for new workers; "+
				"use \"qwenpaw\" for new workers (existing CoPaw workers keep working "+
				"and can be migrated to QwenPaw — see issue #1310)")
		return
	}
	if !validateNativeSelection(w, runtime, req.NativeModel, req.NativeEffort) {
		return
	}
	if backend.IsSubscription(runtime) {
		if req.Model != "" || req.ModelProvider != "" || req.SubagentModel != "" {
			httputil.WriteError(w, http.StatusBadRequest, "subscription uses native account authorization; omit gateway model settings")
			return
		}
	} else if strings.TrimSpace(req.Model) == "" {
		req.Model = h.defaultWorkerModel
	}
	if req.LlmHeartbeatEnabled != nil && !backend.SupportsAutonomousChecks(runtime) {
		httputil.WriteError(w, http.StatusBadRequest, "this runtime does not support autonomous checks")
		return
	}

	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      req.Name,
			Namespace: h.namespace,
		},
		Spec: v1beta1.WorkerSpec{
			LlmHeartbeatEnabled:          req.LlmHeartbeatEnabled,
			Env:                          req.Env,
			Model:                        req.Model,
			SubagentModel:                req.SubagentModel,
			LlmStreamFirstContentTimeout: req.LlmStreamFirstContentTimeout,
			LlmStreamIdleTimeout:         req.LlmStreamIdleTimeout,
			IdleTimeout:                  workerIdlePolicy(req.IdleTimeout),
			LlmMaxRetries:                req.LlmMaxRetries,
			LlmBackoffBase:               req.LlmBackoffBase,
			LlmBackoffCap:                req.LlmBackoffCap,
			LlmMaxConcurrent:             req.LlmMaxConcurrent,
			LlmMaxQpm:                    req.LlmMaxQpm,
			LlmRateLimitPause:            req.LlmRateLimitPause,
			LlmRateLimitJitter:           req.LlmRateLimitJitter,
			LlmAcquireTimeout:            req.LlmAcquireTimeout,
			ModelProvider:                req.ModelProvider,
			NativeModel:                  req.NativeModel,
			NativeEffort:                 req.NativeEffort,
			WorkerName:                   req.WorkerName,
			Runtime:                      runtime,
			Image:                        req.Image,
			Identity:                     req.Identity,
			Soul:                         req.Soul,
			Agents:                       req.Agents,
			Skills:                       req.Skills,
			ApprovalMode:                 req.ApprovalMode,
			McpServers:                   req.McpServers,
			Package:                      req.Package,
			Expose:                       req.Expose,
			ChannelPolicy:                req.ChannelPolicy,
			Resources:                    req.Resources,
			ContainerManaged:             &containerManaged,
			State:                        req.State,
		},
	}

	// Team leaders cannot create infrastructure resources; Manager/Admin owns
	// Worker creation and Team leaders only coordinate assigned members.
	caller := authpkg.CallerFromContext(r.Context())
	if caller != nil && caller.Role == authpkg.RoleTeamLeader {
		httputil.WriteError(w, http.StatusConflict, "team leaders cannot create Worker resources")
		return
	}
	if !h.checkModelBinding(w, r.Context(), worker.Spec.ModelProvider, worker.Spec.Model) {
		return
	}
	// Create-grant: an L1 create carries the chosen model into the worker's
	// implicit grant list before the object exists. An L2 creator granted
	// canCreateWorkers also receives the implicit grant so the new worker is
	// usable; model-access validation remains the Human grant table's
	// responsibility.
	if caller != nil &&
		(caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleManager ||
			(caller.Role == authpkg.RoleHuman && caller.CanCreateWorkers)) &&
		worker.Spec.Model != "" {
		h.appendModelGrant(r.Context(), worker, worker.Spec.ModelProvider, worker.Spec.Model)
	}
	if !validApprovalMode(worker.Spec.ApprovalMode) {
		httputil.WriteError(w, http.StatusBadRequest, "approvalMode must be ask or allow")
		return
	}
	if err := validateMCPApprovals(worker.Spec.McpServers); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if caller != nil && caller.Role == authpkg.RoleHuman && caller.HumanPermissionLevel == 2 {
		if !caller.CanCreateWorkers {
			httputil.WriteError(w, http.StatusForbidden, "L2 human is not allowed to create workers")
			return
		}
		if err := h.checkL2CreateQuota(r.Context(), caller, "worker", caller.MaxWorkers); err != nil {
			httputil.WriteError(w, http.StatusForbidden, err.Error())
			return
		}
		if worker.Labels == nil {
			worker.Labels = map[string]string{}
		}
		worker.Labels[labelCreatedBy] = caller.Username
	}
	h.stampControllerLabel(&worker.ObjectMeta)

	// ReMe replay injection (doc 10 §5.3): merge the reme-memory loader
	// entry into the worker's durable profile-patch object BEFORE the
	// container is created, so the DSH entrypoint hydration picks it up
	// on first start and every later recreation replays it. Strictly
	// best-effort: a ReMe/service outage never blocks worker creation.
	if h.remeReplayer != nil {
		wiring, err := h.remeReplayer.EnsureWiring(r.Context(), req.Name, worker.Spec.Runtime)
		if err != nil {
			log.Printf("[reme-replay] worker %s: %v", req.Name, err)
		} else {
			ApplyPiReMeWiring(worker, wiring)
		}
	}

	if err := h.client.Create(r.Context(), worker); err != nil {
		writeK8sError(w, "create worker", err)
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, workerToResponse(worker))
}

func (h *ResourceHandler) GetWorker(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}

	var worker v1beta1.Worker
	err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker)
	switch {
	case err == nil:
		resp := workerToResponse(&worker)
		if !canManageWorkerEnv(r) {
			resp.Env = nil
			resp.EnvEditable = false
			stripWorkerMCPHeaders(&resp)
		}
		if team, member, ok, terr := findTeamMember(r.Context(), h.client, h.namespace, name); terr != nil {
			writeK8sError(w, "get worker", terr)
			return
		} else if ok {
			applyTeamMember(&resp, team, member, worker.Spec.LlmHeartbeatEnabled)
		}
		// Scoped readers (team leaders or humans) may only fetch workers in
		// the teams they control; L3 (worker-scoped) humans may additionally
		// fetch exactly their assigned workers (standalone or team members).
		// return 404 (not 403) so scoped callers cannot probe worker
		// existence by name — consistent with the project enumeration fix
		// .
		caller := authpkg.CallerFromContext(r.Context())
		if caller != nil &&
			(caller.Role == authpkg.RoleTeamLeader || caller.Role == authpkg.RoleHuman || caller.Role == authpkg.RoleExternalAgent) &&
			!caller.WorkerReadable(resp.Team, name) {
			httputil.WriteError(w, http.StatusNotFound, "get worker: not found")
			return
		}
		// Expose names only on the privileged detail endpoint, never as editable env.
		if resp.EnvEditable && worker.Spec.SecureEnvRevision != "" {
			secret, err := secureenv.Read(r.Context(), h.client, worker.Namespace, worker.Name, worker.UID, worker.Spec.SecureEnvRevision)
			if err != nil {
				resp.SecureEnvUnavailable = true
			} else {
				for name := range secret.Data {
					resp.SecureEnvKeys = append(resp.SecureEnvKeys, name)
				}
				sort.Strings(resp.SecureEnvKeys)
			}
		}
		// L3 (worker-scoped) readers never receive plaintext credentials:
		// scrub the MCP endpoint URLs before the response leaves the server.
		// Other callers get the verbatim spec.
		if caller != nil && (caller.IsWorkerScoped() || caller.Role == authpkg.RoleExternalAgent) {
			sanitizeWorkerResponseForL3(&resp)
		}
		httputil.WriteJSON(w, http.StatusOK, resp)
		return
	case !apierrors.IsNotFound(err):
		writeK8sError(w, "get worker", err)
		return
	}

	httputil.WriteError(w, http.StatusNotFound, "get worker: not found")
}

// teamMemberHit is one entry of the per-request team index built by
// teamMemberIndex: the first team (in list order) that references a
// worker, and that worker's member ref within it — findTeamMember's
// first-hit result, precomputed from a single Team list (issue #1475).
type teamMemberHit struct {
	team   *v1beta1.Team
	member string
}

// teamMemberIndex builds the per-request workerName -> first team hit index from
// a single Team list (issue #1475). findTeamMember re-lists every Team CR per
// worker, so any list endpoint must index once instead. Empty workerNames
// returns an empty map without a List call, matching the per-worker lookups'
// old call pattern exactly. First team in list order referencing a worker
// wins, matching findTeamMember's first-hit traversal.
func teamMemberIndex(ctx context.Context, c client.Client, namespace string, workerNames []string) (map[string]teamMemberHit, error) {
	if len(workerNames) == 0 {
		return map[string]teamMemberHit{}, nil
	}
	var teams v1beta1.TeamList
	if err := c.List(ctx, &teams, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	index := make(map[string]teamMemberHit, len(teams.Items))
	for i := range teams.Items {
		team := &teams.Items[i]
		for _, ref := range team.Spec.WorkerMembers {
			if _, seen := index[ref.Name]; !seen {
				index[ref.Name] = teamMemberHit{team: team, member: ref.Name}
			}
		}
	}
	return index, nil
}

// workerFields is the parsed ?fields= selection of GET /api/v1/workers
// (issue #1475): which projection each list row carries.
type workerFields int

const (
	// workerFieldsAll is the default: the full WorkerResponse, serialized
	// byte-identically to the pre-projection implementation.
	workerFieldsAll workerFields = iota
	workerFieldsSpec
	workerFieldsStatus
	workerFieldsSpecStatus
)

// parseWorkerListFields parses the ?fields= query parameter of
// GET /api/v1/workers (issue #1475). An empty value (or only empty
// tokens) selects the default full response. Otherwise it must be a
// comma-separated selection from "spec" and "status" — token order and
// duplicates do not matter. "all" names the default full response and
// cannot be combined with a subset. Unknown tokens are rejected so a
// typo cannot silently change the payload (same fail-closed stance as
// the kind parameter on the project events endpoint).
func parseWorkerListFields(raw string) (workerFields, error) {
	const valid = "spec, status, all"
	spec, status, all := false, false, false
	for _, token := range strings.Split(raw, ",") {
		token = strings.TrimSpace(token)
		switch token {
		case "":
		case "spec":
			spec = true
		case "status":
			status = true
		case "all":
			all = true
		default:
			return 0, fmt.Errorf("invalid fields value %q: valid values are %s", token, valid)
		}
	}
	if all && (spec || status) {
		return 0, fmt.Errorf("invalid fields value: %q cannot be combined with other values; valid values are %s", "all", valid)
	}
	switch {
	case spec && status:
		return workerFieldsSpecStatus, nil
	case spec:
		return workerFieldsSpec, nil
	case status:
		return workerFieldsStatus, nil
	default:
		return workerFieldsAll, nil
	}
}

// projectWorkerListRow reduces one list row to the requested view.
func projectWorkerListRow(resp WorkerResponse, views workerFields) any {
	switch views {
	case workerFieldsSpec:
		return resp.SpecView()
	case workerFieldsStatus:
		return resp.StatusView()
	default: // workerFieldsSpecStatus
		return resp.SpecStatusView()
	}
}

// listFields is the parsed ?fields= selection of GET /api/v1/teams and
// GET /api/v1/humans (issue #1475): which projection each list row
// carries.
type listFields int

const (
	// listFieldsAll is the default: the full response, serialized
	// byte-identically to the pre-projection implementation.
	listFieldsAll listFields = iota
	listFieldsSummary
)

// parseTeamListFields parses the ?fields= query parameter of
// GET /api/v1/teams (issue #1475). It is fail-closed on purpose: an
// unknown token is a 400 before any cluster access, so a typo cannot
// silently change the payload.
func parseTeamListFields(raw string) (listFields, error) {
	return parseSummaryListFields(raw)
}

// parseHumanListFields parses the ?fields= query parameter of
// GET /api/v1/humans (issue #1475). Same fail-closed contract as
// parseTeamListFields.
func parseHumanListFields(raw string) (listFields, error) {
	return parseSummaryListFields(raw)
}

// parseSummaryListFields is the shared parser behind parseTeamListFields
// and parseHumanListFields. An empty value (or only empty tokens) selects
// the default full response; otherwise the value must be "summary" (the
// stable list-card fields) or "all" (the default full response). Token
// order and duplicates do not matter; "all" cannot be combined with a
// subset (same fail-closed stance as parseWorkerListFields).
func parseSummaryListFields(raw string) (listFields, error) {
	const valid = "summary, all"
	summary, all := false, false
	for _, token := range strings.Split(raw, ",") {
		token = strings.TrimSpace(token)
		switch token {
		case "":
		case "summary":
			summary = true
		case "all":
			all = true
		default:
			return 0, fmt.Errorf("invalid fields value %q: valid values are %s", token, valid)
		}
	}
	if all && summary {
		return 0, fmt.Errorf("invalid fields value: %q cannot be combined with other values; valid values are %s", "all", valid)
	}
	if summary {
		return listFieldsSummary, nil
	}
	return listFieldsAll, nil
}

// projectTeamListRow reduces one team list row to the requested view.
func projectTeamListRow(resp TeamResponse, views listFields) any {
	if views == listFieldsSummary {
		return resp.SummaryView()
	}
	return resp
}

// projectHumanListRow reduces one human list row to the requested view.
func projectHumanListRow(resp HumanResponse, views listFields) any {
	if views == listFieldsSummary {
		return resp.SummaryView()
	}
	return resp
}

func (h *ResourceHandler) ListWorkers(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	teamFilter := r.URL.Query().Get("team")
	// fields selects a slim projection of each list row (issue #1475);
	// absent (or "all") keeps the default full response byte-identical.
	fieldViews, err := parseWorkerListFields(r.URL.Query().Get("fields"))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	workers := make([]WorkerResponse, 0)

	var list v1beta1.WorkerList
	if err := h.client.List(r.Context(), &list, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "list workers", err)
		return
	}
	// Index team membership once per request instead of once per worker
	// (issue #1475) — see teamMemberIndex for the semantics.
	workerNames := make([]string, 0, len(list.Items))
	for i := range list.Items {
		workerNames = append(workerNames, list.Items[i].Name)
	}
	teamIndex, err := teamMemberIndex(r.Context(), h.client, h.namespace, workerNames)
	if err != nil {
		writeK8sError(w, "list workers: lookup team member", err)
		return
	}
	for i := range list.Items {
		resp := workerToResponse(&list.Items[i])
		if !canManageWorkerEnv(r) {
			resp.Env = nil
			resp.EnvEditable = false
			stripWorkerMCPHeaders(&resp)
		}
		if hit, ok := teamIndex[list.Items[i].Name]; ok {
			applyTeamMember(&resp, hit.team, hit.member, list.Items[i].Spec.LlmHeartbeatEnabled)
		}
		// Scoped readers (team leaders or humans) only see the workers in
		// the teams they control; L3 (worker-scoped) humans only see their
		// explicitly assigned workers (standalone or team members).
		if caller != nil && (caller.Role == authpkg.RoleTeamLeader || caller.Role == authpkg.RoleHuman || caller.Role == authpkg.RoleExternalAgent) && !caller.WorkerReadable(resp.Team, list.Items[i].Name) {
			continue
		}
		if teamFilter != "" && resp.Team != teamFilter {
			continue
		}
		// L3 (worker-scoped) readers never receive plaintext credentials:
		// scrub the MCP endpoint URLs before the response leaves the server.
		// Other callers get the verbatim spec.
		if caller != nil && (caller.IsWorkerScoped() || caller.Role == authpkg.RoleExternalAgent) {
			sanitizeWorkerResponseForL3(&resp)
		}
		workers = append(workers, resp)
	}

	if fieldViews == workerFieldsAll {
		httputil.WriteJSON(w, http.StatusOK, WorkerListResponse{Workers: workers, Total: len(workers)})
		return
	}
	// Projected rows share the envelope shape (workers/total) but carry
	// only the selected view per row.
	projected := make([]any, 0, len(workers))
	for i := range workers {
		projected = append(projected, projectWorkerListRow(workers[i], fieldViews))
	}
	httputil.WriteJSON(w, http.StatusOK, workerListProjection{Workers: projected, Total: len(workers)})
}

func (h *ResourceHandler) UpdateWorker(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}

	var req UpdateWorkerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	if !h.validateWorkerEnvRequest(w, r, req.Env) {
		return
	}
	if req.AutonomousChecksEnabled != nil {
		if req.LlmHeartbeatEnabled != nil && *req.AutonomousChecksEnabled != *req.LlmHeartbeatEnabled {
			httputil.WriteError(w, http.StatusBadRequest, "autonomousChecksEnabled and llmHeartbeatEnabled disagree")
			return
		}
		req.LlmHeartbeatEnabled = req.AutonomousChecksEnabled
	}
	if req.LlmHeartbeatEnabled != nil && !canManageWorkerEnv(r) {
		httputil.WriteError(w, http.StatusForbidden, "only Manager or platform Admin can change autonomous checks")
		return
	}

	ctx := r.Context()
	caller := authpkg.CallerFromContext(ctx)
	if caller != nil &&
		(caller.Role == authpkg.RoleHuman || caller.Role == authpkg.RoleTeamLeader) {
		if status, msg := h.checkScopedWorkerUpdate(ctx, caller, name, &req); status != 0 {
			httputil.WriteError(w, status, msg)
			return
		}
	}
	if req.IdleTimeout != nil && !validateWorkerIdleTimeout(w, r, *req.IdleTimeout) {
		return
	}
	for attempt := 0; attempt < k8sUpdateMaxRetries; attempt++ {
		var worker v1beta1.Worker
		if err := h.client.Get(ctx, client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
			writeK8sError(w, "get worker for update", err)
			return
		}
		if worker.Annotations[v1beta1.AnnotationPromptSource] == v1beta1.PromptSourceWorkspace &&
			(req.Identity != "" || req.Soul != "" || req.Agents != "" || req.Package != "" ||
				req.WorkerName != "" && req.WorkerName != worker.Spec.EffectiveWorkerName(name) ||
				req.Runtime != "" && req.Runtime != backend.ResolveRuntime(worker.Spec.Runtime, h.defaultWorkerRuntime)) {
			httputil.WriteError(w, http.StatusConflict, "workspace prompt Agents require the prompt endpoint and their existing storage identity and runtime")
			return
		}

		// Pre-mutation model values: the update-grant comparison (and the
		// implicit grant append) must see the state this attempt starts from.
		oldModel := worker.Spec.Model
		oldProvider := worker.Spec.ModelProvider

		targetRuntime := backend.ResolveRuntime(req.Runtime, backend.ResolveRuntime(worker.Spec.Runtime, h.defaultWorkerRuntime))
		nativeModel, nativeEffort := worker.Spec.NativeModel, worker.Spec.NativeEffort
		if targetRuntime != backend.ResolveRuntime(worker.Spec.Runtime, h.defaultWorkerRuntime) {
			nativeModel, nativeEffort = "", ""
		}
		if !patchNativeSelection(w, targetRuntime, &nativeModel, &nativeEffort, req.NativeModel, req.NativeEffort) {
			return
		}
		if backend.IsSubscription(targetRuntime) {
			if req.Model != "" || (req.ModelProvider != nil && *req.ModelProvider != "") || (req.SubagentModel != nil && *req.SubagentModel != "") {
				httputil.WriteError(w, http.StatusBadRequest, "subscription uses native account authorization; omit gateway model settings")
				return
			}
			if req.Runtime == "" {
				worker.Spec.Model, worker.Spec.ModelProvider, worker.Spec.SubagentModel = "", "", ""
			}
		}
		if req.Env != nil {
			if !h.checkPrivateEnvCollision(w, r, &worker, req.Env) {
				return
			}
			worker.Spec.Env = req.Env
		}
		if req.Model != "" {
			worker.Spec.Model = req.Model
		}
		// Pointer semantics: nil = omitted (keep), "" = explicit clear
		// (return to team default / runtime default).
		if req.SubagentModel != nil {
			worker.Spec.SubagentModel = *req.SubagentModel
		}
		if req.LlmHeartbeatEnabled != nil {
			runtime := worker.Spec.Runtime
			if req.Runtime != "" {
				runtime = req.Runtime
			}
			if !backend.SupportsAutonomousChecks(runtime) {
				httputil.WriteError(w, http.StatusBadRequest, "this runtime does not support autonomous checks")
				return
			}
			worker.Spec.LlmHeartbeatEnabled = req.LlmHeartbeatEnabled
		}
		if req.LlmStreamFirstContentTimeout != nil {
			worker.Spec.LlmStreamFirstContentTimeout = *req.LlmStreamFirstContentTimeout
		}
		if req.IdleTimeout != nil {
			worker.Spec.IdleTimeout = workerIdlePolicy(req.IdleTimeout)
		}
		if req.LlmStreamIdleTimeout != nil {
			worker.Spec.LlmStreamIdleTimeout = *req.LlmStreamIdleTimeout
		}
		if req.LlmMaxRetries != nil {
			worker.Spec.LlmMaxRetries = *req.LlmMaxRetries
		}
		if req.LlmBackoffBase != nil {
			worker.Spec.LlmBackoffBase = *req.LlmBackoffBase
		}
		if req.LlmBackoffCap != nil {
			worker.Spec.LlmBackoffCap = *req.LlmBackoffCap
		}
		if req.LlmMaxConcurrent != nil {
			worker.Spec.LlmMaxConcurrent = *req.LlmMaxConcurrent
		}
		if req.LlmMaxQpm != nil {
			worker.Spec.LlmMaxQpm = *req.LlmMaxQpm
		}
		if req.LlmRateLimitPause != nil {
			worker.Spec.LlmRateLimitPause = *req.LlmRateLimitPause
		}
		if req.LlmRateLimitJitter != nil {
			worker.Spec.LlmRateLimitJitter = *req.LlmRateLimitJitter
		}
		if req.LlmAcquireTimeout != nil {
			worker.Spec.LlmAcquireTimeout = *req.LlmAcquireTimeout
		}
		if req.ModelProvider != nil {
			worker.Spec.ModelProvider = *req.ModelProvider
		}
		if req.WorkerName != "" {
			worker.Spec.WorkerName = req.WorkerName
		}
		if req.Runtime != "" {
			// Switching *to* CoPaw is deprecated; existing CoPaw workers
			// keep working and can be migrated to QwenPaw. A no-op
			// re-apply that repeats the current value stays allowed.
			if strings.EqualFold(req.Runtime, backend.RuntimeCopaw) &&
				!strings.EqualFold(worker.Spec.Runtime, backend.RuntimeCopaw) {
				httputil.WriteError(w, http.StatusBadRequest,
					"switching runtime to \"copaw\" is no longer supported; "+
						"migrate the worker to \"qwenpaw\" instead (see issue #1310)")
				return
			}
			if !strings.EqualFold(worker.Spec.Runtime, req.Runtime) && req.Image == "" {
				// The runtime is changing without an explicit new image:
				// drop the previous runtime's image pin so the recreated
				// container resolves the new runtime's image instead of
				// silently running on the old runtime's image — the CoPaw →
				// QwenPaw upgrade path (see issue #1310). An image provided
				// in this request still wins (applied below).
				worker.Spec.Image = ""
			}
			service.SetWorkerRuntime(&worker, req.Runtime)
		}
		worker.Spec.NativeModel, worker.Spec.NativeEffort = nativeModel, nativeEffort
		if req.Image != "" {
			worker.Spec.Image = req.Image
		}
		if req.Identity != "" {
			worker.Spec.Identity = req.Identity
		}
		if req.Soul != "" {
			worker.Spec.Soul = req.Soul
		}
		if req.Agents != "" {
			worker.Spec.Agents = req.Agents
		}
		if req.Skills != nil {
			worker.Spec.Skills = req.Skills
		}
		if req.RemoteSkills != nil {
			worker.Spec.RemoteSkills = req.RemoteSkills
		}
		if req.ApprovalMode != nil {
			worker.Spec.ApprovalMode = *req.ApprovalMode
		}
		if req.McpServers != nil {
			worker.Spec.McpServers = req.McpServers
		}
		if req.Package != "" {
			worker.Spec.Package = req.Package
		}
		if req.Expose != nil {
			worker.Spec.Expose = req.Expose
		}
		if req.ChannelPolicy != nil {
			worker.Spec.ChannelPolicy = req.ChannelPolicy
		}
		if req.Resources != nil {
			worker.Spec.Resources = req.Resources
		}
		if req.ContainerManaged != nil {
			worker.Spec.ContainerManaged = req.ContainerManaged
		}
		if req.State != nil {
			worker.Spec.State = req.State
		}

		if (worker.Spec.Model != oldModel || worker.Spec.ModelProvider != oldProvider) &&
			!h.checkModelBinding(w, ctx, worker.Spec.ModelProvider, worker.Spec.Model) {
			return
		}

		// Update-grant: an L1 model/provider change appends the
		// resulting pair to the worker's implicit grant list.
		if caller != nil &&
			(caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleManager) &&
			worker.Spec.Model != "" &&
			(worker.Spec.Model != oldModel || worker.Spec.ModelProvider != oldProvider) {
			h.appendModelGrant(ctx, &worker, worker.Spec.ModelProvider, worker.Spec.Model)
		}

		if !validApprovalMode(worker.Spec.ApprovalMode) {
			httputil.WriteError(w, http.StatusBadRequest, "approvalMode must be ask or allow")
			return
		}
		if err := validateMCPApprovals(worker.Spec.McpServers); err != nil {
			httputil.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		// ReMe replay on worker update: the CR update makes the reconciler
		// re-create the container, so refresh the durable reme-memory wiring
		// (profile-patch object) before it starts — same best-effort contract
		// as CreateWorker. Idempotent, so a conflict retry is harmless.
		if h.remeReplayer != nil {
			wiring, err := h.remeReplayer.EnsureWiring(r.Context(), name, worker.Spec.Runtime)
			if err != nil {
				log.Printf("[reme-replay] worker %s: %v", name, err)
			} else {
				ApplyPiReMeWiring(&worker, wiring)
			}
		}
		if err := h.client.Update(ctx, &worker); err != nil {
			if apierrors.IsConflict(err) && attempt+1 < k8sUpdateMaxRetries {
				time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
				continue
			}
			writeK8sError(w, "update worker", err)
			return
		}

		resp := workerToResponse(&worker)
		if !canManageWorkerEnv(r) {
			resp.Env = nil
			resp.EnvEditable = false
		}
		httputil.WriteJSON(w, http.StatusOK, resp)
		return
	}
}

func (h *ResourceHandler) DeleteWorker(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}

	if team, ok, err := h.findTeamForMember(r.Context(), name); err != nil {
		writeK8sError(w, "delete worker", err)
		return
	} else if ok {
		httputil.WriteError(w, http.StatusConflict,
			"worker is a member of team "+team+"; remove via PUT/DELETE /api/v1/teams/"+team)
		return
	}

	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace},
	}
	if err := h.client.Delete(r.Context(), worker); err != nil {
		writeK8sError(w, "delete worker", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// --- Teams ---

var teamGitHubRepositoryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9_.-]+$`)

func validTeamGitHubRepository(value string) bool {
	return value == "" || len(value) <= 256 && teamGitHubRepositoryPattern.MatchString(value) &&
		!strings.HasSuffix(value, "/.") && !strings.HasSuffix(value, "/..")
}

func (h *ResourceHandler) CreateTeam(w http.ResponseWriter, r *http.Request) {
	var req CreateTeamRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if !validTeamGitHubRepository(req.GitHubRepository) {
		httputil.WriteError(w, http.StatusBadRequest, "githubRepository must be a GitHub owner/repository")
		return
	}
	if utf8.RuneCountInString(req.LeaderResponsibilities) > 4000 {
		httputil.WriteError(w, http.StatusBadRequest, "leaderResponsibilities must be at most 4000 characters")
		return
	}
	if req.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}
	if len(req.WorkerMembers) == 0 {
		httputil.WriteError(w, http.StatusBadRequest, "workerMembers is required")
		return
	}
	if req.Admin == nil || strings.TrimSpace(req.Admin.Name) == "" {
		httputil.WriteError(w, http.StatusBadRequest, "admin.name is required (existing Human resource name)")
		return
	}
	req.Admin.Name = strings.TrimSpace(req.Admin.Name)
	if err := h.validateTeamWorkerMembers(r.Context(), req.Name, req.WorkerMembers); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.validateTeamExternalAgentMembers(r.Context(), req.Name, req.ExternalAgentMembers, req.WorkerMembers); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	var admin v1beta1.Human
	err := h.referenceReader().Get(r.Context(), client.ObjectKey{Name: req.Admin.Name, Namespace: h.namespace}, &admin)
	if err != nil && !apierrors.IsNotFound(err) {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to look up Team Admin")
		return
	}
	if apierrors.IsNotFound(err) || h.referenceOutOfScope(admin.Labels) || !admin.DeletionTimestamp.IsZero() {
		httputil.WriteError(w, http.StatusBadRequest, "admin.name must reference an existing Human")
		return
	}

	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{
			Name:      req.Name,
			Namespace: h.namespace,
		},
		Spec: v1beta1.TeamSpec{
			Description:                  req.Description,
			GitHubRepository:             req.GitHubRepository,
			LeaderResponsibilities:       strings.TrimSpace(req.LeaderResponsibilities),
			TeamName:                     req.TeamName,
			Admin:                        req.Admin,
			HumanMembers:                 req.HumanMembers,
			WorkerMembers:                req.WorkerMembers,
			ExternalAgentMembers:         req.ExternalAgentMembers,
			AllowLeaderPromptEdit:        req.AllowLeaderPromptEdit,
			HeartbeatEvery:               req.HeartbeatEvery,
			LlmStreamFirstContentTimeout: req.LlmStreamFirstContentTimeout,
			LlmStreamIdleTimeout:         req.LlmStreamIdleTimeout,
			LlmMaxRetries:                req.LlmMaxRetries,
			LlmBackoffBase:               req.LlmBackoffBase,
			LlmBackoffCap:                req.LlmBackoffCap,
			LlmMaxConcurrent:             req.LlmMaxConcurrent,
			LlmMaxQpm:                    req.LlmMaxQpm,
			LlmRateLimitPause:            req.LlmRateLimitPause,
			LlmRateLimitJitter:           req.LlmRateLimitJitter,
			LlmAcquireTimeout:            req.LlmAcquireTimeout,
			PeerMentions:                 req.PeerMentions,
			ChannelPolicy:                req.ChannelPolicy,
		},
	}

	caller := authpkg.CallerFromContext(r.Context())
	if caller != nil && caller.Role == authpkg.RoleHuman && caller.HumanPermissionLevel == 2 {
		if !caller.CanCreateTeams {
			httputil.WriteError(w, http.StatusForbidden, "L2 human is not allowed to create teams")
			return
		}
		if err := h.checkL2CreateQuota(r.Context(), caller, "team", caller.MaxTeams); err != nil {
			httputil.WriteError(w, http.StatusForbidden, err.Error())
			return
		}
		if team.Labels == nil {
			team.Labels = map[string]string{}
		}
		team.Labels[labelCreatedBy] = caller.Username
	}
	h.stampControllerLabel(&team.ObjectMeta)

	if err := h.client.Create(r.Context(), team); err != nil {
		writeK8sError(w, "create team", err)
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, teamToResponse(team))
}

func (h *ResourceHandler) GetTeam(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "team name is required")
		return
	}

	var team v1beta1.Team
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &team); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, "get team: not found")
			return
		}
		writeK8sError(w, "get team", err)
		return
	}

	// Scoped readers (team leaders or L2 humans) may only fetch the teams
	// they control. return 404 (not 403) so scoped callers cannot probe
	// team existence by name — consistent with the project enumeration fix
	// . The team exists but is out of scope, so it is hidden the same
	// way a non-existent team is.
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil &&
		(caller.Role == authpkg.RoleTeamLeader || caller.Role == authpkg.RoleHuman || caller.Role == authpkg.RoleExternalAgent) &&
		!caller.TeamMatches(name) {
		httputil.WriteError(w, http.StatusNotFound, "get team: not found")
		return
	}

	var workers v1beta1.WorkerList
	if err := h.client.List(r.Context(), &workers, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "get team members", err)
		return
	}
	byName := make(map[string]*v1beta1.Worker, len(workers.Items))
	for i := range workers.Items {
		byName[workers.Items[i].Name] = &workers.Items[i]
	}
	response := teamToResponse(&team)
	for _, member := range team.Spec.WorkerMembers {
		view := TeamMemberView{Name: member.Name, Role: member.Role, Phase: "Missing"}
		if worker := byName[member.Name]; worker != nil {
			view.MatrixUserID = worker.Status.MatrixUserID
			view.Runtime, view.Phase, view.State = worker.Spec.Runtime, worker.Status.Phase, worker.Spec.DesiredState()
			view.Skills = worker.Spec.Skills
			view.NativeCoordinationSupported = coordinationRuntimeSupported(worker.Spec.Runtime)
		}
		response.Members = append(response.Members, view)
	}
	// Roster visibility follows the owner Human's current team membership
	// (delegated scope applied), not Team.spec.externalAgentMembers: the
	// optional list is only a display hint and never gates assignment or
	// visibility. Other teams' users only see their own team's roster.
	explicitRoles := map[string]string{}
	for _, member := range team.Spec.ExternalAgentMembers {
		explicitRoles[member.Name] = member.Role
	}
	teamAgents, err := externalAgentsForTeam(r.Context(), h.externalAgentLookup(), team.Name)
	if err != nil {
		writeK8sError(w, "get team external members", err)
		return
	}
	for i := range teamAgents {
		agent := &teamAgents[i]
		role := effectiveExternalMemberRole(agent, explicitRoles[agent.Name])
		view := TeamMemberView{Name: agent.Name, Role: role, Kind: "external", Phase: "Pending", BindingStatus: v1beta1.ExternalAgentStatusUnbound}
		view.MatrixUserID = agent.Status.MatrixUserID
		view.OwnerHuman = agent.Spec.OwnerHuman
		if agent.Status.Status != "" {
			view.BindingStatus = agent.Status.Status
		}
		if agent.Status.Status == v1beta1.ExternalAgentStatusBound {
			view.Phase = "Running"
		}
		response.Members = append(response.Members, view)
	}
	httputil.WriteJSON(w, http.StatusOK, response)
}

func (h *ResourceHandler) ListTeams(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	// fields selects a slim projection of each list row (issue #1475);
	// parsed before any cluster access (fail-closed 400). Absent (or
	// "all") keeps the default full response byte-identical.
	fieldViews, err := parseTeamListFields(r.URL.Query().Get("fields"))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	var list v1beta1.TeamList
	if err := h.client.List(r.Context(), &list, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "list teams", err)
		return
	}

	teams := make([]TeamResponse, 0, len(list.Items))
	for i := range list.Items {
		// Scoped readers (team leaders or L2 humans) only see the teams they
		// control; admin/manager see everything.
		if caller != nil && (caller.Role == authpkg.RoleTeamLeader || caller.Role == authpkg.RoleHuman || caller.Role == authpkg.RoleExternalAgent) && !caller.TeamMatches(list.Items[i].Name) {
			continue
		}
		teams = append(teams, teamToResponse(&list.Items[i]))
	}

	if fieldViews == listFieldsAll {
		httputil.WriteJSON(w, http.StatusOK, TeamListResponse{Teams: teams, Total: len(teams)})
		return
	}
	// Projected rows share the envelope shape (teams/total) but carry
	// only the requested view per row.
	projected := make([]any, 0, len(teams))
	for i := range teams {
		projected = append(projected, projectTeamListRow(teams[i], fieldViews))
	}
	httputil.WriteJSON(w, http.StatusOK, teamListProjection{Teams: projected, Total: len(teams)})
}

func (h *ResourceHandler) UpdateTeam(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "team name is required")
		return
	}

	var req UpdateTeamRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.GitHubRepository != nil && !validTeamGitHubRepository(*req.GitHubRepository) {
		httputil.WriteError(w, http.StatusBadRequest, "githubRepository must be a GitHub owner/repository")
		return
	}
	if req.LeaderResponsibilities != nil && utf8.RuneCountInString(*req.LeaderResponsibilities) > 4000 {
		httputil.WriteError(w, http.StatusBadRequest, "leaderResponsibilities must be at most 4000 characters")
		return
	}
	if req.WorkerMembers != nil {
		if err := h.validateTeamWorkerMembers(r.Context(), name, req.WorkerMembers); err != nil {
			httputil.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	ctx := r.Context()
	for attempt := 0; attempt < k8sUpdateMaxRetries; attempt++ {
		var team v1beta1.Team
		if err := h.client.Get(ctx, client.ObjectKey{Name: name, Namespace: h.namespace}, &team); err != nil {
			writeK8sError(w, "get team for update", err)
			return
		}
		if req.ExternalAgentMembers != nil {
			workers := team.Spec.WorkerMembers
			if req.WorkerMembers != nil {
				workers = req.WorkerMembers
			}
			if err := h.validateTeamExternalAgentMembers(ctx, name, req.ExternalAgentMembers, workers); err != nil {
				httputil.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
		}

		if req.Description != "" {
			team.Spec.Description = req.Description
		}
		if req.GitHubRepository != nil {
			team.Spec.GitHubRepository = *req.GitHubRepository
		}
		if req.LeaderResponsibilities != nil {
			team.Spec.LeaderResponsibilities = strings.TrimSpace(*req.LeaderResponsibilities)
		}
		if req.TeamName != "" {
			team.Spec.TeamName = req.TeamName
		}
		if req.AdminProvided || req.Admin != nil {
			team.Spec.Admin = req.Admin
		}
		if req.HumanMembers != nil {
			team.Spec.HumanMembers = req.HumanMembers
		}
		if req.PeerMentions != nil {
			team.Spec.PeerMentions = req.PeerMentions
		}
		if req.ChannelPolicy != nil {
			team.Spec.ChannelPolicy = req.ChannelPolicy
		}
		if req.WorkerMembers != nil {
			team.Spec.WorkerMembers = req.WorkerMembers
		}
		if req.ExternalAgentMembers != nil {
			team.Spec.ExternalAgentMembers = req.ExternalAgentMembers
		}
		if req.AllowLeaderPromptEdit != nil {
			team.Spec.AllowLeaderPromptEdit = *req.AllowLeaderPromptEdit
		}
		if req.HeartbeatEvery != nil {
			team.Spec.HeartbeatEvery = *req.HeartbeatEvery
		}
		if req.LlmStreamFirstContentTimeout != nil {
			team.Spec.LlmStreamFirstContentTimeout = *req.LlmStreamFirstContentTimeout
		}
		if req.LlmStreamIdleTimeout != nil {
			team.Spec.LlmStreamIdleTimeout = *req.LlmStreamIdleTimeout
		}
		if req.LlmMaxRetries != nil {
			team.Spec.LlmMaxRetries = *req.LlmMaxRetries
		}
		if req.LlmBackoffBase != nil {
			team.Spec.LlmBackoffBase = *req.LlmBackoffBase
		}
		if req.LlmBackoffCap != nil {
			team.Spec.LlmBackoffCap = *req.LlmBackoffCap
		}
		if req.LlmMaxConcurrent != nil {
			team.Spec.LlmMaxConcurrent = *req.LlmMaxConcurrent
		}
		if req.LlmMaxQpm != nil {
			team.Spec.LlmMaxQpm = *req.LlmMaxQpm
		}
		if req.LlmRateLimitPause != nil {
			team.Spec.LlmRateLimitPause = *req.LlmRateLimitPause
		}
		if req.LlmRateLimitJitter != nil {
			team.Spec.LlmRateLimitJitter = *req.LlmRateLimitJitter
		}
		if req.LlmAcquireTimeout != nil {
			team.Spec.LlmAcquireTimeout = *req.LlmAcquireTimeout
		}

		if err := h.client.Update(ctx, &team); err != nil {
			if apierrors.IsConflict(err) && attempt+1 < k8sUpdateMaxRetries {
				time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
				continue
			}
			writeK8sError(w, "update team", err)
			return
		}

		httputil.WriteJSON(w, http.StatusOK, teamToResponse(&team))
		return
	}
}

func (h *ResourceHandler) DeleteTeam(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "team name is required")
		return
	}

	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace},
	}
	if err := h.client.Delete(r.Context(), team); err != nil {
		writeK8sError(w, "delete team", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// --- Humans ---

func (h *ResourceHandler) CreateHuman(w http.ResponseWriter, r *http.Request) {
	var req CreateHumanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}
	if req.MaxTeams < 0 || req.MaxWorkers < 0 {
		httputil.WriteError(w, http.StatusBadRequest, "maxTeams and maxWorkers must be non-negative")
		return
	}
	if req.WorkspaceQuotaBytes != nil && *req.WorkspaceQuotaBytes < 0 {
		httputil.WriteError(w, http.StatusBadRequest, "workspaceQuotaBytes must be non-negative")
		return
	}
	if req.WorkspaceFileAccess != "" && req.WorkspaceFileAccess != "read" && req.WorkspaceFileAccess != "readwrite" {
		httputil.WriteError(w, http.StatusBadRequest, "workspaceFileAccess must be read or readwrite")
		return
	}
	if req.WorkspaceAccess != nil {
		if err := validateHumanWorkspaceAccess(req.WorkspaceAccess); err != nil {
			httputil.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.ModelAccess != nil {
		if err := h.validateModelAccess(r.Context(), req.ModelAccess); err != nil {
			if errors.Is(err, errDanglingReference) || errors.Is(err, errInvalidModelAccess) {
				httputil.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeK8sError(w, "validate model access", err)
			return
		}
	}

	human := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{
			Name:      req.Name,
			Namespace: h.namespace,
		},
		Spec: v1beta1.HumanSpec{
			DisplayName:         req.DisplayName,
			Email:               req.Email,
			PermissionLevel:     req.PermissionLevel,
			AccessibleTeams:     req.AccessibleTeams,
			AccessibleWorkers:   req.AccessibleWorkers,
			Note:                req.Note,
			ModelAccess:         req.ModelAccess,
			CanCreateTeams:      req.CanCreateTeams,
			MaxTeams:            req.MaxTeams,
			CanCreateWorkers:    req.CanCreateWorkers,
			MaxWorkers:          req.MaxWorkers,
			WorkspaceQuotaBytes: req.WorkspaceQuotaBytes,
			WorkspaceFileAccess: req.WorkspaceFileAccess,
			WorkspaceAccess:     req.WorkspaceAccess,
		},
	}

	h.stampControllerLabel(&human.ObjectMeta)

	if err := h.client.Create(r.Context(), human); err != nil {
		writeK8sError(w, "create human", err)
		return
	}

	// Audit wiring point (#1220 §8 event table, line 6): the initial
	// scope granted at creation is a sensitive-surface change and is
	// recorded on both audit layers.
	h.auditHumanCreated(r.Context(), human)

	httputil.WriteJSON(w, http.StatusCreated, humanToResponse(human))
}

func (h *ResourceHandler) GetHuman(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "human name is required")
		return
	}

	var human v1beta1.Human
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &human); err != nil {
		writeK8sError(w, "get human", err)
		return
	}

	httputil.WriteJSON(w, http.StatusOK, humanToResponse(&human))
}

func (h *ResourceHandler) UpdateHuman(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "human name is required")
		return
	}

	var req UpdateHumanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	ctx := r.Context()
	caller := authpkg.CallerFromContext(ctx)
	for attempt := 0; attempt < k8sUpdateMaxRetries; attempt++ {
		var human v1beta1.Human
		if err := h.client.Get(ctx, client.ObjectKey{Name: name, Namespace: h.namespace}, &human); err != nil {
			writeK8sError(w, "get human for update", err)
			return
		}
		capsBefore := human.Spec.Capabilities
		plBefore := human.Spec.PermissionLevel
		teamsBefore := human.Spec.AccessibleTeams
		workersBefore := human.Spec.AccessibleWorkers
		modelAccessBefore := human.Spec.ModelAccess

		if req.PermissionLevel != nil && (*req.PermissionLevel < 1 || *req.PermissionLevel > 3) {
			httputil.WriteError(w, http.StatusBadRequest, "permissionLevel must be 1 (admin), 2 (team), or 3 (worker)")
			return
		}
		if req.MaxTeams != nil && *req.MaxTeams < 0 {
			httputil.WriteError(w, http.StatusBadRequest, "maxTeams must be non-negative")
			return
		}
		if req.MaxWorkers != nil && *req.MaxWorkers < 0 {
			httputil.WriteError(w, http.StatusBadRequest, "maxWorkers must be non-negative")
			return
		}
		if req.WorkspaceQuotaBytes != nil && *req.WorkspaceQuotaBytes < 0 {
			httputil.WriteError(w, http.StatusBadRequest, "workspaceQuotaBytes must be non-negative")
			return
		}
		if req.WorkspaceFileAccess != nil && *req.WorkspaceFileAccess != "" &&
			*req.WorkspaceFileAccess != "read" && *req.WorkspaceFileAccess != "readwrite" {
			httputil.WriteError(w, http.StatusBadRequest, "workspaceFileAccess must be read or readwrite")
			return
		}
		if err := h.validateHumanReferences(ctx, req.AccessibleTeams, req.AccessibleWorkers); err != nil {
			if errors.Is(err, errDanglingReference) {
				httputil.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			// Backend lookup failure (K8s API timeout, permission, or
			// service error): a server problem, not a client error.
			writeK8sError(w, "validate human references", err)
			return
		}
		if req.Capabilities != nil {
			if err := validateCapabilities(req.Capabilities); err != nil {
				httputil.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		if req.ModelAccess != nil {
			if err := h.validateModelAccess(ctx, req.ModelAccess); err != nil {
				if errors.Is(err, errDanglingReference) || errors.Is(err, errInvalidModelAccess) {
					httputil.WriteError(w, http.StatusBadRequest, err.Error())
					return
				}
				writeK8sError(w, "validate model access", err)
				return
			}
		}
		if req.WorkspaceAccess != nil {
			if err := validateHumanWorkspaceAccess(req.WorkspaceAccess); err != nil {
				httputil.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
		}

		if req.DisplayName != nil {
			human.Spec.DisplayName = *req.DisplayName
		}
		if req.Email != nil {
			human.Spec.Email = *req.Email
		}
		if req.PermissionLevel != nil {
			human.Spec.PermissionLevel = *req.PermissionLevel
		}
		if req.AccessibleTeams != nil {
			human.Spec.AccessibleTeams = *req.AccessibleTeams
		}
		if req.AccessibleWorkers != nil {
			human.Spec.AccessibleWorkers = *req.AccessibleWorkers
		}
		if req.Capabilities != nil {
			// Store the canonical form (deduped + sorted); validation above
			// already rejected values outside the closed set.
			human.Spec.Capabilities = authpkg.NormalizeCapabilities(*req.Capabilities)
		}
		if req.ModelAccess != nil {
			// Full replace (merge-patch): a present table — including an
			// empty object — replaces the whole grant table.
			human.Spec.ModelAccess = req.ModelAccess
		}
		if req.WorkspaceAccess != nil {
			// Merge-patch semantics like Capabilities: a present object
			// replaces the whole object (an empty object clears both
			// lists); absent or null leaves the spec unchanged.
			// Validation above already rejected invalid rules.
			human.Spec.WorkspaceAccess = req.WorkspaceAccess
		}
		if req.Note != nil {
			human.Spec.Note = *req.Note
		}
		if req.CanCreateTeams != nil {
			human.Spec.CanCreateTeams = *req.CanCreateTeams
		}
		if req.MaxTeams != nil {
			human.Spec.MaxTeams = *req.MaxTeams
		}
		if req.CanCreateWorkers != nil {
			human.Spec.CanCreateWorkers = *req.CanCreateWorkers
		}
		if req.MaxWorkers != nil {
			human.Spec.MaxWorkers = *req.MaxWorkers
		}
		if req.WorkspaceQuotaBytes != nil {
			human.Spec.WorkspaceQuotaBytes = req.WorkspaceQuotaBytes
		}
		if req.WorkspaceFileAccess != nil {
			human.Spec.WorkspaceFileAccess = *req.WorkspaceFileAccess
		}

		if err := h.client.Update(ctx, &human); err != nil {
			if apierrors.IsConflict(err) && attempt+1 < k8sUpdateMaxRetries {
				time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
				continue
			}
			writeK8sError(w, "update human", err)
			return
		}

		// Audit wiring point (#1220 §8 event table, line 1): a capability
		// grant/revoke is a sensitive-surface change and is recorded on
		// both audit layers.
		if req.Capabilities != nil {
			h.auditCapabilityChange(ctx, name, caller, capsBefore, human.Spec.Capabilities)
		}

		// Audit wiring point: a model-grant change is a sensitive-surface
		// change and is recorded on both audit layers.
		if req.ModelAccess != nil {
			h.auditModelAccessChange(ctx, name, caller, modelAccessBefore, human.Spec.ModelAccess)
		}

		// Audit wiring point (#1220 §8 event table, line 6): human scope
		// changes (permission level / accessible teams / accessible
		// workers) are sensitive-surface changes and are recorded on both
		// audit layers.
		h.auditHumanScopeChange(ctx, name, caller, plBefore, teamsBefore, workersBefore, human.Spec)

		httputil.WriteJSON(w, http.StatusOK, humanToResponse(&human))
		return
	}
}

// auditCapabilityChange emits one event per changed capability value
// (#1220 §8 event table, line 1: capability grant/revoke). Audit failures
// never break the update: the audit client logs durable-layer errors
// internally.
func (h *ResourceHandler) auditCapabilityChange(ctx context.Context, name string, caller *authpkg.CallerIdentity, before, after []string) {
	if h.audit == nil || caller == nil {
		return
	}
	beforeN := authpkg.NormalizeCapabilities(before)
	afterN := authpkg.NormalizeCapabilities(after)
	for _, cap := range diffStringSlices(beforeN, afterN) {
		h.audit.Record(ctx, audit.Event{
			Who: caller.Username, Role: caller.Role, Target: name,
			Action: "capability_grant", Capability: cap,
			Before: beforeN, After: afterN,
		})
	}
	for _, cap := range diffStringSlices(afterN, beforeN) {
		h.audit.Record(ctx, audit.Event{
			Who: caller.Username, Role: caller.Role, Target: name,
			Action: "capability_revoke", Capability: cap,
			Before: beforeN, After: afterN,
		})
	}
}

// auditHumanScopeChange emits one event per changed scope field
// (#1220 §8 event table, line 6: human scope change). Reordering a list
// without membership changes is not a change and emits no event. Audit
// failures never break the update: the audit client logs durable-layer
// errors internally.
func (h *ResourceHandler) auditHumanScopeChange(ctx context.Context, name string, caller *authpkg.CallerIdentity, plBefore int, teamsBefore, workersBefore []string, after v1beta1.HumanSpec) {
	if h.audit == nil || caller == nil {
		return
	}
	if after.PermissionLevel != plBefore {
		h.audit.Record(ctx, audit.Event{
			Who: caller.Username, Role: caller.Role, Target: name,
			Action: "permission_level_change",
			Before: []string{strconv.Itoa(plBefore)},
			After:  []string{strconv.Itoa(after.PermissionLevel)},
			Detail: fmt.Sprintf("permission_level %d -> %d", plBefore, after.PermissionLevel),
		})
	}
	auditScopeListChange(h.audit, ctx, name, caller, "accessible_teams_change", teamsBefore, after.AccessibleTeams)
	auditScopeListChange(h.audit, ctx, name, caller, "accessible_workers_change", workersBefore, after.AccessibleWorkers)
}

// auditScopeListChange records one scope-list field (accessible teams or
// workers) when its set membership changed.
func auditScopeListChange(ac *audit.Client, ctx context.Context, name string, caller *authpkg.CallerIdentity, action string, before, after []string) {
	if ac == nil || caller == nil {
		return
	}
	added := diffStringSlices(before, after)
	removed := diffStringSlices(after, before)
	if len(added) == 0 && len(removed) == 0 {
		return
	}
	ac.Record(ctx, audit.Event{
		Who: caller.Username, Role: caller.Role, Target: name,
		Action: action,
		Before: before, After: after,
		Detail: "added=[" + strings.Join(added, ", ") + "] removed=[" + strings.Join(removed, ", ") + "]",
	})
}

// humanScopeSummary renders the non-empty scope fields of a human spec as
// a controlled summary (never secret values) for create/delete audit
// events.
func humanScopeSummary(spec v1beta1.HumanSpec) []string {
	var out []string
	if spec.PermissionLevel >= 1 {
		out = append(out, "permission_level="+strconv.Itoa(spec.PermissionLevel))
	}
	if len(spec.AccessibleTeams) > 0 {
		out = append(out, "accessible_teams=["+strings.Join(spec.AccessibleTeams, ", ")+"]")
	}
	if len(spec.AccessibleWorkers) > 0 {
		out = append(out, "accessible_workers=["+strings.Join(spec.AccessibleWorkers, ", ")+"]")
	}
	return out
}

// auditHumanCreated records a human creation with its initial scope
// (#1220 §8 event table, line 6). The After list carries the granted
// scope summary.
func (h *ResourceHandler) auditHumanCreated(ctx context.Context, human *v1beta1.Human) {
	if h.audit == nil {
		return
	}
	caller := authpkg.CallerFromContext(ctx)
	if caller == nil {
		return
	}
	h.audit.Record(ctx, audit.Event{
		Who: caller.Username, Role: caller.Role, Target: human.Name,
		Action: "human_created", After: humanScopeSummary(human.Spec),
	})
}

// auditHumanDeleted records a human deletion with the scope that was
// revoked (#1220 §8 event table, line 6). The Before list carries the
// removed scope summary.
func (h *ResourceHandler) auditHumanDeleted(ctx context.Context, human *v1beta1.Human) {
	if h.audit == nil {
		return
	}
	caller := authpkg.CallerFromContext(ctx)
	if caller == nil {
		return
	}
	h.audit.Record(ctx, audit.Event{
		Who: caller.Username, Role: caller.Role, Target: human.Name,
		Action: "human_deleted", Before: humanScopeSummary(human.Spec),
	})
}

// diffStringSlices returns the elements present in b but not in a.
func diffStringSlices(a, b []string) []string {
	set := make(map[string]struct{}, len(a))
	for _, s := range a {
		set[s] = struct{}{}
	}
	var out []string
	for _, s := range b {
		if _, ok := set[s]; !ok {
			out = append(out, s)
		}
	}
	return out
}

// validateCapabilities rejects capability values outside the closed set
// (#1220 §3). The error message lists the valid values so the client can
// self-correct; the set itself is pinned in internal/auth
// (TestValidCapabilitiesMatchesDocumentedValueSet).
func validateCapabilities(caps *[]string) error {
	var invalid []string
	for _, c := range *caps {
		if !authpkg.IsValidCapability(authpkg.Capability(c)) {
			invalid = append(invalid, c)
		}
	}
	if len(invalid) > 0 {
		return fmt.Errorf("capabilities contains unknown value(s) %s; valid values: %s",
			strings.Join(invalid, ", "), strings.Join(authpkg.ValidCapabilityList(), ", "))
	}
	return nil
}

// errDanglingReference marks validation errors where a referenced Team or
// Worker does not exist (a client error, mapped to 400 by the caller).
// Any other error from validateHumanReferences is a backend lookup
// failure (mapped to a server error).
var errDanglingReference = errors.New("dangling reference")

// errInvalidModelAccess marks a structural violation of Human.modelAccess
// (bad role, table/inline XOR, duplicate scope, empty entry, …). It maps to
// 400; backend failures stay 500.
var errInvalidModelAccess = errors.New("invalid model access")

// validateHumanReferences rejects permission grants that point at missing
// Teams or Workers: a dangling reference silently widens nothing but leaves
// the human unable to reach a resource they believe they can. Missing
// references are returned wrapped in errDanglingReference; backend lookup
// failures (List/Get errors other than NotFound) are returned unwrapped so
// the caller can surface them as a server error instead of a 400.
func (h *ResourceHandler) validateHumanReferences(ctx context.Context, teams *[]string, workers *[]string) error {
	if teams != nil {
		var teamList v1beta1.TeamList
		if err := h.referenceReader().List(ctx, &teamList, client.InNamespace(h.namespace)); err != nil {
			return fmt.Errorf("list teams: %w", err)
		}
		existing := make(map[string]struct{}, len(teamList.Items))
		for i := range teamList.Items {
			if h.referenceOutOfScope(teamList.Items[i].Labels) {
				continue
			}
			existing[teamList.Items[i].Name] = struct{}{}
		}
		var missing []string
		for _, t := range *teams {
			if t == "" {
				continue
			}
			if _, ok := existing[t]; !ok {
				missing = append(missing, t)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("%w: accessibleTeams references missing teams: %s", errDanglingReference, strings.Join(missing, ", "))
		}
	}
	if workers != nil {
		var missing []string
		for _, wn := range *workers {
			if wn == "" {
				continue
			}
			var worker v1beta1.Worker
			if err := h.referenceReader().Get(ctx, client.ObjectKey{Name: wn, Namespace: h.namespace}, &worker); err != nil {
				if apierrors.IsNotFound(err) {
					missing = append(missing, wn)
					continue
				}
				return fmt.Errorf("get worker %s: %w", wn, err)
			}
			if h.referenceOutOfScope(worker.Labels) {
				missing = append(missing, wn)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("%w: accessibleWorkers references missing workers: %s", errDanglingReference, strings.Join(missing, ", "))
		}
	}
	return nil
}

// modelAccessRoleSet / modelAccessCLISet are the closed value sets of
// PR-A1a §6.
var (
	modelAccessRoleSet = map[string]struct{}{
		"":            {},
		"*":           {},
		"team_leader": {},
		"worker":      {},
	}
	modelAccessCLISet = map[string]struct{}{
		"qwen-code": {},
		"opencode":  {},
		"qoder":     {},
	}
)

// validateModelAccess enforces the PR-A1a §6 invariants on the per-human
// model-grant table. Structural violations are wrapped in
// errInvalidModelAccess (400); a scope referencing an unknown or
// out-of-scope ModelAccessTable is wrapped in errDanglingReference (400,
// table name in the message); backend lookup failures propagate unwrapped
// (500, per the reference-validation pattern).
func (h *ResourceHandler) validateModelAccess(ctx context.Context, spec *v1beta1.ModelAccessSpec) error {
	if spec == nil {
		return nil
	}
	if len(spec.Scopes) > 50 {
		return fmt.Errorf("%w: modelAccess.scopes: at most 50 scopes, got %d", errInvalidModelAccess, len(spec.Scopes))
	}
	seenRoles := map[string]struct{}{}
	for i := range spec.Scopes {
		sc := &spec.Scopes[i]
		if _, ok := modelAccessRoleSet[sc.Role]; !ok {
			return fmt.Errorf("%w: modelAccess.scopes[%d].role: %q is not one of \"\", \"*\", \"team_leader\", \"worker\"", errInvalidModelAccess, i, sc.Role)
		}
		hasInline := sc.Main != nil || sc.Spawn != nil || len(sc.CodingCli) > 0
		if sc.Table != "" && hasInline {
			return fmt.Errorf("%w: modelAccess.scopes[%d]: table and inline surfaces are mutually exclusive", errInvalidModelAccess, i)
		}
		if sc.Table == "" && !hasInline {
			return fmt.Errorf("%w: modelAccess.scopes[%d]: a scope needs a table or at least one inline surface", errInvalidModelAccess, i)
		}
		roleKey := sc.Role
		if roleKey == "" {
			roleKey = "*"
		}
		if _, dup := seenRoles[roleKey]; dup {
			return fmt.Errorf("%w: modelAccess.scopes[%d]: duplicate role %q", errInvalidModelAccess, i, sc.Role)
		}
		seenRoles[roleKey] = struct{}{}
		if err := validateModelAccessSurfaces(sc.Main, sc.Spawn, sc.CodingCli); err != nil {
			return fmt.Errorf("%w: modelAccess.scopes[%d]: %w", errInvalidModelAccess, i, err)
		}
		if sc.Table != "" {
			if h.modelAccessTables != nil {
				// R3-1: validate against the service-owned rows. A dangling
				// reference keeps the same 400 errDanglingReference shape;
				// any other service failure propagates as a 500 (never a
				// silent success).
				if _, terr := h.modelAccessTables.GetModelAccessTableSpec(ctx, sc.Table); terr != nil {
					if errors.Is(terr, authpkg.ErrModelAccessTableNotFound) {
						return fmt.Errorf("%w: unknown model access table %q", errDanglingReference, sc.Table)
					}
					return fmt.Errorf("get model access table %s: %w", sc.Table, terr)
				}
				continue
			}
			var table v1beta1.ModelAccessTable
			if err := h.referenceReader().Get(ctx, client.ObjectKey{Name: sc.Table, Namespace: h.namespace}, &table); err != nil {
				if apierrors.IsNotFound(err) || h.referenceOutOfScope(table.Labels) {
					return fmt.Errorf("%w: unknown model access table %q", errDanglingReference, sc.Table)
				}
				return fmt.Errorf("get model access table %s: %w", sc.Table, err)
			}
		}
	}
	return nil
}

// validateModelAccessSurfaces checks the inline surfaces of one scope or
// one table spec: per-surface entry limits, non-empty (provider, model),
// duplicate models within a surface, and the closed CLI set.
func validateModelAccessSurfaces(main, spawn *v1beta1.ModelAccessSurface, cli []v1beta1.ModelAccessCli) error {
	if err := validateModelAccessSurface(main, "main"); err != nil {
		return err
	}
	if err := validateModelAccessSurface(spawn, "spawn"); err != nil {
		return err
	}
	if len(cli) > 3 {
		return fmt.Errorf("codingCli: at most 3 entries, got %d", len(cli))
	}
	seen := map[string]struct{}{}
	for i := range cli {
		c := &cli[i]
		if _, ok := modelAccessCLISet[c.CLI]; !ok {
			return fmt.Errorf("codingCli[%d].cli: %q is not one of qwen-code, opencode, qoder", i, c.CLI)
		}
		if _, dup := seen[c.CLI]; dup {
			return fmt.Errorf("codingCli[%d]: duplicate cli %q", i, c.CLI)
		}
		seen[c.CLI] = struct{}{}
		if err := validateModelAccessSurfaceEntries(c.Entries, "codingCli["+c.CLI+"]"); err != nil {
			return err
		}
	}
	return nil
}

// validateModelAccessSurface checks one optional surface wrapper.
func validateModelAccessSurface(s *v1beta1.ModelAccessSurface, label string) error {
	if s == nil {
		return nil
	}
	return validateModelAccessSurfaceEntries(s.Entries, label)
}

// validateModelAccessSurfaceEntries is the per-entry rule set (PR-A1a §6.6):
// at most 200 entries, non-empty provider/model after TrimSpace, and no
// duplicate model within the same surface.
func validateModelAccessSurfaceEntries(entries []v1beta1.ModelAccessEntry, label string) error {
	if len(entries) > 200 {
		return fmt.Errorf("%s: at most 200 entries, got %d", label, len(entries))
	}
	seen := map[string]struct{}{}
	for _, e := range entries {
		provider := strings.TrimSpace(e.Provider)
		model := strings.TrimSpace(e.Model)
		if provider == "" {
			return fmt.Errorf("%s: entry with empty provider", label)
		}
		if model == "" {
			return fmt.Errorf("%s: entry with empty model", label)
		}
		if _, dup := seen[model]; dup {
			return fmt.Errorf("%s: duplicate model %q", label, model)
		}
		seen[model] = struct{}{}
	}
	return nil
}

// validateModelAccessTableSpec reuses the scope surface checks for the body
// of a shared ModelAccessTable.
func validateModelAccessTableSpec(spec *v1beta1.ModelAccessTableSpec) error {
	return validateModelAccessSurfaces(spec.Main, spec.Spawn, spec.CodingCli)
}

// modelAccessSummary renders a one-line per-scope role/table/row-count
// summary for the audit trail — never the full entry list.
func modelAccessSummary(spec *v1beta1.ModelAccessSpec) string {
	if spec == nil {
		return "(none)"
	}
	parts := make([]string, 0, len(spec.Scopes))
	for _, sc := range spec.Scopes {
		role := sc.Role
		if role == "" {
			role = "*"
		}
		part := role
		if sc.Table != "" {
			part += " table=" + sc.Table
		}
		if sc.Main != nil {
			part += fmt.Sprintf(" main=%d", len(sc.Main.Entries))
		}
		if sc.Spawn != nil {
			part += fmt.Sprintf(" spawn=%d", len(sc.Spawn.Entries))
		}
		for _, c := range sc.CodingCli {
			part += fmt.Sprintf(" %s=%d", c.CLI, len(c.Entries))
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

// auditModelAccessChange records a model-grant change on both audit layers.
// Before/After carry the compact per-scope summaries; a no-op rewrite
// (identical policy) emits no event. Audit failures never break the
// update: the audit client logs durable-layer errors internally.
func (h *ResourceHandler) auditModelAccessChange(ctx context.Context, name string, caller *authpkg.CallerIdentity, before, after *v1beta1.ModelAccessSpec) {
	if h.audit == nil || caller == nil || reflect.DeepEqual(before, after) {
		return
	}
	beforeSummary := modelAccessSummary(before)
	afterSummary := modelAccessSummary(after)
	h.audit.Record(ctx, audit.Event{
		Who: caller.Username, Role: caller.Role, Target: name,
		Action: "model_access_update",
		Before: []string{beforeSummary},
		After:  []string{afterSummary},
		Detail: "model_access " + beforeSummary + " -> " + afterSummary,
	})
}

// leaderHumanListAllowed reports whether a Team Leader may see a Human in
// their scoped GET /api/v1/humans: deployment admins (L1), humans whose
// accessibleTeams names the leader's Team (resource or display name), and
// the Team's own admin/humanMembers. Roster entries match by name or Matrix
// user id, mirroring the Team admin/member identity fields.
func leaderHumanListAllowed(team *v1beta1.Team, human *v1beta1.Human) bool {
	if human == nil {
		return false
	}
	if human.Spec.PermissionLevel == 1 {
		return true
	}
	if team == nil {
		return false
	}
	teamName := team.Spec.EffectiveTeamName(team.Name)
	for _, name := range human.Spec.AccessibleTeams {
		if name == team.Name || name == teamName {
			return true
		}
	}
	humanID := human.Status.MatrixUserID
	matches := func(name, matrixUserID string) bool {
		if name != "" && name == human.Name {
			return true
		}
		return matrixUserID != "" && humanID != "" && matrixUserID == humanID
	}
	if admin := team.Spec.Admin; admin != nil && matches(admin.Name, admin.MatrixUserID) {
		return true
	}
	for _, member := range team.Spec.HumanMembers {
		if matches(member.Name, member.MatrixUserID) {
			return true
		}
	}
	return false
}

func (h *ResourceHandler) ListHumans(w http.ResponseWriter, r *http.Request) {
	// fields selects a slim projection of each list row (issue #1475);
	// parsed before any cluster access (fail-closed 400). Absent (or
	// "all") keeps the default full response byte-identical.
	fieldViews, err := parseHumanListFields(r.URL.Query().Get("fields"))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	var list v1beta1.HumanList
	if err := h.client.List(r.Context(), &list, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "list humans", err)
		return
	}

	// Team leaders list only the humans who can open a Leader DM in their
	// own Team: L1 humans, humans whose accessibleTeams covers the Team,
	// and the Team's admin/humanMembers. The Human registry is otherwise
	// admin/manager-only, so a leader must never enumerate other Teams'
	// people. Fail closed: an unresolved or unreadable Team yields an empty
	// list rather than the full registry.
	caller := authpkg.CallerFromContext(r.Context())
	leaderScoped := caller != nil && caller.Role == authpkg.RoleTeamLeader
	var leaderTeam *v1beta1.Team
	if leaderScoped && caller.Team != "" {
		team := &v1beta1.Team{}
		if err := h.client.Get(r.Context(), client.ObjectKey{Namespace: h.namespace, Name: caller.Team}, team); err == nil {
			leaderTeam = team
		} else if !apierrors.IsNotFound(err) {
			log.Printf("list humans: resolve leader team %q: %v", caller.Team, err)
		}
	}

	humans := make([]HumanResponse, 0, len(list.Items))
	for i := range list.Items {
		human := &list.Items[i]
		if leaderScoped && (leaderTeam == nil || !leaderHumanListAllowed(leaderTeam, human)) {
			continue
		}
		response := humanListToResponse(human)
		response.PasswordResetAvailable = h.passwordResetEnabled && h.passwordResetter != nil && canResetHumanPassword(human)
		humans = append(humans, response)
	}

	if fieldViews == listFieldsAll {
		httputil.WriteJSON(w, http.StatusOK, HumanListResponse{Humans: humans, Total: len(humans)})
		return
	}
	// Projected rows share the envelope shape (humans/total) but carry
	// only the requested view per row.
	projected := make([]any, 0, len(humans))
	for i := range humans {
		projected = append(projected, projectHumanListRow(humans[i], fieldViews))
	}
	httputil.WriteJSON(w, http.StatusOK, humanListProjection{Humans: projected, Total: len(humans)})
}

func (h *ResourceHandler) DeleteHuman(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "human name is required")
		return
	}

	human := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace},
	}
	// Read before delete so the revoked scope can be recorded (#1220 §8
	// event table, line 6). A missing object is still a plain 404 with
	// no audit event.
	if err := h.client.Get(r.Context(), client.ObjectKeyFromObject(human), human); err != nil {
		writeK8sError(w, "get human for delete", err)
		return
	}
	if err := h.client.Delete(r.Context(), human); err != nil {
		writeK8sError(w, "delete human", err)
		return
	}

	// Audit wiring point (#1220 §8 event table, line 6): deleting a human
	// revokes all of its access and is recorded on both audit layers.
	h.auditHumanDeleted(r.Context(), human)

	w.WriteHeader(http.StatusNoContent)
}

// --- Managers ---

func (h *ResourceHandler) CreateManager(w http.ResponseWriter, r *http.Request) {
	var req CreateManagerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}
	runtime := backend.ResolveRuntime(req.Runtime, h.defaultManagerRuntime)
	if backend.BrowserSubscription(runtime) {
		httputil.WriteError(w, 400, "browser subscription is worker only")
		return
	}
	if !validateNativeSelection(w, runtime, req.NativeModel, req.NativeEffort) {
		return
	}
	if backend.IsSubscription(runtime) {
		req.Runtime = runtime
		if req.Model != "" || req.ModelProvider != "" {
			httputil.WriteError(w, http.StatusBadRequest, "subscription uses native account authorization")
			return
		}
	} else if req.Model == "" {
		httputil.WriteError(w, http.StatusBadRequest, "model is required")
		return
	}

	if !h.checkModelBinding(w, r.Context(), req.ModelProvider, req.Model) {
		return
	}

	mgr := &v1beta1.Manager{
		ObjectMeta: metav1.ObjectMeta{
			Name:      req.Name,
			Namespace: h.namespace,
		},
		Spec: v1beta1.ManagerSpec{
			Model:         req.Model,
			ModelProvider: req.ModelProvider,
			NativeModel:   req.NativeModel,
			NativeEffort:  req.NativeEffort,
			Runtime:       req.Runtime,
			Image:         req.Image,
			Soul:          req.Soul,
			Agents:        req.Agents,
			Skills:        req.Skills,
			ApprovalMode:  req.ApprovalMode,
			McpServers:    req.McpServers,
			Package:       req.Package,
			State:         req.State,
			Resources:     req.Resources,
		},
	}
	if req.Config != nil {
		if !validateManagerIdleTimeout(w, req.Config.WorkerIdleTimeout) {
			return
		}
		mgr.Spec.Config = *req.Config
	}

	if !validApprovalMode(mgr.Spec.ApprovalMode) {
		httputil.WriteError(w, http.StatusBadRequest, "approvalMode must be ask or allow")
		return
	}
	if err := validateMCPApprovals(mgr.Spec.McpServers); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.stampControllerLabel(&mgr.ObjectMeta)

	if err := h.client.Create(r.Context(), mgr); err != nil {
		writeK8sError(w, "create manager", err)
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, managerToResponse(mgr))
}

func (h *ResourceHandler) GetManager(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "manager name is required")
		return
	}

	var mgr v1beta1.Manager
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &mgr); err != nil {
		writeK8sError(w, "get manager", err)
		return
	}

	resp := h.managerResponseForCaller(r, &mgr)
	if canManageWorkerEnv(r) {
		resp.Env = mgr.Spec.Env
		if resp.Env == nil {
			resp.Env = map[string]string{}
		}
		resp.EnvEditable = true
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (h *ResourceHandler) ListManagers(w http.ResponseWriter, r *http.Request) {
	var list v1beta1.ManagerList
	if err := h.client.List(r.Context(), &list, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "list managers", err)
		return
	}

	managers := make([]ManagerResponse, 0, len(list.Items))
	for i := range list.Items {
		managers = append(managers, h.managerResponseForCaller(r, &list.Items[i]))
	}

	httputil.WriteJSON(w, http.StatusOK, ManagerListResponse{Managers: managers, Total: len(managers)})
}

func (h *ResourceHandler) UpdateManager(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "manager name is required")
		return
	}

	var req UpdateManagerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if !h.validateManagerEnvRequest(w, r, req.Env) {
		return
	}

	ctx := r.Context()
	for attempt := 0; attempt < k8sUpdateMaxRetries; attempt++ {
		var mgr v1beta1.Manager
		if err := h.client.Get(ctx, client.ObjectKey{Name: name, Namespace: h.namespace}, &mgr); err != nil {
			writeK8sError(w, "get manager for update", err)
			return
		}
		if mgr.Annotations[v1beta1.AnnotationPromptSource] == v1beta1.PromptSourceWorkspace &&
			(req.Soul != "" || req.Agents != "" || req.Package != "" || req.Runtime != "" && req.Runtime != backend.ResolveRuntime(mgr.Spec.Runtime, h.defaultManagerRuntime)) {
			httputil.WriteError(w, http.StatusConflict, "workspace prompt Managers require the prompt endpoint and their existing runtime")
			return
		}

		oldModel, oldProvider := mgr.Spec.Model, mgr.Spec.ModelProvider
		targetRuntime := backend.ResolveRuntime(req.Runtime, backend.ResolveRuntime(mgr.Spec.Runtime, h.defaultManagerRuntime))
		if backend.BrowserSubscription(targetRuntime) {
			httputil.WriteError(w, 400, "browser subscription is worker only")
			return
		}
		if targetRuntime != backend.ResolveRuntime(mgr.Spec.Runtime, h.defaultManagerRuntime) {
			mgr.Spec.NativeModel, mgr.Spec.NativeEffort = "", ""
		}
		if !patchNativeSelection(w, targetRuntime, &mgr.Spec.NativeModel, &mgr.Spec.NativeEffort, req.NativeModel, req.NativeEffort) {
			return
		}
		if backend.IsSubscription(targetRuntime) {
			if req.Model != "" || (req.ModelProvider != nil && *req.ModelProvider != "") {
				httputil.WriteError(w, http.StatusBadRequest, "subscription uses native account authorization")
				return
			}
			mgr.Spec.Model, mgr.Spec.ModelProvider = "", ""
		}
		if req.Env != nil {
			mgr.Spec.Env = req.Env
		}
		if req.Model != "" {
			mgr.Spec.Model = req.Model
		}
		if req.ModelProvider != nil {
			mgr.Spec.ModelProvider = *req.ModelProvider
		}
		if (mgr.Spec.Model != oldModel || mgr.Spec.ModelProvider != oldProvider) &&
			!h.checkModelBinding(w, ctx, mgr.Spec.ModelProvider, mgr.Spec.Model) {
			return
		}
		if req.Runtime != "" {
			if !strings.EqualFold(mgr.Spec.Runtime, req.Runtime) && req.Image == "" {
				mgr.Spec.Image = ""
			}
			mgr.Spec.Runtime = req.Runtime
		}
		if req.Image != "" {
			mgr.Spec.Image = req.Image
		}
		if req.Soul != "" {
			mgr.Spec.Soul = req.Soul
		}
		if req.Agents != "" {
			mgr.Spec.Agents = req.Agents
		}
		if req.Skills != nil {
			mgr.Spec.Skills = req.Skills
		}
		if req.ApprovalMode != nil {
			mgr.Spec.ApprovalMode = *req.ApprovalMode
		}
		if req.McpServers != nil {
			mgr.Spec.McpServers = req.McpServers
		}
		if req.Package != "" {
			mgr.Spec.Package = req.Package
		}
		if req.Config != nil {
			if !validateManagerIdleTimeout(w, req.Config.WorkerIdleTimeout) {
				return
			}
			mgr.Spec.Config = *req.Config
		}
		if req.State != nil {
			mgr.Spec.State = req.State
		}
		if req.Resources != nil {
			mgr.Spec.Resources = req.Resources
		}

		if !validApprovalMode(mgr.Spec.ApprovalMode) {
			httputil.WriteError(w, http.StatusBadRequest, "approvalMode must be ask or allow")
			return
		}
		if err := validateMCPApprovals(mgr.Spec.McpServers); err != nil {
			httputil.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := h.client.Update(ctx, &mgr); err != nil {
			if apierrors.IsConflict(err) && attempt+1 < k8sUpdateMaxRetries {
				time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
				continue
			}
			writeK8sError(w, "update manager", err)
			return
		}

		resp := h.managerResponseForCaller(r, &mgr)
		if canManageWorkerEnv(r) {
			resp.Env = mgr.Spec.Env
			if resp.Env == nil {
				resp.Env = map[string]string{}
			}
			resp.EnvEditable = true
		}
		httputil.WriteJSON(w, http.StatusOK, resp)
		return
	}
}

func (h *ResourceHandler) DeleteManager(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "manager name is required")
		return
	}

	mgr := &v1beta1.Manager{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace},
	}
	if err := h.client.Delete(r.Context(), mgr); err != nil {
		writeK8sError(w, "delete manager", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// --- Conversion helpers ---

func workerToResponse(w *v1beta1.Worker) WorkerResponse {
	resp := WorkerResponse{
		EnvEditable:                  true,
		Env:                          w.Spec.Env,
		Name:                         w.Name,
		WorkerName:                   w.Spec.WorkerName,
		Phase:                        w.Status.Phase,
		State:                        w.Spec.DesiredState(),
		Model:                        w.Spec.Model,
		ModelProvider:                w.Spec.ModelProvider,
		NativeModel:                  w.Spec.NativeModel,
		NativeEffort:                 w.Spec.NativeEffort,
		SubagentModel:                w.Spec.SubagentModel,
		LlmStreamFirstContentTimeout: w.Spec.LlmStreamFirstContentTimeout,
		LlmStreamIdleTimeout:         w.Spec.LlmStreamIdleTimeout,
		IdleTimeout:                  w.Spec.IdleTimeout,
		LlmMaxRetries:                w.Spec.LlmMaxRetries,
		LlmBackoffBase:               w.Spec.LlmBackoffBase,
		LlmBackoffCap:                w.Spec.LlmBackoffCap,
		LlmMaxConcurrent:             w.Spec.LlmMaxConcurrent,
		LlmMaxQpm:                    w.Spec.LlmMaxQpm,
		LlmRateLimitPause:            w.Spec.LlmRateLimitPause,
		LlmRateLimitJitter:           w.Spec.LlmRateLimitJitter,
		LlmAcquireTimeout:            w.Spec.LlmAcquireTimeout,
		Runtime:                      w.Spec.Runtime,
		PromptSource:                 w.Annotations[v1beta1.AnnotationPromptSource],
		Image:                        w.Spec.Image,
		Identity:                     w.Spec.Identity,
		Soul:                         w.Spec.Soul,
		Agents:                       w.Spec.Agents,
		Skills:                       w.Spec.Skills,
		ApprovalMode:                 w.Spec.ApprovalMode,
		McpServers:                   w.Spec.McpServers,
		Package:                      w.Spec.Package,
		BackendRuntime:               w.Spec.GetBackendRuntime(),
		ContainerManaged:             w.Spec.DesiredContainerMan(),
		ChannelPolicy:                w.Spec.ChannelPolicy,
		ContainerState:               w.Status.ContainerState,
		MatrixUserID:                 w.Status.MatrixUserID,
		RoomID:                       w.Status.RoomID,
		Updating:                     w.Status.ObservedGeneration > 0 && w.Status.ObservedGeneration < w.Generation,
		Retrying:                     w.Generation > 0 && w.Status.RetryingGeneration == w.Generation,
		Message:                      w.Status.Message,
		LastActiveAt:                 w.Status.LastActiveAt,
		AgentStatus:                  w.Status.AgentStatus,
		RunningTaskCount:             w.Status.RunningTaskCount,
		LastRunAt:                    w.Status.LastRunAt,
		LastFinishAt:                 w.Status.LastFinishAt,
		SkillWarnings:                w.Status.SkillWarnings,
		SkillHotReload: w.Status.Phase == "Running" && w.Status.SpecHash != "" &&
			w.Status.SpecHash == w.Status.SkillHotReloadSpecHash &&
			((w.Spec.Runtime != backend.RuntimeHermes && w.Spec.Runtime != backend.RuntimeOpenHuman) || w.Status.SkillHotReloadBaseHash != ""),
		MatrixSyncReady:   w.Status.MatrixSyncReady,
		MatrixSyncReadyAt: w.Status.MatrixSyncReadyAt,
	}
	if backend.SupportsAutonomousChecks(w.Spec.Runtime) {
		setAutonomousChecks(&resp, agentconfig.ResolveLLMHeartbeat(w.Spec.LlmHeartbeatEnabled, nil))
		available := w.Spec.Runtime == backend.RuntimeOpenClaw
		if reportedAt, err := time.Parse(time.RFC3339, w.Status.AutonomousChecksReportedAt); err == nil &&
			w.Status.Phase == "Running" && time.Since(reportedAt) < 2*time.Minute {
			available = true
		}
		resp.AutonomousChecksAvailable = &available
	}
	resp.RuntimeDeprecated = strings.EqualFold(w.Spec.Runtime, backend.RuntimeCopaw)
	if resp.Phase == "" {
		resp.Phase = "Pending"
	}
	for _, ep := range w.Status.ExposedPorts {
		resp.ExposedPorts = append(resp.ExposedPorts, ExposedPortInfo{Port: ep.Port, Domain: ep.Domain})
	}
	return resp
}

// sanitizeWorkerResponseForL3 scrubs credential material from a worker
// response before it is served to an L3 (worker-scoped) reader. The MCP
// server URLs are the credential-bearing field: an endpoint URL may embed
// the API key in the query (?api_key=..., ?apiKey=..., ?key=...) or in the
// userinfo component (https://user:pass@host). Each URL is reduced to
// scheme://host[:port]/path — the query and fragment are unclassified
// input and dropped wholesale, not filtered key by key. No other
// WorkerResponse field carries
// secret material on the L3 read surfaces (audited: channel configs are
// sanitized separately on the channel routes; the approval endpoint returns
// a single level; checkpoints/workspace-files hide as 404 for L3; the
// runtime-status endpoint is authorizer-denied for humans).
func sanitizeWorkerResponseForL3(resp *WorkerResponse) {
	for i := range resp.McpServers {
		resp.McpServers[i].URL = sanitizeMCPURLForL3(resp.McpServers[i].URL)
		resp.McpServers[i].Headers = nil
	}
}

// stripWorkerMCPHeaders removes per-server MCP headers (which may carry
// credentials such as the per-agent ReMe bearer token) from a worker response
// served to a caller that may not manage worker env (below admin/manager).
func stripWorkerMCPHeaders(resp *WorkerResponse) {
	for i := range resp.McpServers {
		resp.McpServers[i].Headers = nil
	}
}

// sanitizeMCPURLForL3 reduces an MCP endpoint URL to the metadata an L3
// (worker-scoped) reader may safely see: scheme, host, port and path.
//
// MCP endpoints are arbitrary external URLs, so their query strings are
// unclassified input. A denylist of known credential field names (such as
// the L3 channel-config denylist) cannot be a complete credential contract
// for that namespace — apiKey, key, token, or any vendor-specific name may
// carry a secret. The query and fragment are therefore dropped wholesale,
// along with the userinfo component (always secret in this context); no
// query value, classified or not, is exposed to L3. scheme://host[:port]/
// path still identifies the endpoint without exposing values.
//
// A URL without userinfo, query, or fragment is returned byte-identical.
// It fails closed: a URL that cannot be parsed, is not absolute, or has no
// host is a URL we cannot prove clean, so it is omitted entirely.
func sanitizeMCPURLForL3(raw string) string {
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" {
		return ""
	}
	if u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		return raw
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String()
}

func teamToResponse(t *v1beta1.Team) TeamResponse {
	resp := TeamResponse{
		Name:                         t.Name,
		TeamName:                     t.Spec.EffectiveTeamName(t.Name),
		Phase:                        t.Status.Phase,
		Description:                  t.Spec.Description,
		GitHubRepository:             t.Spec.GitHubRepository,
		LeaderResponsibilities:       t.Spec.LeaderResponsibilities,
		Admin:                        t.Spec.Admin,
		HumanMembers:                 t.Spec.HumanMembers,
		WorkerMembers:                t.Spec.WorkerMembers,
		ExternalAgentMembers:         t.Spec.ExternalAgentMembers,
		AllowLeaderPromptEdit:        t.Spec.AllowLeaderPromptEdit,
		HeartbeatEvery:               t.Spec.HeartbeatEvery,
		TeamRoomID:                   t.Status.TeamRoomID,
		LeaderDMRoomID:               t.Status.LeaderDMRoomID,
		LeaderReady:                  t.Status.LeaderReady,
		ReadyWorkers:                 t.Status.ReadyWorkers,
		TotalWorkers:                 t.Status.TotalWorkers,
		Message:                      t.Status.Message,
		SubagentModel:                t.Spec.SubagentModel,
		LlmStreamFirstContentTimeout: t.Spec.LlmStreamFirstContentTimeout,
		LlmStreamIdleTimeout:         t.Spec.LlmStreamIdleTimeout,
		LlmMaxRetries:                t.Spec.LlmMaxRetries,
		LlmBackoffBase:               t.Spec.LlmBackoffBase,
		LlmBackoffCap:                t.Spec.LlmBackoffCap,
		LlmMaxConcurrent:             t.Spec.LlmMaxConcurrent,
		LlmMaxQpm:                    t.Spec.LlmMaxQpm,
		LlmRateLimitPause:            t.Spec.LlmRateLimitPause,
		LlmRateLimitJitter:           t.Spec.LlmRateLimitJitter,
		LlmAcquireTimeout:            t.Spec.LlmAcquireTimeout,
	}
	if resp.Phase == "" {
		resp.Phase = "Pending"
	}
	for _, ref := range t.Spec.WorkerMembers {
		if ref.Role == "team_leader" {
			resp.LeaderName = ref.Name
			continue
		}
		resp.WorkerNames = append(resp.WorkerNames, ref.Name)
	}
	for _, ms := range t.Status.Members {
		if len(ms.ExposedPorts) == 0 {
			continue
		}
		if resp.WorkerExposedPorts == nil {
			resp.WorkerExposedPorts = make(map[string][]ExposedPortInfo)
		}
		for _, p := range ms.ExposedPorts {
			resp.WorkerExposedPorts[ms.Name] = append(resp.WorkerExposedPorts[ms.Name], ExposedPortInfo{Port: p.Port, Domain: p.Domain})
		}
	}
	return resp
}

func managerToResponse(m *v1beta1.Manager) ManagerResponse {
	resp := ManagerResponse{
		Config:        m.Spec.Config,
		ApprovalMode:  m.Spec.ApprovalMode,
		Ready:         m.Status.Ready,
		Name:          m.Name,
		Phase:         m.Status.Phase,
		State:         m.Spec.DesiredState(),
		Model:         m.Spec.Model,
		ModelProvider: m.Spec.ModelProvider,
		NativeModel:   m.Spec.NativeModel,
		NativeEffort:  m.Spec.NativeEffort,
		Runtime:       m.Spec.Runtime,
		Image:         m.Spec.Image,
		MatrixUserID:  m.Status.MatrixUserID,
		RoomID:        m.Status.RoomID,
		Version:       m.Status.Version,
		Message:       m.Status.Message,
		WelcomeSent:   m.Status.WelcomeSent,
	}
	resp.RuntimeDeprecated = strings.EqualFold(m.Spec.Runtime, backend.RuntimeCopaw)
	if resp.Phase == "" {
		resp.Phase = "Pending"
	}
	return resp
}

func humanToResponse(h *v1beta1.Human) HumanResponse {
	resp := HumanResponse{
		SystemAdmin:         h.Labels[v1beta1.LabelSystemAdmin] == "true",
		Name:                h.Name,
		Phase:               h.Status.Phase,
		DisplayName:         h.Spec.DisplayName,
		Email:               h.Spec.Email,
		PermissionLevel:     h.Spec.PermissionLevel,
		AccessibleTeams:     h.Spec.AccessibleTeams,
		AccessibleWorkers:   h.Spec.AccessibleWorkers,
		Capabilities:        h.Spec.Capabilities,
		Note:                h.Spec.Note,
		MatrixUserID:        h.Status.MatrixUserID,
		InitialPassword:     h.Status.InitialPassword,
		Rooms:               h.Status.Rooms,
		Message:             h.Status.Message,
		ModelAccess:         h.Spec.ModelAccess,
		CanCreateTeams:      h.Spec.CanCreateTeams,
		MaxTeams:            h.Spec.MaxTeams,
		CanCreateWorkers:    h.Spec.CanCreateWorkers,
		MaxWorkers:          h.Spec.MaxWorkers,
		WorkspaceQuotaBytes: h.Spec.WorkspaceQuotaBytes,
		WorkspaceFileAccess: h.Spec.WorkspaceFileAccess,
		WorkspaceAccess:     h.Spec.WorkspaceAccess,
	}
	if resp.Phase == "" {
		resp.Phase = "Pending"
	}
	return resp
}

// humanListToResponse renders a human for a LIST body: identical to
// humanToResponse except initialPassword, which no list response carries
// (issue #1475: the one-shot provisioning credential must not ride along
// on every enumeration). The detail endpoints keep returning it via
// humanToResponse.
func humanListToResponse(h *v1beta1.Human) HumanResponse {
	resp := humanToResponse(h)
	resp.InitialPassword = ""
	return resp
}

// findTeamForMember reports whether the given worker name is a member
// (leader or worker) of any Team in the current namespace.
func (h *ResourceHandler) findTeamForMember(ctx context.Context, name string) (string, bool, error) {
	team, _, ok, err := findTeamMember(ctx, h.client, h.namespace, name)
	if err != nil || !ok {
		return "", false, err
	}
	return team.Name, true, nil
}

// checkScopedWorkerUpdate enforces the scoped write boundary on worker
// updates for L2 humans (#1220 §5/§9,). Team leaders cannot write resource
// configuration, including when this handler is used without middleware.
// L2 humans may touch only the non-sensitive surfaces: skills (public-catalog assignment)
// and mcpServers — the gateway credential is attached at generation time
// only to entries on the trusted AI gateway host (GenerateMcporterConfig,
// #1220 §7), so an external URL no longer receives the key and writing
// mcpServers is no longer a credential-exfiltration path. remoteSkills
// (arbitrary external registries whose source URIs may embed tokens) is
// gated on the external_sources capability; team leaders are
// service-account scoped and never carry it. The model slot is grant-gated
// for L2 humans (PR- §2.3: value-changing writes are checked against the
// caller's effective grant set; team leaders stay hard-forbidden).
// Everything else (image, identity, resources, ...) is the team owner's /
// admin's domain.
// The worker must be a member of one of the caller's accessibleTeams —
// standalone workers are hidden from scoped readers (ListWorkers), so they
// are hidden here as well (404 keeps the endpoint probe-resistant,).
// The middleware still carries the ActionUpdate+requireSameTeam scope; this
// handler is the field-level boundary (same pattern as the #1216 approval
// proxy — the middleware cannot parse the request body).
// TestL2WorkerUpdateFieldPolicyCoversAllRequestFields pins the policy so no
// field of UpdateWorkerRequest becomes scoped-writable by omission.
// Returns (0, "") when the update is allowed.
func (h *ResourceHandler) checkScopedWorkerUpdate(ctx context.Context, caller *authpkg.CallerIdentity, name string, req *UpdateWorkerRequest) (int, string) {
	team, _, ok, err := findTeamMember(ctx, h.client, h.namespace, name)
	if err != nil {
		return http.StatusInternalServerError, "lookup worker team: " + err.Error()
	}
	if !ok {
		return http.StatusNotFound, "worker: not found"
	}
	// Out-of-scope workers are hidden from L2 readers on the read path
	// (GET → 404, LIST → filtered). The update path must not reopen that
	// probe surface: a 403 here would let a scoped human enumerate workers
	// it cannot see and learn which team owns them .
	if !caller.TeamMatches(team.Name) {
		return http.StatusNotFound, "worker: not found"
	}
	if caller.Role == authpkg.RoleTeamLeader {
		return http.StatusForbidden, "team leaders cannot update Worker resources; ask Manager or platform Admin"
	}
	var forbidden []string
	if req.NativeModel != nil {
		forbidden = append(forbidden, "nativeModel")
	}
	if req.NativeEffort != nil {
		forbidden = append(forbidden, "nativeEffort")
	}
	if req.IdleTimeout != nil {
		forbidden = append(forbidden, "idleTimeout")
	}
	if req.LlmHeartbeatEnabled != nil {
		forbidden = append(forbidden, "autonomousChecksEnabled")
	}
	if req.WorkerName != "" {
		forbidden = append(forbidden, "workerName")
	}
	// model / subagentModel: for team leaders the model slot remains a
	// decision-layer field owned by the team owner / admin (L1). For L2
	// humans it is grant-gated instead (PR- §2.3): only a value change is
	// checked against the caller's effective set, so identical writes pass —
	// enforced in checkHumanModelUpdate, not in this forbidden list.
	if caller.Role != authpkg.RoleHuman {
		if req.Model != "" {
			forbidden = append(forbidden, "model")
		}
		// subagentModel sits with model: the pointer check also covers an
		// explicit clear ("" present).
		if req.SubagentModel != nil {
			forbidden = append(forbidden, "subagentModel")
		}
	}
	// llmStream* sit with model: LLM behavior tuning is a decision-layer
	// field of the team owner / admin (L1). Same pointer check covers the
	// explicit-clear case.
	if req.LlmStreamFirstContentTimeout != nil {
		forbidden = append(forbidden, "llmStreamFirstContentTimeout")
	}
	if req.LlmStreamIdleTimeout != nil {
		forbidden = append(forbidden, "llmStreamIdleTimeout")
	}
	if req.LlmMaxRetries != nil {
		forbidden = append(forbidden, "llmMaxRetries")
	}
	if req.LlmBackoffBase != nil {
		forbidden = append(forbidden, "llmBackoffBase")
	}
	if req.LlmBackoffCap != nil {
		forbidden = append(forbidden, "llmBackoffCap")
	}
	if req.LlmMaxConcurrent != nil {
		forbidden = append(forbidden, "llmMaxConcurrent")
	}
	if req.LlmMaxQpm != nil {
		forbidden = append(forbidden, "llmMaxQpm")
	}
	if req.LlmRateLimitPause != nil {
		forbidden = append(forbidden, "llmRateLimitPause")
	}
	if req.LlmRateLimitJitter != nil {
		forbidden = append(forbidden, "llmRateLimitJitter")
	}
	if req.LlmAcquireTimeout != nil {
		forbidden = append(forbidden, "llmAcquireTimeout")
	}
	// modelProvider is grant-gated for L2 humans too (PR- §2.3): it must
	// travel with model (model_pair_required), so it never lands in this
	// forbidden list for humans — checkHumanModelUpdate owns both outcomes.
	if req.ModelProvider != nil && caller.Role != authpkg.RoleHuman {
		forbidden = append(forbidden, "modelProvider")
	}
	if req.ApprovalMode != nil {
		forbidden = append(forbidden, "approvalMode")
	}
	if req.Runtime != "" {
		forbidden = append(forbidden, "runtime")
	}
	if req.Image != "" {
		forbidden = append(forbidden, "image")
	}
	if req.Identity != "" {
		forbidden = append(forbidden, "identity")
	}
	if req.Soul != "" {
		forbidden = append(forbidden, "soul")
	}
	if req.Agents != "" {
		forbidden = append(forbidden, "agents")
	}
	// remoteSkills: arbitrary external registries whose source URIs may
	// embed tokens — gated on the external_sources capability. L2 humans
	// with the grant (or full_access) may write it; team leaders are
	// service-account scoped and never carry the capability, so for them
	// remoteSkills is always forbidden.
	if req.RemoteSkills != nil && !authpkg.HasCapability(caller, authpkg.CapabilityExternalSources) {
		forbidden = append(forbidden, "remoteSkills")
	}
	// mcpServers: writable for both scoped roles (#1220 §7, part 2). The
	// gateway credential is attached at generation time only to entries on
	// the trusted AI gateway host, so a scoped caller can no longer exfil
	// the key through an external URL; pointing a worker at an external
	// endpoint is an operator decision, not a credential leak.
	if req.Package != "" {
		forbidden = append(forbidden, "package")
	}
	if req.Expose != nil {
		forbidden = append(forbidden, "expose")
	}
	if req.ChannelPolicy != nil {
		forbidden = append(forbidden, "channelPolicy")
	}
	if req.Resources != nil {
		forbidden = append(forbidden, "resources")
	}
	if req.ContainerManaged != nil {
		forbidden = append(forbidden, "containerManaged")
	}
	if req.State != nil {
		forbidden = append(forbidden, "state")
	}
	if len(forbidden) > 0 {
		return http.StatusBadRequest,
			"L2 humans and team leaders may only update the skills and mcpServers fields; model slots follow the caller's model grants (PR-B1); remoteSkills requires the external_sources capability; not allowed: " + strings.Join(forbidden, ", ")
	}
	// PR- §2.3: an L2 human's model-slot write is grant-gated, with
	// same-value writes always allowed ("lock ≠ unavailable").
	if caller.Role == authpkg.RoleHuman {
		return h.checkHumanModelUpdate(ctx, caller, team, name, req)
	}
	return 0, ""
}

func (h *ResourceHandler) validateTeamWorkerMembers(ctx context.Context, teamName string, members []v1beta1.TeamWorkerRef) error {
	seen := make(map[string]struct{}, len(members))
	leaders := 0
	for _, ref := range members {
		if ref.Name == "" {
			return fmt.Errorf("workerMembers.name is required")
		}
		if _, ok := seen[ref.Name]; ok {
			return fmt.Errorf("Worker %s is listed more than once", ref.Name)
		}
		seen[ref.Name] = struct{}{}
		switch ref.Role {
		case "team_leader":
			leaders++
		case "worker":
		default:
			return fmt.Errorf("Worker %s has invalid role %q", ref.Name, ref.Role)
		}

		var worker v1beta1.Worker
		if err := h.referenceReader().Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: h.namespace}, &worker); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("referenced Worker %s does not exist", ref.Name)
			}
			return fmt.Errorf("get referenced Worker %s: %w", ref.Name, err)
		}
		if h.referenceOutOfScope(worker.Labels) {
			return fmt.Errorf("referenced Worker %s does not exist", ref.Name)
		}
	}
	if leaders != 1 {
		return fmt.Errorf("workerMembers must contain exactly one team_leader")
	}

	var teams v1beta1.TeamList
	if err := h.referenceReader().List(ctx, &teams, client.InNamespace(h.namespace)); err != nil {
		return fmt.Errorf("list Teams: %w", err)
	}
	for i := range teams.Items {
		team := &teams.Items[i]
		if team.Name == teamName || h.referenceOutOfScope(team.Labels) {
			continue
		}
		for _, ref := range team.Spec.WorkerMembers {
			if _, ok := seen[ref.Name]; ok {
				return fmt.Errorf("Worker %s is already a member of Team %s", ref.Name, team.Name)
			}
		}
	}
	return nil
}

// validateTeamExternalAgentMembers validates the Team.Spec.ExternalAgentMembers
// roster at the API edge (the TeamReconciler repeats the checks for out-of-band
// CR edits): names are unique and do not collide with workers; the referenced
// ExternalAgent exists and is not deleting. For an assistant the roster is
// optional metadata and its owner Human must currently belong to this Team.
// For a worker the roster is authoritative: the worker's spec.team must name
// this Team.
func (h *ResourceHandler) validateTeamExternalAgentMembers(ctx context.Context, teamName string, members []v1beta1.TeamExternalAgentRef, workers []v1beta1.TeamWorkerRef) error {
	workerNames := make(map[string]struct{}, len(workers))
	for _, ref := range workers {
		workerNames[ref.Name] = struct{}{}
	}
	seen := make(map[string]struct{}, len(members))
	for _, ref := range members {
		if ref.Name == "" {
			return fmt.Errorf("externalAgentMembers.name is required")
		}
		if _, ok := seen[ref.Name]; ok {
			return fmt.Errorf("ExternalAgent %s is listed more than once", ref.Name)
		}
		seen[ref.Name] = struct{}{}
		if _, ok := workerNames[ref.Name]; ok {
			return fmt.Errorf("ExternalAgent %s conflicts with a Worker member of the same name", ref.Name)
		}
		switch ref.Role {
		case "", v1beta1.ExternalAgentRoleWorker, v1beta1.ExternalAgentRoleAssistant:
		default:
			return fmt.Errorf("ExternalAgent %s has invalid role %q", ref.Name, ref.Role)
		}
		agent, err := h.externalAgentLookup().GetExternalAgent(ctx, ref.Name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("referenced ExternalAgent %s does not exist", ref.Name)
			}
			return fmt.Errorf("get referenced ExternalAgent %s: %w", ref.Name, err)
		}
		if h.referenceOutOfScope(agent.Labels) {
			return fmt.Errorf("referenced ExternalAgent %s does not exist", ref.Name)
		}
		if !agent.DeletionTimestamp.IsZero() {
			return fmt.Errorf("referenced ExternalAgent %s is being deleted", ref.Name)
		}
		role := agent.Spec.EffectiveRole()
		if ref.Role != "" && ref.Role != role {
			return fmt.Errorf("referenced ExternalAgent %s role %q does not match roster role %q", ref.Name, role, ref.Role)
		}
		if role == v1beta1.ExternalAgentRoleWorker {
			// A worker's authoritative team pointer must be this Team.
			if strings.TrimSpace(agent.Spec.Team) != teamName {
				return fmt.Errorf("referenced ExternalAgent %s is a worker whose team is %q, not %q", ref.Name, agent.Spec.Team, teamName)
			}
			continue
		}
		if strings.TrimSpace(agent.Spec.OwnerHuman) == "" {
			return fmt.Errorf("referenced ExternalAgent %s has no ownerHuman binding", ref.Name)
		}
		// The assistant's roster entry is optional metadata; it is valid only
		// when the owner Human currently belongs to this team (with
		// delegatedTeams applied).
		teams, err := h.externalAgentLookup().ExternalAgentTeamScope(ctx, agent)
		if err != nil {
			return fmt.Errorf("referenced ExternalAgent %s owner team scope: %w", ref.Name, err)
		}
		ownerMember := false
		for _, team := range teams {
			if team == teamName {
				ownerMember = true
				break
			}
		}
		if !ownerMember {
			return fmt.Errorf("referenced ExternalAgent %s owner Human %q is not a member of team %q", ref.Name, agent.Spec.OwnerHuman, teamName)
		}
	}
	return nil
}

// findTeamMember resolves the Team CR and member name used to enrich Worker
// responses from both declarative and lifecycle endpoints.
func findTeamMember(ctx context.Context, c client.Reader, namespace, name string) (*v1beta1.Team, string, bool, error) {
	var list v1beta1.TeamList
	if err := c.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, "", false, err
	}
	for i := range list.Items {
		t := &list.Items[i]
		for _, ref := range t.Spec.WorkerMembers {
			if ref.Name == name {
				return t, ref.Name, true, nil
			}
		}
	}
	return nil, "", false, nil
}

func setAutonomousChecks(resp *WorkerResponse, hb agentconfig.HeartbeatConfig) {
	resp.AutonomousChecksEnabled = &hb.Enabled
	resp.AutonomousChecksEvery = hb.Every
	resp.LlmHeartbeatEnabled = &hb.Enabled
}

func applyTeamMember(resp *WorkerResponse, t *v1beta1.Team, memberName string, heartbeatOverride *bool) {
	resp.Team = t.Name
	resp.Role = teamMemberRole(t, memberName)
	if resp.AutonomousChecksEnabled != nil && resp.Role == "team_leader" {
		hb := agentconfig.ResolveLLMHeartbeat(heartbeatOverride,
			&agentconfig.HeartbeatConfig{Enabled: t.Spec.HeartbeatEvery != "" && t.Spec.HeartbeatEvery != "0m", Every: t.Spec.HeartbeatEvery})
		setAutonomousChecks(resp, hb)
	}
	if ms := t.Status.MemberByName(memberName); ms != nil {
		if resp.RoomID == "" {
			resp.RoomID = ms.RoomID
		}
		if resp.MatrixUserID == "" {
			resp.MatrixUserID = ms.MatrixUserID
		}
	}
}

func teamMemberRole(t *v1beta1.Team, memberName string) string {
	for _, ref := range t.Spec.WorkerMembers {
		if ref.Name != memberName {
			continue
		}
		if ref.Role == "team_leader" {
			return "team_leader"
		}
		return "worker"
	}
	return "worker"
}

// writeK8sError maps K8s API errors to HTTP status codes.
func writeK8sError(w http.ResponseWriter, op string, err error) {
	switch {
	case apierrors.IsNotFound(err):
		httputil.WriteError(w, http.StatusNotFound, op+": not found")
	case apierrors.IsAlreadyExists(err):
		httputil.WriteError(w, http.StatusConflict, op+": already exists")
	case apierrors.IsConflict(err):
		httputil.WriteError(w, http.StatusConflict, op+": conflict (object modified, retry)")
	default:
		httputil.WriteError(w, http.StatusInternalServerError, op+": "+err.Error())
	}
}

func validateMCPApprovals(servers []v1beta1.MCPServer) error {
	for _, server := range servers {
		p := server.Approvals
		if p == nil {
			continue
		}
		if p.Tools != "*" || (p.Mode != "ask" && p.Mode != "allow") {
			return fmt.Errorf("MCP %s approvals require tools '*' and mode ask or allow", server.Name)
		}
	}
	return nil
}

func validApprovalMode(mode string) bool {
	return mode == "" || mode == "ask" || mode == "allow"
}

// An omitted policy inherits the Manager default. Preserve the API's explicit
// empty-string opt-out across omitempty serialization of the Worker CR.
func workerIdlePolicy(value *string) string {
	if value == nil || *value == "inherit" {
		return ""
	}
	if *value == "" {
		return "0"
	}
	return *value
}

func validateManagerIdleTimeout(w http.ResponseWriter, value string) bool {
	if value == "" || value == "0" {
		return true
	}
	if d, err := time.ParseDuration(value); err != nil || d <= 0 {
		httputil.WriteError(w, http.StatusBadRequest, "workerIdleTimeout must be a positive duration, 0 to disable, or empty for 30m")
		return false
	}
	return true
}

func validateWorkerIdleTimeout(w http.ResponseWriter, r *http.Request, value string) bool {
	if !canManageWorkerEnv(r) {
		httputil.WriteError(w, http.StatusForbidden, "only Manager or platform Admin can change worker idle timeout")
		return false
	}
	if value != "" && value != "0" && value != "inherit" {
		if d, err := time.ParseDuration(value); err != nil || d <= 0 {
			httputil.WriteError(w, http.StatusBadRequest, "idleTimeout must be a positive duration or empty to disable auto-sleep")
			return false
		}
	}
	return true
}

const labelCreatedBy = "agentteams.io/created-by"

// checkL2CreateQuota counts active resources labelled as created by the L2
// caller. max <= 0 means unlimited once the permission bit is on.
func (h *ResourceHandler) checkL2CreateQuota(ctx context.Context, caller *authpkg.CallerIdentity, kind string, max int) error {
	if caller == nil || max <= 0 {
		return nil
	}
	selector := client.MatchingLabels{labelCreatedBy: caller.Username}
	switch kind {
	case "team":
		// Team documents carry labels, so the label filter can be applied
		// in memory over the service-first list (R3-2 P5).
		if h.serviceResourceReader != nil && h.serviceResourceReader.Configured() {
			var list v1beta1.TeamList
			if err := h.listTeamsCR(ctx, &list); err != nil {
				return fmt.Errorf("count teams created by %s: %w", caller.Username, err)
			}
			count := 0
			for i := range list.Items {
				if list.Items[i].Labels[labelCreatedBy] == caller.Username {
					count++
				}
			}
			if count >= max {
				return fmt.Errorf("team creation quota exceeded (%d/%d)", count, max)
			}
			return nil
		}
		var list v1beta1.TeamList
		if err := h.client.List(ctx, &list, client.InNamespace(h.namespace), selector); err != nil {
			return fmt.Errorf("count teams created by %s: %w", caller.Username, err)
		}
		if len(list.Items) >= max {
			return fmt.Errorf("team creation quota exceeded (%d/%d)", len(list.Items), max)
		}
	case "worker":
		// Worker documents from the service omit labels, so the
		// created-by selector can only be applied by the CR client.
		var list v1beta1.WorkerList
		if err := h.client.List(ctx, &list, client.InNamespace(h.namespace), selector); err != nil {
			return fmt.Errorf("count workers created by %s: %w", caller.Username, err)
		}
		if len(list.Items) >= max {
			return fmt.Errorf("worker creation quota exceeded (%d/%d)", len(list.Items), max)
		}
	}
	return nil
}
