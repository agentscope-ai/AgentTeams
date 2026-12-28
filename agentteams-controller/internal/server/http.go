package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credentials"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/proxy"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"
	dshreg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/deepseek"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/hermes"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/openclaw"
	pireg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/pi"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/skillscan"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ServerDeps aggregates all dependencies needed by the HTTP API handlers.
type ServerDeps struct {
	HandoffMatrix    service.WorkerHandoffMatrix
	WorkerEnvBuilder *service.WorkerEnvBuilder
	Client           client.Client
	// APIReader reads CRs straight from the API server (uncached). Write-path
	// reference validation uses it so a reference created moments earlier in
	// the same request chain is visible; nil falls back to Client.
	APIReader             client.Reader
	Backend               *backend.Registry
	DefaultBackendRuntime string
	Gateway               gateway.Client
	OSS                   oss.StorageClient
	STS                   *credentials.STSService
	AuthMw                *authpkg.Middleware
	// AuthCache invalidates cached token validation after credential changes.
	AuthCache             interface{ InvalidateCache() }
	KubeMode              string
	Version               string // controller version for /api/v1/version (stamped at build time; empty falls back to "dev")
	Namespace             string
	ControllerName        string            // AGENTTEAMS_CONTROLLER_NAME; empty in embedded mode
	SocketPath            string            // Docker proxy (embedded only)
	SkillScanner          *skillscan.Client // shared skill content scan (upload ① + assign ②)
	ContainerPrefix       string            // effective worker container prefix (config.ContainerPrefix); embedded-only address resolution
	ResourcePrefix        string            // resource name prefix ("" = agentteams-); manager container name derivation for skillscan
	MatrixConfig          matrix.Config     // for AppService rotation endpoint
	MatrixClient          matrix.Client     // for project intervention notifications (SendMessageAsAdmin); nil to skip
	PromptOriginPublicKey string
	Provisioner           *service.Provisioner // for Matrix token refresh

	AdminPasswordRotation *credentials.AdminPasswordRotation

	GatewayURL            string
	DefaultWorkerRuntime  string // install-time default for Worker create requests
	DefaultManagerRuntime string // install-time default for Manager prompt requests
	DefaultModel          string // install-time model for Worker create requests without a model
	VoiceNavigationModel  string // optional override for voice navigation intent resolution
	DefaultTimezone       string
	// KineEnabled mirrors AGENTTEAMS_KINE (default true). It selects the
	// /readyz predicate: CR client presence while kine is on, the
	// service /readyz probe when kine is off (P7).
	KineEnabled bool
	// InternalToken enables the /internal/v1 surface when non-empty.
	// It is the shared service↔controller bearer; empty = routes not
	// registered at all (no internal surface on deployments without the
	// service).
	InternalToken string
	// ReMeServiceURL + InternalToken together (plus a usable object store)
	// enable the creation-time ReMe replay injection (doc 10 §5.3):
	// CreateWorker merges the reme-memory loader entry into the worker's
	// durable profile-patch object before the container starts.
	ReMeServiceURL string
	// ReMeAutoProvision provisions a service-side ReMe row for a DSH
	// worker that has none (default false).
	ReMeAutoProvision bool
	// ServiceURL is the agentteams-service root. Required for the resource
	// cutover flags below.
	ServiceURL string
	// ExternalAgentBackend is the R3 ExternalAgent persistence/scope backend
	// (CR-backed by default, service-backed when
	// AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service/auto). One instance is shared
	// by the EA handler, the bt- authenticator, the grant helpers, the
	// project-room invite syncer and the internal export. Nil falls back to
	// the CR-backed lookup.
	ExternalAgentBackend authpkg.ExternalAgentStore
	// ServiceManagerCutover forwards public Manager CRUD/read endpoints to the
	// service API. Off keeps the legacy CRD path.
	ServiceManagerCutover bool
	// ServiceWorkerReadCutover forwards Worker GET/list to the service read
	// API. Off keeps the legacy CRD read path.
	ServiceWorkerReadCutover bool
	// ServiceTeamReadCutover forwards Team GET/list to the service read API.
	ServiceTeamReadCutover bool
	// ServiceHumanReadCutover forwards Human GET/list to the service read API.
	ServiceHumanReadCutover bool
	// ServiceHumanWriteCutover forwards Human POST/PUT/DELETE to the service
	// write API.
	ServiceHumanWriteCutover bool
	// ServiceTeamWriteCutover forwards Team POST/PUT/DELETE to the service
	// write API.
	ServiceTeamWriteCutover bool
	// ServiceWorkerWriteCutover forwards admin/manager Worker writes to the
	// service write API.
	ServiceWorkerWriteCutover bool
	// ServiceModelAccessTableCutover forwards ModelAccessTable CRUD/read to
	// the service API. The default is on (the shared grant tables live in
	// res.model_access_tables); off keeps the legacy CRD path for rollback.
	ServiceModelAccessTableCutover bool
	// ModelAccessTables is the service-owned ModelAccessTable read face used
	// by the controller's indirect grant resolution (the /api/v1/model-access
	// preview, human-write table validation and the worker/CLI model checks).
	// It follows the same cutover as the public CRUD routes: set only while
	// ServiceModelAccessTableCutover is on, nil keeps the CRD read path.
	ModelAccessTables authpkg.ModelAccessTableLookup
	// TaskForge proxy (P0 foundation): /internal/v1/taskforge/* forwards to
	// TaskForgeURL with Bearer TaskForgeToken (30s bound, 503 when disabled
	// or unreachable). TaskForgeEnabled is derived at config load: URL set.
	TaskForgeURL     string
	TaskForgeToken   string
	TaskForgeEnabled bool
	// TaskForgeGateway is nil unless both TaskForgeURL and the claims secret
	// are configured. Nil leaves every new TaskForge route unregistered.
	TaskForgeGateway *taskforge.Gateway
	// TaskForgeClient is the signed service client shared with the gateway and
	// the state backend. When set together with TaskForgeEnabled it lets the
	// controller install/refresh its own service notification route, so
	// service-side task.submit/task.accept signals reach the internal webhook
	// instead of dead-lettering on the queue channel.
	TaskForgeClient *taskforge.Client
	// ControllerURL is the service-reachable controller base URL
	// (AGENTTEAMS_CONTROLLER_URL) used as the notification webhook origin.
	// Empty disables route registration (deployments without a service).
	ControllerURL string
	// TaskForgeTaskListCutover moves GET /api/v1/tasks to the gateway. The
	// legacy registration is skipped when this flag or TaskForgeRoutesCutover
	// is enabled together with the gateway: with RoutesCutover alone the
	// authoritative list moves to GET /api/v1/taskforge/tasks (always
	// registered by registerTaskForgeGateway) and the legacy path is retired
	// for the duration of the staged cutover — callers such as `agt trace`
	// must use the taskforge path. Route ownership is centralized in
	// taskForgeOwnsTaskList (route_ownership.go).
	TaskForgeTaskListCutover bool
	// TaskForgeClaimsAudience scopes v1 claims (empty = legacy v0).
	TaskForgeClaimsAudience string
	// TaskStateBackend is the task/v1 protocol state backend (task/v1 design
	// §2.2), constructed by the app wiring from
	// AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND. Nil keeps the ProjectHandler
	// default (file backend).
	TaskStateBackend TaskStateBackend
	// TaskStateBackendIsR1 is true when TaskStateBackend is the R1 backend
	// (AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND=r1): task state documents live
	// in service rows, not OSS objects. Gates the create-route
	// switchover — the protocol CreateTask handler owns POST /api/v1/tasks
	// and writes through the backend — and retires the gateway's bare
	// create forward on the same stacks (task/v1 design, ;
	// the bare forward dropped provenance headers and
	// assigned opaque service-side ids, which failed receipt confirmation
	// and poisoned the native-operation fence).
	TaskStateBackendIsR1 bool
	// TaskReconcile, when set, serves the dry-run meta vs task-module
	// reconciliation (parent reconciliation, slice B).
	TaskReconcile TaskReconcileFunc
	// SignalOutbox, when set, mirrors controller signal events into the task
	// module's transactional outbox (; nil disables it).
	SignalOutbox SignalOutboxFunc
	// WorkflowRead, when set, serves the workflow graph from the task module
	// DB projection (read cutover) with meta fallback.
	WorkflowRead WorkflowReadFunc
	// TaskForgeMetaReader, when set, serves /projects/{id}/meta and
	// /tasks/{id}/meta from service rows (detail cutover) with the
	// legacy meta object as fallback. Nil keeps the legacy behavior.
	TaskForgeMetaReader TaskForgeReader
	// ProjectNodesReader serves the service-owned project node tree to the
	// knowledge-hierarchy endpoint. It is wired whenever the task service is
	// configured, independent of the meta/route cutover flags, so the tree
	// can carry project nodes without changing project-read behavior.
	ProjectNodesReader ProjectNodesReader
	// TaskForgeDualWriteRequired makes the mirror a write precondition .
	TaskForgeDualWriteRequired bool
	// TaskForgeStopMetaWrites freezes project and task meta writes .
	TaskForgeStopMetaWrites bool
	// TaskForgeRoutesCutover moves project/task business routes to the task
	// module (cutover).
	TaskForgeRoutesCutover bool
	// TaskForgeRecoveryCutover switches the Worker recovery endpoints
	// (task discovery + execution commit) onto the task/v1 state backend seam.
	// Effective only when TaskStateBackend is wired; off by default.
	TaskForgeRecoveryCutover bool
	// TaskDispatchRequireMatrixReady gates handoff creation and Matrix
	// assignment delivery on the recipient Harness having reported
	// matrixSyncReady for its current runtime start. Off by default.
	TaskDispatchRequireMatrixReady bool
	WorkerAgentDir                 string // source of builtin agent templates (skill catalog)
	PluginDir                      string // bundled plugin packages (skill catalog plugin source); empty = no plugin entries
}

// HTTPServer serves the unified controller REST API.
type HTTPServer struct {
	Addr               string
	Mux                *http.ServeMux
	server             *http.Server
	entry              *http.Server
	entryConfig        *entryTLS
	coordination       *CoordinationHandler
	archives           *TaskRoomArchiveHandler
	coordinationCtx    context.Context
	coordinationCancel context.CancelFunc
	notifyRoute        *NotificationRouteRegistrar
}

// newRuntimeRegistry builds the registry of runtime adapters compiled into
// this binary. It is the single wiring site: a runtime whose adapter is not
// registered here 404s as an unknown runtime even though its package builds,
// so TestNewRuntimeRegistry_RegistersEveryCompiledRuntime pins it.
func newRuntimeRegistry() *runtimeconfig.Registry {
	reg := runtimeconfig.NewRegistry()
	reg.Register(openclaw.New())
	reg.Register(hermes.New())
	reg.Register(pireg.New())
	reg.Register(dshreg.New())
	return reg
}

