package server

// Internal service API. These routes are the receiving half
// of the agentteams-service adapter contract:
//
//	POST /internal/v1/workers/{name}/provision    service → controller
//	POST /internal/v1/workers/{name}/deprovision  service → controller
//	GET  /internal/v1/workers/{name}/execution    service → controller
//	GET  /internal/v1/resources/export            migration: kine/CR export
//	POST /internal/v1/token-review                service → controller
//
// The surface is opt-in: it is registered only when AGENTTEAMS_INTERNAL_TOKEN
// is set, authenticated with that shared bearer plus an RFC3339 timestamp
// inside a ±5min window and an X-AT-Request-Id — never with the public claims
// chain, and never routed by Higress. Adding it does not change any existing
// public route (closed-mode zero change).

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
)

const (
	// provisionGenerationAnnotation records the last service generation the
	// controller applied, so a redelivered (name, generation) is a no-op and
	// an older generation can never overwrite a newer spec.
	provisionGenerationAnnotation = "agentteams.io/provision-generation"
	// provisionIncarnationAnnotation identifies one life of a worker name.
	// A soft-deleted row frees the name, so delete→create is a new life; a
	// delayed deprovision from the old life must not delete the new CR.
	provisionIncarnationAnnotation = "agentteams.io/provision-incarnation"

	internalReplayWindow    = 5 * time.Minute
	internalTimestampHeader = "X-AT-Timestamp"
	internalRequestIDHeader = "X-AT-Request-Id"
	internalMaxBodyBytes    = 4 << 20
)

// internalAPI owns the /internal/v1 handlers. It deliberately does not
// depend on the public ResourceHandler: the internal contract is a small,
// separately testable surface.
type internalAPI struct {
	client         client.Client
	reader         client.Reader
	namespace      string
	auth           *authpkg.Middleware
	token          string
	controllerName string
	defaultRuntime string
	defaultModel   string
	defaultManaged bool
	now            func() time.Time

	// Service notification webhook: task.submit signals carry only task ids;
	// the handler resolves the task room/meta and pings the Leader in Matrix.
	matrix         matrix.Client
	taskReader     TaskForgeReader
	claimsAudience string
	notified       sync.Map
	project        *ProjectHandler

	// externalAgents is the R3 ExternalAgent inventory source for
	// /internal/v1/resources/export: the service-backed store when configured,
	// otherwise the CR-backed lookup. It is the same instance the public EA
	// handler uses, so the export reflects the persistence authority.
	externalAgents authpkg.ExternalAgentLookup

	// TaskForge proxy (P0 foundation): /internal/v1/taskforge/* pass-through.
	// taskforgeEnabled mirrors the derived config flag (URL non-empty) and is
	// what decides 503 vs proxy.
	taskforgeURL     string
	taskforgeToken   string
	taskforgeEnabled bool
	taskforgeClient  *http.Client
}

