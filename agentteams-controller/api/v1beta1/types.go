// +k8s:deepcopy-gen=package

package v1beta1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	GroupName = "agentteams.io"
	Version   = "v1beta1"
)

// LabelController marks the agentteams-controller instance that owns a CR.
// The value must equal the owning controller's AGENTTEAMS_CONTROLLER_NAME
// environment variable. When set, the controller's informer cache
// filters CR events by this label so multiple controller instances in
// the same namespace do not reconcile each other's resources.
const LabelController = "agentteams.io/controller"

// LabelSystemAdmin marks the existing installation administrator's Human.
const LabelSystemAdmin = "agentteams.io/system-admin"

// AnnotationPromptSource marks an Agent whose workspace prompt has been migrated.
const AnnotationPromptSource = "agentteams.io/prompt-source"

const PromptSourceWorkspace = "workspace-v1"

// AnnotationPromptMigrationGuard is set only after a legacy runtime has stopped.
// Provisioning then restricts writes before the Controller snapshots its prompt.
const AnnotationPromptMigrationGuard = "agentteams.io/prompt-migration-guard"

const (
	LabelWorker  = "agentteams.io/worker"
	LabelManager = "agentteams.io/manager"
	LabelRole    = "agentteams.io/role"
	LabelRuntime = "agentteams.io/runtime"
)

// LabelWorkerSvcName records the ClusterIP Service name created for a
// Worker when spec.serviceEnabled is true. Removed when the service is
// disabled or deleted.
const LabelWorkerSvcName = "agentteams.io/worker-svc-name"

// LabelWorkerEdgeUUID records the per-Worker UUID used to identify this
// worker on an external Edge host (Edge DeployMode). The value is stable
// across reconciles so credential issuance and rotation can target the
// same identity on the remote side.
const LabelWorkerEdgeUUID = "agentteams.io/worker-edge-uuid"

// WorkerAPIDomain keeps a published Worker awake without changing its pod spec.
const WorkerAPIDomain = "agentteams.io/worker-api-domain"

// AnnotationEdgeAppliedUUID tracks the UUID that was last used to issue
// an SA token, used for rotation detection. When the current
// LabelWorkerEdgeUUID differs from this annotation, the controller
// re-issues credentials and updates the annotation to match.
const AnnotationEdgeAppliedUUID = "agentteams.io/edge-applied-uuid"

// AnnotationWorkerTeamName records the effective Team identity for a referenced
// Worker so independent Worker reconciles preserve its scoped team storage access.
const AnnotationWorkerTeamName = "agentteams.io/team-name"

// AnnotationSubagentModelApplied records the Team.spec.subagentModel value that
// was last propagated to member workers. The TeamReconciler compares it against
// the live spec value; on a change it bumps each member Worker's
// resourceVersion so their config reconciles re-resolve the team default
// (read-time merge — the Team never writes Worker specs).
const AnnotationSubagentModelApplied = "agentteams.io/subagent-model-applied"

// AnnotationModelGatewayURL pins the AI gateway endpoint projected into a
// headless member's runtime.yaml (deepseek-harness, pi). The config surface
// writes it when model.baseUrl is saved so the next member/team reconcile
// keeps the override instead of re-rendering the cluster-wide gateway URL.
const AnnotationModelGatewayURL = "agentteams.io/model-gateway-url"

// AnnotationConfigPendingRestart records the member-config write whose
// applies=restart keys the running container has not consumed yet. The
// config surface reports them as pendingRestart until a restart clears the
// marker (the runtime re-reads runtime.yaml at container start).
const AnnotationConfigPendingRestart = "agentteams.io/config-pending-restart"

// AccessEntry declares one cloud-permission grant under a logical
// service. v1 supported services: "object-storage", "ai-gateway", "ai-registry", "schedulerx3".
//
// Scope is a schema-less JSON blob in the CR layer: it may reference
// logical names (bucketRef: workspace, gatewayRef: default) and
// template variables (${self.name}, ${self.kind}, ${self.namespace}).
// The agentteams-controller resolves it to real resource values before
// calling agentteams-credential-provider; the provider never sees the
// CR-layer form.
//
// AccessEntry is only honored when the controller runs with a
// credential-provider sidecar (gateway.provider=ai-gateway or
// storage.provider=oss). In local higress+minio deployments the
// field is accepted by the CRD but not read by the controller.
type AccessEntry struct {
	Service     string                `json:"service"`
	Permissions []string              `json:"permissions,omitempty"`
	Scope       *apiextensionsv1.JSON `json:"scope,omitempty"`
}

// AgentIdentitySpec carries the non-secret workload identity facts a runtime
// needs to exchange for scoped data-plane credentials.
type AgentIdentitySpec struct {
	WorkloadIdentityName string `json:"workloadIdentityName,omitempty"`
}

// CredentialRef identifies one runtime credential provider without carrying
// the real credential value.
type CredentialRef struct {
	TokenVaultName               string `json:"tokenVaultName,omitempty"`
	APIKeyCredentialProviderName string `json:"apiKeyCredentialProviderName,omitempty"`
}

// CredentialBinding grants a worker-like member access to one referenced
// runtime credential. The value is resolved by the runtime, not by controller.
type CredentialBinding struct {
	CredentialRef CredentialRef `json:"credentialRef"`
	ToolWhitelist []string      `json:"toolWhitelist,omitempty"`
}

// MCPServer declares one MCP server the agent can call via mcporter.
// Name maps to the key in mcporter-servers.json (used by tool calls as <name>.<tool>).
// URL is the full endpoint (e.g. https://apig.example.com/mcp-servers/github/mcp).
// Transport: "http" (Streamable HTTP, default) | "sse".
//
// The controller translates this slice directly into mcporter-servers.json and
// injects an Authorization: Bearer <consumer-key> header using the same
// gateway consumer key the agent uses for LLM access. The controller does not
// perform any gateway-side authorization for MCP servers — upstream access
// control is the gateway operator's responsibility (or, for local Higress
// deployments, handled out-of-band by Manager skills).
type MCPServer struct {
	Approvals *MCPApprovals `json:"approvals,omitempty"`
	// Headers are extra HTTP headers sent to the MCP endpoint (for example
	// an Authorization bearer for a platform proxy in front of the server).
	// Runtime adapters that support per-server headers (Pi / mcp.json)
	// materialise them; runtimes that do not simply ignore them.
	Headers   map[string]string `json:"headers,omitempty"`
	Name      string            `json:"name"`
	URL       string            `json:"url"`
	Transport string            `json:"transport,omitempty"`
}

// MCPApprovals controls native tool calls on this agent's MCP binding.
type MCPApprovals struct {
	Tools string `json:"tools"`
	Mode  string `json:"mode"`
}