// statusReadyCheck builds the /readyz predicate (R3-2 P1). With kine
// on, readiness is the CR client being built (mgr non-nil upstream).
// With AGENTTEAMS_KINE=off the controller has no apiserver, so
// readiness is the service answering GET /readyz on the ServiceURL.
// A missing ServiceURL while kine is off reports not-ready instead of
// claiming health.
func statusReadyCheck(deps ServerDeps) func() (bool, string) {
	return func() (bool, string) {
		if deps.KineEnabled {
			if deps.Client != nil {
				return true, ""
			}
			return false, "controller client not built"
		}
		if strings.TrimSpace(deps.ServiceURL) == "" {
			return false, "AGENTTEAMS_KINE=off without AGENTTEAMS_SERVICE_URL"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			strings.TrimRight(strings.TrimSpace(deps.ServiceURL), "/")+"/readyz", nil)
		if err != nil {
			return false, "build service readyz probe: " + err.Error()
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false, "service /readyz unreachable: " + err.Error()
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode != http.StatusOK {
			return false, fmt.Sprintf("service /readyz returned HTTP %d", resp.StatusCode)
		}
		return true, ""
	}
}

func NewHTTPServer(addr string, deps ServerDeps) *HTTPServer {
	mux := http.NewServeMux()
	coordinationCtx, coordinationCancel := context.WithCancel(context.Background())
	s := &HTTPServer{
		Addr:               addr,
		Mux:                mux,
		coordinationCtx:    coordinationCtx,
		coordinationCancel: coordinationCancel,
		server: &http.Server{
			Addr: addr,
			// Absolute body and write deadlines also cap large transfers and
			// synchronous provisioning. Bound headers and idle connections only.
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       5 * time.Minute,
			Handler:           withControllerHTTPMetrics(mux),
		},
	}

	mw := deps.AuthMw
	if enabled, _ := strconv.ParseBool(os.Getenv("AGENTTEAMS_UNIFIED_ENTRY_ENABLED")); enabled && os.Getenv("AGENTTEAMS_DASHBOARD_URL") != "" {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			target := "/dashboard/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusFound)
		})
	}
	if port := os.Getenv("AGENTTEAMS_PORT_HTTPS"); port != "" && os.Getenv("AGENTTEAMS_UNIFIED_ENTRY_ENABLED") == "true" {
		entry := &entryTLS{path: "/data/entry-tls/certificate.json", port: port}
		s.entryConfig = entry
		if err := entry.load(); err != nil && !os.IsNotExist(err) {
			log.Log.Error(err, "Cannot restore HTTPS entry certificate")
		}
		mux.Handle("GET /api/v1/admin/entry-tls", mw.RequireAuthz(authpkg.ActionGet, "gateway", nil)(entry))
		mux.Handle("POST /api/v1/admin/entry-tls", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(entry))
		s.entry = &http.Server{Addr: ":19443", ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 5 * time.Minute,
			Handler: entry.proxy("http://127.0.0.1:8080"), TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: entry.getCertificate}}
	}
	assistant := NewAssistantHandler(deps)
	ctxHandler := newChatContextHandler(deps)
	mux.Handle("GET /api/v1/chat/usage", mw.Authenticate(http.HandlerFunc(ctxHandler.roomUsage)))
	chatContext := mw.Authenticate(ctxHandler)
	mux.Handle("GET "+chatContextPath, chatContext)
	mux.Handle("POST "+chatContextPath+"/compact", chatContext)
	mux.Handle("POST "+chatContextPath+"/cancel", chatContext)
	mux.Handle("GET /api/v1/assistant/context", mw.Authenticate(http.HandlerFunc(assistant.Context)))
	mux.Handle("GET /api/v1/assistant/conversation", mw.Authenticate(http.HandlerFunc(assistant.Conversation)))
	for _, method := range []string{"GET", "POST", "PATCH", "DELETE"} {
		mux.Handle(method+" /api/v1/assistant/conversations", mw.Authenticate(http.HandlerFunc(assistant.Topics)))
	}
	mux.Handle("PUT /api/v1/assistant/context", mw.Authenticate(http.HandlerFunc(assistant.Context)))
	mux.Handle("GET /api/v1/assistant/business", mw.Authenticate(http.HandlerFunc(assistant.Business)))
	mux.Handle("PUT /api/v1/assistant/business", mw.Authenticate(http.HandlerFunc(assistant.Business)))
	mux.Handle("POST /api/v1/assistant/messages", mw.Authenticate(http.HandlerFunc(assistant.Send)))
	mux.Handle("GET /api/v1/assistant/messages/{id}", mw.Authenticate(http.HandlerFunc(assistant.Receipt)))
	rooms := matrix.NewRoomLifecycleClient(deps.MatrixConfig.ServerURL, deps.MatrixClient)
	archives := newTaskRoomArchiveHandler(deps, rooms)
	s.archives = archives
	timezones := mw.Authenticate(&timezoneHandler{deps: deps, actorToken: archives.actorToken})
	mux.Handle("GET /api/v1/chat/timezone", timezones)
	mux.Handle("PUT /api/v1/chat/timezone", timezones)
	mux.Handle("POST /api/v1/projects/rooms/{roomId}/join-admin", mw.Authenticate(joinProjectAdmin(deps, archives)))
	mux.Handle("GET /api/v1/task-rooms/archived", mw.Authenticate(http.HandlerFunc(archives.List)))
	mux.Handle("GET /api/v1/task-rooms/{roomId}/archive", mw.Authenticate(http.HandlerFunc(archives.Status)))
	for _, action := range []string{"archive", "unarchive", "delete"} {
		mux.Handle("POST /api/v1/task-rooms/{roomId}/"+action, mw.Authenticate(archives.Mutate(action)))
	}
	s.coordination = NewCoordinationHandler(deps)
	s.coordination.assistant = assistant
	mux.Handle("POST /api/v1/coordination/events", mw.Authenticate(http.HandlerFunc(s.coordination.PostEvent)))
	mux.Handle("POST /api/v1/teams/{name}/task-rooms/{roomId}/join-humans", mw.Authenticate(http.HandlerFunc(s.coordination.JoinTaskRoomHumans)))
	mux.Handle("GET /api/v1/coordination/events/{id}", mw.Authenticate(http.HandlerFunc(s.coordination.GetEvent)))
	mux.Handle("POST /api/v1/coordination/events/{id}/phase", mw.Authenticate(http.HandlerFunc(s.coordination.NativePhase)))

	// Container-level telemetry is restricted to administrator/Manager
	// identities; scoped Humans, Leaders and Workers cannot read host logs.
	monitoring := newMonitoringHandler(deps)
	mux.Handle("GET /api/v1/monitoring", mw.RequireAuthz(authpkg.ActionGet, "monitoring", nil)(http.HandlerFunc(monitoring.snapshot)))
	mux.Handle("GET /api/v1/monitoring/worker/{name}", mw.RequireAuthz(authpkg.ActionGet, "monitoring", nil)(http.HandlerFunc(monitoring.workerDetail)))
	mux.Handle("GET /api/v1/monitoring/{kind}/{name}/logs", mw.RequireAuthz(authpkg.ActionGet, "monitoring", nil)(http.HandlerFunc(monitoring.logs)))

	// --- Status / health (no auth) ---
	sh := NewStatusHandler(deps.Client, deps.Namespace, deps.KubeMode, deps.Version).
		WithServiceCounts(deps.ServiceURL, deps.InternalToken).
		WithReadyCheck(statusReadyCheck(deps))
	mux.HandleFunc("GET /healthz", sh.Healthz)
	mux.HandleFunc("GET /readyz", sh.Readyz)

	// --- Status endpoints (authenticated, any role) ---
	// /status is a live metrics view and stays unprotected; /version is a
	// stable deployment descriptor, so it gets ETag/304 (issue #1475 PR-3).
	mux.Handle("GET /api/v1/status", mw.RequireAuthz(authpkg.ActionGet, "status", nil)(http.HandlerFunc(sh.ClusterStatus)))
	mux.Handle("GET /api/v1/files/policy", mw.Authenticate(http.HandlerFunc(getFilePolicy)))
	mux.Handle("GET /api/v1/version", mw.Authenticate(httputil.ETagMiddleware(http.HandlerFunc(sh.Version))))
	avatarAPI := avatarHandler{dir: "/data/avatars", matrix: deps.MatrixConfig.ServerURL}
	avatars := mw.Authenticate(avatarAPI)
	mux.Handle("PUT /api/v1/avatars/agent/{name}", mw.Authenticate(avatarAPI.updateAgent(deps)))
	mux.Handle("GET /api/v1/avatars/presets", avatars)
	mux.Handle("GET /api/v1/avatars/{kind}/{name}", avatars)
	mux.Handle("PUT /api/v1/avatars/human/{name}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.SetPathValue("kind", "human"); avatars.ServeHTTP(w, r) }))

	mux.Handle("GET /api/v1/me", mw.Authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := authpkg.CallerFromContext(r.Context())
		if caller == nil || caller.MatrixUserID == "" {
			httputil.WriteError(w, http.StatusUnauthorized, "a Human Matrix identity is required")
			return
		}
		level := caller.HumanPermissionLevel
		teams := caller.Teams
		if teams == nil {
			teams = []string{}
		}
		httputil.WriteJSON(w, http.StatusOK, map[string]interface{}{"name": caller.Username, "permissionLevel": level, "accessibleTeams": teams, "accessibleWorkers": caller.AccessibleWorkers, "capabilities": caller.Capabilities})
	})))

	// --- Declarative resource CRUD ---
	// One shared audit client: resource mutations (human updates, capability
	// changes) and approval OFF transitions append to the same durable trail.
	auditClient := audit.NewClient(deps.OSS)
	rh := NewResourceHandler(deps.Client, deps.Namespace, deps.Backend, deps.ControllerName, auditClient).WithOSS(deps.OSS).WithAPIReader(deps.APIReader)
	rh.externalAgents = deps.ExternalAgentBackend
	rh.modelAccessTables = deps.ModelAccessTables
	if deps.ServiceURL != "" && deps.InternalToken != "" {
		// R3-2 P5: hidden reads prefer the service internal read face
		// (res.*) over CR Gets/Lists when available.
		rh.serviceResourceReader = NewServiceResourceReader(deps.ServiceURL, deps.InternalToken)
		rh.matReader = authpkg.NewServiceModelAccessTableLookup(deps.ServiceURL, deps.InternalToken)
	}
	if deps.ReMeServiceURL != "" && deps.InternalToken != "" && deps.OSS != nil {
		rh.remeReplayer = NewReMeReplayer(deps.ReMeServiceURL, deps.InternalToken, deps.OSS, deps.ReMeAutoProvision, nil)
	}
	if deps.ReMeServiceURL != "" && deps.InternalToken != "" {
		// ReMe L1 ops face (doc 10 §5.2): the handler enforces L1-only and
		// forwards to the service internal list (tokens stripped there).
		opsReMe := newOpsReMeHandler(deps.ReMeServiceURL, deps.InternalToken)
		mux.Handle("GET /api/v1/ops/reme/agents", mw.RequireAuthz(authpkg.ActionGet, "memory", nil)(http.HandlerFunc(opsReMe.Agents)))
	}
	rh.authCache = deps.AuthCache
	rh.workerEnvBuilder = deps.WorkerEnvBuilder
	rh.defaultWorkerRuntime = deps.DefaultWorkerRuntime
	rh.defaultManagerRuntime = deps.DefaultManagerRuntime
	rh.defaultWorkerModel = deps.DefaultModel
	rh.modelBindingValidator, _ = deps.Gateway.(gateway.ModelBindingValidator)
	if events, ok := deps.MatrixClient.(promptRoomEvents); ok && deps.Provisioner != nil {
		rh.promptOrigin = newPromptOriginVerifier(deps.PromptOriginPublicKey, events, deps.Provisioner.AgentMatrixToken)
	}
	nameFn := authpkg.NameFromPath

	// Shared Worker avatar storage (Controller OSS) + Matrix profile mirror.
	// Reads follow the worker read scope; writes are restricted to Controller
	// admin (L1) by the handler, matching the Dashboard avatar permission.
	var avatarTokens avatarTokenProvider
	if deps.Provisioner != nil {
		avatarTokens = deps.Provisioner
	}
	avatar := newWorkerAvatarHandler(deps.Client, deps.Namespace, deps.OSS, deps.MatrixConfig.ServerURL, avatarTokens)
	avatar.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/workers/{name}/avatar", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(avatar.GetWorker)))
	mux.Handle("PUT /api/v1/workers/{name}/avatar", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(avatar.PutWorker)))
	mux.Handle("DELETE /api/v1/workers/{name}/avatar", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(avatar.DeleteWorker)))

	// Shared Team avatar storage (Controller OSS). Reads follow the team read
	// scope; writes are Controller admin or the Team's L2 owner. The authorizer
	// only allows admins to update a Team spec, so the write policy is enforced
	// by the handler (authenticated callers only).
	teamAvatar := newTeamAvatarHandler(deps.Client, deps.Namespace, deps.OSS, deps.MatrixConfig.ServerURL, deps.MatrixClient)
	teamAvatar.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/teams/{name}/avatar", mw.RequireAuthz(authpkg.ActionGet, "team", nameFn)(http.HandlerFunc(teamAvatar.GetTeam)))
	mux.Handle("PUT /api/v1/teams/{name}/avatar", mw.Authenticate(http.HandlerFunc(teamAvatar.PutTeam)))
	mux.Handle("DELETE /api/v1/teams/{name}/avatar", mw.Authenticate(http.HandlerFunc(teamAvatar.DeleteTeam)))

	// Shared Manager avatar storage (Controller OSS). Managers are
	// platform-level resources: reads and writes use the Manager scope and
	// the handler restricts writes to Controller admins.
	managerAvatar := newManagerAvatarHandler(deps.Client, deps.Namespace, deps.OSS)
	managerAvatar.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/managers/{name}/avatar", mw.RequireAuthz(authpkg.ActionGet, "manager", nameFn)(http.HandlerFunc(managerAvatar.GetManager)))
	mux.Handle("PUT /api/v1/managers/{name}/avatar", mw.RequireAuthz(authpkg.ActionUpdate, "manager", nameFn)(http.HandlerFunc(managerAvatar.PutManager)))
	mux.Handle("DELETE /api/v1/managers/{name}/avatar", mw.RequireAuthz(authpkg.ActionUpdate, "manager", nameFn)(http.HandlerFunc(managerAvatar.DeleteManager)))

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		mux.Handle(method+" /api/v1/workers/{name}/prompt", mw.Authenticate(rh.agentPrompt(false)))
		mux.Handle(method+" /api/v1/managers/{name}/prompt", mw.Authenticate(rh.agentPrompt(true)))
	}

	// Workers
	var workerWriteProxy http.Handler
	if deps.ServiceWorkerWriteCutover {
		workerWriteProxy = newServiceResourceProxy(deps.ServiceURL)
	}
	workerWrite := func(local http.HandlerFunc) http.Handler {
		if workerWriteProxy != nil {
			return workerWriteProxy
		}
		return local
	}
	workerPut := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := authpkg.CallerFromContext(r.Context())
		if workerWriteProxy != nil && caller != nil &&
			(caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleManager) {
			workerWriteProxy.ServeHTTP(w, r)
			return
		}
		rh.UpdateWorker(w, r)
	})
	mux.Handle("POST /api/v1/workers", mw.RequireAuthz(authpkg.ActionCreate, "worker", nil)(workerWrite(rh.CreateWorker)))
	// ETag/304 applies only when the request selects the stable spec
	// projection (fields=spec); volatile views (status / spec+status / the
	// default all view) must never be cached (issue #1475 PR-3).
	var workerReadProxy http.Handler
	if deps.ServiceWorkerReadCutover {
		workerReadProxy = newServiceResourceProxy(deps.ServiceURL)
	}
	workerRead := func(local http.HandlerFunc) http.Handler {
		if workerReadProxy != nil {
			return workerReadProxy
		}
		return local
	}
	mux.Handle("GET /api/v1/workers", mw.RequireAuthz(authpkg.ActionList, "worker", nil)(specViewETag(workerRead(rh.ListWorkers))))
	mux.Handle("GET /api/v1/workers/{name}", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(workerRead(rh.GetWorker)))
	mux.Handle("PUT /api/v1/workers/{name}", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(workerPut))
	mux.Handle("DELETE /api/v1/workers/{name}", mw.RequireAuthz(authpkg.ActionDelete, "worker", nameFn)(workerWrite(rh.DeleteWorker)))
	// Deployment-level MCP catalog: shared registry (object storage) x
	// per-worker spec.mcpServers, read-only, L1/L2 readable (issue #1248).
	// The catalog is spec-derived (shared registry x spec.mcpServers):
	// stable while specs are, so it is ETag/304-protected (#1475 PR-3).
	mux.Handle("GET /api/v1/mcp-servers", mw.RequireAuthz(authpkg.ActionList, "mcp-server", nil)(httputil.ETagMiddleware(http.HandlerFunc(rh.ListMCPServers))))

	// Externally managed agents (#1681 Phase 1): locally hosted agent
	// identities onboarded through one-time join codes. The admin
	// management surface is standard authz; the /api/v1/join exchange path
	// carries no pre-auth by design — the join code is the credential.
	eah := NewExternalAgentHandler(deps.Client, deps.Namespace, deps.MatrixClient, deps.MatrixConfig.ServerURL, deps.MatrixConfig.AppServiceEnabled, deps.MatrixConfig.AdminUser, auditClient)
	eah.SetExternalAgentStore(deps.ExternalAgentBackend)
	mux.Handle("POST /api/v1/agents", mw.RequireAuthz(authpkg.ActionCreate, "externalagent", nil)(http.HandlerFunc(eah.CreateExternalAgent)))
	mux.Handle("GET /api/v1/agents/{id}", mw.RequireAuthz(authpkg.ActionGet, "externalagent", nameFn)(http.HandlerFunc(eah.GetExternalAgent)))
	mux.Handle("POST /api/v1/agents/{id}/join-codes", mw.RequireAuthz(authpkg.ActionCreate, "externalagent", nameFn)(http.HandlerFunc(eah.CreateJoinCode)))
	mux.Handle("GET /api/v1/agents/{id}/join-codes", mw.RequireAuthz(authpkg.ActionGet, "externalagent", nameFn)(http.HandlerFunc(eah.ListJoinCodes)))
	mux.Handle("POST /api/v1/agents/{id}/join-codes/{codeId}/revoke", mw.RequireAuthz(authpkg.ActionUpdate, "externalagent", nameFn)(http.HandlerFunc(eah.RevokeJoinCode)))
	mux.Handle("POST /api/v1/agents/{id}/unbind", mw.RequireAuthz(authpkg.ActionUpdate, "externalagent", nameFn)(http.HandlerFunc(eah.UnbindAgent)))
	mux.Handle("POST /api/v1/join", http.HandlerFunc(eah.ExchangeJoin))
	mux.Handle("GET /api/v1/join/status", http.HandlerFunc(eah.JoinStatus))
	mux.Handle("POST /api/v1/join/revoke", http.HandlerFunc(eah.RevokeJoin))

	probe := &workerGatewayProbe{client: deps.Client, namespace: deps.Namespace, gatewayURL: deps.GatewayURL, gateway: deps.Gateway, healthStore: deps.OSS, resourceReader: depsResourceReader(deps)}
	if deps.Provisioner != nil {
		probe.key = deps.Provisioner.WorkerGatewayKey
	}
	mux.Handle("POST /api/v1/workers/{name}/gateway-probe", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(probe))
	managerProbe := &workerGatewayProbe{client: deps.Client, namespace: deps.Namespace, gatewayURL: deps.GatewayURL, manager: true, gateway: deps.Gateway, healthStore: deps.OSS, resourceReader: depsResourceReader(deps)}
	if deps.Provisioner != nil {
		managerProbe.key = deps.Provisioner.ManagerGatewayKey
	}
	voice := &voiceSettings{resources: rh, url: deps.GatewayURL, key: managerProbe.key, manager: managerVoiceModel(depsServiceFirstReader(deps), deps.Namespace), fallback: deps.DefaultModel, legacy: deps.VoiceNavigationModel}
	mux.Handle("GET /api/v1/navigation/model", mw.RequireAuthz(authpkg.ActionGet, "gateway", nil)(voice))
	mux.Handle("PUT /api/v1/navigation/model", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(voice))
	mux.Handle("POST /api/v1/navigation/resolve", mw.Authenticate(http.HandlerFunc(voice.resolve)))
	mux.Handle("POST /api/v1/managers/{name}/gateway-probe", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(managerProbe))
	workerHealth := &harnessHealth{client: deps.Client, namespace: deps.Namespace, store: deps.OSS}
	managerHealth := &harnessHealth{client: deps.Client, namespace: deps.Namespace, store: deps.OSS, manager: true}
	mux.Handle("GET /api/v1/workers/{name}/health", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(workerHealth.Get)))
	mux.Handle("POST /api/v1/workers/{name}/health/probe", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(http.HandlerFunc(workerHealth.Probe)))
	mux.Handle("GET /api/v1/managers/{name}/health", mw.RequireAuthz(authpkg.ActionGet, "manager", nameFn)(http.HandlerFunc(managerHealth.Get)))
	mux.Handle("POST /api/v1/managers/{name}/health/probe", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(http.HandlerFunc(managerHealth.Probe)))
	modelStatus := &managerModelStatus{client: deps.Client, namespace: deps.Namespace, gateway: deps.Gateway, resourceReader: depsResourceReader(deps)}
	mux.Handle("GET /api/v1/managers/{name}/model-status", mw.RequireAuthz(authpkg.ActionGet, "gateway", nil)(modelStatus))

	// Teams
	var teamWriteProxy http.Handler
	if deps.ServiceTeamWriteCutover {
		teamWriteProxy = newServiceResourceProxy(deps.ServiceURL)
	}
	teamWrite := func(local http.HandlerFunc) http.Handler {
		if teamWriteProxy != nil {
			return teamWriteProxy
		}
		return local
	}
	mux.Handle("POST /api/v1/teams", mw.RequireAuthz(authpkg.ActionCreate, "team", nil)(teamWrite(rh.CreateTeam)))
	var teamReadProxy, humanReadProxy http.Handler
	if deps.ServiceTeamReadCutover {
		teamReadProxy = newServiceResourceProxy(deps.ServiceURL)
	}
	if deps.ServiceHumanReadCutover {
		humanReadProxy = newHumanReadProxy(deps.ServiceURL, func() bool {
			return rh.passwordResetEnabled && rh.passwordResetter != nil
		})
	}
	teamRead := func(local http.HandlerFunc) http.Handler {
		if teamReadProxy != nil {
			return teamReadProxy
		}
		return local
	}
	humanRead := func(local http.HandlerFunc) http.Handler {
		if humanReadProxy != nil {
			return humanReadProxy
		}
		return local
	}
	mux.Handle("GET /api/v1/teams", mw.RequireAuthz(authpkg.ActionList, "team", nil)(teamRead(rh.ListTeams)))
	mux.Handle("GET /api/v1/teams/{name}", mw.RequireAuthz(authpkg.ActionGet, "team", nameFn)(teamRead(rh.GetTeam)))
	mux.Handle("PUT /api/v1/teams/{name}", mw.RequireAuthz(authpkg.ActionUpdate, "team", nameFn)(teamWrite(rh.UpdateTeam)))
	mux.Handle("DELETE /api/v1/teams/{name}", mw.RequireAuthz(authpkg.ActionDelete, "team", nameFn)(teamWrite(rh.DeleteTeam)))
	// --- Team module aggregation (read-only; module-update UI) ---
	mux.Handle("GET /api/v1/teams/{name}/modules", mw.RequireAuthz(authpkg.ActionGet, "team", nameFn)(http.HandlerFunc(rh.GetTeamModules(deps.KubeMode, deps.ContainerPrefix))))
	mux.Handle("POST /api/v1/teams/{name}/modules/{module}/install", mw.RequireAuthz(authpkg.ActionUpdate, "team", nameFn)(http.HandlerFunc(rh.InstallTeamModule(deps.KubeMode, deps.ContainerPrefix, deps.ResourcePrefix))))

	// Humans
	var humanWriteProxy http.Handler
	if deps.ServiceHumanWriteCutover {
		humanWriteProxy = newServiceResourceProxy(deps.ServiceURL)
	}
	humanWrite := func(local http.HandlerFunc) http.Handler {
		if humanWriteProxy != nil {
			return humanWriteProxy
		}
		return local
	}
	mux.Handle("POST /api/v1/humans", mw.RequireAuthz(authpkg.ActionCreate, "human", nil)(humanWrite(rh.CreateHuman)))
	mux.Handle("GET /api/v1/humans", mw.RequireAuthz(authpkg.ActionList, "human", nil)(humanRead(rh.ListHumans)))
	mux.Handle("GET /api/v1/humans/{name}", mw.RequireAuthz(authpkg.ActionGet, "human", nameFn)(humanRead(rh.GetHuman)))
	mux.Handle("PUT /api/v1/humans/{name}", mw.RequireAuthz(authpkg.ActionUpdate, "human", nameFn)(humanWrite(rh.UpdateHuman)))
	rh.passwordResetter, _ = deps.MatrixClient.(humanPasswordResetter)
	rh.passwordResetEnabled = deps.MatrixConfig.AppServiceEnabled
	mux.Handle("POST /api/v1/humans/{name}/reset-password", mw.Authenticate(http.HandlerFunc(rh.ResetHumanPassword)))
	mux.Handle("POST /api/v1/me/password", mw.Authenticate(http.HandlerFunc(rh.ChangeOwnPassword)))
	mux.Handle("DELETE /api/v1/humans/{name}", mw.RequireAuthz(authpkg.ActionDelete, "human", nameFn)(humanWrite(rh.DeleteHuman)))

	mux.Handle("GET /api/v1/admin/password", mw.Authenticate(adminPasswordHandler(deps.AdminPasswordRotation, deps.MatrixConfig.AdminUser, http.MethodGet)))
	mux.Handle("POST /api/v1/admin/password", mw.Authenticate(adminPasswordHandler(deps.AdminPasswordRotation, deps.MatrixConfig.AdminUser, http.MethodPost)))

	// ModelAccessTable (PR-A1a): shared model-grant tables. Humans are
	// denied by the authorizer default branch (403); admin/manager full.
	var modelAccessTableProxy http.Handler
	if deps.ServiceModelAccessTableCutover {
		modelAccessTableProxy = newServiceResourceProxy(deps.ServiceURL)
	}
	modelAccessTableRoute := func(local http.HandlerFunc) http.Handler {
		if modelAccessTableProxy != nil {
			return modelAccessTableProxy
		}
		return local
	}
	mux.Handle("GET /api/v1/model-access-tables", mw.RequireAuthz(authpkg.ActionList, "model-access-table", nil)(modelAccessTableRoute(rh.ListModelAccessTables)))
	mux.Handle("POST /api/v1/model-access-tables", mw.RequireAuthz(authpkg.ActionCreate, "model-access-table", nil)(modelAccessTableRoute(rh.CreateModelAccessTable)))
	mux.Handle("GET /api/v1/model-access-tables/{name}", mw.RequireAuthz(authpkg.ActionGet, "model-access-table", nameFn)(modelAccessTableRoute(rh.GetModelAccessTable)))
	mux.Handle("PUT /api/v1/model-access-tables/{name}", mw.RequireAuthz(authpkg.ActionUpdate, "model-access-table", nameFn)(modelAccessTableRoute(rh.UpdateModelAccessTable)))
	mux.Handle("DELETE /api/v1/model-access-tables/{name}", mw.RequireAuthz(authpkg.ActionDelete, "model-access-table", nameFn)(modelAccessTableRoute(rh.DeleteModelAccessTable)))
	// The preview's read scope is enforced in the handler, not by the
	// middleware: the authorizer resolves worker targets to 403 for the
	// leader/worker legs, and this surface must hide out-of-scope targets as
	// 404 (anti-probing). The handler applies the same boundary the worker
	// GET entry uses: leader same-team, worker self, human accessibleTeams.
	mux.Handle("GET /api/v1/model-access", mw.RequireAuthz(authpkg.ActionGet, "worker", nil)(http.HandlerFunc(rh.GetModelAccess)))

	// Human file area (#1414 P1): per-human working files + recycle bin.
	// Auth-only middleware: the handler performs its own authorization so
	// non-access callers get 404 (no existence probing) and partial-access
	// callers get 403 on admin-only operations.
	hfh := NewHumanFilesHandler(deps.Client, deps.Namespace, deps.OSS, auditClient)
	hfh.resourceReader = depsResourceReader(deps)
	hfh.serviceURL = deps.ServiceURL
	hfh.humanWriteCutover = deps.ServiceHumanWriteCutover
	mux.Handle("PUT /api/v1/teams/{name}/shared-files/{path...}", mw.RequireAuthz(authpkg.ActionUpdate, "team", nameFn)(http.HandlerFunc(hfh.mutateTeamFile)))
	mux.Handle("DELETE /api/v1/teams/{name}/shared-files/{path...}", mw.RequireAuthz(authpkg.ActionUpdate, "team", nameFn)(http.HandlerFunc(hfh.mutateTeamFile)))
	// The files root is its own exact route (registered before the
	// wildcard, which outranks it and also suppresses the wildcard's
	// auto-redirect of the bare path): it serves the root directory
	// listing and the recursive flat listing (?recursive=1). Listing-
	// optimization pipeline: ETag inner (validator
	// over the uncompressed JSON), gzip outer — every response of this
	// route is a listing JSON, never file content.
	mux.Handle("GET /api/v1/humans/{name}/files", mw.Authenticate(httputil.GzipMiddleware(httputil.ETagMiddleware(http.HandlerFunc(hfh.listFiles)))))
	// Incremental change feed: the literal pattern outranks the {path...}
	// wildcard below, so a file literally named "changes" at the area root
	// is served only through the feed route (GET-shadowed) — the same
	// tradeoff the exact files-root route makes against the wildcard.
	mux.Handle("GET /api/v1/humans/{name}/files/changes", mw.Authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only an explicit cursor selects the delta API. Without it,
		// preserve reads of the existing file named "changes".
		if !r.URL.Query().Has("since") {
			r.SetPathValue("path", "changes")
			hfh.getFile(w, r)
			return
		}
		hfh.fileChanges(w, r)
	})))
	mux.Handle("GET /api/v1/humans/{name}/files/{path...}", mw.Authenticate(http.HandlerFunc(hfh.getFile)))
	mux.Handle("PUT /api/v1/humans/{name}/files/{path...}", mw.Authenticate(http.HandlerFunc(hfh.putFile)))
	mux.Handle("DELETE /api/v1/humans/{name}/files/{path...}", mw.Authenticate(http.HandlerFunc(hfh.deleteFile)))
	// Presigned (direct) uploads, #P4a. One POST route serves both the
	// issuer (?presign=1) and the accounting commit (a path ending in
	// "/commit"): Go's ServeMux requires the wildcard to be the final
	// pattern segment, so .../files/{path...}/commit cannot be registered
	// alongside — postFile dispatches between the two forms.
	mux.Handle("POST /api/v1/humans/{name}/files/{path...}", mw.Authenticate(http.HandlerFunc(hfh.postFile)))
	// The trash listing takes the same listing-optimization pipeline as
	// the files listings; it is a bounded JSON list.
	mux.Handle("GET /api/v1/humans/{name}/trash", mw.Authenticate(httputil.GzipMiddleware(httputil.ETagMiddleware(http.HandlerFunc(hfh.listTrash)))))
	mux.Handle("POST /api/v1/humans/{name}/trash/{id}/restore", mw.Authenticate(http.HandlerFunc(hfh.restoreTrash)))
	mux.Handle("DELETE /api/v1/humans/{name}/trash/{id}", mw.Authenticate(http.HandlerFunc(hfh.purgeTrash)))
	mux.Handle("GET /api/v1/humans/{name}/quota", mw.Authenticate(http.HandlerFunc(hfh.getQuota)))
	mux.Handle("PUT /api/v1/humans/{name}/quota", mw.Authenticate(http.HandlerFunc(hfh.putQuota)))

	// Human sync state (#1414 P3): per-human sync manifest + status. The
	// .sync/ prefix is reserved by the file API (validateHumanFilePath),
	// so these endpoints are the manifest's only address. Same auth-only
	// middleware as the file area: the handler authorizes (file_sync
	// capability) and answers 404 for non-access callers.
	// The manifest keeps its OWN storage-bound ETag inside
	// getSyncManifest (revalidated with If-None-Match); the generic
	// ETagMiddleware is deliberately NOT stacked on it — it would re-
	// validate the serialized JSON and mask the storage validator.
	// Gzip only: bounded JSON, no body on the 304 the handler answers.
	mux.Handle("GET /api/v1/humans/{name}/sync/manifest", mw.Authenticate(httputil.GzipMiddleware(http.HandlerFunc(hfh.getSyncManifest))))
	mux.Handle("PUT /api/v1/humans/{name}/sync/manifest", mw.Authenticate(http.HandlerFunc(hfh.putSyncManifest)))
	mux.Handle("GET /api/v1/humans/{name}/sync/status", mw.Authenticate(httputil.GzipMiddleware(http.HandlerFunc(hfh.getSyncStatus))))

	// Managers
	var managerResourceProxy http.Handler
	if deps.ServiceManagerCutover {
		managerResourceProxy = newServiceResourceProxy(deps.ServiceURL)
	}
	managerResource := func(local http.HandlerFunc) http.Handler {
		if managerResourceProxy != nil {
			return managerResourceProxy
		}
		return local
	}
	mux.Handle("POST /api/v1/managers", mw.RequireAuthz(authpkg.ActionCreate, "manager", nil)(managerResource(rh.CreateManager)))
	mux.Handle("GET /api/v1/managers", mw.RequireAuthz(authpkg.ActionList, "manager", nil)(managerResource(rh.ListManagers)))
	mux.Handle("GET /api/v1/managers/{name}", mw.RequireAuthz(authpkg.ActionGet, "manager", nameFn)(managerResource(rh.GetManager)))
	mux.Handle("PUT /api/v1/managers/{name}", mw.RequireAuthz(authpkg.ActionUpdate, "manager", nameFn)(managerResource(rh.UpdateManager)))
	mux.Handle("DELETE /api/v1/managers/{name}", mw.RequireAuthz(authpkg.ActionDelete, "manager", nameFn)(managerResource(rh.DeleteManager)))
	// --- Manager plugin registry (read-only; module-update UI) ---
	mux.Handle("GET /api/v1/managers/{name}/plugins", mw.RequireAuthz(authpkg.ActionGet, "manager", nameFn)(http.HandlerFunc(rh.GetManagerPlugins(deps.KubeMode, deps.ResourcePrefix))))
	mux.Handle("POST /api/v1/managers/{name}/plugins/install", mw.RequireAuthz(authpkg.ActionUpdate, "manager", nameFn)(http.HandlerFunc(rh.InstallManagerPlugin(deps.KubeMode, deps.ResourcePrefix))))

	// --- Loop control plane (R3-1: service-native, no CRD authority) ---
	// The whole loop family is owned by the TaskForge gateway (service
	// work.loops) whenever a gateway is configured; registerTaskForgeGateway
	// mounts it and registerLoopServiceFallback below answers 503 when no
	// gateway exists. There is deliberately no legacy CRD handler here.

	// --- Audit (read-only view of the durable audit store, #1220 §8) ---
	audh := NewAuditHandler(deps.OSS)
	mux.Handle("GET /api/v1/audit", mw.RequireAuthz(authpkg.ActionGet, "audit", nil)(http.HandlerFunc(audh.List)))

	// --- Package upload ---
	ph := NewPackageHandler(deps.OSS)
	mux.Handle("POST /api/v1/packages", mw.RequireAuthz(authpkg.ActionCreate, "worker", nil)(http.HandlerFunc(ph.Upload)))

	// --- Imperative lifecycle ---
	lh := NewLifecycleHandler(deps.Client, deps.Backend, deps.Namespace, deps.ResourcePrefix)
	mux.Handle("POST /api/v1/managers/{name}/ready", mw.RequireAuthz(authpkg.ActionReady, "manager", nameFn)(http.HandlerFunc(lh.ManagerReady)))
	mux.Handle("POST /api/v1/workers/{name}/wake", mw.RequireAuthz(authpkg.ActionWake, "worker", nameFn)(http.HandlerFunc(lh.Wake)))
	mux.Handle("POST /api/v1/workers/{name}/restart", mw.RequireAuthz(authpkg.ActionWake, "worker", nameFn)(http.HandlerFunc(lh.Restart)))
	mux.Handle("POST /api/v1/managers/{name}/restart", mw.RequireAuthz(authpkg.ActionUpdate, "manager", nameFn)(http.HandlerFunc(lh.RestartManager)))
	mux.Handle("POST /api/v1/workers/{name}/sleep", mw.RequireAuthz(authpkg.ActionSleep, "worker", nameFn)(http.HandlerFunc(lh.Sleep)))
	mux.Handle("POST /api/v1/workers/{name}/ensure-ready", mw.RequireAuthz(authpkg.ActionEnsureReady, "worker", nameFn)(http.HandlerFunc(lh.EnsureReady)))
	mux.Handle("POST /api/v1/workers/{name}/ready", mw.RequireAuthz(authpkg.ActionReady, "worker", nameFn)(http.HandlerFunc(lh.Ready)))
	mux.Handle("POST /api/v1/workers/{name}/skill-warnings", mw.RequireAuthz(authpkg.ActionReady, "worker", nameFn)(http.HandlerFunc(lh.ReportSkillWarnings)))
	mux.Handle("GET /api/v1/workers/{name}/status", mw.RequireAuthz(authpkg.ActionStatus, "worker", nameFn)(http.HandlerFunc(lh.GetWorkerRuntimeStatus)))

	// --- Projects (workflow inspection; read from object storage) ---
	projh := NewProjectHandler(deps.Client, deps.Namespace, deps.OSS, deps.MatrixClient)
	projh.resourceReader = depsResourceReader(deps)
	projh.externalAgents = deps.ExternalAgentBackend
	projh.archives = archives
	if deps.TaskStateBackend != nil {
		projh.taskState = deps.TaskStateBackend
	}
	projh.SetTaskReconcile(deps.TaskReconcile)
	projh.SetSignalOutbox(deps.SignalOutbox)
	projh.SetWorkflowRead(deps.WorkflowRead)
	projh.SetTaskForgeReader(deps.TaskForgeMetaReader, deps.TaskForgeClaimsAudience)
	projh.SetStopMetaWrites(deps.TaskForgeStopMetaWrites)
	projh.requireMatrixReady = deps.TaskDispatchRequireMatrixReady
	// Knowledge navigation hierarchy (read-only relationship tree). This is a
	// controller-owned endpoint (not part of the TaskForge gateway): it joins
	// CR relations (Human/Team/Worker), project metadata and — when the task
	// service is configured — service-owned project nodes. The route is
	// always registered; the BFF merges the result with /knowledge/scopes.
	hierarchy := NewKnowledgeHierarchyHandler(deps.Client, deps.Namespace, projh)
	hierarchy.resourceReader = depsResourceReader(deps)
	if deps.ProjectNodesReader != nil {
		hierarchy.SetProjectNodesReader(deps.ProjectNodesReader, deps.TaskForgeClaimsAudience)
	}
	mux.Handle("GET /api/v1/knowledge/hierarchy", mw.RequireAuthz(authpkg.ActionList, "knowledge", nil)(http.HandlerFunc(hierarchy.GetHierarchy)))
	projh.coordination = s.coordination
	s.coordination.taskNotifications = projh
	recovery := NewTaskRecoveryHandler(projh, deps)
	projh.recovery = recovery
	// Unbind/revoke cleans task-room access and flags in-flight assignments
	// through the same task-state backend the task protocol uses.
	eah.taskState = projh.taskState
	mux.Handle("GET /api/v1/task-deliveries", mw.Authenticate(http.HandlerFunc(s.coordination.ListTaskDeliveries)))
	mux.Handle("POST /api/v1/tasks/native-operations", mw.Authenticate(http.HandlerFunc(projh.NativeTaskOperation)))
	// codex/task-protocol-129, S2 2026-11-21). The pre-task-protocol int
	// line never registered this route: task creation lived in the task
	// module behind the gateway. With a configured taskforge gateway the
	// gateway registration (taskforge_gateway_routes.go, under
	// TaskForgeRoutesCutover) owns the path; registering both panics the
	// mux. Gateway-less stacks get the protocol handler.
	//
	// switchover (task/v1 design), landed 2026-12-04 :
	// with the R1 task state backend the protocol handler owns the route
	// again — it verifies the original Matrix request, binds the row to
	// the deterministic sourceMainTaskID identity the native-operation
	// fence expects, writes through the state backend (service row with
	// the protocol document residual), and returns the receipt envelope
	// the TeamHarness creation_receipt() verifies. The gateway's bare
	// create forward cannot do any of that: it dropped the provenance
	// headers, assigned an opaque service-side id, and echoed the raw row
	// view, so receipt confirmation failed and every retry re-polluted
	// the fence ledger.
	if !taskForgeOwnsTaskCreate(deps) {
		mux.Handle("POST /api/v1/tasks", mw.Authenticate(http.HandlerFunc(projh.CreateTask)))
	}
	mux.Handle("POST /api/v1/tasks/submission-check", mw.Authenticate(http.HandlerFunc(recovery.RequestSubmissionCheck)))
	mux.Handle("GET /api/v1/tasks/recoverable", mw.Authenticate(http.HandlerFunc(recovery.ListRecoverableTasks)))
	mux.Handle("GET /api/v1/tasks/room-context", mw.Authenticate(http.HandlerFunc(recovery.GetRoomContext)))
	mux.Handle("GET /api/v1/runtime/leader-room-input", mw.Authenticate(http.HandlerFunc(recovery.LeaderRoomInput)))
	mux.Handle("POST /api/v1/tasks/{id}/execution", mw.Authenticate(http.HandlerFunc(recovery.UpdateExecution)))
	workerMatrix := NewWorkerMatrixHandler(deps, recovery)
	mux.Handle("GET /api/v1/runtime/handoff", mw.Authenticate(http.HandlerFunc(workerMatrix.SelfHandoff)))
	mux.Handle("POST /api/v1/runtime/handoff/recovered", mw.Authenticate(http.HandlerFunc(workerMatrix.ConfirmHandoffRecovery)))
	mux.Handle("GET /api/v1/workers/{name}/runtime-handoff", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(workerMatrix.RuntimeHandoff)))
	mux.Handle("POST /api/v1/workers/{name}/runtime-handoff", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(workerMatrix.RuntimeHandoff)))
	mux.Handle("GET /api/v1/runtime/sessions", mw.Authenticate(http.HandlerFunc(workerMatrix.GetSession)))
	mux.Handle("PUT /api/v1/runtime/sessions", mw.Authenticate(http.HandlerFunc(workerMatrix.RememberSession)))
	mux.Handle("GET /api/v1/runtime/matrix", mw.Authenticate(http.HandlerFunc(workerMatrix.Get)))
	mux.Handle("POST /api/v1/runtime/matrix", mw.Authenticate(http.HandlerFunc(workerMatrix.Update)))
	mux.Handle("GET /api/v1/runtime/matrix/events", mw.Authenticate(http.HandlerFunc(workerMatrix.GetInputs)))
	mux.Handle("GET /api/v1/runtime/matrix/events/{key}", mw.Authenticate(http.HandlerFunc(workerMatrix.GetInput)))
	mux.Handle("GET /api/v1/runtime/matrix/events/{key}/native", mw.Authenticate(http.HandlerFunc(workerMatrix.GetNativeInput)))
	mux.Handle("POST /api/v1/runtime/matrix/events/{key}/native", mw.Authenticate(http.HandlerFunc(workerMatrix.CommitNativeInput)))
	mux.Handle("GET /api/v1/runtime/matrix/events/{key}/execution", mw.Authenticate(http.HandlerFunc(workerMatrix.GetExecution)))
	mux.Handle("POST /api/v1/runtime/matrix/events/{key}/execution", mw.Authenticate(http.HandlerFunc(workerMatrix.UpdateExecution)))
	mux.Handle("POST /api/v1/runtime/matrix/events/{key}/group-control", mw.Authenticate(http.HandlerFunc(workerMatrix.UpdateGroupControl)))
	mux.Handle("GET /api/v1/runtime/matrix/group-runs/{run}", mw.Authenticate(http.HandlerFunc(workerMatrix.GetGroupRun)))
	mux.Handle("POST /api/v1/runtime/matrix/group-runs/{run}", mw.Authenticate(http.HandlerFunc(workerMatrix.UpdateGroupRun)))
	projh.taskAssigned = s.coordination.wakeRunner
	if deps.APIReader != nil {
		projh.configReader = deps.APIReader
	}
	mux.Handle("GET /api/v1/observability/config", mw.Authenticate(http.HandlerFunc(projh.GetObservabilityConfig)))
	mux.Handle("PUT /api/v1/observability/config", mw.Authenticate(http.HandlerFunc(projh.PutObservabilityConfig)))
	mux.Handle("POST /api/v1/observability/test", mw.Authenticate(http.HandlerFunc(projh.TestObservabilityConfig)))
	mux.Handle("POST /api/v1/observability/apply", mw.Authenticate(http.HandlerFunc(projh.ApplyObservabilityConfig)))
	mux.Handle("GET /api/v1/traces", mw.Authenticate(http.HandlerFunc(projh.ListTraces)))
	mux.Handle("GET /api/v1/traces/{traceId}", mw.Authenticate(http.HandlerFunc(projh.GetTrace)))
	projectNameFn := func(r *http.Request) string { return r.PathValue("id") }
	projectTaskNameFn := func(r *http.Request) string { return r.PathValue("id") + "/" + r.PathValue("taskId") }
	if !taskForgeOwnsLegacyRoutes(deps) {
		mux.Handle("GET /api/v1/projects", mw.RequireAuthz(authpkg.ActionList, "project", nil)(http.HandlerFunc(projh.ListProjects)))
	}
	for _, action := range []string{"archive", "unarchive", "delete"} {
		mux.Handle("POST /api/v1/tasks/{id}/"+action, mw.Authenticate(projh.unboundTaskAction(action)))
	}
	if !taskForgeOwnsTaskList(deps) {
		mux.Handle("GET /api/v1/tasks", mw.RequireAuthz(authpkg.ActionList, "project", nil)(http.HandlerFunc(projh.ListTasks)))
	}
	mux.Handle("GET /api/v1/projects/{id}/workflow", mw.RequireAuthz(authpkg.ActionGet, "project", projectNameFn)(http.HandlerFunc(projh.GetProjectWorkflow)))
	// Authoritative project↔room association for UI navigation (read-only;
	// workbench project→rooms rail, stage 1). ACL mirrors the project GETs.
	mux.Handle("GET /api/v1/projects/{id}/rooms", mw.RequireAuthz(authpkg.ActionGet, "project", projectNameFn)(http.HandlerFunc(projh.GetProjectRooms)))
	// Public write face for the room→project binding (SPEC-PROJECT-UID-CA v2);
	// the service keeps the uniqueness rules. AC L=project update.
	mux.Handle("PUT /api/v1/projects/{id}/rooms", mw.RequireAuthz(authpkg.ActionUpdate, "project", projectNameFn)(http.HandlerFunc(projh.PutProjectRoom)))
	// POST（而非 DELETE + 路径通配）用于 unbind：与现有 POST 子资源注册同形，
	// 规避 ServeMux 在 DELETE 通配模式上的匹配问题（Round-50 实测 404）。
	mux.Handle("POST /api/v1/projects/{id}/rooms/unbind", mw.RequireAuthz(authpkg.ActionUpdate, "project", projectNameFn)(http.HandlerFunc(projh.DeleteProjectRoom)))
	mux.Handle("GET /api/v1/projects/{id}/tasks/{taskId}", mw.RequireAuthz(authpkg.ActionGet, "project-read", projectNameFn)(http.HandlerFunc(projh.GetTaskInspection)))
	mux.Handle("GET /api/v1/projects/{id}/tasks/{taskId}/traces", mw.RequireAuthz(authpkg.ActionGet, "project-read", projectNameFn)(http.HandlerFunc(projh.GetTaskTraces)))
	mux.Handle("GET /api/v1/projects/{id}/tasks/{taskId}/artifact", mw.RequireAuthz(authpkg.ActionGet, "project-read", projectNameFn)(http.HandlerFunc(projh.GetTaskArtifact)))
	mux.Handle("GET /api/v1/projects/{id}/spawns", mw.RequireAuthz(authpkg.ActionGet, "project-read", projectNameFn)(http.HandlerFunc(projh.GetProjectSpawns)))
	mux.Handle("GET /api/v1/projects/{id}/spawns/{sessionId}/messages", mw.RequireAuthz(authpkg.ActionGet, "project-read", projectNameFn)(http.HandlerFunc(projh.GetProjectSpawnMessages)))
	mux.Handle("GET /api/v1/projects/{id}/history", mw.RequireAuthz(authpkg.ActionGet, "project-read", projectNameFn)(http.HandlerFunc(projh.GetProjectHistory)))
	// Project event stream (transition engine history feed; read-only, L2 self-scope).
	mux.Handle("GET /api/v1/projects/{id}/events", mw.RequireAuthz(authpkg.ActionGet, "project-read", projectNameFn)(http.HandlerFunc(projh.GetProjectEvents)))
	// S2 signal-event read surface (#1405 writes only; browsers need a read).
	mux.Handle("GET /api/v1/projects/{id}/signal-events", mw.RequireAuthz(authpkg.ActionGet, "project-read", projectNameFn)(http.HandlerFunc(projh.GetProjectSignalEvents)))
	// Attention read surface (workbench decision modal; answers go to the room).
	mux.Handle("GET /api/v1/projects/{id}/attention", mw.RequireAuthz(authpkg.ActionGet, "project-read", projectNameFn)(http.HandlerFunc(projh.GetProjectAttention)))
	// Team-level attention inbox (#1394 S1): one read for the whole
	// team, so the dashboard inbox does not fan out one request per project.
	mux.Handle("GET /api/v1/teams/{name}/attention", mw.RequireAuthz(authpkg.ActionGet, "team", nameFn)(http.HandlerFunc(projh.GetTeamAttention)))
	// Attention resolve (#1515) moved to the task module: the gateway
	// forwards POST /api/v1/tasks/{id}/attention/resolve to the service.
	// The legacy project-scoped meta write endpoint was removed in a later cutover.
	mux.Handle("GET /api/v1/projects/{id}/history/{timestamp}", mw.RequireAuthz(authpkg.ActionGet, "project-read", projectNameFn)(http.HandlerFunc(projh.GetProjectHistorySnapshot)))

	// --- Coding runs (read-only coding-CLI transcript visibility, 路 A;
	// read from object storage, embedded + K8s both) ---
	crh := NewCodingRunsHandler(deps.Client, deps.Namespace, deps.OSS)
	crh.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/coding-runs", mw.RequireAuthz(authpkg.ActionGet, "coding-runs", nil)(http.HandlerFunc(crh.ListCodingRuns)))
	mux.Handle("GET /api/v1/coding-runs/{taskID}/runs/{run}", mw.RequireAuthz(authpkg.ActionGet, "coding-runs", nil)(http.HandlerFunc(crh.GetCodingRun)))

	// --- Worker checkpoints (execution timeline; proxy to the worker's qwenpaw app) ---
	ckh := NewCheckpointHandler(deps.Client, deps.Namespace, deps.KubeMode, deps.ContainerPrefix)
	ckh.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/workers/{name}/checkpoints/{sub}", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(ckh.proxyCheckpoint)))

	// --- Worker chats (read-only session visibility; proxy to the worker's
	// qwenpaw app). The dashboard renders a worker's conversation history
	// for the caller's scoped workers; embedded mode only. ---
	chatsh := NewChatsHandler(deps.Client, deps.Namespace, deps.KubeMode, deps.ContainerPrefix)
	chatsh.resourceReader = depsResourceReader(deps)
	// L2 participation anchor (room level): the caller's own Matrix token
	// → homeserver GET /joined_rooms (ListJoinedRooms takes the caller's
	// token — membership is a property of the token's user, no admin
	// substitute view). When there is no Matrix client the field stays
	// nil and every L2 request fails closed (uniform 404).
	if deps.MatrixClient != nil {
		chatsh.joinedRooms = deps.MatrixClient.ListJoinedRooms
	}
	mux.Handle("GET /api/v1/workers/{name}/chats", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(chatsh.listChats)))
	mux.Handle("GET /api/v1/workers/{name}/chats/{chat_id}", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(chatsh.getChat)))
	mux.Handle("GET /api/v1/workers/{name}/chats/{chat_id}/status", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(chatsh.getChatStatus)))

	// --- Worker knowledge base files (read-only MEMORY.md / memory/** / digest/** inspection; proxy to the worker's qwenpaw app) ---
	wfh := NewWorkspaceFilesHandler(deps.Client, deps.Namespace, deps.KubeMode, deps.ContainerPrefix)
	wfh.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/workers/{name}/workspace-files/{sub}", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(wfh.proxyWorkspaceFiles)))
	mux.Handle("PUT /api/v1/workers/{name}/workspace-files/file-content", mw.RequireAuthz(authpkg.ActionWorkspaceFilesWrite, "worker", nameFn)(http.HandlerFunc(wfh.proxyWorkspaceFileWrite)))
	// Worker runtime-config proxy (qwenpaw running-config: 5-tab settings +
	// Loop Engine catalog/status + custom-loop CRUD). runtime-aware (400 for
	// non-qwenpaw), L2 team-scoped, 5-tab field whitelist for L2 writes, and
	// loop-change notification (@leader + @changer) on custom-loop writes.
	rch := NewRuntimeConfigHandler(deps.Client, deps.Namespace, deps.KubeMode, deps.ContainerPrefix, deps.MatrixClient)
	rch.resourceReader = depsResourceReader(deps)
	mrch := NewManagerRuntimeConfigHandler(deps)
	for _, route := range []struct{ method, path string }{
		{"GET", "runtime-config"}, {"PUT", "runtime-config"}, {"GET", "loops"}, {"GET", "loops/status"},
		{"GET", "loops/custom"}, {"POST", "loops/custom"}, {"PUT", "loops/custom/{loop}"}, {"DELETE", "loops/custom/{loop}"},
	} {
		action := authpkg.ActionGet
		if isWrite(route.method) {
			action = authpkg.ActionUpdate
		}
		mux.Handle(route.method+" /api/v1/managers/{name}/"+route.path, mw.RequireAuthz(action, "manager", nameFn)(http.HandlerFunc(mrch.Handle)))
	}
	mux.Handle("GET /api/v1/workers/{name}/runtime-config", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(rch.Handle)))
	mux.Handle("PUT /api/v1/workers/{name}/runtime-config", mw.RequireAuthz(authpkg.ActionRuntimeConfig, "worker", nameFn)(http.HandlerFunc(rch.Handle)))
	mux.Handle("GET /api/v1/workers/{name}/loops", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(rch.Handle)))
	mux.Handle("GET /api/v1/workers/{name}/loops/status", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(rch.Handle)))
	mux.Handle("GET /api/v1/workers/{name}/loops/custom", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(rch.Handle)))
	mux.Handle("POST /api/v1/workers/{name}/loops/custom", mw.RequireAuthz(authpkg.ActionRuntimeConfig, "worker", nameFn)(http.HandlerFunc(rch.Handle)))
	mux.Handle("PUT /api/v1/workers/{name}/loops/custom/{loop}", mw.RequireAuthz(authpkg.ActionRuntimeConfig, "worker", nameFn)(http.HandlerFunc(rch.Handle)))
	mux.Handle("DELETE /api/v1/workers/{name}/loops/custom/{loop}", mw.RequireAuthz(authpkg.ActionRuntimeConfig, "worker", nameFn)(http.HandlerFunc(rch.Handle)))

	// --- Worker skill runtime state + preload policy (QwenPaw >= 2.2.1; proxy to the worker's qwenpaw app) ---
	wskh := NewWorkerSkillsHandler(deps.Client, deps.Namespace, deps.KubeMode, deps.ContainerPrefix)
	wskh.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/workers/{name}/skills", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(wskh.getWorkerSkills)))
	mux.Handle("PUT /api/v1/workers/{name}/skills/{skill_name}/preload", mw.RequireAuthz(authpkg.ActionWorkerSkillPreload, "worker", nameFn)(http.HandlerFunc(wskh.putWorkerSkillPreload)))

	// --- Worker tool approval (team-scoped; proxy to the worker's qwenpaw app) ---
	ah := NewApprovalHandler(deps.Client, deps.Namespace, deps.KubeMode, deps.ContainerPrefix, auditClient)
	ah.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/workers/{name}/approval", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(ah.getWorkerApproval)))
	mux.Handle("PUT /api/v1/workers/{name}/approval", mw.RequireAuthz(authpkg.ActionWorkerApproval, "worker", nameFn)(http.HandlerFunc(ah.updateWorkerApproval)))

	// --- Worker tool settings (qwenpaw built-in tools: enable / async execution;
	// proxy to the worker's qwenpaw app; declarative PATCH, L2 team-scoped,
	// leaders read-only) ---
	th := NewToolsHandler(deps.Client, deps.Namespace, deps.KubeMode, deps.ContainerPrefix)
	th.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/workers/{name}/tools", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(th.listWorkerTools)))
	mux.Handle("PATCH /api/v1/workers/{name}/tools/{tool}", mw.RequireAuthz(authpkg.ActionWorkerTools, "worker", nameFn)(http.HandlerFunc(th.patchWorkerTool)))

	// --- Skill catalog (read: builtin per runtime + shared/team layers +
	// plugin-bundled skills; write: team-skill upload) ---
	// The scanner is shared with the Deployer (one content-hash cache
	// across upload scan ① and assign-time scan ②).
	skh := NewSkillsHandler(deps.WorkerAgentDir, deps.PluginDir, deps.OSS, deps.Client, deps.Namespace, deps.SkillScanner)
	skh.resourceReader = depsResourceReader(deps)

	// ListSkills is a bounded JSON catalog: ETag/304-protected (#1475
	// PR-3). The {name}/download route streams a file and must never be
	// buffered.
	mux.Handle("GET /api/v1/skills", mw.RequireAuthz(authpkg.ActionList, "skills", nil)(httputil.ETagMiddleware(http.HandlerFunc(skh.ListSkills))))
	mux.Handle("GET /api/v1/skills/{name}/download", mw.RequireAuthz(authpkg.ActionList, "skills", nil)(http.HandlerFunc(skh.DownloadSkill)))
	mux.Handle("POST /api/v1/skills", mw.RequireAuthz(authpkg.ActionSkillPublish, "skills", nil)(http.HandlerFunc(skh.UploadSkill)))

	// --- Worker channels (channel configuration; proxy to the worker's qwenpaw app) ---
	// Reads use ActionGet; mutations use ActionUpdate so the authorizer's
	// worker-scoped policy applies (L2 human writes ride on the
	// worker-scoped update rule). The handler is the real boundary: team
	// leaders are read-only (403 on mutations), L2 humans are team-checked
	// (404, never 403) and credential-field writes additionally require
	// the channel_secrets capability (gated + audit-logged in the handler).
	chh := NewChannelsHandler(deps.Client, deps.Namespace, deps.KubeMode, deps.ContainerPrefix, deps.OSS, auditClient)
	chh.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/workers/{name}/channels", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(chh.getChannels)))
	mux.Handle("GET /api/v1/workers/{name}/channels/{sub}", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(chh.getChannelResource)))
	// Proxies to the worker channel API only; it does NOT write WorkerSpec.
	// Display flags set here are runtime-only (see WorkerSpec.channels.matrix
	// for the declarative source).
	mux.Handle("PUT /api/v1/workers/{name}/channels/{channel}", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(chh.putChannel)))
	mux.Handle("GET /api/v1/workers/{name}/channels/{channel}/health", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(chh.getChannelHealth)))
	mux.Handle("GET /api/v1/workers/{name}/channels/{channel}/qrcode", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(chh.getChannelQrcode)))
	mux.Handle("GET /api/v1/workers/{name}/channels/{channel}/qrcode/status", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(chh.getQrcodeStatus)))
	mux.Handle("POST /api/v1/workers/{name}/channels/{channel}/restart", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(chh.restartChannel)))
	mux.Handle("POST /api/v1/workers/{name}/channels/{channel}/conflict-check", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(chh.checkChannelConflict)))

	// --- Worker MCP registry (the worker's self-registered MCP servers;
	// read-only proxy to the worker's qwenpaw app). The deployment catalog
	// (GET /api/v1/mcp-servers) covers only the shared registry and
	// spec.mcpServers; this route exposes what the worker's own qwenpaw
	// app registered (builtin plugins, runtime additions). Same boundary
	// discipline as channels: ActionGet, team scope in the handler,
	// uniform 503 in kube mode, embedded only. ---
	mux.Handle("GET /api/v1/workers/{name}/mcp", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(rh.WorkerMCP(deps.KubeMode, deps.ContainerPrefix)))

	// --- Millforge module index (read-only proxy; module-update UI) ---
	mfh := NewMillforgeIndexHandler()
	mux.Handle("GET /api/v1/millforge/index",
		mw.RequireAuthz(authpkg.ActionGet, "status", nil)(http.HandlerFunc(mfh.GetIndex)))

	// --- Worker plugin install (module-update UI) ---
	// Module install is a deployment operation: use the dedicated "module"
	// resource kind so only admin/manager pass (unknown kinds are denied for
	// humans, team leaders and workers by the authorizer). Using ActionUpdate
	// on "worker" would silently grant L2 humans a new code-install path.
	mux.Handle("POST /api/v1/workers/{name}/plugins/install", mw.RequireAuthz(authpkg.ActionUpdate, "module", nameFn)(http.HandlerFunc(rh.InstallWorkerPlugin(deps.KubeMode, deps.ContainerPrefix, deps.ResourcePrefix))))
	// --- Worker plugin registry (the worker's installed qwenpaw plugins;
	// read-only registry, embedded-only — the qwenpaw runtime guard and
	// the team boundary live in the handler). ---
	mux.Handle("GET /api/v1/workers/{name}/plugins",
		mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(
			http.HandlerFunc(rh.WorkerPlugins(deps.KubeMode, deps.ContainerPrefix))))

	// --- Worker package management (Pi runtime only; the worker's own
	// bridge-bypass package executor, design). The read side follows
	// the plugin registry boundary (ActionGet on "worker", team scope
	// in the handler); the write side is a deployment operation on the
	// "module" resource kind, same as plugins/install (only admin/manager
	// pass; unknown kinds are denied for humans, team leaders and
	// workers by the authorizer). The worker's own management surface
	// authenticates against the worker gateway key the controller
	// persisted (zero new credential surface). ---
	pkgKeyLoader := func(ctx context.Context, workerName string) (string, error) {
		if deps.Provisioner == nil {
			return "", errors.New("provisioner unavailable")
		}
		return deps.Provisioner.WorkerGatewayKey(ctx, workerName)
	}
	mux.Handle("GET /api/v1/workers/{name}/packages",
		mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(
			http.HandlerFunc(rh.WorkerPackages(deps.KubeMode, deps.ContainerPrefix, "", pkgKeyLoader))))
	mux.Handle("POST /api/v1/workers/{name}/packages/install",
		mw.RequireAuthz(authpkg.ActionUpdate, "module", nameFn)(
			http.HandlerFunc(rh.WorkerPackages(deps.KubeMode, deps.ContainerPrefix, "install", pkgKeyLoader))))
	mux.Handle("POST /api/v1/workers/{name}/packages/remove",
		mw.RequireAuthz(authpkg.ActionUpdate, "module", nameFn)(
			http.HandlerFunc(rh.WorkerPackages(deps.KubeMode, deps.ContainerPrefix, "remove", pkgKeyLoader))))
	mux.Handle("POST /api/v1/workers/{name}/packages/update",
		mw.RequireAuthz(authpkg.ActionUpdate, "module", nameFn)(
			http.HandlerFunc(rh.WorkerPackages(deps.KubeMode, deps.ContainerPrefix, "update", pkgKeyLoader))))
	mux.Handle("POST /api/v1/workers/{name}/packages/enable",
		mw.RequireAuthz(authpkg.ActionUpdate, "module", nameFn)(
			http.HandlerFunc(rh.WorkerPackages(deps.KubeMode, deps.ContainerPrefix, "enable", pkgKeyLoader))))
	mux.Handle("POST /api/v1/workers/{name}/packages/disable",
		mw.RequireAuthz(authpkg.ActionUpdate, "module", nameFn)(
			http.HandlerFunc(rh.WorkerPackages(deps.KubeMode, deps.ContainerPrefix, "disable", pkgKeyLoader))))

	// --- DSH profile plugins (deepseek-harness workers only; controller-side
	// management through the dsh plugin CLI via container exec — the headless
	// profile has no worker-side management surface; see
	// worker_dsh_plugins.go). Same boundary discipline as coding-cli: fixed
	// routes only, embedded mode, team scope, team leaders read-only.
	dshp := NewDshPluginsHandler(deps.Client, deps.Namespace, deps.KubeMode, auditClient, deps.OSS, deps.Backend)
	dshp.resourceReader = depsResourceReader(deps)
	mux.Handle("GET /api/v1/workers/{name}/dsh-plugins", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(dshp.List)))
	mux.Handle("GET /api/v1/workers/{name}/dsh-schema", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(dshp.Schema)))
	mux.Handle("GET /api/v1/workers/{name}/dsh-plugins/{plugin...}", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(dshp.Detail)))
	mux.Handle("PUT /api/v1/workers/{name}/dsh-plugins/config", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(dshp.PutPluginConfig)))
	mux.Handle("GET /api/v1/workers/{name}/dsh-config-surface", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(dshp.EntrySurface)))
	mux.Handle("PUT /api/v1/workers/{name}/dsh-config-surface", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(dshp.PutEntryConfig)))
	mux.Handle("POST /api/v1/workers/{name}/dsh-plugins/operations", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(dshp.StartOperation)))
	mux.Handle("GET /api/v1/workers/{name}/dsh-plugins/operations/{task_id}", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(dshp.GetOperation)))

	// --- Worker coding CLIs (qwen-code / opencode / qoder; controller-side
	// management via container exec — runtime-agnostic, works for any
	// current runtime without worker-side cooperation or a QwenPaw
	// release; see worker_coding_cli.go) ---
	// Same boundary discipline as channels: fixed routes only, embedded
	// mode, team scope, team leaders read-only.
	cci := NewCodingCliHandler(deps.Client, deps.Namespace, deps.KubeMode, auditClient, deps.Backend)
	cci.resourceReader = depsResourceReader(deps)
	cci.modelAccessTables = deps.ModelAccessTables
	mux.Handle("GET /api/v1/workers/{name}/coding-cli", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(cci.listCLIs)))
	mux.Handle("GET /api/v1/workers/{name}/coding-cli/{cli}/settings", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(cci.getCliSettings)))
	mux.Handle("PUT /api/v1/workers/{name}/coding-cli/{cli}/settings", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(cci.putCliSettings)))
	mux.Handle("POST /api/v1/workers/{name}/coding-cli/{cli}/install", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(cci.startInstall)))
	mux.Handle("GET /api/v1/workers/{name}/coding-cli/{cli}/install/{task_id}", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(cci.getInstallStatus)))

	// --- Per-runtime member config surface (P8: each runtime's OWN native
	// config schema; the controller only routes/permits/persists desired
	// state, never translates fields; see member_config.go) ---
	// The surface route is a runtime-level static resource: login only, no
	// team scope, strongly cached with an ETag. The member routes carry the
	// standing authorizer's worker-scoped policy (ActionGet/ActionUpdate)
	// plus the handler's team scope, embedded-mode gate, and the
	// leader-read-only rule.
	runtimeReg := newRuntimeRegistry()
	mch := NewMemberConfigHandler(deps.Client, deps.Namespace, deps.KubeMode, auditClient, deps.Backend, deps.OSS, runtimeReg, deps.DefaultWorkerRuntime)
	mch.resourceReader = depsResourceReader(deps)
	mch.modelAccessTables = deps.ModelAccessTables
	mux.Handle("GET /api/runtimes/{runtime}/surface", mw.Authenticate(http.HandlerFunc(mch.getSurface)))
	mux.Handle("GET /api/members/{name}/config", mw.RequireAuthz(authpkg.ActionGet, "worker", nameFn)(http.HandlerFunc(mch.getConfig)))
	mux.Handle("PUT /api/members/{name}/config", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(mch.putConfig)))
	mux.Handle("POST /api/members/{name}/config/rollback", mw.RequireAuthz(authpkg.ActionUpdate, "worker", nameFn)(http.HandlerFunc(mch.rollbackConfig)))

	// Project meta read surface (#1402 read half; the meta cutover serves
	// the service row with X-Workflow-Source and the legacy meta object as
	// fallback). The legacy conditional commit endpoint is preserved below
	// for the default (cutover-off) deployment.
	mux.Handle("GET /api/v1/projects/{id}/meta", mw.RequireAuthz(authpkg.ActionGet, "project-meta", projectNameFn)(http.HandlerFunc(projh.GetProjectMeta)))
	mux.Handle("GET /api/v1/projects/{id}/meta:reconcile", mw.RequireAuthz(authpkg.ActionGet, "project-meta", projectNameFn)(http.HandlerFunc(projh.ReconcileProjectMeta)))

	// Project lifecycle / meta-write surface (legacy default). Under the
	// routes cutover with a configured TaskForge gateway, the task module is
	// the write authority and registerTaskForgeGateway (below) owns these
	// external paths (project create/pause/resume/replan/complete and the
	// project meta commit); registering both would panic the mux. With the
	// cutover flag off — or with no gateway configured — the legacy handlers
	// keep the same behavior they had before the kernel layer.
	if !taskForgeOwnsLegacyRoutes(deps) {
		// W-PR-2: human intervention + lifecycle (write endpoints). All writes
		// go through RequireAuthz ActionUpdate + "project" so the authorizer's
		// requireSameTeam (TeamLeader / L2) rejects cross-team writes at the
		// code level before the handler runs. The handler additionally calls
		// checkProjectAccess after resolving the owning team (middleware cannot
		// resolve project -> team, so requireSameTeam would otherwise
		// short-circuit on an empty ResourceTeam).
		mux.Handle("POST /api/v1/projects", mw.RequireAuthz(authpkg.ActionCreate, "project", nil)(http.HandlerFunc(projh.CreateProject)))
		mux.Handle("POST /api/v1/projects/{id}/pause", mw.RequireAuthz(authpkg.ActionUpdate, "project", projectNameFn)(http.HandlerFunc(projh.PauseProject)))
		mux.Handle("POST /api/v1/projects/{id}/resume", mw.RequireAuthz(authpkg.ActionUpdate, "project", projectNameFn)(http.HandlerFunc(projh.ResumeProject)))
		mux.Handle("POST /api/v1/projects/{id}/replan", mw.RequireAuthz(authpkg.ActionUpdate, "project", projectNameFn)(http.HandlerFunc(projh.ReplanProject)))
		mux.Handle("POST /api/v1/projects/{id}/tasks/{taskId}/cancel", mw.RequireAuthz(authpkg.ActionUpdate, "project", projectTaskNameFn)(http.HandlerFunc(projh.CancelTask)))
		mux.Handle("POST /api/v1/projects/{id}/complete", mw.RequireAuthz(authpkg.ActionUpdate, "project", projectNameFn)(http.HandlerFunc(projh.CompleteProject)))
		// Conditional project meta commit (#1402): the worker sync path
		// commits the full meta.json against a strict If-Match CAS. The
		// resource kind is the dedicated "project-meta" — NOT "project" — so
		// the authorizer can grant workers exactly this one write without
		// opening pause/resume/replan/complete/cancel (see authorizeWorker).
		mux.Handle("PUT /api/v1/projects/{id}/meta", mw.RequireAuthz(authpkg.ActionUpdate, "project-meta", projectNameFn)(http.HandlerFunc(projh.PutProjectMeta)))
	}

	// Task meta read surface (#1471 read half; cutover serves the
	// service row with X-Workflow-Source and the legacy meta object as
	// fallback). The #1471 conditional commit endpoint was removed in a later cutover
	// and restored 2026-11-19 (chain R3): the teamharness plugin (worker
	// image) commits the leader/worker task record through it and the task
	// module has no meta-commit route; the strict If-Match CAS and the
	// #1651 MinIO fence keep the write safe.
	taskNameFn := func(r *http.Request) string { return r.PathValue("id") }
	// The six legacy-named task routes (GET {id} + submit/accept/reject/
	// cancel/complete) are owned by the legacy protocol handlers unless
	// ROUTES_CUTOVER is on AND a TaskForge gateway was constructed
	// (route_ownership.go). Gateway configuration alone is capability
	// exposure, not a route cutover; the old nil-gate was a ServeMux
	// conflict workaround (task/v1 design) and is replaced by the explicit
	// ownership helper.
	if !taskForgeOwnsLegacyRoutes(deps) {
		mux.Handle("GET /api/v1/tasks/{id}", mw.RequireAuthz(authpkg.ActionGet, "task-meta", taskNameFn)(http.HandlerFunc(projh.GetTaskResource)))
		mux.Handle("POST /api/v1/tasks/{id}/cancel", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.CancelMainTask)))
		mux.Handle("POST /api/v1/tasks/{id}/accept", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(projh.ReviewTask(true)))
		mux.Handle("POST /api/v1/tasks/{id}/reject", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(projh.ReviewTask(false)))
		mux.Handle("POST /api/v1/tasks/{id}/submit", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.SubmitTask)))
		mux.Handle("POST /api/v1/tasks/{id}/complete", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.CompleteTask)))
		mux.Handle("POST /api/v1/tasks/{id}/retry-handoff", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.RetryTaskHandoff)))
	}
	mux.Handle("GET /api/v1/tasks/{id}/files", mw.RequireAuthz(authpkg.ActionGet, "task-meta", taskNameFn)(http.HandlerFunc(projh.GetTaskFiles)))
	mux.Handle("GET /api/v1/tasks/{id}/traces", mw.RequireAuthz(authpkg.ActionGet, "task-meta", taskNameFn)(http.HandlerFunc(projh.GetMainTaskTraces)))
	mux.Handle("POST /api/v1/tasks/{id}/files", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.PublishTaskFile)))
	mux.Handle("GET /api/v1/tasks/persist/active", mw.RequireAuthz(authpkg.ActionList, "project", nil)(http.HandlerFunc(projh.ActivePersist)))
	mux.Handle("POST /api/v1/tasks/{id}/persist", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.SetPersist)))
	mux.Handle("POST /api/v1/tasks/{id}/recover-review", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(projh.ReviewIntervention("recover-review")))
	mux.Handle("POST /api/v1/tasks/{id}/approve", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(projh.ReviewIntervention("approve")))
	mux.Handle("POST /api/v1/tasks/{id}/review-decision", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(projh.ReviewIntervention("review-decision")))
	mux.Handle("POST /api/v1/tasks/{id}/retry-execution", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.RetryTaskExecution)))
	mux.Handle("POST /api/v1/tasks/{id}/plan", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.PlanTask)))
	mux.Handle("POST /api/v1/tasks/{id}/begin", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.BeginTask)))
	mux.Handle("POST /api/v1/tasks/{id}/amend", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.AmendTask)))
	mux.Handle("POST /api/v1/tasks/{id}/rework", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.ReworkTask)))
	mux.Handle("GET /api/v1/tasks/{id}/meta", mw.RequireAuthz(authpkg.ActionGet, "task-meta", taskNameFn)(http.HandlerFunc(projh.GetTaskMeta)))
	// pattern (BUG-② a / a-b): under routes cutover the task meta WRITE
	// surface moves to the task service — registerTaskForgeGateway registers
	// the same external path for the service forward, and registering both
	// would panic the mux. The stop window (PutTaskMeta) therefore applies
	// only to the legacy path: on the cutover stack the forwarded service
	// write is the intended write authority, and STOP_META_WRITES freezes the
	// legacy OSS branch, not the service path ("double-state dead" fixed).
	if !taskForgeOwnsLegacyRoutes(deps) {
		mux.Handle("PUT /api/v1/tasks/{id}/meta", mw.RequireAuthz(authpkg.ActionUpdate, "task-meta", taskNameFn)(http.HandlerFunc(projh.PutTaskMeta)))
	}

	// --- Gateway ---
	mux.Handle("GET /api/v1/gateway/model-probe-policy", mw.RequireAuthz(authpkg.ActionGet, "gateway", nil)(http.HandlerFunc(rh.GetModelProbePolicy)))
	mux.Handle("PUT /api/v1/gateway/model-probe-policy", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(http.HandlerFunc(rh.PutModelProbePolicy)))
	gh := NewGatewayHandler(deps.Gateway)
	gh.resources = rh
	managerMCPHandler := mw.Authenticate(managerMCP(deps))
	mux.Handle("POST /api/v1/gateway/manager-mcp/service-sources", managerMCPHandler)
	mux.Handle("GET /api/v1/gateway/manager-mcp/mcpServer", managerMCPHandler)
	mux.Handle("PUT /api/v1/gateway/manager-mcp/mcpServer", managerMCPHandler)
	mux.Handle("GET /api/v1/gateway/manager-mcp/mcpServer/consumers", managerMCPHandler)
	mux.Handle("PUT /api/v1/gateway/manager-mcp/mcpServer/consumers", managerMCPHandler)
	assets := &gatewayAssets{gateway: deps.Gateway, resources: rh, gatewayURL: deps.GatewayURL, workerKey: probe.key, modelProbeKey: managerProbe.key}
	secure := newSecureInputs(assets, assistant.reader(), deps.Namespace)
	secure.prefix = authpkg.ResourcePrefix(deps.ResourcePrefix)
	mux.Handle("GET /api/v1/native-models/{provider}/{name}", mw.RequireAuthz(authpkg.ActionGet, "gateway", nil)(http.HandlerFunc(secure.nativeModels)))
	mux.Handle("GET /api/v1/native-status/{provider}/{name}", mw.RequireAuthz(authpkg.ActionGet, "gateway", nil)(http.HandlerFunc(secure.nativeStatus)))
	mux.Handle("POST /api/v1/secure-inputs", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(secure))
	mux.Handle("GET /api/v1/secure-inputs/{id}", mw.RequireAuthz(authpkg.ActionGet, "gateway", nil)(secure))
	mux.Handle("POST /api/v1/secure-inputs/{id}/{action}", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(secure))
	mux.Handle("GET /api/v1/gateway/assets/{asset}", mw.RequireAuthz(authpkg.ActionGet, "gateway", nil)(assets))
	mux.Handle("POST /api/v1/gateway/assets/{asset}", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(assets))
	mux.Handle("GET /api/v1/gateway/consumers", mw.RequireAuthz(authpkg.ActionList, "gateway", nil)(http.HandlerFunc(gh.ListConsumers)))
	mux.Handle("POST /api/v1/gateway/consumers", mw.RequireAuthz(authpkg.ActionCreate, "gateway", nil)(http.HandlerFunc(gh.CreateConsumer)))
	mux.Handle("POST /api/v1/gateway/consumers/{id}/bind", mw.RequireAuthz(authpkg.ActionUpdate, "gateway", nil)(http.HandlerFunc(gh.BindConsumer)))
	mux.Handle("DELETE /api/v1/gateway/consumers/{id}", mw.RequireAuthz(authpkg.ActionDelete, "gateway", nil)(http.HandlerFunc(gh.DeleteConsumer)))
	// The route catalog is a stable gateway configuration view:
	// ETag/304-protected (#1475 PR-3).
	mux.Handle("GET /api/v1/gateway/ai-routes", mw.RequireAuthz(authpkg.ActionGet, "gateway", nil)(httputil.ETagMiddleware(http.HandlerFunc(gh.ListAIRoutes))))
	for method, action := range map[string]authpkg.Action{"GET": authpkg.ActionGet, "POST": authpkg.ActionCreate, "PUT": authpkg.ActionUpdate, "DELETE": authpkg.ActionDelete} {
		pattern := method + " /api/v1/gateway/ai/{resource}"
		if method != "POST" {
			mux.Handle(pattern+"/{name}", mw.RequireAuthz(action, "gateway", nil)(http.HandlerFunc(gh.ManageAI)))
		}
		if method == "GET" || method == "POST" {
			mux.Handle(pattern, mw.RequireAuthz(action, "gateway", nil)(http.HandlerFunc(gh.ManageAI)))
		}
	}

	// --- Credentials ---
	// STS is self-scoped: no {name} in path; handler uses CallerIdentity to scope the issued token.
	ch := NewCredentialsHandler(deps.STS, deps.Provisioner)
	ch.client, ch.namespace, ch.controllerName = deps.Client, deps.Namespace, deps.ControllerName
	mux.Handle("POST /api/v1/credentials/sts", mw.RequireAuthz(authpkg.ActionSTS, "credentials", nil)(http.HandlerFunc(ch.RefreshSTS)))
	mux.Handle("POST /api/v1/credentials/matrix-token", mw.RequireAuthz(authpkg.ActionRefreshMatrixToken, "credentials", nil)(http.HandlerFunc(ch.RefreshMatrixToken)))

	// --- AppService management ---
	ash := NewAppServiceHandler(deps.MatrixConfig)
	mux.Handle("POST /api/v1/appservice/rotate-token", mw.RequireAuthz(authpkg.ActionUpdate, "appservice", nil)(http.HandlerFunc(ash.RotateToken)))
	if deps.MatrixConfig.AppServiceEnabled && deps.MatrixConfig.AppServiceHSToken != "" {
		router := service.NewMessageWakeRouter(deps.Client, deps.Namespace, rooms, deps.OSS)
		router.WithResourceReader(depsResourceReader(deps))
		asEvents := NewAppserviceHandler(deps.MatrixConfig.AppServiceHSToken, router)
		mux.Handle("PUT /_matrix/app/v1/transactions/{txnId}", http.HandlerFunc(asEvents.HandleTransactions))
		mux.Handle("GET /_matrix/app/v1/users/{userId}", http.HandlerFunc(asEvents.HandleUserQuery))
		mux.Handle("GET /_matrix/app/v1/rooms/{roomAlias}", http.HandlerFunc(asEvents.HandleRoomQuery))
	}

	// --- Docker API passthrough (embedded mode only) ---
	if deps.KubeMode == "embedded" && deps.SocketPath != "" {
		validator := proxy.NewSecurityValidator()
		proxyHandler := proxy.NewHandler(deps.SocketPath, validator)
		mux.Handle("/docker/", mw.RequireAuthz(authpkg.ActionGateway, "gateway", nil)(http.StripPrefix("/docker", proxyHandler)))
	}

	// --- Internal service API (opt-in via AGENTTEAMS_INTERNAL_TOKEN) ---
	// Registered after the public surface; never routed by Higress. The
	// guard is the shared bearer + replay window, not the public claims
	// chain.
	registerTaskForgeGateway(mux, mw, deps.TaskForgeGateway, taskForgeOwnsTaskList(deps), taskForgeOwnsLegacyRoutes(deps), taskForgeOwnsTaskCreate(deps), deps.TaskForgeClaimsAudience, projh)
	if deps.TaskForgeGateway == nil {
		// No service gateway: the loop family still has an owner (fail
		// closed), so the route-ownership invariant holds and no Loop CR
		// fallback is ever registered.
		registerLoopServiceFallback(mux, mw)
	}
	registerInternalRoutes(mux, deps, projh)
	// The controller owns the service notification route that feeds its internal
	// webhook. Without it the service publisher falls back to its queue channel
	// and service-side accept never projects into the main Task plan (dependents
	// stay undispatched). Registration is idempotent and disabled when the
	// deployment does not expose a service-reachable controller URL.
	if deps.TaskForgeClient != nil && deps.TaskForgeEnabled && deps.ControllerURL != "" {
		token := deps.InternalToken
		if token == "" {
			token = deps.TaskForgeToken
		}
		s.notifyRoute = &NotificationRouteRegistrar{
			Client:        deps.TaskForgeClient,
			Audience:      deps.TaskForgeClaimsAudience,
			ControllerURL: deps.ControllerURL,
			Token:         token,
		}
	}

	return s
}