func registerInternalRoutes(mux *http.ServeMux, deps ServerDeps, project *ProjectHandler) {
	// The internal service API requires its own bearer. Some embedded stacks
	// only provision the taskforge internal token; it is the same service
	// shared secret, so the notification webhook can still authenticate while
	// the guarded provision/token routes stay opt-in on AGENTTEAMS_INTERNAL_TOKEN.
	token := deps.InternalToken
	if token == "" {
		token = deps.TaskForgeToken
	}
	if token == "" {
		return
	}
	reader := deps.APIReader
	if reader == nil {
		reader = deps.Client
	}
	eaLookup := authpkg.ExternalAgentLookup(nil)
	if deps.ExternalAgentBackend != nil {
		eaLookup = deps.ExternalAgentBackend
	} else {
		eaLookup = authpkg.NewCRExternalAgentLookup(reader, deps.Namespace)
	}
	api := &internalAPI{
		client:         deps.Client,
		reader:         reader,
		namespace:      deps.Namespace,
		externalAgents: eaLookup,
		auth:           deps.AuthMw,
		token:          token,
		controllerName: deps.ControllerName,
		defaultRuntime: deps.DefaultWorkerRuntime,
		defaultModel:   deps.DefaultModel,
		defaultManaged: true,
		now:            time.Now,

		matrix:         deps.MatrixClient,
		taskReader:     deps.TaskForgeMetaReader,
		claimsAudience: deps.TaskForgeClaimsAudience,
		project:        project,

		taskforgeURL:     strings.TrimRight(deps.TaskForgeURL, "/"),
		taskforgeToken:   deps.TaskForgeToken,
		taskforgeEnabled: deps.TaskForgeEnabled && deps.TaskForgeURL != "",
		taskforgeClient:  &http.Client{Timeout: taskforgeProxyTimeout},
	}
	if deps.InternalToken != "" {
		mux.Handle("POST /internal/v1/token-review", api.guard(http.HandlerFunc(api.tokenReview)))
		mux.Handle("POST /internal/v1/workers/{name}/provision", api.guard(http.HandlerFunc(api.provision)))
		mux.Handle("POST /internal/v1/workers/{name}/deprovision", api.guard(http.HandlerFunc(api.deprovision)))
		mux.Handle("POST /internal/v1/workers/{name}/patch", api.guard(http.HandlerFunc(api.workerPatch)))
		mux.Handle("GET /internal/v1/workers/{name}/prompt-source", api.guard(http.HandlerFunc(api.workerPromptSource)))
		mux.Handle("POST /internal/v1/managers/{name}/provision", api.guard(http.HandlerFunc(api.managerProvision)))
		mux.Handle("POST /internal/v1/managers/{name}/deprovision", api.guard(http.HandlerFunc(api.managerDeprovision)))
		mux.Handle("POST /internal/v1/humans/{name}/provision", api.guard(http.HandlerFunc(api.humanProvision)))
		mux.Handle("POST /internal/v1/humans/{name}/deprovision", api.guard(http.HandlerFunc(api.humanDeprovision)))
		mux.Handle("POST /internal/v1/teams/{name}/provision", api.guard(http.HandlerFunc(api.teamProvision)))
		mux.Handle("POST /internal/v1/teams/{name}/deprovision", api.guard(http.HandlerFunc(api.teamDeprovision)))
		mux.Handle("POST /internal/v1/model-access-tables/{name}/provision", api.guard(http.HandlerFunc(api.modelAccessTableProvision)))
		mux.Handle("POST /internal/v1/model-access-tables/{name}/deprovision", api.guard(http.HandlerFunc(api.modelAccessTableDeprovision)))
		mux.Handle("GET /internal/v1/workers/{name}/execution", api.guard(http.HandlerFunc(api.execution)))
		mux.Handle("GET /internal/v1/resources/export", api.guard(http.HandlerFunc(api.exportResources)))
		// TaskForge pass-through (P0 foundation): the whole subtree rides the
		// same internal guard; proxyTaskForge 503s when the upstream is not
		// configured. No public route yet.
		mux.Handle("/internal/v1/taskforge/{path...}", api.guard(http.HandlerFunc(api.proxyTaskForge)))
	}
	// Notification webhook target for agentteams-service notify deliveries.
	// The query token is the shared internal token because the service webhook
	// channel sends no headers; the route is never public (internal mux only).
	mux.Handle("POST /internal/v1/notify/task-submitted", http.HandlerFunc(api.taskSubmittedNotification))
}