// RemoteSkill identifies one skill from a remote source.
// version and label are mutually exclusive; set at most one.
type RemoteSkill struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Label   string `json:"label,omitempty"`
}

// RemoteSkillSource groups remote skills by source and auth mode.
// Source format: nacos://host:port/{namespace-id}
// AuthType values: "nacos" (username:password embedded in source URL as nacos://user:pass@host:port/namespace),
// "sts-agentteams" (STS credential provider), "none" (unauthenticated). Empty auto-detects:
// embedded username/password selects "nacos"; otherwise "none".
type RemoteSkillSource struct {
	Source   string        `json:"source"`
	AuthType string        `json:"authType,omitempty"`
	Skills   []RemoteSkill `json:"skills"`
}

// AgentResourceRequirements declares optional CPU/memory requests and limits
// for one managed agent Pod. Empty fields fall back to controller/backend
// defaults field-by-field.
type AgentResourceRequirements struct {
	Requests AgentResourceValues `json:"requests,omitempty"`
	Limits   AgentResourceValues `json:"limits,omitempty"`
}

// AgentResourceValues holds Kubernetes quantity strings for CPU and memory.
type AgentResourceValues struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// BackendRuntime constants define backend runtime identifiers used by Worker
// specs.
const (
	BackendRuntimePod     = "pod"
	BackendRuntimeSandbox = "sandbox"
)

// DeployMode constants define where the worker pod runs.
const (
	DeployModeLocal  = "Local"
	DeployModeRemote = "Remote"
	DeployModeEdge   = "Edge"
)

// WorkerResourceSpec defines a compact resource shape. CPU and memory are
// applied as both requests and limits where this helper is used.
type WorkerResourceSpec struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// Worker volume provider constants.
const (
	WorkerVolumeTypeOSS = "OSS"
)

// +genclient
// +kubebuilder:subresource:status
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Worker represents an AI agent worker in AgentTeams.
type Worker struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              WorkerSpec   `json:"spec"`
	Status            WorkerStatus `json:"status,omitempty"`
}

type WorkerSpec struct {
	// ApprovalMode selects native tool approval behavior without changing sandbox access.
	// +kubebuilder:validation:Enum=ask;allow
	ApprovalMode  string `json:"approvalMode,omitempty"`
	Model         string `json:"model"`
	ModelProvider string `json:"modelProvider,omitempty"` // APIG Model API name for per-worker LLM provider
	NativeModel   string `json:"nativeModel,omitempty"`
	NativeEffort  string `json:"nativeEffort,omitempty"`
	// LlmHeartbeatEnabled stores the override for model-driven autonomous checks.
	// Nil defaults off for ordinary Workers and inherits the Team cadence for Leaders.
	// Health reporting and independent scheduled jobs are unaffected.
	LlmHeartbeatEnabled *bool `json:"llmHeartbeatEnabled,omitempty"`
	// SubagentModel optionally names a (cheaper/faster) model used by
	// spawned subagents instead of the worker's primary model. It must be
	// a model id served by the team's AI gateway (free string; the
	// controller does not validate against any catalog — an unknown model
	// surfaces as a visible upstream error at spawn time). Consumed by
	// QwenPaw >= 2.1.1 via the native AgentProfileConfig.subagent_model
	// field; on older runtimes the field is silently ignored.
	SubagentModel string `json:"subagentModel,omitempty"`
	// LlmStreamFirstContentTimeout and LlmStreamIdleTimeout bound a stalled
	// worker LLM stream, in seconds (e.g. "300", "0.5"). The controller
	// hot-applies them to the QwenPaw runtime envs
	// (QWENPAW_LLM_STREAM_FIRST_CONTENT_TIMEOUT /
	// QWENPAW_LLM_STREAM_IDLE_TIMEOUT), which the runtime re-reads on every
	// stream — so a change takes effect without a restart. An explicit
	// worker value wins over the team default (TeamSpec.LlmStream*).
	// Consumed by QwenPaw >= 2.2.1 (envs hot-apply API); older runtimes
	// ignore them.
	LlmStreamFirstContentTimeout string `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         string `json:"llmStreamIdleTimeout,omitempty"`
	// Llm* tuning knobs are the QwenPaw startup-only LLM settings
	// (QWENPAW_LLM_MAX_RETRIES and friends). The controller projects the
	// effective value (worker over team default) into the worker container
	// environment at (re)creation, so a change takes effect when the
	// container is recreated (spec-hash driven) — not hot, matching the
	// QwenPaw registry's startup_only mutability. Values must be
	// non-negative numbers matching the registry value type (integer or
	// float); invalid values are skipped with a log, never breaking the
	// container. All eight default to empty = "do not set the env" (the
	// QwenPaw registry default then applies: 3/1/10/10/600/5/1/300).
	LlmMaxRetries      string                     `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase     string                     `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap      string                     `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent   string                     `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm          string                     `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause  string                     `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter string                     `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout  string                     `json:"llmAcquireTimeout,omitempty"`
	Runtime            string                     `json:"runtime,omitempty"`      // Harness identity
	Subscription       string                     `json:"subscription,omitempty"` // Account service, empty for gateway connections
	Image              string                     `json:"image,omitempty"`        // custom Docker image
	WorkerName         string                     `json:"workerName,omitempty"`   // business/runtime identity (Matrix localpart, OSS path key)
	Identity           string                     `json:"identity,omitempty"`
	Soul               string                     `json:"soul,omitempty"`
	Agents             string                     `json:"agents,omitempty"`
	Skills             []string                   `json:"skills,omitempty"`       // built-in skills only
	RemoteSkills       []RemoteSkillSource        `json:"remoteSkills,omitempty"` // remote skills from source registries
	McpServers         []MCPServer                `json:"mcpServers,omitempty"`
	Package            string                     `json:"package,omitempty"` // file://, http(s)://, or nacos://[user:pass@]host:port/...; optional ?authType=nacos|sts-agentteams|none
	Expose             []ExposePort               `json:"expose,omitempty"`  // ports to expose via Higress gateway
	ChannelPolicy      *ChannelPolicySpec         `json:"channelPolicy,omitempty"`
	Channels           *ChannelsSpec              `json:"channels,omitempty"`
	Resources          *AgentResourceRequirements `json:"resources,omitempty"`
	IdleTimeout        string                     `json:"idleTimeout,omitempty"`

	// ContainerManaged indicates whether the controller should manage
	// container lifecycle for this worker. When false, container
	// reconciliation is skipped entirely (for remote/pip workers).
	// Default is true (controller manages container).
	ContainerManaged *bool `json:"containerManaged,omitempty"`

	// State is the desired lifecycle state of the worker.
	// Valid values: "Running" (default), "Sleeping", "Stopped".
	// The controller reconciles actual backend state toward this desired state.
	State *string `json:"state,omitempty"`

	// AccessEntries declares the cloud permissions this worker should be
	// granted via agentteams-credential-provider. See AccessEntry for semantics.
	// When empty the controller applies a sensible default (object-storage
	// scoped to agents/<name>/* and shared/*).
	AccessEntries []AccessEntry `json:"accessEntries,omitempty"`

	// AgentIdentity carries non-secret workload identity metadata used by
	// managed runtimes when resolving runtime credential bindings.
	AgentIdentity *AgentIdentitySpec `json:"agentIdentity,omitempty"`

	// CredentialBindings declares credential references available to the
	// worker runtime. Bindings never contain real credential values and are
	// intentionally separate from Env, which is container-global.
	CredentialBindings []CredentialBinding `json:"credentialBindings,omitempty"`

	// DeployMode specifies where the worker pod runs.
	// "Local" (default): created in the controller's own cluster.
	// "Edge": externally hosted outside the controller's managed pod path.
	DeployMode *string `json:"deployMode,omitempty"`

	// ServiceEnabled controls whether a ClusterIP Service is created
	// alongside the worker pod (same cluster, namespace, name).
	ServiceEnabled *bool `json:"serviceEnabled,omitempty"`

	// Env holds user-defined environment variables injected into the worker
	// container. Keys that collide with variables already set by the
	// controller or backend (AGENTTEAMS_*, OPENCLAW_*, HOME, and similar
	// internal keys) are silently ignored with a warning log — the system
	// value always wins.
	Env map[string]string `json:"env,omitempty"`

	// SecureEnvRevision references a Worker-owned Secret, never the values.
	SecureEnvRevision string `json:"secureEnvRevision,omitempty"`

	// BackendRuntime specifies the container runtime backend for this worker.
	// "pod" (default): creates a standard Kubernetes Pod.
	// Only effective in incluster mode; ignored in embedded (Docker) mode.
	BackendRuntime *string `json:"backendRuntime,omitempty"`

	// Labels are user-defined Pod labels stamped onto the worker Pod.
	// Merged under the four-layer priority order (see controller docs):
	// pod-template < CR metadata.labels < CR spec.labels < controller
	// system labels. Entries whose keys collide with controller-forced
	// system labels (agentteams.io/controller, agentteams.io/worker, etc.) are
	// silently overridden. Must carry the omitempty tag so Teams that
	// embed WorkerSpec-shaped hashes keep a stable spec hash when the
	// field is absent.
	Labels map[string]string `json:"labels,omitempty"`

	// Volumes is reserved for runtimes that provide custom external storage
	// mounts. It is not supported by the open-source pod backend.
	Volumes []WorkerVolumeSpec `json:"volumes,omitempty"`

	// Mounts is reserved for runtimes that provide custom dynamic mounts. It is
	// not supported by the open-source pod backend.
	Mounts []WorkerMountSpec `json:"mounts,omitempty"`
}