// RunTaskRoomAutoArchive shares the manual handler's restore guard and audit client.
func (s *HTTPServer) RunTaskRoomAutoArchive(ctx context.Context) error {
	done := make(chan struct{})
	go func() { defer close(done); s.archives.runTopicArchive(ctx) }()
	s.archives.runAutoArchive(ctx)
	<-done
	return nil
}

func (s *HTTPServer) Start() error {
	if s.coordination != nil && s.coordinationCtx != nil {
		defer s.coordinationCancel()
		go s.coordination.Run(s.coordinationCtx)
	}
	if s.notifyRoute != nil && s.coordinationCtx != nil {
		go s.notifyRoute.Run(s.coordinationCtx)
	}
	logger := log.Log.WithName("http-server")
	if s.entry != nil {
		go func() {
			if err := s.entry.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.entryConfig.failed.Store(true)
				logger.Error(err, "HTTPS listener unavailable")
			}
		}()
	}
	logger.Info("starting unified REST API server", "addr", s.Addr)
	if err := s.server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Shutdown gracefully stops the HTTP server, waiting for in-flight requests
// to finish or ctx to be cancelled. Idempotent.
func (s *HTTPServer) Shutdown(ctx context.Context) error {
	if s.coordinationCancel != nil {
		s.coordinationCancel()
	}
	if s.entry != nil {
		defer s.entry.Close()
	}
	return s.server.Shutdown(ctx)
}