// guard enforces the internal bearer + replay window + request id. The
// timestamp is a coarse clock-skew/replay guard, not a nonce store: the
// routes are idempotent on (name, generation) and status writes are
// naturally idempotent, matching the service-side guard.
func (a *internalAPI) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+a.token)) != 1 {
			httputil.WriteError(w, http.StatusUnauthorized, "internal bearer token required")
			return
		}
		ts, err := time.Parse(time.RFC3339, r.Header.Get(internalTimestampHeader))
		if err != nil {
			httputil.WriteError(w, http.StatusUnauthorized, "X-AT-Timestamp is required (RFC3339)")
			return
		}
		skew := a.now().Sub(ts)
		if skew < 0 {
			skew = -skew
		}
		if skew > internalReplayWindow {
			httputil.WriteError(w, http.StatusUnauthorized, "X-AT-Timestamp outside the replay window")
			return
		}
		if r.Header.Get(internalRequestIDHeader) == "" {
			httputil.WriteError(w, http.StatusBadRequest, "X-AT-Request-Id is required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func decodeInternal(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, internalMaxBodyBytes)).Decode(v); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

// internalIdentity mirrors authpkg.CallerIdentity on the wire with the JSON
// names the service consumes (internal/kernel/identity.Identity). Explicit
// DTO: the auth struct has no json tags, and changing it would change the
// public /api/v1/me shape.
type internalIdentity struct {
	MatrixUserID         string   `json:"matrixUserID,omitempty"`
	HumanPermissionLevel int      `json:"humanPermissionLevel,omitempty"`
	Role                 string   `json:"role"`
	Username             string   `json:"username,omitempty"`
	Team                 string   `json:"team,omitempty"`
	Teams                []string `json:"teams,omitempty"`
	Capabilities         []string `json:"capabilities,omitempty"`
	AccessibleWorkers    []string `json:"accessibleWorkers,omitempty"`
	CanCreateTeams       bool     `json:"canCreateTeams,omitempty"`
	MaxTeams             int      `json:"maxTeams,omitempty"`
	CanCreateWorkers     bool     `json:"canCreateWorkers,omitempty"`
	MaxWorkers           int      `json:"maxWorkers,omitempty"`
	WorkerName           string   `json:"workerName,omitempty"`
	OwnerHuman           string   `json:"ownerHuman,omitempty"`
	// ExternalAgentRole is the canonical worker|secretary role for a
	// RoleExternalAgent caller (empty for every other role).
	ExternalAgentRole string `json:"externalAgentRole,omitempty"`
}

func wireIdentity(c *authpkg.CallerIdentity) internalIdentity {
	if c == nil {
		return internalIdentity{}
	}
	return internalIdentity{
		MatrixUserID:         c.MatrixUserID,
		HumanPermissionLevel: c.HumanPermissionLevel,
		Role:                 c.Role,
		Username:             c.Username,
		Team:                 c.Team,
		Teams:                c.Teams,
		Capabilities:         c.Capabilities,
		AccessibleWorkers:    c.AccessibleWorkers,
		CanCreateTeams:       c.CanCreateTeams,
		MaxTeams:             c.MaxTeams,
		CanCreateWorkers:     c.CanCreateWorkers,
		MaxWorkers:           c.MaxWorkers,
		WorkerName:           c.WorkerName,
		OwnerHuman:           c.OwnerHuman,
		ExternalAgentRole:    authpkg.CanonicalExternalAgentRole(c.ExternalAgentRole),
	}
}

// tokenReview exchanges a public bearer token for the enriched caller
// identity. An invalid/expired token is 401; the service surfaces it
// verbatim as unauthenticated.
// exportResources returns a consistent point-in-time view of the six
// business CR types for migration tooling. It reads through APIReader when
// available so a migration cannot observe a stale controller cache.
func (a *internalAPI) exportResources(w http.ResponseWriter, r *http.Request) {
	reader := a.reader
	if reader == nil {
		reader = a.client
	}
	lists := []struct {
		key  string
		list client.ObjectList
	}{
		{key: "workers", list: &v1beta1.WorkerList{}},
		{key: "teams", list: &v1beta1.TeamList{}},
		{key: "humans", list: &v1beta1.HumanList{}},
		{key: "managers", list: &v1beta1.ManagerList{}},
		{key: "loops", list: &v1beta1.LoopList{}},
		{key: "modelAccessTables", list: &v1beta1.ModelAccessTableList{}},
	}
	counts := make(map[string]int, len(lists))
	out := make(map[string]any, len(lists)+3)
	out["exportedAt"] = a.now().UTC().Format(time.RFC3339)
	out["namespace"] = a.namespace
	for _, item := range lists {
		if err := reader.List(r.Context(), item.list, client.InNamespace(a.namespace)); err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "export "+item.key+": "+err.Error())
			return
		}
		objects, err := meta.ExtractList(item.list)
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "export "+item.key+": "+err.Error())
			return
		}
		counts[item.key] = len(objects)
		out[item.key] = item.list
	}
	// R3: ExternalAgent inventory joins the six legacy CR kinds. It is read
	// from the configured EA backend (service in R3, CR otherwise) so the
	// export follows the persistence authority rather than a possibly empty
	// CR list.
	if a.externalAgents != nil {
		eaItems, eaErr := a.externalAgents.ListExternalAgents(r.Context())
		if eaErr != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "export externalAgents: "+eaErr.Error())
			return
		}
		if eaItems == nil {
			eaItems = []v1beta1.ExternalAgent{}
		}
		counts["externalAgents"] = len(eaItems)
		out["externalAgents"] = &v1beta1.ExternalAgentList{
			TypeMeta: metav1.TypeMeta{APIVersion: "agentteams.io/v1beta1", Kind: "ExternalAgentList"},
			Items:    eaItems,
		}
	}
	out["counts"] = counts
	httputil.WriteJSON(w, http.StatusOK, out)
}

func (a *internalAPI) tokenReview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if !decodeInternal(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Token) == "" {
		httputil.WriteError(w, http.StatusBadRequest, "token is required")
		return
	}
	if a.auth == nil {
		httputil.WriteError(w, http.StatusInternalServerError, "authenticator is not configured")
		return
	}
	id, err := a.auth.ReviewToken(r.Context(), body.Token)
	if err != nil {
		httputil.WriteError(w, http.StatusUnauthorized, "invalid or expired token")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, wireIdentity(id))
}