type WorkerVolumeSpec struct {
	Name string               `json:"name"`
	Type string               `json:"type"` // OSS
	OSS  *WorkerOSSVolumeSpec `json:"oss,omitempty"`
}

type WorkerMountSpec struct {
	Name      string `json:"name"`
	VolumeRef string `json:"volumeRef"`
	SubPath   string `json:"subPath"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly"`
}

type WorkerOSSVolumeSpec struct {
	Bucket   string            `json:"bucket,omitempty"`
	Endpoint string            `json:"endpoint,omitempty"`
	Auth     WorkerOSSAuthSpec `json:"auth,omitempty"`
}

type WorkerOSSAuthSpec struct {
	Type      string                   `json:"type,omitempty"`
	RRSA      *WorkerOSSRRSASpec       `json:"rrsa,omitempty"`
	AccessKey *WorkerAccessKeyAuthSpec `json:"accessKey,omitempty"`
}

type WorkerOSSRRSASpec struct {
	RoleName string `json:"roleName,omitempty"`
	RoleARN  string `json:"roleArn,omitempty"`
}

type WorkerAccessKeyAuthSpec struct {
	// SecretRef names the target-cluster Secret used by the CSI driver for
	// mounting this OSS volume. The controller does not read this Secret when
	// writing worker-deps objects; those are written through the main AgentTeams
	// workspace OSS client.
	SecretRef NamespacedSecretRef `json:"secretRef,omitempty"`
}

type NamespacedSecretRef struct {
	Name string `json:"name,omitempty"`
	// Namespace must be omitted for worker OSS AccessKey auth. The mount
	// Secret is resolved in the worker targetNamespace.
	Namespace string `json:"namespace,omitempty"`
}

// GetBackendRuntime returns the explicitly set backendRuntime from spec, or empty string
// if not set. Empty means "use cluster-level default from AGENTTEAMS_WORKER_BACKEND_RUNTIME".
func (s WorkerSpec) GetBackendRuntime() string {
	if s.BackendRuntime != nil && *s.BackendRuntime != "" {
		return *s.BackendRuntime
	}
	return ""
}

// DesiredContainerMan returns the effective desired containerManaged, defaulting to true.
func (s WorkerSpec) DesiredContainerMan() bool {
	if s.ContainerManaged != nil {
		return *s.ContainerManaged
	}
	return true
}

// DesiredState returns the effective desired state, defaulting to "Running".
func (s WorkerSpec) DesiredState() string {
	if s.State != nil && *s.State != "" {
		return *s.State
	}
	return "Running"
}

// EffectiveWorkerName returns the runtime identity key for a Worker.
// Empty WorkerName falls back to metadata.name supplied by caller.
func (s WorkerSpec) EffectiveWorkerName(metadataName string) string {
	if s.WorkerName != "" {
		return s.WorkerName
	}
	return metadataName
}

// ExposePort defines a container port to expose via the Higress gateway.
type ExposePort struct {
	Port     int    `json:"port"`
	Protocol string `json:"protocol,omitempty"` // http (default) | grpc
}

// ChannelPolicySpec defines additive/subtractive overrides on top of default
// communication policies. Values are Matrix user IDs (@user:domain) or
// short usernames (auto-resolved to full IDs by config generation scripts).
type ChannelPolicySpec struct {
	GroupAllowExtra []string `json:"groupAllowExtra,omitempty"`
	GroupDenyExtra  []string `json:"groupDenyExtra,omitempty"`
	DmAllowExtra    []string `json:"dmAllowExtra,omitempty"`
	DmDenyExtra     []string `json:"dmDenyExtra,omitempty"`
}