// net/http already recovers handler panics. Log them with request context
// and send a 500 only while we can still replace the response.
func recoverHandlerPanic(w *statusRecorder, r *http.Request) {
	rec := recover()
	if rec == nil {
		return
	}
	if rec == http.ErrAbortHandler {
		panic(rec)
	}
	log.Log.WithName("http-server").Error(
		fmt.Errorf("panic of type %T", rec), "request handler panicked",
		"method", r.Method, "route", routePattern(r), "stack", string(debug.Stack()),
	)
	if w.committed {
		panic(http.ErrAbortHandler)
	}
	clear(w.Header())
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// specViewETag applies the ETag/304 middleware to a worker list handler
// only for the stable spec projection (issue #1475 PR-3): the request must
// select exactly the spec view (fields=spec). Views containing status
// (status, spec+status) and the default all view are poll-volatile and
// must never carry an ETag; an invalid fields value falls through so the
// handler returns its own 400. Kinds whose spec projection does not exist
// yet (teams / humans / managers) are not wrapped at all: a bare
// ?fields=spec there is ignored by the handler, so the response is the
// full view — ETag-ing it would be the "ETag on all" semantic error.
func specViewETag(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		views, err := parseWorkerListFields(r.URL.Query().Get("fields"))
		if err == nil && views == workerFieldsSpec {
			httputil.ETagMiddleware(next).ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