// provision creates or updates the Worker CR from the service spec.
//
// Wire shape: the service sends {"name","generation","spec"} where spec is
// the camelCase controller API shape (resources.WireSpec) — it unmarshals
// straight into v1beta1.WorkerSpec. Idempotent on (name, generation): an
// applied generation >= the requested one returns 200 without a write.
func (a *internalAPI) provision(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}
	var body struct {
		Name        string          `json:"name"`
		Generation  int64           `json:"generation"`
		Incarnation string          `json:"incarnation"`
		Spec        json.RawMessage `json:"spec"`
	}
	if !decodeInternal(w, r, &body) {
		return
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	if body.Generation <= 0 {
		httputil.WriteError(w, http.StatusBadRequest, "generation must be positive")
		return
	}
	var spec v1beta1.WorkerSpec
	if len(body.Spec) > 0 {
		if err := json.Unmarshal(body.Spec, &spec); err != nil {
			httputil.WriteError(w, http.StatusBadRequest, "invalid spec: "+err.Error())
			return
		}
	}
	runtime := backend.ResolveRuntime(spec.Runtime, a.defaultRuntime)
	if strings.EqualFold(runtime, backend.RuntimeCopaw) {
		httputil.WriteError(w, http.StatusBadRequest, "runtime copaw is deprecated; use qwenpaw")
		return
	}
	spec.Runtime = runtime
	if strings.TrimSpace(spec.Model) == "" {
		spec.Model = a.defaultModel
	}
	if spec.ContainerManaged == nil {
		managed := a.defaultManaged
		spec.ContainerManaged = &managed
	}

	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var existing v1beta1.Worker
	err := a.client.Get(ctx, key, &existing)
	switch {
	case apierrors.IsNotFound(err):
		if len(body.Spec) == 0 {
			httputil.WriteError(w, http.StatusBadRequest, "spec is required to create a worker")
			return
		}
		worker := &v1beta1.Worker{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: a.namespace,
				Annotations: map[string]string{
					provisionGenerationAnnotation:  strconv.FormatInt(body.Generation, 10),
					provisionIncarnationAnnotation: body.Incarnation,
				},
			},
			Spec: spec,
		}
		appendImplicitModelGrant(ctx, worker, spec.ModelProvider, spec.Model)
		a.stamp(&worker.ObjectMeta)
		if err := a.client.Create(ctx, worker); err != nil {
			writeK8sError(w, "provision worker", err)
			return
		}
	case err != nil:
		writeK8sError(w, "provision worker: get", err)
		return
	default:
		applied := appliedProvision(existing.Annotations)
		// Idempotent on (incarnation, generation): a redelivery of the same
		// life at an already-applied generation is a no-op. A different
		// incarnation is a new life and must apply even at generation 1
		// (delete→create), where the old annotation would otherwise block it.
		if applied.incarnation == body.Incarnation && applied.generation >= body.Generation {
			httputil.WriteJSON(w, http.StatusOK, map[string]any{})
			return
		}
		if len(body.Spec) > 0 {
			// Full spec (create/update). "sync" events send no spec and only
			// refresh the generation/incarnation bookkeeping below.
			existing.Spec = spec
			appendImplicitModelGrant(ctx, &existing, spec.ModelProvider, spec.Model)
		}
		if existing.Annotations == nil {
			existing.Annotations = map[string]string{}
		}
		existing.Annotations[provisionGenerationAnnotation] = strconv.FormatInt(body.Generation, 10)
		existing.Annotations[provisionIncarnationAnnotation] = body.Incarnation
		a.stamp(&existing.ObjectMeta)
		if err := a.client.Update(ctx, &existing); err != nil {
			writeK8sError(w, "provision worker: update", err)
			return
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

// workerPromptSource returns the workspace-prompt marker the service native
// update path needs before it accepts prompt/runtime changes.
func (a *internalAPI) workerPromptSource(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var worker v1beta1.Worker
	if err := a.client.Get(r.Context(), types.NamespacedName{Namespace: a.namespace, Name: name}, &worker); err != nil {
		writeK8sError(w, "worker prompt source: get", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"promptSource": worker.Annotations[v1beta1.AnnotationPromptSource]})
}

// workerPatch merges a service-owned partial spec onto the existing Worker
// CR. The merge preserves every CR-only field; the controller remains
// authoritative for annotations/status and appends the implicit model grant.
func (a *internalAPI) workerPatch(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}
	var body struct {
		Name        string          `json:"name"`
		Generation  int64           `json:"generation"`
		Incarnation string          `json:"incarnation"`
		Patch       json.RawMessage `json:"patch"`
	}
	if !decodeInternal(w, r, &body) {
		return
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	if body.Generation <= 0 {
		httputil.WriteError(w, http.StatusBadRequest, "generation must be positive")
		return
	}
	if len(body.Patch) == 0 || !json.Valid(body.Patch) {
		httputil.WriteError(w, http.StatusBadRequest, "patch must be valid JSON")
		return
	}
	var patch map[string]json.RawMessage
	if err := json.Unmarshal(body.Patch, &patch); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "patch must be a JSON object")
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var existing v1beta1.Worker
	if err := a.client.Get(ctx, key, &existing); err != nil {
		writeK8sError(w, "patch worker: get", err)
		return
	}
	applied := appliedProvision(existing.Annotations)
	if applied.incarnation == body.Incarnation && applied.generation >= body.Generation {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if existing.Annotations[v1beta1.AnnotationPromptSource] == v1beta1.PromptSourceWorkspace {
		bad := false
		for _, field := range []string{"soul", "agents", "package", "identity"} {
			if raw, ok := patch[field]; ok {
				var v string
				if json.Unmarshal(raw, &v) == nil && v != "" {
					bad = true
				}
			}
		}
		if raw, ok := patch["runtime"]; ok {
			var v string
			if json.Unmarshal(raw, &v) == nil && v != "" &&
				v != backend.ResolveRuntime(existing.Spec.Runtime, a.defaultRuntime) {
				bad = true
			}
		}
		if raw, ok := patch["workerName"]; ok {
			var v string
			if json.Unmarshal(raw, &v) == nil && v != "" && v != existing.Spec.EffectiveWorkerName(name) {
				bad = true
			}
		}
		if bad {
			httputil.WriteError(w, http.StatusConflict, "workspace prompt Agents require the prompt endpoint and their existing storage identity and runtime")
			return
		}
	}
	base := map[string]json.RawMessage{}
	if raw, err := json.Marshal(existing.Spec); err == nil {
		_ = json.Unmarshal(raw, &base)
	}
	for k, v := range patch {
		base[k] = v
	}
	merged, err := json.Marshal(base)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "encode merged spec: "+err.Error())
		return
	}
	var next v1beta1.WorkerSpec
	if err := json.Unmarshal(merged, &next); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid patch: "+err.Error())
		return
	}
	if strings.EqualFold(next.Runtime, backend.RuntimeCopaw) &&
		!strings.EqualFold(existing.Spec.Runtime, backend.RuntimeCopaw) {
		httputil.WriteError(w, http.StatusBadRequest, "switching runtime to \"copaw\" is no longer supported; migrate the worker to \"qwenpaw\" instead")
		return
	}
	if !validApprovalMode(next.ApprovalMode) {
		httputil.WriteError(w, http.StatusBadRequest, "approvalMode must be ask or allow")
		return
	}
	if err := validateMCPApprovals(next.McpServers); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	oldModel, oldProvider := existing.Spec.Model, existing.Spec.ModelProvider
	existing.Spec = next
	if existing.Spec.Model != oldModel || existing.Spec.ModelProvider != oldProvider {
		appendImplicitModelGrant(ctx, &existing, existing.Spec.ModelProvider, existing.Spec.Model)
	}
	if existing.Annotations == nil {
		existing.Annotations = map[string]string{}
	}
	existing.Annotations[provisionGenerationAnnotation] = strconv.FormatInt(body.Generation, 10)
	existing.Annotations[provisionIncarnationAnnotation] = body.Incarnation
	a.stamp(&existing.ObjectMeta)
	if err := a.client.Update(ctx, &existing); err != nil {
		writeK8sError(w, "patch worker: update", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

// deprovision deletes the Worker CR; an already-absent worker is success
// (idempotent redelivery).
func (a *internalAPI) deprovision(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}
	var body struct {
		Name        string `json:"name"`
		Generation  int64  `json:"generation"`
		Incarnation string `json:"incarnation"`
	}
	// An empty body is tolerated (older callers); the guard simply has no
	// incarnation to compare.
	if r.ContentLength != 0 {
		if !decodeInternal(w, r, &body) {
			return
		}
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var worker v1beta1.Worker
	err := a.client.Get(ctx, key, &worker)
	if apierrors.IsNotFound(err) {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if err != nil {
		writeK8sError(w, "deprovision worker: get", err)
		return
	}
	// A delayed deprovision from a previous life must not delete the CR of
	// the current life (delete→create with a failed deprovision + backoff).
	if applied := appliedProvision(worker.Annotations); body.Incarnation != "" &&
		applied.incarnation != "" && applied.incarnation != body.Incarnation {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if err := a.client.Delete(ctx, &worker); err != nil && !apierrors.IsNotFound(err) {
		writeK8sError(w, "deprovision worker: delete", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

// managerProvision upserts the Manager projection from a service-owned spec.
// The same (incarnation, generation) guard as workers keeps outbox
// redelivery idempotent and blocks stale updates.
func (a *internalAPI) managerProvision(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "manager name is required")
		return
	}
	var body struct {
		Name        string          `json:"name"`
		Generation  int64           `json:"generation"`
		Incarnation string          `json:"incarnation"`
		Spec        json.RawMessage `json:"spec"`
	}
	if !decodeInternal(w, r, &body) {
		return
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	if body.Generation <= 0 {
		httputil.WriteError(w, http.StatusBadRequest, "generation must be positive")
		return
	}
	if len(body.Spec) == 0 {
		httputil.WriteError(w, http.StatusBadRequest, "spec is required")
		return
	}
	var spec v1beta1.ManagerSpec
	if err := json.Unmarshal(body.Spec, &spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid spec: "+err.Error())
		return
	}
	if strings.TrimSpace(spec.Model) == "" {
		httputil.WriteError(w, http.StatusBadRequest, "model is required")
		return
	}
	if !validApprovalMode(spec.ApprovalMode) {
		httputil.WriteError(w, http.StatusBadRequest, "approvalMode must be ask or allow")
		return
	}
	if err := validateMCPApprovals(spec.McpServers); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var existing v1beta1.Manager
	err := a.client.Get(ctx, key, &existing)
	switch {
	case apierrors.IsNotFound(err):
		manager := &v1beta1.Manager{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: a.namespace,
				Annotations: map[string]string{
					provisionGenerationAnnotation:  strconv.FormatInt(body.Generation, 10),
					provisionIncarnationAnnotation: body.Incarnation,
				},
			},
			Spec: spec,
		}
		a.stamp(&manager.ObjectMeta)
		if err := a.client.Create(ctx, manager); err != nil {
			writeK8sError(w, "provision manager", err)
			return
		}
	case err != nil:
		writeK8sError(w, "provision manager: get", err)
		return
	default:
		applied := appliedProvision(existing.Annotations)
		if applied.incarnation == body.Incarnation && applied.generation >= body.Generation {
			httputil.WriteJSON(w, http.StatusOK, map[string]any{})
			return
		}
		existing.Spec = spec
		if existing.Annotations == nil {
			existing.Annotations = map[string]string{}
		}
		existing.Annotations[provisionGenerationAnnotation] = strconv.FormatInt(body.Generation, 10)
		existing.Annotations[provisionIncarnationAnnotation] = body.Incarnation
		a.stamp(&existing.ObjectMeta)
		if err := a.client.Update(ctx, &existing); err != nil {
			writeK8sError(w, "provision manager: update", err)
			return
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

// modelAccessTableProvision creates or updates a ModelAccessTable CR from
// the service-owned spec.
func (a *internalAPI) modelAccessTableProvision(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "model access table name is required")
		return
	}
	var body struct {
		Name        string          `json:"name"`
		Generation  int64           `json:"generation"`
		Incarnation string          `json:"incarnation"`
		Spec        json.RawMessage `json:"spec"`
	}
	if !decodeInternal(w, r, &body) {
		return
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	if body.Generation <= 0 {
		httputil.WriteError(w, http.StatusBadRequest, "generation must be positive")
		return
	}
	if len(body.Spec) == 0 {
		httputil.WriteError(w, http.StatusBadRequest, "spec is required")
		return
	}
	var spec v1beta1.ModelAccessTableSpec
	if err := json.Unmarshal(body.Spec, &spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid spec: "+err.Error())
		return
	}
	if err := validateModelAccessTableSpec(&spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var existing v1beta1.ModelAccessTable
	err := a.client.Get(ctx, key, &existing)
	switch {
	case apierrors.IsNotFound(err):
		table := &v1beta1.ModelAccessTable{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: a.namespace,
				Annotations: map[string]string{
					provisionGenerationAnnotation:  strconv.FormatInt(body.Generation, 10),
					provisionIncarnationAnnotation: body.Incarnation,
					"agentteams.io/table-id":       body.Incarnation,
				},
			},
			Spec: spec,
		}
		a.stamp(&table.ObjectMeta)
		if err := a.client.Create(ctx, table); err != nil {
			writeK8sError(w, "provision model access table", err)
			return
		}
	case err != nil:
		writeK8sError(w, "provision model access table: get", err)
		return
	default:
		applied := appliedProvision(existing.Annotations)
		if applied.incarnation == body.Incarnation && applied.generation >= body.Generation {
			httputil.WriteJSON(w, http.StatusOK, map[string]any{})
			return
		}
		existing.Spec = spec
		if existing.Annotations == nil {
			existing.Annotations = map[string]string{}
		}
		existing.Annotations[provisionGenerationAnnotation] = strconv.FormatInt(body.Generation, 10)
		existing.Annotations[provisionIncarnationAnnotation] = body.Incarnation
		existing.Annotations["agentteams.io/table-id"] = body.Incarnation
		a.stamp(&existing.ObjectMeta)
		if err := a.client.Update(ctx, &existing); err != nil {
			writeK8sError(w, "provision model access table: update", err)
			return
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

func (a *internalAPI) modelAccessTableDeprovision(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "model access table name is required")
		return
	}
	var body struct {
		Name        string `json:"name"`
		Generation  int64  `json:"generation"`
		Incarnation string `json:"incarnation"`
	}
	if r.ContentLength != 0 {
		if !decodeInternal(w, r, &body) {
			return
		}
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var table v1beta1.ModelAccessTable
	err := a.client.Get(ctx, key, &table)
	if apierrors.IsNotFound(err) {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if err != nil {
		writeK8sError(w, "deprovision model access table: get", err)
		return
	}
	if applied := appliedProvision(table.Annotations); body.Incarnation != "" &&
		applied.incarnation != "" && applied.incarnation != body.Incarnation {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if err := a.client.Delete(ctx, &table); err != nil && !apierrors.IsNotFound(err) {
		writeK8sError(w, "deprovision model access table: delete", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

// teamProvision creates or updates a Team CR from the service-owned spec.
// The team-id annotation joins the incumbent id to the controller projection;
// it is missing only after a migration that already carries its own id.
func (a *internalAPI) teamProvision(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "team name is required")
		return
	}
	var body struct {
		Name        string          `json:"name"`
		Generation  int64           `json:"generation"`
		Incarnation string          `json:"incarnation"`
		Spec        json.RawMessage `json:"spec"`
	}
	if !decodeInternal(w, r, &body) {
		return
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	if body.Generation <= 0 {
		httputil.WriteError(w, http.StatusBadRequest, "generation must be positive")
		return
	}
	if len(body.Spec) == 0 {
		httputil.WriteError(w, http.StatusBadRequest, "spec is required")
		return
	}
	var spec v1beta1.TeamSpec
	if err := json.Unmarshal(body.Spec, &spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid spec: "+err.Error())
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var existing v1beta1.Team
	err := a.client.Get(ctx, key, &existing)
	switch {
	case apierrors.IsNotFound(err):
		team := &v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: a.namespace,
				Annotations: map[string]string{
					provisionGenerationAnnotation:  strconv.FormatInt(body.Generation, 10),
					provisionIncarnationAnnotation: body.Incarnation,
					"agentteams.io/team-id":        body.Incarnation,
				},
			},
			Spec: spec,
		}
		a.stamp(&team.ObjectMeta)
		if err := a.client.Create(ctx, team); err != nil {
			writeK8sError(w, "provision team", err)
			return
		}
	case err != nil:
		writeK8sError(w, "provision team: get", err)
		return
	default:
		applied := appliedProvision(existing.Annotations)
		if applied.incarnation == body.Incarnation && applied.generation >= body.Generation {
			httputil.WriteJSON(w, http.StatusOK, map[string]any{})
			return
		}
		existing.Spec = spec
		if existing.Annotations == nil {
			existing.Annotations = map[string]string{}
		}
		existing.Annotations[provisionGenerationAnnotation] = strconv.FormatInt(body.Generation, 10)
		existing.Annotations[provisionIncarnationAnnotation] = body.Incarnation
		existing.Annotations["agentteams.io/team-id"] = body.Incarnation
		a.stamp(&existing.ObjectMeta)
		if err := a.client.Update(ctx, &existing); err != nil {
			writeK8sError(w, "provision team: update", err)
			return
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

// teamDeprovision deletes the Team CR; stale incarnation events never delete
// a newer team life.
func (a *internalAPI) teamDeprovision(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "team name is required")
		return
	}
	var body struct {
		Name        string `json:"name"`
		Generation  int64  `json:"generation"`
		Incarnation string `json:"incarnation"`
	}
	if r.ContentLength != 0 {
		if !decodeInternal(w, r, &body) {
			return
		}
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var team v1beta1.Team
	err := a.client.Get(ctx, key, &team)
	if apierrors.IsNotFound(err) {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if err != nil {
		writeK8sError(w, "deprovision team: get", err)
		return
	}
	if applied := appliedProvision(team.Annotations); body.Incarnation != "" &&
		applied.incarnation != "" && applied.incarnation != body.Incarnation {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if err := a.client.Delete(ctx, &team); err != nil && !apierrors.IsNotFound(err) {
		writeK8sError(w, "deprovision team: delete", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

// humanProvision creates or updates a Human CR from the service-owned spec.
// Identity/status remain controller-owned; the service owns the mutable spec.
func (a *internalAPI) humanProvision(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "human name is required")
		return
	}
	var body struct {
		Name        string          `json:"name"`
		Generation  int64           `json:"generation"`
		Incarnation string          `json:"incarnation"`
		Spec        json.RawMessage `json:"spec"`
	}
	if !decodeInternal(w, r, &body) {
		return
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	if body.Generation <= 0 {
		httputil.WriteError(w, http.StatusBadRequest, "generation must be positive")
		return
	}
	if len(body.Spec) == 0 {
		httputil.WriteError(w, http.StatusBadRequest, "spec is required")
		return
	}
	var spec v1beta1.HumanSpec
	if err := json.Unmarshal(body.Spec, &spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid spec: "+err.Error())
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var existing v1beta1.Human
	err := a.client.Get(ctx, key, &existing)
	switch {
	case apierrors.IsNotFound(err):
		human := &v1beta1.Human{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: a.namespace,
				Annotations: map[string]string{
					provisionGenerationAnnotation:  strconv.FormatInt(body.Generation, 10),
					provisionIncarnationAnnotation: body.Incarnation,
				},
			},
			Spec: spec,
		}
		a.stamp(&human.ObjectMeta)
		if err := a.client.Create(ctx, human); err != nil {
			writeK8sError(w, "provision human", err)
			return
		}
	case err != nil:
		writeK8sError(w, "provision human: get", err)
		return
	default:
		applied := appliedProvision(existing.Annotations)
		if applied.incarnation == body.Incarnation && applied.generation >= body.Generation {
			httputil.WriteJSON(w, http.StatusOK, map[string]any{})
			return
		}
		existing.Spec = spec
		if existing.Annotations == nil {
			existing.Annotations = map[string]string{}
		}
		existing.Annotations[provisionGenerationAnnotation] = strconv.FormatInt(body.Generation, 10)
		existing.Annotations[provisionIncarnationAnnotation] = body.Incarnation
		a.stamp(&existing.ObjectMeta)
		if err := a.client.Update(ctx, &existing); err != nil {
			writeK8sError(w, "provision human: update", err)
			return
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

// humanDeprovision deletes the Human CR; stale incarnation events never
// delete a newer human life.
func (a *internalAPI) humanDeprovision(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "human name is required")
		return
	}
	var body struct {
		Name        string `json:"name"`
		Generation  int64  `json:"generation"`
		Incarnation string `json:"incarnation"`
	}
	if r.ContentLength != 0 {
		if !decodeInternal(w, r, &body) {
			return
		}
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var human v1beta1.Human
	err := a.client.Get(ctx, key, &human)
	if apierrors.IsNotFound(err) {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if err != nil {
		writeK8sError(w, "deprovision human: get", err)
		return
	}
	if applied := appliedProvision(human.Annotations); body.Incarnation != "" &&
		applied.incarnation != "" && applied.incarnation != body.Incarnation {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if err := a.client.Delete(ctx, &human); err != nil && !apierrors.IsNotFound(err) {
		writeK8sError(w, "deprovision human: delete", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

// managerDeprovision deletes the Manager CR; an already-absent manager is
// success so an outbox redelivery is idempotent. A stale event from a
// previous manager life does not delete a newer CR.
func (a *internalAPI) managerDeprovision(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "manager name is required")
		return
	}
	var body struct {
		Name        string `json:"name"`
		Generation  int64  `json:"generation"`
		Incarnation string `json:"incarnation"`
	}
	if r.ContentLength != 0 {
		if !decodeInternal(w, r, &body) {
			return
		}
	}
	if body.Name != "" && body.Name != name {
		httputil.WriteError(w, http.StatusBadRequest, "name in body does not match the path")
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: a.namespace, Name: name}
	var manager v1beta1.Manager
	err := a.client.Get(ctx, key, &manager)
	if apierrors.IsNotFound(err) {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if err != nil {
		writeK8sError(w, "deprovision manager: get", err)
		return
	}
	if applied := appliedProvision(manager.Annotations); body.Incarnation != "" &&
		applied.incarnation != "" && applied.incarnation != body.Incarnation {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{})
		return
	}
	if err := a.client.Delete(ctx, &manager); err != nil && !apierrors.IsNotFound(err) {
		writeK8sError(w, "deprovision manager: delete", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{})
}

// executionResponse is the observed execution state the service reads for
// retry decisions and get-by-name refresh. SpecHash is intentionally
// empty: the controller's applied hash uses a different canonicalization
// (runtime+resources aware) than the service's spec_hash, and returning it
// would create false "spec changed" signals. R2 aligns the algorithms.
type executionResponse struct {
	Name             string `json:"name"`
	Generation       int64  `json:"generation"`
	Phase            string `json:"phase"`
	ContainerState   string `json:"containerState,omitempty"`
	MatrixUserID     string `json:"matrixUserID,omitempty"`
	RoomID           string `json:"roomID,omitempty"`
	Message          string `json:"message,omitempty"`
	LastActiveAt     string `json:"lastActiveAt,omitempty"`
	AgentStatus      string `json:"agentStatus,omitempty"`
	RunningTaskCount *int   `json:"runningTaskCount,omitempty"`
	LastRunAt        string `json:"lastRunAt,omitempty"`
	LastFinishAt     string `json:"lastFinishAt,omitempty"`
}

func (a *internalAPI) execution(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}
	var worker v1beta1.Worker
	if err := a.client.Get(r.Context(), types.NamespacedName{Namespace: a.namespace, Name: name}, &worker); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return
		}
		writeK8sError(w, "execution worker: get", err)
		return
	}
	phase := worker.Status.Phase
	if phase == "" {
		phase = "Pending"
	}
	httputil.WriteJSON(w, http.StatusOK, executionResponse{
		Name:             worker.Name,
		Generation:       appliedGeneration(worker.Annotations),
		Phase:            phase,
		ContainerState:   worker.Status.ContainerState,
		MatrixUserID:     worker.Status.MatrixUserID,
		RoomID:           worker.Status.RoomID,
		Message:          worker.Status.Message,
		LastActiveAt:     worker.Status.LastActiveAt,
		AgentStatus:      worker.Status.AgentStatus,
		RunningTaskCount: worker.Status.RunningTaskCount,
		LastRunAt:        worker.Status.LastRunAt,
		LastFinishAt:     worker.Status.LastFinishAt,
	})
}

type appliedProvisionState struct {
	generation  int64
	incarnation string
}

func appliedProvision(annotations map[string]string) appliedProvisionState {
	st := appliedProvisionState{incarnation: annotations[provisionIncarnationAnnotation]}
	raw, ok := annotations[provisionGenerationAnnotation]
	if !ok {
		return st
	}
	gen, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return st
	}
	st.generation = gen
	return st
}

func appliedGeneration(annotations map[string]string) int64 {
	raw, ok := annotations[provisionGenerationAnnotation]
	if !ok {
		return 0
	}
	gen, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return gen
}

func (a *internalAPI) stamp(meta *metav1.ObjectMeta) {
	if a.controllerName == "" {
		return
	}
	if meta.Labels == nil {
		meta.Labels = map[string]string{}
	}
	meta.Labels[v1beta1.LabelController] = a.controllerName
}