type ChannelsSpec struct {
	DingTalk *DingTalkChannelSpec `json:"dingtalk,omitempty"`
	Matrix   *MatrixChannelSpec   `json:"matrix,omitempty"`
}

// MatrixChannelSpec holds display flags for the worker's Matrix channel.
// Declarative source of truth for Matrix display flags; runtime channel-API
// writes are not persisted to the CRD and survive only until this section
// is set. When the section is present, unset flags default to false
// (hidden), mirroring DingTalk semantics.
type MatrixChannelSpec struct {
	ShowThinking  bool `json:"showThinking,omitempty"`
	ShowToolCalls bool `json:"showToolCalls,omitempty"`
}

type DingTalkChannelSpec struct {
	Enabled          *bool  `json:"enabled"`
	ClientID         string `json:"clientId,omitempty"`
	ClientSecret     string `json:"clientSecret,omitempty"`
	RobotCode        string `json:"robotCode,omitempty"`
	ShowThinking     bool   `json:"showThinking,omitempty"`
	ShowToolCalls    bool   `json:"showToolCalls,omitempty"`
	StreamingEnabled bool   `json:"streamingEnabled,omitempty"`
	MessageType      string `json:"messageType,omitempty"`
	CardTemplateID   string `json:"cardTemplateId,omitempty"`
}

type WorkerStatus struct {
	// RetryingGeneration identifies the last failed reconcile that will be retried.
	RetryingGeneration         int64  `json:"retryingGeneration,omitempty"`
	ObservedGeneration         int64  `json:"observedGeneration,omitempty"`
	SpecHash                   string `json:"specHash,omitempty"`
	Phase                      string `json:"phase,omitempty"` // Pending/Running/Sleeping/Failed
	MatrixUserID               string `json:"matrixUserID,omitempty"`
	RoomID                     string `json:"roomID,omitempty"`
	ContainerState             string `json:"containerState,omitempty"`
	LastHeartbeat              string `json:"lastHeartbeat,omitempty"`
	LastActiveAt               string `json:"lastActiveAt,omitempty"`
	LastWakeAt                 string `json:"lastWakeAt,omitempty"` // Manual wake grace period, separate from session activity.
	AutonomousChecksReportedAt string `json:"autonomousChecksReportedAt,omitempty"`
	// AgentStatus is the worker runtime's task-level state self-reported by
	// the worker heartbeat. Values: "idle" (no active tasks), "running"
	// (one or more active tasks), "disabled". Empty when the runtime does
	// not report it (legacy or non-QwenPaw runtimes).
	AgentStatus string `json:"agentStatus,omitempty"`
	// RunningTaskCount is the number of active runtime tasks reported by the
	// worker heartbeat. Nil when unknown or not reported.
	RunningTaskCount *int `json:"runningTaskCount,omitempty"`
	// LastRunAt is the runtime-reported timestamp of the last task start
	// (RFC3339 UTC, from the QwenPaw agent-status endpoint).
	LastRunAt string `json:"lastRunAt,omitempty"`
	// LastFinishAt is the runtime-reported timestamp of the last task finish
	// (RFC3339 UTC, from the QwenPaw agent-status endpoint).
	LastFinishAt string `json:"lastFinishAt,omitempty"`
	// SkillHotReloadSpecHash identifies the deployed Worker spec that reported Skill hot reload.
	SkillHotReloadSpecHash string `json:"skillHotReloadSpecHash,omitempty"`
	// SkillHotReloadBaseHash records the last applied legacy Worker spec without its Skills.
	SkillHotReloadBaseHash string `json:"skillHotReloadBaseHash,omitempty"`

	// MatrixSyncReady is set by a Harness ready report that carries
	// matrixSyncReady=true: that start's Matrix sync consumer is live. Legacy
	// runtimes never report it. The dispatcher only trusts it while
	// MatrixSyncReadyProcessID matches the registered runtime start.
	MatrixSyncReady bool `json:"matrixSyncReady,omitempty"`
	// MatrixSyncReadyAt is the RFC3339 UTC time of the last accepted
	// matrixSyncReady report.
	MatrixSyncReadyAt string `json:"matrixSyncReadyAt,omitempty"`
	// MatrixSyncReadyProcessID is the Harness process that reported readiness;
	// it fences a late report from a previous start.
	MatrixSyncReadyProcessID string `json:"matrixSyncReadyProcessID,omitempty"`

	// SkillWarnings are non-blocking skill load/enable failures reported by the runtime.
	SkillWarnings []string            `json:"skillWarnings,omitempty"`
	Message       string              `json:"message,omitempty"`
	ExposedPorts  []ExposedPortStatus `json:"exposedPorts,omitempty"`

	// BackendRuntime records the backend type currently used for this worker's container.
	// Set after successful creation or backend switch.
	// Values: "pod" (default), or "" before the first successful deployment.
	// Only meaningful in incluster mode; Docker mode leaves this empty.
	BackendRuntime string `json:"backendRuntime,omitempty"`

	// DeployMode records where the current backend resource was actually
	// provisioned.
	DeployMode string `json:"deployMode,omitempty"`
}

// ExposedPortStatus records a port that has been exposed via Higress.
type ExposedPortStatus struct {
	Port   int    `json:"port"`
	Domain string `json:"domain"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

type WorkerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Worker `json:"items"`
}

// +genclient
// +kubebuilder:subresource:status
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Team represents a group of workers led by a Team Leader.
type Team struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              TeamSpec   `json:"spec"`
	Status            TeamStatus `json:"status,omitempty"`
}

type TeamSpec struct {
	Description  string           `json:"description,omitempty"`
	TeamName     string           `json:"teamName,omitempty"`
	Admin        *TeamAdminSpec   `json:"admin,omitempty"`
	HumanMembers []TeamMemberSpec `json:"humanMembers,omitempty"`

	// GitHubRepository is the owner/repository assigned at squad deployment.
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9_.-]+$`
	GitHubRepository string `json:"githubRepository,omitempty"`

	// LeaderResponsibilities records the team's additional priorities for scheduled Leader reminders.
	// +kubebuilder:validation:MaxLength=4000
	LeaderResponsibilities string `json:"leaderResponsibilities,omitempty"`

	// WorkerMembers references existing Worker CRs as team members.
	// The TeamReconciler validates membership, provisions rooms, injects
	// runtime context, and aggregates member status from these references.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=128
	WorkerMembers []TeamWorkerRef `json:"workerMembers,omitempty"`

	// ExternalAgentMembers is the authoritative roster for worker-role
	// ExternalAgents (worker.spec.team must point at this Team and the worker
	// must be listed here). For assistant-role external agents it is an
	// optional roster/display entry: their teams come from the owner Human's
	// current accessible teams (narrowed by delegatedTeams), and their
	// rooms/roster visibility is reconciled from that relationship even when
	// this list does not include them. Names must not collide with
	// workerMembers (assigned_to is one namespace). Explicit assistant entries
	// are valid only when the owner Human currently belongs to this Team; no
	// entry creates a platform container.
	// +kubebuilder:validation:MaxItems=128
	ExternalAgentMembers []TeamExternalAgentRef `json:"externalAgentMembers,omitempty"`

	// AllowLeaderPromptEdit permits authorized human requests to the current
	// Team Leader to edit its own prompt or a Worker prompt in this Team.
	// Default false.
	AllowLeaderPromptEdit bool `json:"allowLeaderPromptEdit,omitempty"`

	PeerMentions  *bool              `json:"peerMentions,omitempty"`  // default true
	ChannelPolicy *ChannelPolicySpec `json:"channelPolicy,omitempty"` // team-wide overrides

	// HeartbeatEvery configures the Team Leader agent's periodic heartbeat
	// check interval. The TeamReconciler writes this value into the leader
	// Worker's openclaw.json and coordination context AGENTS.md.
	// Example: "30m". Empty means leader heartbeat is disabled.
	HeartbeatEvery string `json:"heartbeatEvery,omitempty"`

	// SubagentModel is the team-wide default for the model used by spawned
	// subagents (see WorkerSpec.SubagentModel). A worker's own
	// subagentModel always takes precedence; members without an explicit
	// value inherit this default via read-time merge during their config
	// reconcile. Changing it re-triggers member config reconciles.
	SubagentModel string `json:"subagentModel,omitempty"`

	// LlmStreamFirstContentTimeout and LlmStreamIdleTimeout are the
	// team-wide defaults for the worker LLM stream timeouts (see
	// WorkerSpec.LlmStreamFirstContentTimeout). A worker's own value always
	// takes precedence; members without an explicit value inherit these via
	// read-time merge during their config reconcile.
	LlmStreamFirstContentTimeout string `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         string `json:"llmStreamIdleTimeout,omitempty"`

	// Llm* tuning knobs are the team-wide defaults for the QwenPaw
	// startup-only LLM settings (see WorkerSpec.LlmMaxRetries and friends).
	// A worker's own value always takes precedence; members without an
	// explicit value inherit these defaults into their container environment
	// at (re)creation.
	LlmMaxRetries      string `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase     string `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap      string `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent   string `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm          string `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause  string `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter string `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout  string `json:"llmAcquireTimeout,omitempty"`
}

// TeamWorkerRef references an existing Worker CR as a team member.
type TeamWorkerRef struct {
	// Name is the metadata.name of the referenced Worker CR.
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Role is this member's role within the team: "team_leader" or "worker".
	// +kubebuilder:validation:Enum=team_leader;worker
	Role string `json:"role"`
}

// TeamExternalAgentRef references an existing ExternalAgent CR as a
// container-less Team member. Role mirrors the agent's role: for "worker" the
// list is the authoritative membership roster; for "assistant" it is optional
// display metadata (the owner relationship is authoritative). Both are
// worker-capable execution identities and never grant platform-admin or
// approval rights.
type TeamExternalAgentRef struct {
	// Name is the metadata.name of the referenced ExternalAgent CR.
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Role mirrors the ExternalAgent role: "worker" or "assistant".
	// +kubebuilder:validation:Enum=worker;assistant
	Role string `json:"role,omitempty"`
}

// AllowsLeaderPromptEdit checks current declarative membership for a request
// to edit the active Leader's prompt or a Worker prompt in its Team.
func (s TeamSpec) AllowsLeaderPromptEdit(leaderName, workerName string) bool {
	if !s.AllowLeaderPromptEdit || leaderName == "" || workerName == "" {
		return false
	}
	var leaders, leaderMatches, workerMatches int
	for _, ref := range s.WorkerMembers {
		if ref.Role == "team_leader" {
			leaders++
			if ref.Name == leaderName {
				leaderMatches++
			}
		}
		if ref.Name == workerName && ref.Role == "worker" {
			workerMatches++
		}
	}
	return leaders == 1 && leaderMatches == 1 && (leaderName == workerName || workerMatches == 1)
}

func (s TeamSpec) EffectiveTeamName(metadataName string) string {
	if s.TeamName != "" {
		return s.TeamName
	}
	return metadataName
}

type TeamAdminSpec struct {
	Name         string `json:"name"`
	MatrixUserID string `json:"matrixUserId,omitempty"`
}

type TeamMemberSpec struct {
	Name         string `json:"name"`
	MatrixUserID string `json:"matrixUserId,omitempty"`
	Role         string `json:"role,omitempty"` // coordinator (default) or member
}

type TeamStatus struct {
	Phase          string `json:"phase,omitempty"` // Pending/Active/Degraded/Failed
	TeamRoomID     string `json:"teamRoomID,omitempty"`
	LeaderDMRoomID string `json:"leaderDMRoomID,omitempty"`
	// AssistantRecipient binds the private room to its Human identity.
	// Leader replacement preserves it; Admin replacement creates a separate DM.
	AssistantRecipient string `json:"assistantRecipient,omitempty"`
	LeaderReady        bool   `json:"leaderReady,omitempty"`
	ReadyWorkers       int    `json:"readyWorkers,omitempty"`
	TotalWorkers       int    `json:"totalWorkers,omitempty"`
	Message            string `json:"message,omitempty"`
	// Members carries per-member state (one entry per leader + worker).
	// TeamReconciler sorts the slice by Name for stable status patches and
	// deterministic test assertions.
	//
	// This slice replaces the previous ObservedMembers / MemberSpecHashes /
	// WorkerExposedPorts trio — each of which maintained its own stale-
	// cleanup loop and contributed independent patch churn. Consolidating
	// them here means adding a new per-member field costs one struct field
	// (vs one status field + one map + one cleanup loop + one consumer).
	Members []TeamMemberStatus `json:"members,omitempty"`
}

// MemberByName returns a pointer to the TeamMemberStatus entry for name,
// or nil when no such member has been recorded. Callers that need to
// create-on-absent must use the controller-package memberStatus helper
// instead — we keep creation out of the API types to avoid accidental
// mutation from API response codepaths.
func (s *TeamStatus) MemberByName(name string) *TeamMemberStatus {
	for i := range s.Members {
		if s.Members[i].Name == name {
			return &s.Members[i]
		}
	}
	return nil
}

// TeamMemberStatus captures all per-member state for one team member
// (leader or worker). Collects the fields that previously lived in the
// scattered ObservedMembers / MemberSpecHashes / WorkerExposedPorts maps.
type TeamMemberStatus struct {
	// Name is the member's canonical Worker CR name from
	// Team.Spec.WorkerMembers. Uniquely identifies the entry within
	// Team.Status.Members.
	Name string `json:"name"`
	// Kind distinguishes platform workers from externally managed agents.
	// Empty is treated as "worker" for backwards compatibility.
	Kind string `json:"kind,omitempty"`
	// RuntimeName is the member's runtime identity key (Matrix localpart,
	// OSS path key, room alias key). Empty falls back to Name.
	RuntimeName string `json:"runtimeName,omitempty"`
	// Role is "team_leader" or "worker". Mirrors MemberContext.Role and the
	// synthesized WorkerResponse.Role exposed via /api/v1/workers/<name>.
	Role string `json:"role,omitempty"`
	// OwnerHuman is the Human CR that owns an external agent member. Empty
	// for platform workers.
	OwnerHuman string `json:"ownerHuman,omitempty"`
	// BindingStatus mirrors an external agent's binding lifecycle
	// (unbound/bound/revoked). Empty for platform workers.
	BindingStatus string `json:"bindingStatus,omitempty"`
	// RoomID is the member's personal communication room with the Manager —
	// same semantic as Worker.Status.RoomID for standalone workers. Distinct
	// from Team.Status.TeamRoomID (shared team room) and
	// Team.Status.LeaderDMRoomID (Leader↔Admin DM). Consumers reading this
	// include the AgentTeams CLI (`agt get workers <name> -o json | jq .roomID`)
	// and the Manager Agent when it needs to target a specific member.
	RoomID string `json:"roomID,omitempty"`
	// MatrixUserID is the member's Matrix MXID. Populated by
	// ReconcileMemberInfra alongside RoomID.
	MatrixUserID string `json:"matrixUserID,omitempty"`
	// SpecHash mirrors the referenced Worker.Status.SpecHash after status
	// aggregation so Team consumers can inspect the member runtime revision.
	SpecHash string `json:"specHash,omitempty"`
	// Observed flips to true the instant ReconcileMemberInfra succeeds and
	// stays true even if later phases fail.
	Observed bool `json:"observed,omitempty"`
	// Ready mirrors backend.Status ∈ {Running, Ready}, re-evaluated by
	// summarizeBackendReadiness on each reconcile pass. Aggregates into
	// Team.Status.LeaderReady and Team.Status.ReadyWorkers.
	Ready bool `json:"ready,omitempty"`
	// Phase is the member lifecycle phase: Pending, Starting, Running,
	// Updating, Stopping, Sleeping, Stopped, Failed.
	Phase string `json:"phase,omitempty"`
	// ContainerState is the raw backend container status.
	ContainerState string `json:"containerState,omitempty"`
	// Message holds per-member error detail from reconcile. Cleared on success.
	Message string `json:"message,omitempty"`
	// LastActiveAt is the latest runtime-reported business activity time.
	LastActiveAt string `json:"lastActiveAt,omitempty"`
	// AgentStatus mirrors the member's Worker.Status.AgentStatus (runtime
	// task state: "idle" / "running" / "disabled"; empty = not reported).
	AgentStatus string `json:"agentStatus,omitempty"`
	// LastFinishAt mirrors the member's Worker.Status.LastFinishAt.
	LastFinishAt string `json:"lastFinishAt,omitempty"`
	// LastHeartbeat is the latest heartbeat timestamp for this member.
	LastHeartbeat string `json:"lastHeartbeat,omitempty"`
	// ExposedPorts records the ports currently exposed via Higress for this
	// member. Leader members never expose ports (this field stays nil).
	ExposedPorts []ExposedPortStatus `json:"exposedPorts,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

type TeamList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Team `json:"items"`
}

// +genclient
// +kubebuilder:subresource:status
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Human represents a real human user with configurable access permissions.
type Human struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              HumanSpec   `json:"spec"`
	Status            HumanStatus `json:"status,omitempty"`
}

type HumanSpec struct {
	DisplayName       string              `json:"displayName"`
	Username          string              `json:"username,omitempty"`
	Email             string              `json:"email,omitempty"`
	PermissionLevel   int                 `json:"permissionLevel"` // 1=Admin, 2=Team, 3=Worker
	AccessibleTeams   []string            `json:"accessibleTeams,omitempty"`
	AccessibleWorkers []string            `json:"accessibleWorkers,omitempty"`
	IdentitySource    *IdentitySourceSpec `json:"identitySource,omitempty"`
	Note              string              `json:"note,omitempty"`
	// WorkspaceFileAccess controls what this human may do to the knowledge
	// base files (workspace-files endpoints) of workers in their own teams:
	// "read" (the default, including when empty) allows the read endpoints
	// (tree / file-metadata / file-content / file-download); "readwrite"
	// additionally allows PUT file-content. Write is an explicit opt-in so
	// that a controller upgrade cannot silently grant pre-existing humans
	// the new ability to modify worker knowledge files. Admin (L1) callers
	// are never restricted, and team leaders always stay read-only on this
	// API.
	WorkspaceFileAccess string `json:"workspaceFileAccess,omitempty"`
	// Capabilities grants named sensitive-surface privileges beyond the L2
	// baseline (five-value set per docs/design/capability-foundation.md,
	// #1220 §3). List-shaped so future values are additive; unknown values
	// are rejected at admission by the human-update API. Team leaders and
	// other SA-based identities never hold capabilities (#1220 §5).
	Capabilities []string `json:"capabilities,omitempty"`
	// WorkspaceQuotaBytes is the total byte budget for this human's file
	// area (#1414 P1): files/** plus .trash/**. nil = unlimited. Enforced
	// before writes and trash restores (413 quota_exceeded); usage is
	// computed live, never persisted.
	WorkspaceQuotaBytes *int64 `json:"workspaceQuotaBytes,omitempty"`
	// ModelAccess is the per-human model-grant table. Absent means every
	// model surface is locked (fail-closed).
	ModelAccess *ModelAccessSpec `json:"modelAccess,omitempty"`

	// WorkspaceAccess holds per-team access rules for this human's file
	// area (#1414 P2). The default set — accessibleTeams plus every team
	// that lists the human in spec.humanMembers (its Leader and Worker
	// SAs) — has readwrite on files/**; Team.spec.admin grants nothing.
	// Grants extend non-member teams, restrictions narrow default teams,
	// and a restriction always wins over a grant (fail closed).
	// memory/** and digest/** are never addressable through the files API
	// and cannot be granted.
	WorkspaceAccess *HumanWorkspaceAccess `json:"workspaceAccess,omitempty"`
	// Creation grants are L1-controlled, L2-only creation permissions.
	// max* is the maximum number of active objects labelled as created by
	// this human; 0 means no limit once the corresponding permission is on.
	CanCreateTeams   bool `json:"canCreateTeams,omitempty"`
	MaxTeams         int  `json:"maxTeams,omitempty"`
	CanCreateWorkers bool `json:"canCreateWorkers,omitempty"`
	MaxWorkers       int  `json:"maxWorkers,omitempty"`
}

// HumanWorkspaceAccessRule is one per-team rule of HumanWorkspaceAccess
// (#1414 P2). Grant rules use mode read|readwrite; restriction rules use
// none|read (the per-list mode set is enforced by the human-update API,
// which rejects mismatches with 400). Paths are glob patterns under
// files/ where "*" matches exactly one segment and "**" matches zero or
// more whole segments.
type HumanWorkspaceAccessRule struct {
	// Team is the metadata.name of the Team CR this rule applies to.
	// +kubebuilder:validation:MinLength=1
	Team string `json:"team"`
	// Paths are the files/ glob patterns this rule covers.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Paths []string `json:"paths"`
	// Mode is the access level the rule sets: read|readwrite in grants,
	// none|read in restrictions. The CRD-level enum is the union of both
	// sets because one struct serves both lists.
	// +kubebuilder:validation:Enum=none;read;readwrite
	Mode string `json:"mode"`
}

// HumanWorkspaceAccess is the per-team workspace access configuration of a
// human's file area (#1414 P2). At most one rule per team within a list;
// the same team may appear in both lists, in which case the restriction
// wins (fail closed).
type HumanWorkspaceAccess struct {
	// Grants add access for teams outside the default set.
	// +kubebuilder:validation:MaxItems=32
	Grants []HumanWorkspaceAccessRule `json:"grants,omitempty"`
	// Restrictions narrow the default readwrite of a default team to read
	// or none.
	// +kubebuilder:validation:MaxItems=32
	Restrictions []HumanWorkspaceAccessRule `json:"restrictions,omitempty"`
}

type IdentitySourceSpec struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

type HumanStatus struct {
	Phase                       string   `json:"phase,omitempty"` // Pending/Active/Failed/Degraded
	MatrixUserID                string   `json:"matrixUserID,omitempty"`
	InitialPassword             string   `json:"initialPassword,omitempty"` // Set on creation, shown once
	DisplayNameSyncedGeneration int64    `json:"displayNameSyncedGeneration,omitempty"`
	Rooms                       []string `json:"rooms,omitempty"`
	// ManagerRooms retains personal DM mappings across demotion/re-promotion.
	ManagerRooms map[string]string `json:"managerRooms,omitempty"`
	EmailSent    bool              `json:"emailSent,omitempty"`
	Message      string            `json:"message,omitempty"`
}

// EffectiveUsername returns the Matrix localpart for a Human.
// Empty username falls back to metadata.name supplied by caller.
func (s HumanSpec) EffectiveUsername(metadataName string) string {
	if s.Username != "" {
		return s.Username
	}
	return metadataName
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

type HumanList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Human `json:"items"`
}

// ModelAccessSpec is a list of role-scoped model grants. There is no team
// dimension: a grant follows the human across every accessible team, and the
// role is resolved from the target worker's TeamWorkerRef.Role.
type ModelAccessSpec struct {
	Scopes []ModelAccessScope `json:"scopes,omitempty"`
}

// ModelAccessScope grants one role either a shared table (Table) or an
// inline set of surfaces — never both.
type ModelAccessScope struct {
	// Role is team_leader, worker, "*" or empty ("*" and empty both mean
	// "every role"; an explicit role block wins over the blanket).
	Role string `json:"role,omitempty"`
	// Table names a ModelAccessTable in the same namespace.
	Table string `json:"table,omitempty"`

	Main      *ModelAccessSurface `json:"main,omitempty"`
	Spawn     *ModelAccessSurface `json:"spawn,omitempty"`
	CodingCli []ModelAccessCli    `json:"codingCli,omitempty"`
}

// ModelAccessSurface is the allowed (provider, model) table of one surface.
type ModelAccessSurface struct {
	Entries []ModelAccessEntry `json:"entries,omitempty"`
	// Inherit allows the value to stay empty: spawn inherits the primary
	// model, a coding CLI follows the worker's spawn model.
	Inherit *bool `json:"inherit,omitempty"`
}

// ModelAccessCli is one coding CLI's table.
type ModelAccessCli struct {
	CLI     string             `json:"cli"`
	Entries []ModelAccessEntry `json:"entries,omitempty"`
	Inherit *bool              `json:"inherit,omitempty"`
}

// ModelAccessEntry is one row: the provider that serves the model, plus the
// model name (a Higress route alias).
type ModelAccessEntry struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ModelAccessTable is a reusable grant set shared by many humans.
type ModelAccessTable struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec ModelAccessTableSpec `json:"spec,omitempty"`
}

// ModelAccessTableSpec mirrors the inline surfaces of a scope.
type ModelAccessTableSpec struct {
	Main      *ModelAccessSurface `json:"main,omitempty"`
	Spawn     *ModelAccessSurface `json:"spawn,omitempty"`
	CodingCli []ModelAccessCli    `json:"codingCli,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ModelAccessTableList is the list type for the table CRD.
type ModelAccessTableList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []ModelAccessTable `json:"items"`
}

// +genclient
// +kubebuilder:subresource:status
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Manager represents the AgentTeams Manager Agent — the coordinator that receives
// natural-language instructions from Admin and orchestrates Workers/Teams via
// the agt CLI / Controller REST API.
type Manager struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ManagerSpec   `json:"spec"`
	Status            ManagerStatus `json:"status,omitempty"`
}

type ManagerSpec struct {
	// +kubebuilder:validation:Enum=ask;allow
	ApprovalMode  string                     `json:"approvalMode,omitempty"`
	Model         string                     `json:"model"`
	ModelProvider string                     `json:"modelProvider,omitempty"` // APIG Model API name for per-manager LLM provider
	NativeModel   string                     `json:"nativeModel,omitempty"`
	NativeEffort  string                     `json:"nativeEffort,omitempty"`
	Runtime       string                     `json:"runtime,omitempty"`      // Harness identity
	Subscription  string                     `json:"subscription,omitempty"` // Account service, empty for gateway connections
	Image         string                     `json:"image,omitempty"`        // custom Docker image
	Soul          string                     `json:"soul,omitempty"`         // custom SOUL.md content
	Agents        string                     `json:"agents,omitempty"`       // custom AGENTS.md content
	Skills        []string                   `json:"skills,omitempty"`       // on-demand skills to enable
	McpServers    []MCPServer                `json:"mcpServers,omitempty"`   // MCP servers callable by the Manager via mcporter
	Package       string                     `json:"package,omitempty"`      // file://, http(s)://, or nacos://; optional ?authType= for Nacos
	Config        ManagerConfig              `json:"config,omitempty"`
	Resources     *AgentResourceRequirements `json:"resources,omitempty"`

	// State is the desired lifecycle state of the manager.
	// Valid values: "Running" (default), "Sleeping", "Stopped".
	// The controller reconciles actual backend state toward this desired state.
	State *string `json:"state,omitempty"`

	// AccessEntries declares the cloud permissions this manager should be
	// granted via agentteams-credential-provider. See AccessEntry for semantics.
	// When empty the controller applies a sensible default (object-storage
	// scoped to agents/<name>/*, shared/*, and manager/*).
	AccessEntries []AccessEntry `json:"accessEntries,omitempty"`

	// Env holds user-defined environment variables injected into the
	// manager container. See WorkerSpec.Env for the collision policy.
	Env map[string]string `json:"env,omitempty"`

	// Labels are user-defined Pod labels stamped onto the manager Pod.
	// Merged under the four-layer priority order (see WorkerSpec.Labels
	// godoc): pod-template < CR metadata.labels < CR spec.labels <
	// controller system labels.
	Labels map[string]string `json:"labels,omitempty"`
}

// DesiredState returns the effective desired state, defaulting to "Running".
func (s ManagerSpec) DesiredState() string {
	if s.State != nil && *s.State != "" {
		return *s.State
	}
	return "Running"

}

type ManagerConfig struct {
	HeartbeatInterval string `json:"heartbeatInterval,omitempty"` // default: 15m
	WorkerIdleTimeout string `json:"workerIdleTimeout,omitempty"` // default: 30m, 0 disables inherited sleep
	NotifyChannel     string `json:"notifyChannel,omitempty"`     // default: admin-dm
}

type ManagerStatus struct {
	Ready              bool   `json:"ready,omitempty"`
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`
	SpecHash           string `json:"specHash,omitempty"`
	Phase              string `json:"phase,omitempty"` // Pending/Running/Updating/Failed
	MatrixUserID       string `json:"matrixUserID,omitempty"`
	RoomID             string `json:"roomID,omitempty"` // Admin DM room
	ContainerState     string `json:"containerState,omitempty"`
	Version            string `json:"version,omitempty"`
	Message            string `json:"message,omitempty"`

	// WelcomeSent records whether the controller has already delivered the
	// first-boot onboarding prompt to the Admin DM room. Used as the
	// idempotency guard for reconcileManagerWelcome — once true the
	// controller will not re-send even if the manager container is later
	// recreated. The Manager Agent's own `~/soul-configured` file remains
	// the orthogonal marker that the agent has finished the resulting
	// onboarding Q&A.
	WelcomeSent bool `json:"welcomeSent,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

type ManagerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Manager `json:"items"`
}

// LoopType constants define how a Loop is triggered.
const (
	LoopTypeCron     = "cron"     // schedule is a cron expression
	LoopTypeInterval = "interval" // schedule is a seconds count
	LoopTypeEvent    = "event"    // triggered by external events; schedule ignored
)

// LoopState constants define the observed lifecycle state of a Loop.
const (
	LoopStatePending   = "pending"   // accepted, not yet observed by the reconciler
	LoopStateActive    = "active"    // iterations are being scheduled/executed
	LoopStatePaused    = "paused"    // mirrors spec.paused while true
	LoopStateCompleted = "completed" // all iterations finished within maxIterations
	LoopStateFailed    = "failed"    // a fatal error stopped the loop
)

// +genclient
// +kubebuilder:subresource:status
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Loop represents a scheduled or event-driven iteration over a task. It is
// the first-class K8s resource that mirrors the runtime's self-managed loop
// (plan_loop / record_loop_iteration) so the control plane can observe loop
// progress via `kubectl get loops`.
//
// Writers: Spec is written by users or the controller (desired state);
// Status is written only by the loop reconciler (an independent goroutine,
// not a separate controller instance). This type is the resource definition
// only — the reconciler that fills Status is implemented separately.
type Loop struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              LoopSpec   `json:"spec"`
	Status            LoopStatus `json:"status,omitempty"`
}

type LoopSpec struct {
	// TaskID is the id of the task this loop iterates over.
	TaskID string `json:"taskID"`
	// TeamName is the owning Team. Empty for standalone loops not tied
	// to a Team.
	TeamName string `json:"teamName,omitempty"`
	// LoopType selects the trigger: "cron" (schedule is a cron expression),
	// "interval" (schedule is a seconds count, e.g. "300"), or "event"
	// (external wakeups; schedule is ignored).
	// +kubebuilder:validation:Enum=cron;interval;event
	LoopType string `json:"loopType"`
	// Schedule is the trigger expression, interpreted by LoopType: a cron
	// expression for "cron", a seconds count for "interval", ignored for
	// "event". Written by the user; validated by the reconciler.
	Schedule string `json:"schedule,omitempty"`
	// TimeoutSeconds bounds one iteration. Nil = no per-iteration timeout.
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`
	// MaxIterations caps the total number of iterations. Nil or 0 =
	// unlimited.
	MaxIterations *int32 `json:"maxIterations,omitempty"`
	// Paused is the desired pause state (control-plane action, not a
	// decision request). While true the reconciler holds the loop at
	// status.state "paused" and skips scheduled iterations.
	Paused bool `json:"paused,omitempty"`
}

// LoopStatus is the observed state of a Loop. Written only by the loop
// reconciler; every field must be derivable from spec plus runtime
// observation so the reconciler can mirror it idempotently.
type LoopStatus struct {
	// State is the observed lifecycle state: pending / active / paused /
	// completed / failed.
	State string `json:"state,omitempty"`
	// CurrentIteration counts iterations started so far (0 before the
	// first).
	CurrentIteration int32 `json:"currentIteration,omitempty"`
	// NextRunAt is when the next iteration is due, if any.
	NextRunAt *metav1.Time `json:"nextRunAt,omitempty"`
	// LastRunAt is when the most recent iteration started.
	LastRunAt *metav1.Time `json:"lastRunAt,omitempty"`
	// LastResult carries the terminal result or error message of the last
	// iteration.
	LastResult string `json:"lastResult,omitempty"`
	// Conditions tracks typed loop conditions (e.g. Paused, Completed,
	// Failed) following metav1.Condition semantics.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// ObservedGeneration is the metadata.generation last reconciled.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

type LoopList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Loop `json:"items"`
}
