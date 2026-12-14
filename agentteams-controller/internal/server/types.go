package server

import (
	"encoding/json"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/modelhealth"
)

// --- Worker API types ---

type CreateWorkerRequest struct {
	ApprovalMode                 string                             `json:"approvalMode,omitempty"`
	AutonomousChecksEnabled      *bool                              `json:"autonomousChecksEnabled,omitempty"`
	LlmHeartbeatEnabled          *bool                              `json:"llmHeartbeatEnabled,omitempty"`
	Env                          map[string]string                  `json:"env,omitempty"`
	Name                         string                             `json:"name"`
	WorkerName                   string                             `json:"workerName,omitempty"`
	Model                        string                             `json:"model,omitempty"`
	SubagentModel                string                             `json:"subagentModel,omitempty"`
	LlmStreamFirstContentTimeout string                             `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         string                             `json:"llmStreamIdleTimeout,omitempty"`
	IdleTimeout                  *string                            `json:"idleTimeout,omitempty"`
	ModelProvider                string                             `json:"modelProvider,omitempty"`
	NativeModel                  string                             `json:"nativeModel,omitempty"`
	NativeEffort                 string                             `json:"nativeEffort,omitempty"`
	Runtime                      string                             `json:"runtime,omitempty"`
	Subscription                 string                             `json:"subscription,omitempty"`
	Image                        string                             `json:"image,omitempty"`
	Identity                     string                             `json:"identity,omitempty"`
	Soul                         string                             `json:"soul,omitempty"`
	Agents                       string                             `json:"agents,omitempty"`
	Skills                       []string                           `json:"skills,omitempty"`
	RemoteSkills                 []v1beta1.RemoteSkillSource        `json:"remoteSkills,omitempty"`
	McpServers                   []v1beta1.MCPServer                `json:"mcpServers,omitempty"`
	Package                      string                             `json:"package,omitempty"`
	Expose                       []v1beta1.ExposePort               `json:"expose,omitempty"`
	ChannelPolicy                *v1beta1.ChannelPolicySpec         `json:"channelPolicy,omitempty"`
	Resources                    *v1beta1.AgentResourceRequirements `json:"resources,omitempty"`
	LlmMaxRetries                string                             `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase               string                             `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap                string                             `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent             string                             `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm                    string                             `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause            string                             `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter           string                             `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout            string                             `json:"llmAcquireTimeout,omitempty"`

	// ContainerManaged indicates whether the controller should manage
	// container lifecycle for this worker. When false, container
	// reconciliation is skipped entirely (for remote/pip workers).
	// Default is true (controller manages container).
	ContainerManaged *bool   `json:"containerManaged,omitempty"`
	State            *string `json:"state,omitempty"` // desired lifecycle state: Running, Sleeping, Stopped
}

// UpdateWorkerRequest preserves modelProvider when omitted or null and clears it
// when an explicit empty string is supplied.
type UpdateWorkerRequest struct {
	ApprovalMode            *string           `json:"approvalMode,omitempty"`
	AutonomousChecksEnabled *bool             `json:"autonomousChecksEnabled,omitempty"`
	LlmHeartbeatEnabled     *bool             `json:"llmHeartbeatEnabled,omitempty"`
	Env                     map[string]string `json:"env,omitempty"`
	WorkerName              string            `json:"workerName,omitempty"`
	Model                   string            `json:"model,omitempty"`
	// SubagentModel is a pointer so callers can distinguish omission (nil:
	// keep the current value) from an explicit clear ("" — the worker
	// returns to inheriting the team default / the runtime default).
	SubagentModel *string `json:"subagentModel,omitempty"`
	// LlmStream* follow the same pointer semantics (nil = keep, "" = clear
	// back to the team default / registry default).
	LlmStreamFirstContentTimeout *string                            `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         *string                            `json:"llmStreamIdleTimeout,omitempty"`
	IdleTimeout                  *string                            `json:"idleTimeout,omitempty"`
	LlmMaxRetries                *string                            `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase               *string                            `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap                *string                            `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent             *string                            `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm                    *string                            `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause            *string                            `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter           *string                            `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout            *string                            `json:"llmAcquireTimeout,omitempty"`
	ModelProvider                *string                            `json:"modelProvider,omitempty"`
	NativeModel                  *string                            `json:"nativeModel,omitempty"`
	NativeEffort                 *string                            `json:"nativeEffort,omitempty"`
	Runtime                      string                             `json:"runtime,omitempty"`
	Subscription                 *string                            `json:"subscription,omitempty"`
	Image                        string                             `json:"image,omitempty"`
	Identity                     string                             `json:"identity,omitempty"`
	Soul                         string                             `json:"soul,omitempty"`
	Agents                       string                             `json:"agents,omitempty"`
	Skills                       []string                           `json:"skills,omitempty"`
	RemoteSkills                 []v1beta1.RemoteSkillSource        `json:"remoteSkills,omitempty"`
	McpServers                   []v1beta1.MCPServer                `json:"mcpServers,omitempty"`
	Package                      string                             `json:"package,omitempty"`
	Expose                       []v1beta1.ExposePort               `json:"expose,omitempty"`
	ChannelPolicy                *v1beta1.ChannelPolicySpec         `json:"channelPolicy,omitempty"`
	Resources                    *v1beta1.AgentResourceRequirements `json:"resources,omitempty"`

	// ContainerManaged indicates whether the controller should manage
	// container lifecycle for this worker. When false, container
	// reconciliation is skipped entirely (for remote/pip workers).
	// Default is true (controller manages container).
	ContainerManaged *bool   `json:"containerManaged,omitempty"`
	State            *string `json:"state,omitempty"` // desired lifecycle state: Running, Sleeping, Stopped
}

type WorkerResponse struct {
	SkillHotReload            bool              `json:"skillHotReload,omitempty"`
	ApprovalMode              string            `json:"approvalMode,omitempty"`
	AutonomousChecksAvailable *bool             `json:"autonomousChecksAvailable,omitempty"`
	AutonomousChecksEvery     string            `json:"autonomousChecksEvery,omitempty"`
	AutonomousChecksEnabled   *bool             `json:"autonomousChecksEnabled,omitempty"`
	LlmHeartbeatEnabled       *bool             `json:"llmHeartbeatEnabled,omitempty"`
	SecureEnvKeys             []string          `json:"secureEnvKeys,omitempty"`
	SecureEnvUnavailable      bool              `json:"secureEnvUnavailable,omitempty"`
	EnvEditable               bool              `json:"envEditable"`
	Env                       map[string]string `json:"env,omitempty"`
	Name                      string            `json:"name"`
	WorkerName                string            `json:"workerName,omitempty"`
	Phase                     string            `json:"phase"`
	ContainerManaged          bool              `json:"containerManaged"`
	State                     string            `json:"state,omitempty"` // desired lifecycle state
	Model                     string            `json:"model,omitempty"`
	// ModelProvider is the worker's LLM provider (WorkerSpec.ModelProvider,
	// an APIG Model API name). The model alias alone does not select the
	// upstream when the deployment has several Higress providers.
	ModelProvider string `json:"modelProvider,omitempty"`
	NativeModel   string `json:"nativeModel,omitempty"`
	NativeEffort  string `json:"nativeEffort,omitempty"`
	// SubagentModel is the model used by spawned subagents ("" = inherit
	// the worker's primary model). See WorkerSpec.SubagentModel.
	SubagentModel string `json:"subagentModel,omitempty"`
	// LlmStream* mirror WorkerSpec ("" = unset). See WorkerSpec.LlmStream*.
	LlmStreamFirstContentTimeout string `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         string `json:"llmStreamIdleTimeout,omitempty"`
	IdleTimeout                  string `json:"idleTimeout,omitempty"`
	LlmMaxRetries                string `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase               string `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap                string `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent             string `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm                    string `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause            string `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter           string `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout            string `json:"llmAcquireTimeout,omitempty"`
	Runtime                      string `json:"runtime,omitempty"`
	Subscription                 string `json:"subscription,omitempty"`
	PromptSource                 string `json:"promptSource,omitempty"`
	// RuntimeDeprecated marks legacy runtimes that are upgrade-compat
	// only (CoPaw): new creation is rejected; migrate to QwenPaw.
	RuntimeDeprecated bool                       `json:"runtimeDeprecated,omitempty"`
	Image             string                     `json:"image,omitempty"`
	Identity          string                     `json:"identity,omitempty"`
	Soul              string                     `json:"soul,omitempty"`
	Agents            string                     `json:"agents,omitempty"`
	Skills            []string                   `json:"skills,omitempty"`
	McpServers        []v1beta1.MCPServer        `json:"mcpServers,omitempty"`
	Package           string                     `json:"package,omitempty"`
	BackendRuntime    string                     `json:"backendRuntime,omitempty"`
	ChannelPolicy     *v1beta1.ChannelPolicySpec `json:"channelPolicy,omitempty"`
	ContainerState    string                     `json:"containerState,omitempty"`
	MatrixUserID      string                     `json:"matrixUserID,omitempty"`
	RoomID            string                     `json:"roomID,omitempty"`
	Message           string                     `json:"message,omitempty"`
	Updating          bool                       `json:"updating,omitempty"`
	Retrying          bool                       `json:"retrying,omitempty"`
	LastActiveAt      string                     `json:"lastActiveAt,omitempty"`
	// AgentStatus is the runtime task-level state reported by the worker
	// heartbeat: "idle" / "running" / "disabled"; empty = not reported.
	AgentStatus      string   `json:"agentStatus,omitempty"`
	RunningTaskCount *int     `json:"runningTaskCount,omitempty"`
	LastRunAt        string   `json:"lastRunAt,omitempty"`
	LastFinishAt     string   `json:"lastFinishAt,omitempty"`
	SkillWarnings    []string `json:"skillWarnings,omitempty"`
	// MatrixSyncReady reports that the Harness's Matrix sync consumer is live
	// for the current runtime start; legacy runtimes never set it.
	MatrixSyncReady   bool              `json:"matrixSyncReady,omitempty"`
	MatrixSyncReadyAt string            `json:"matrixSyncReadyAt,omitempty"`
	ExposedPorts      []ExposedPortInfo `json:"exposedPorts,omitempty"`
	Team              string            `json:"team,omitempty"`
	Role              string            `json:"role,omitempty"`
}

type ExposedPortInfo struct {
	Port   int    `json:"port"`
	Domain string `json:"domain"`
}

type WorkerListResponse struct {
	Workers []WorkerResponse `json:"workers"`
	Total   int              `json:"total"`
}

// workerListProjection is the GET /api/v1/workers envelope for a ?fields=
// projection: the same workers/total wrapping as WorkerListResponse, with
// each row already reduced to the requested view (WorkerSpecView,
// WorkerStatusView, or WorkerSpecStatusView).
type workerListProjection struct {
	Workers []any `json:"workers"`
	Total   int   `json:"total"`
}

// --- Worker list projection views (GET /api/v1/workers?fields=...) ---
//
// The views project a WorkerResponse down to a stable subset of its fields
// for list consumers that do not need the full payload. Each view is a
// struct (never a map) whose fields follow WorkerResponse's order, so the
// JSON encoding is byte-stable — issue #1475's ETag work hashes these
// projections.
//
// Split (issue #1475):
//   - spec:   stable configuration — identity, model and LLM tuning,
//     runtime, package, exposed ports, team membership. Excludes prompt
//     bodies and full configuration (soul/agents/env/skills/mcpServers/
//     channelPolicy) and every status field.
//   - status: volatile runtime state — phase, container state, heartbeat
//     and task fields.
//   - all:    the full WorkerResponse (the default; not a projection).
//
// Identity contract (issue #1477): every view carries the worker's stable
// identity — name (the CR name, always present) plus workerName (the
// display name, when set). List rows are keyed by name; a consumer must
// never correlate rows by position in the list, because workers can be
// created, deleted, or reordered between two list calls.
//
// team and role belong to both views: a membership change is a spec change
// as well.

// WorkerSpecView is the fields=spec projection of a worker.
type WorkerSpecView struct {
	AutonomousChecksAvailable    *bool             `json:"autonomousChecksAvailable,omitempty"`
	AutonomousChecksEvery        string            `json:"autonomousChecksEvery,omitempty"`
	AutonomousChecksEnabled      *bool             `json:"autonomousChecksEnabled,omitempty"`
	LlmHeartbeatEnabled          *bool             `json:"llmHeartbeatEnabled,omitempty"`
	Name                         string            `json:"name"`
	WorkerName                   string            `json:"workerName,omitempty"`
	ContainerManaged             bool              `json:"containerManaged"`
	State                        string            `json:"state,omitempty"`
	Model                        string            `json:"model,omitempty"`
	NativeModel                  string            `json:"nativeModel,omitempty"`
	NativeEffort                 string            `json:"nativeEffort,omitempty"`
	SubagentModel                string            `json:"subagentModel,omitempty"`
	ApprovalMode                 string            `json:"approvalMode,omitempty"`
	LlmStreamFirstContentTimeout string            `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         string            `json:"llmStreamIdleTimeout,omitempty"`
	IdleTimeout                  string            `json:"idleTimeout,omitempty"`
	LlmMaxRetries                string            `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase               string            `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap                string            `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent             string            `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm                    string            `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause            string            `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter           string            `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout            string            `json:"llmAcquireTimeout,omitempty"`
	Runtime                      string            `json:"runtime,omitempty"`
	Subscription                 string            `json:"subscription,omitempty"`
	RuntimeDeprecated            bool              `json:"runtimeDeprecated,omitempty"`
	Image                        string            `json:"image,omitempty"`
	Identity                     string            `json:"identity,omitempty"`
	Package                      string            `json:"package,omitempty"`
	BackendRuntime               string            `json:"backendRuntime,omitempty"`
	MatrixUserID                 string            `json:"matrixUserID,omitempty"`
	RoomID                       string            `json:"roomID,omitempty"`
	ExposedPorts                 []ExposedPortInfo `json:"exposedPorts,omitempty"`
	Team                         string            `json:"team,omitempty"`
	Role                         string            `json:"role,omitempty"`
}

// WorkerStatusView is the fields=status projection of a worker. Like every
// other view it carries the stable identity (name/workerName), so a status
// row can be keyed by name instead of by its position in the list
// (issue #1477).
type WorkerStatusView struct {
	SkillHotReload            bool     `json:"skillHotReload,omitempty"`
	AutonomousChecksAvailable *bool    `json:"autonomousChecksAvailable,omitempty"`
	SkillWarnings             []string `json:"skillWarnings,omitempty"`
	MatrixSyncReady           bool     `json:"matrixSyncReady,omitempty"`
	MatrixSyncReadyAt         string   `json:"matrixSyncReadyAt,omitempty"`
	Name                      string   `json:"name"`
	WorkerName                string   `json:"workerName,omitempty"`
	Phase                     string   `json:"phase"`
	ContainerState            string   `json:"containerState,omitempty"`
	Message                   string   `json:"message,omitempty"`
	Updating                  bool     `json:"updating,omitempty"`
	Retrying                  bool     `json:"retrying,omitempty"`
	LastActiveAt              string   `json:"lastActiveAt,omitempty"`
	AgentStatus               string   `json:"agentStatus,omitempty"`
	RunningTaskCount          *int     `json:"runningTaskCount,omitempty"`
	LastRunAt                 string   `json:"lastRunAt,omitempty"`
	LastFinishAt              string   `json:"lastFinishAt,omitempty"`
	Team                      string   `json:"team,omitempty"`
	Role                      string   `json:"role,omitempty"`
}

// WorkerSpecStatusView is the fields=spec,status projection: the union of
// WorkerSpecView and WorkerStatusView in WorkerResponse field order.
type WorkerSpecStatusView struct {
	SkillHotReload               bool              `json:"skillHotReload,omitempty"`
	SkillWarnings                []string          `json:"skillWarnings,omitempty"`
	MatrixSyncReady              bool              `json:"matrixSyncReady,omitempty"`
	MatrixSyncReadyAt            string            `json:"matrixSyncReadyAt,omitempty"`
	AutonomousChecksAvailable    *bool             `json:"autonomousChecksAvailable,omitempty"`
	AutonomousChecksEvery        string            `json:"autonomousChecksEvery,omitempty"`
	AutonomousChecksEnabled      *bool             `json:"autonomousChecksEnabled,omitempty"`
	LlmHeartbeatEnabled          *bool             `json:"llmHeartbeatEnabled,omitempty"`
	Name                         string            `json:"name"`
	WorkerName                   string            `json:"workerName,omitempty"`
	Phase                        string            `json:"phase"`
	ContainerManaged             bool              `json:"containerManaged"`
	State                        string            `json:"state,omitempty"`
	Model                        string            `json:"model,omitempty"`
	NativeModel                  string            `json:"nativeModel,omitempty"`
	NativeEffort                 string            `json:"nativeEffort,omitempty"`
	SubagentModel                string            `json:"subagentModel,omitempty"`
	ApprovalMode                 string            `json:"approvalMode,omitempty"`
	LlmStreamFirstContentTimeout string            `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         string            `json:"llmStreamIdleTimeout,omitempty"`
	IdleTimeout                  string            `json:"idleTimeout,omitempty"`
	LlmMaxRetries                string            `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase               string            `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap                string            `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent             string            `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm                    string            `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause            string            `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter           string            `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout            string            `json:"llmAcquireTimeout,omitempty"`
	Runtime                      string            `json:"runtime,omitempty"`
	Subscription                 string            `json:"subscription,omitempty"`
	RuntimeDeprecated            bool              `json:"runtimeDeprecated,omitempty"`
	Image                        string            `json:"image,omitempty"`
	Identity                     string            `json:"identity,omitempty"`
	Package                      string            `json:"package,omitempty"`
	BackendRuntime               string            `json:"backendRuntime,omitempty"`
	ContainerState               string            `json:"containerState,omitempty"`
	MatrixUserID                 string            `json:"matrixUserID,omitempty"`
	RoomID                       string            `json:"roomID,omitempty"`
	Message                      string            `json:"message,omitempty"`
	Updating                     bool              `json:"updating,omitempty"`
	Retrying                     bool              `json:"retrying,omitempty"`
	LastActiveAt                 string            `json:"lastActiveAt,omitempty"`
	AgentStatus                  string            `json:"agentStatus,omitempty"`
	RunningTaskCount             *int              `json:"runningTaskCount,omitempty"`
	LastRunAt                    string            `json:"lastRunAt,omitempty"`
	LastFinishAt                 string            `json:"lastFinishAt,omitempty"`
	ExposedPorts                 []ExposedPortInfo `json:"exposedPorts,omitempty"`
	Team                         string            `json:"team,omitempty"`
	Role                         string            `json:"role,omitempty"`
}

// SpecView projects a full worker response down to its stable
// configuration fields (GET /api/v1/workers?fields=spec).
func (r WorkerResponse) SpecView() WorkerSpecView {
	return WorkerSpecView{
		AutonomousChecksAvailable:    r.AutonomousChecksAvailable,
		AutonomousChecksEvery:        r.AutonomousChecksEvery,
		AutonomousChecksEnabled:      r.AutonomousChecksEnabled,
		LlmHeartbeatEnabled:          r.LlmHeartbeatEnabled,
		Name:                         r.Name,
		WorkerName:                   r.WorkerName,
		ContainerManaged:             r.ContainerManaged,
		State:                        r.State,
		Model:                        r.Model,
		NativeModel:                  r.NativeModel,
		NativeEffort:                 r.NativeEffort,
		SubagentModel:                r.SubagentModel,
		ApprovalMode:                 r.ApprovalMode,
		LlmStreamFirstContentTimeout: r.LlmStreamFirstContentTimeout,
		LlmStreamIdleTimeout:         r.LlmStreamIdleTimeout,
		IdleTimeout:                  r.IdleTimeout,
		LlmMaxRetries:                r.LlmMaxRetries,
		LlmBackoffBase:               r.LlmBackoffBase,
		LlmBackoffCap:                r.LlmBackoffCap,
		LlmMaxConcurrent:             r.LlmMaxConcurrent,
		LlmMaxQpm:                    r.LlmMaxQpm,
		LlmRateLimitPause:            r.LlmRateLimitPause,
		LlmRateLimitJitter:           r.LlmRateLimitJitter,
		LlmAcquireTimeout:            r.LlmAcquireTimeout,
		Runtime:                      r.Runtime,
		Subscription:                 r.Subscription,
		RuntimeDeprecated:            r.RuntimeDeprecated,
		Image:                        r.Image,
		Identity:                     r.Identity,
		Package:                      r.Package,
		BackendRuntime:               r.BackendRuntime,
		MatrixUserID:                 r.MatrixUserID,
		RoomID:                       r.RoomID,
		ExposedPorts:                 r.ExposedPorts,
		Team:                         r.Team,
		Role:                         r.Role,
	}
}

// StatusView projects a full worker response down to its volatile runtime
// fields (GET /api/v1/workers?fields=status). The identity fields are part
// of the projection: the status view must stay keyable by name
// (issue #1477).
func (r WorkerResponse) StatusView() WorkerStatusView {
	return WorkerStatusView{
		SkillHotReload:            r.SkillHotReload,
		AutonomousChecksAvailable: r.AutonomousChecksAvailable,
		Name:                      r.Name,
		WorkerName:                r.WorkerName,
		Phase:                     r.Phase,
		ContainerState:            r.ContainerState,
		Message:                   r.Message,
		Updating:                  r.Updating,
		Retrying:                  r.Retrying,
		LastActiveAt:              r.LastActiveAt,
		AgentStatus:               r.AgentStatus,
		RunningTaskCount:          r.RunningTaskCount,
		LastRunAt:                 r.LastRunAt,
		LastFinishAt:              r.LastFinishAt,
		SkillWarnings:             r.SkillWarnings,
		MatrixSyncReady:           r.MatrixSyncReady,
		MatrixSyncReadyAt:         r.MatrixSyncReadyAt,
		Team:                      r.Team,
		Role:                      r.Role,
	}
}

// SpecStatusView projects a full worker response down to the spec+status
// union (GET /api/v1/workers?fields=spec,status).
func (r WorkerResponse) SpecStatusView() WorkerSpecStatusView {
	return WorkerSpecStatusView{
		SkillHotReload:               r.SkillHotReload,
		AutonomousChecksAvailable:    r.AutonomousChecksAvailable,
		AutonomousChecksEvery:        r.AutonomousChecksEvery,
		AutonomousChecksEnabled:      r.AutonomousChecksEnabled,
		LlmHeartbeatEnabled:          r.LlmHeartbeatEnabled,
		Name:                         r.Name,
		WorkerName:                   r.WorkerName,
		Phase:                        r.Phase,
		ContainerManaged:             r.ContainerManaged,
		State:                        r.State,
		Model:                        r.Model,
		NativeModel:                  r.NativeModel,
		NativeEffort:                 r.NativeEffort,
		SubagentModel:                r.SubagentModel,
		ApprovalMode:                 r.ApprovalMode,
		LlmStreamFirstContentTimeout: r.LlmStreamFirstContentTimeout,
		LlmStreamIdleTimeout:         r.LlmStreamIdleTimeout,
		IdleTimeout:                  r.IdleTimeout,
		LlmMaxRetries:                r.LlmMaxRetries,
		LlmBackoffBase:               r.LlmBackoffBase,
		LlmBackoffCap:                r.LlmBackoffCap,
		LlmMaxConcurrent:             r.LlmMaxConcurrent,
		LlmMaxQpm:                    r.LlmMaxQpm,
		LlmRateLimitPause:            r.LlmRateLimitPause,
		LlmRateLimitJitter:           r.LlmRateLimitJitter,
		LlmAcquireTimeout:            r.LlmAcquireTimeout,
		Runtime:                      r.Runtime,
		Subscription:                 r.Subscription,
		RuntimeDeprecated:            r.RuntimeDeprecated,
		Image:                        r.Image,
		Identity:                     r.Identity,
		Package:                      r.Package,
		BackendRuntime:               r.BackendRuntime,
		ContainerState:               r.ContainerState,
		MatrixUserID:                 r.MatrixUserID,
		RoomID:                       r.RoomID,
		Message:                      r.Message,
		Updating:                     r.Updating,
		Retrying:                     r.Retrying,
		LastActiveAt:                 r.LastActiveAt,
		AgentStatus:                  r.AgentStatus,
		RunningTaskCount:             r.RunningTaskCount,
		LastRunAt:                    r.LastRunAt,
		LastFinishAt:                 r.LastFinishAt,
		SkillWarnings:                r.SkillWarnings,
		MatrixSyncReady:              r.MatrixSyncReady,
		MatrixSyncReadyAt:            r.MatrixSyncReadyAt,
		ExposedPorts:                 r.ExposedPorts,
		Team:                         r.Team,
		Role:                         r.Role,
	}
}

// --- Team API types ---

type CreateTeamRequest struct {
	AllowLeaderPromptEdit        bool                           `json:"allowLeaderPromptEdit,omitempty"`
	GitHubRepository             string                         `json:"githubRepository,omitempty"`
	LeaderResponsibilities       string                         `json:"leaderResponsibilities,omitempty"`
	Name                         string                         `json:"name"`
	TeamName                     string                         `json:"teamName,omitempty"`
	Description                  string                         `json:"description,omitempty"`
	Admin                        *v1beta1.TeamAdminSpec         `json:"admin,omitempty"`
	HumanMembers                 []v1beta1.TeamMemberSpec       `json:"humanMembers,omitempty"`
	WorkerMembers                []v1beta1.TeamWorkerRef        `json:"workerMembers"`
	ExternalAgentMembers         []v1beta1.TeamExternalAgentRef `json:"externalAgentMembers,omitempty"`
	HeartbeatEvery               string                         `json:"heartbeatEvery,omitempty"`
	LlmStreamFirstContentTimeout string                         `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         string                         `json:"llmStreamIdleTimeout,omitempty"`
	LlmMaxRetries                string                         `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase               string                         `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap                string                         `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent             string                         `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm                    string                         `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause            string                         `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter           string                         `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout            string                         `json:"llmAcquireTimeout,omitempty"`
	PeerMentions                 *bool                          `json:"peerMentions,omitempty"`
	ChannelPolicy                *v1beta1.ChannelPolicySpec     `json:"channelPolicy,omitempty"`
}

type UpdateTeamRequest struct {
	LeaderName                   *string                    `json:"leaderName,omitempty"`
	AllowLeaderPromptEdit        *bool                      `json:"allowLeaderPromptEdit,omitempty"`
	GitHubRepository             *string                    `json:"githubRepository,omitempty"`
	LeaderResponsibilities       *string                    `json:"leaderResponsibilities,omitempty"`
	AdminProvided                bool                       `json:"-"`
	TeamName                     string                     `json:"teamName,omitempty"`
	Description                  string                     `json:"description,omitempty"`
	Admin                        *v1beta1.TeamAdminSpec     `json:"admin,omitempty"`
	HumanMembers                 []v1beta1.TeamMemberSpec   `json:"humanMembers,omitempty"`
	WorkerMembers                []v1beta1.TeamWorkerRef    `json:"workerMembers,omitempty"`
	ExternalAgentMembers         []v1beta1.TeamExternalAgentRef `json:"externalAgentMembers,omitempty"`
	HeartbeatEvery               *string                    `json:"heartbeatEvery,omitempty"`
	LlmStreamFirstContentTimeout *string                    `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         *string                    `json:"llmStreamIdleTimeout,omitempty"`
	LlmMaxRetries                *string                    `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase               *string                    `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap                *string                    `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent             *string                    `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm                    *string                    `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause            *string                    `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter           *string                    `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout            *string                    `json:"llmAcquireTimeout,omitempty"`
	PeerMentions                 *bool                      `json:"peerMentions,omitempty"`
	ChannelPolicy                *v1beta1.ChannelPolicySpec `json:"channelPolicy,omitempty"`
}

// An explicit null clears the admin; omission preserves the current assignment.
func (req *UpdateTeamRequest) UnmarshalJSON(data []byte) error {
	type request UpdateTeamRequest
	var decoded request
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	_, decoded.AdminProvided = fields["admin"]
	*req = UpdateTeamRequest(decoded)
	return nil
}

type TeamResponse struct {
	Name                 string                         `json:"name"`
	TeamName             string                         `json:"teamName,omitempty"`
	Phase                string                         `json:"phase"`
	Description          string                         `json:"description,omitempty"`
	Admin                *v1beta1.TeamAdminSpec         `json:"admin,omitempty"`
	HumanMembers         []v1beta1.TeamMemberSpec       `json:"humanMembers,omitempty"`
	WorkerMembers        []v1beta1.TeamWorkerRef        `json:"workerMembers"`
	ExternalAgentMembers []v1beta1.TeamExternalAgentRef `json:"externalAgentMembers,omitempty"`
	Members              []TeamMemberView               `json:"members,omitempty"`
	LeaderName           string                         `json:"leaderName"`
	HeartbeatEvery       string                         `json:"heartbeatEvery,omitempty"`
	TeamRoomID           string                         `json:"teamRoomID,omitempty"`
	LeaderDMRoomID       string                         `json:"leaderDMRoomID,omitempty"`
	LeaderReady          bool                           `json:"leaderReady"`
	ReadyWorkers         int                            `json:"readyWorkers"`
	TotalWorkers         int                            `json:"totalWorkers"`
	Message              string                         `json:"message,omitempty"`
	WorkerNames          []string                       `json:"workerNames,omitempty"`
	WorkerExposedPorts   map[string][]ExposedPortInfo   `json:"workerExposedPorts,omitempty"`

	GitHubRepository       string `json:"githubRepository,omitempty"`
	LeaderResponsibilities string `json:"leaderResponsibilities,omitempty"`
	AllowLeaderPromptEdit  bool   `json:"allowLeaderPromptEdit,omitempty"`

	// SubagentModel exposes the team-wide default (Team.spec.subagentModel) so
	// frontends can display the model members inherit; per-worker values stay
	// on WorkerResponse.
	SubagentModel string `json:"subagentModel,omitempty"`
	// LlmStream* expose the team-wide defaults (Team.spec.llmStream*) so
	// frontends can display the values members inherit.
	LlmStreamFirstContentTimeout string `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         string `json:"llmStreamIdleTimeout,omitempty"`
	LlmMaxRetries                string `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase               string `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap                string `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent             string `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm                    string `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause            string `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter           string `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout            string `json:"llmAcquireTimeout,omitempty"`
}

// TeamMemberView contains only the identity and readiness needed for delegation.
type TeamMemberView struct {
	Name                        string   `json:"name"`
	Role                        string   `json:"role"`
	Kind                        string   `json:"kind,omitempty"`
	OwnerHuman                  string   `json:"ownerHuman,omitempty"`
	BindingStatus               string   `json:"bindingStatus,omitempty"`
	MatrixUserID                string   `json:"matrixUserID,omitempty"`
	Runtime                     string   `json:"runtime,omitempty"`
	Subscription                string   `json:"subscription,omitempty"`
	Phase                       string   `json:"phase"`
	State                       string   `json:"state,omitempty"`
	Skills                      []string `json:"skills,omitempty"`
	NativeCoordinationSupported bool     `json:"nativeCoordinationSupported"`
}

type TeamListResponse struct {
	Teams []TeamResponse `json:"teams"`
	Total int            `json:"total"`
}

// teamListProjection is the GET /api/v1/teams envelope for a ?fields=
// projection: the same teams/total wrapping as TeamListResponse, with
// each row already reduced to the requested view (TeamSummaryView).
type teamListProjection struct {
	Teams []any `json:"teams"`
	Total int   `json:"total"`
}

// TeamSummaryView is the fields=summary projection of a team (issue
// #1475): the stable identity, readiness and membership-name fields a
// list card renders. Fields follow TeamResponse's order, so the JSON
// encoding is byte-stable. Excluded from the list: the member and port
// references (admin, humanMembers, workerMembers, workerExposedPorts),
// the room IDs, heartbeatEvery and the team-wide LLM defaults — those
// stay on the detail endpoint.
type TeamSummaryView struct {
	Name         string   `json:"name"`
	TeamName     string   `json:"teamName,omitempty"`
	Phase        string   `json:"phase"`
	Description  string   `json:"description,omitempty"`
	LeaderName   string   `json:"leaderName"`
	LeaderReady  bool     `json:"leaderReady"`
	ReadyWorkers int      `json:"readyWorkers"`
	TotalWorkers int      `json:"totalWorkers"`
	Message      string   `json:"message,omitempty"`
	WorkerNames  []string `json:"workerNames,omitempty"`
}

// SummaryView projects a full team response down to its list summary.
func (r TeamResponse) SummaryView() TeamSummaryView {
	return TeamSummaryView{
		Name:         r.Name,
		TeamName:     r.TeamName,
		Phase:        r.Phase,
		Description:  r.Description,
		LeaderName:   r.LeaderName,
		LeaderReady:  r.LeaderReady,
		ReadyWorkers: r.ReadyWorkers,
		TotalWorkers: r.TotalWorkers,
		Message:      r.Message,
		WorkerNames:  r.WorkerNames,
	}
}

// --- Human API types ---

type CreateHumanRequest struct {
	Name                string                        `json:"name"`
	DisplayName         string                        `json:"displayName"`
	Email               string                        `json:"email,omitempty"`
	PermissionLevel     int                           `json:"permissionLevel"`
	AccessibleTeams     []string                      `json:"accessibleTeams,omitempty"`
	AccessibleWorkers   []string                      `json:"accessibleWorkers,omitempty"`
	Note                string                        `json:"note,omitempty"`
	ModelAccess         *v1beta1.ModelAccessSpec      `json:"modelAccess,omitempty"`
	CanCreateTeams      bool                          `json:"canCreateTeams,omitempty"`
	MaxTeams            int                           `json:"maxTeams,omitempty"`
	CanCreateWorkers    bool                          `json:"canCreateWorkers,omitempty"`
	MaxWorkers          int                           `json:"maxWorkers,omitempty"`
	WorkspaceQuotaBytes *int64                        `json:"workspaceQuotaBytes,omitempty"`
	WorkspaceFileAccess string                        `json:"workspaceFileAccess,omitempty"`
	WorkspaceAccess     *v1beta1.HumanWorkspaceAccess `json:"workspaceAccess,omitempty"`
}

// UpdateHumanRequest is the merge-patch body of PUT /api/v1/humans/{name}.
// Pointer fields: absent = unchanged, present = replace (an empty non-nil
// slice clears the list). Matrix identity (name / username) is not
// updatable — changing it re-provisions the account.
type UpdateHumanRequest struct {
	DisplayName       *string   `json:"displayName,omitempty"`
	Email             *string   `json:"email,omitempty"`
	PermissionLevel   *int      `json:"permissionLevel,omitempty"`
	AccessibleTeams   *[]string `json:"accessibleTeams,omitempty"`
	AccessibleWorkers *[]string `json:"accessibleWorkers,omitempty"`
	Note              *string   `json:"note,omitempty"`
	// Capabilities follows the same merge-patch semantics as
	// AccessibleTeams: absent = unchanged, explicit list = replaces,
	// empty list = clears. Unknown values are rejected (400).
	Capabilities *[]string `json:"capabilities,omitempty"`
	// ModelAccess has the same semantics: absent = unchanged, present =
	// replace the whole grant table (an empty object clears all grants,
	// locking every surface).
	ModelAccess *v1beta1.ModelAccessSpec `json:"modelAccess,omitempty"`
	// WorkspaceAccess follows the same merge-patch semantics as
	// Capabilities: absent (or null) = unchanged, present object =
	// replace, an empty object clears both lists. Invalid paths/modes
	// or duplicate teams are rejected (400).
	WorkspaceAccess *v1beta1.HumanWorkspaceAccess `json:"workspaceAccess,omitempty"`
	// Creation grants are L1-controlled merge-patch fields; absent keeps the
	// current value, explicit false/0 clears it.
	CanCreateTeams      *bool   `json:"canCreateTeams,omitempty"`
	MaxTeams            *int    `json:"maxTeams,omitempty"`
	CanCreateWorkers    *bool   `json:"canCreateWorkers,omitempty"`
	MaxWorkers          *int    `json:"maxWorkers,omitempty"`
	WorkspaceQuotaBytes *int64  `json:"workspaceQuotaBytes,omitempty"`
	WorkspaceFileAccess *string `json:"workspaceFileAccess,omitempty"`
}

type HumanResponse struct {
	PasswordResetAvailable bool                          `json:"passwordResetAvailable,omitempty"`
	SystemAdmin            bool                          `json:"systemAdmin,omitempty"`
	Name                   string                        `json:"name"`
	Phase                  string                        `json:"phase"`
	DisplayName            string                        `json:"displayName"`
	Email                  string                        `json:"email,omitempty"`
	PermissionLevel        int                           `json:"permissionLevel"`
	AccessibleTeams        []string                      `json:"accessibleTeams,omitempty"`
	AccessibleWorkers      []string                      `json:"accessibleWorkers,omitempty"`
	Capabilities           []string                      `json:"capabilities,omitempty"`
	Note                   string                        `json:"note,omitempty"`
	MatrixUserID           string                        `json:"matrixUserID,omitempty"`
	InitialPassword        string                        `json:"initialPassword,omitempty"`
	Rooms                  []string                      `json:"rooms,omitempty"`
	Message                string                        `json:"message,omitempty"`
	ModelAccess            *v1beta1.ModelAccessSpec      `json:"modelAccess,omitempty"`
	CanCreateTeams         bool                          `json:"canCreateTeams,omitempty"`
	MaxTeams               int                           `json:"maxTeams,omitempty"`
	CanCreateWorkers       bool                          `json:"canCreateWorkers,omitempty"`
	MaxWorkers             int                           `json:"maxWorkers,omitempty"`
	WorkspaceQuotaBytes    *int64                        `json:"workspaceQuotaBytes,omitempty"`
	WorkspaceFileAccess    string                        `json:"workspaceFileAccess,omitempty"`
	WorkspaceAccess        *v1beta1.HumanWorkspaceAccess `json:"workspaceAccess,omitempty"`
}

type HumanListResponse struct {
	Humans []HumanResponse `json:"humans"`
	Total  int             `json:"total"`
}

// humanListProjection is the GET /api/v1/humans envelope for a ?fields=
// projection: the same humans/total wrapping as HumanListResponse, with
// each row already reduced to the requested view (HumanSummaryView).
type humanListProjection struct {
	Humans []any `json:"humans"`
	Total  int   `json:"total"`
}

// HumanSummaryView is the fields=summary projection of a human (issue
// #1475): identity and permission level for a list card. Fields follow
// HumanResponse's order, so the JSON encoding is byte-stable. Excluded
// from the list: the scope lists (accessibleTeams/accessibleWorkers),
// capabilities, note, rooms and initialPassword — those stay on the
// detail endpoint. initialPassword is never a list field in any view.
type HumanSummaryView struct {
	Name            string `json:"name"`
	Phase           string `json:"phase"`
	DisplayName     string `json:"displayName"`
	Email           string `json:"email,omitempty"`
	PermissionLevel int    `json:"permissionLevel"`
	MatrixUserID    string `json:"matrixUserID,omitempty"`
	Message         string `json:"message,omitempty"`
}

// SummaryView projects a full human response down to its list summary.
func (r HumanResponse) SummaryView() HumanSummaryView {
	return HumanSummaryView{
		Name:            r.Name,
		Phase:           r.Phase,
		DisplayName:     r.DisplayName,
		Email:           r.Email,
		PermissionLevel: r.PermissionLevel,
		MatrixUserID:    r.MatrixUserID,
		Message:         r.Message,
	}
}

// ModelAccessTableRequest is the writable body of a table.
type ModelAccessTableRequest struct {
	Name      string                      `json:"name"`
	Main      *v1beta1.ModelAccessSurface `json:"main,omitempty"`
	Spawn     *v1beta1.ModelAccessSurface `json:"spawn,omitempty"`
	CodingCli []v1beta1.ModelAccessCli    `json:"codingCli,omitempty"`
}

// ModelAccessTableResponse is the read shape of a table.
type ModelAccessTableResponse struct {
	Name      string                      `json:"name"`
	Main      *v1beta1.ModelAccessSurface `json:"main,omitempty"`
	Spawn     *v1beta1.ModelAccessSurface `json:"spawn,omitempty"`
	CodingCli []v1beta1.ModelAccessCli    `json:"codingCli,omitempty"`
}

// ModelAccessTableListResponse is the read shape of GET /api/v1/model-access-tables.
type ModelAccessTableListResponse struct {
	Tables []ModelAccessTableResponse `json:"tables"`
	Total  int                        `json:"total"`
}

// --- Manager API types ---

type CreateManagerRequest struct {
	ApprovalMode  string                             `json:"approvalMode,omitempty"`
	Name          string                             `json:"name"`
	Model         string                             `json:"model"`
	ModelProvider string                             `json:"modelProvider,omitempty"`
	NativeModel   string                             `json:"nativeModel,omitempty"`
	NativeEffort  string                             `json:"nativeEffort,omitempty"`
	Runtime       string                             `json:"runtime,omitempty"`
	Subscription  string                             `json:"subscription,omitempty"`
	Image         string                             `json:"image,omitempty"`
	Soul          string                             `json:"soul,omitempty"`
	Agents        string                             `json:"agents,omitempty"`
	Skills        []string                           `json:"skills,omitempty"`
	RemoteSkills  []v1beta1.RemoteSkillSource        `json:"remoteSkills,omitempty"`
	McpServers    []v1beta1.MCPServer                `json:"mcpServers,omitempty"`
	Package       string                             `json:"package,omitempty"`
	Config        *v1beta1.ManagerConfig             `json:"config,omitempty"`
	State         *string                            `json:"state,omitempty"` // desired lifecycle state: Running, Sleeping, Stopped
	Resources     *v1beta1.AgentResourceRequirements `json:"resources,omitempty"`
}

type UpdateManagerRequest struct {
	ApprovalMode  *string                            `json:"approvalMode,omitempty"`
	Env           map[string]string                  `json:"env,omitempty"`
	Model         string                             `json:"model,omitempty"`
	ModelProvider *string                            `json:"modelProvider,omitempty"`
	NativeModel   *string                            `json:"nativeModel,omitempty"`
	NativeEffort  *string                            `json:"nativeEffort,omitempty"`
	Runtime       string                             `json:"runtime,omitempty"`
	Subscription  *string                            `json:"subscription,omitempty"`
	Image         string                             `json:"image,omitempty"`
	Soul          string                             `json:"soul,omitempty"`
	Agents        string                             `json:"agents,omitempty"`
	Skills        []string                           `json:"skills,omitempty"`
	RemoteSkills  []v1beta1.RemoteSkillSource        `json:"remoteSkills,omitempty"`
	McpServers    []v1beta1.MCPServer                `json:"mcpServers,omitempty"`
	Package       string                             `json:"package,omitempty"`
	Config        *v1beta1.ManagerConfig             `json:"config,omitempty"`
	State         *string                            `json:"state,omitempty"` // desired lifecycle state: Running, Sleeping, Stopped
	Resources     *v1beta1.AgentResourceRequirements `json:"resources,omitempty"`
}

type ManagerResponse struct {
	Config               v1beta1.ManagerConfig  `json:"config"`
	ModelHealthReminders []modelhealth.Reminder `json:"modelHealthReminders,omitempty"`
	ApprovalMode         string                 `json:"approvalMode,omitempty"`
	Ready                bool                   `json:"ready"`
	Name                 string                 `json:"name"`
	Phase                string                 `json:"phase"`
	State                string                 `json:"state,omitempty"` // desired lifecycle state
	Model                string                 `json:"model,omitempty"`
	// ModelProvider mirrors ManagerSpec.ModelProvider (APIG Model API name).
	ModelProvider string `json:"modelProvider,omitempty"`
	NativeModel   string `json:"nativeModel,omitempty"`
	NativeEffort  string `json:"nativeEffort,omitempty"`
	Runtime       string `json:"runtime,omitempty"`
	Subscription  string `json:"subscription,omitempty"`
	// RuntimeDeprecated marks legacy runtimes that are upgrade-compat
	// only (CoPaw): new creation is rejected; migrate to QwenPaw.
	RuntimeDeprecated bool   `json:"runtimeDeprecated,omitempty"`
	Image             string `json:"image,omitempty"`
	MatrixUserID      string `json:"matrixUserID,omitempty"`
	RoomID            string `json:"roomID,omitempty"`
	Version           string `json:"version,omitempty"`
	Message           string `json:"message,omitempty"`
	// WelcomeSent mirrors ManagerStatus.WelcomeSent so installers / CLI can
	// poll for first-boot onboarding completion (DM joined + LLM auth ready
	// + welcome prompt actually delivered). Always present (false until set)
	// so the install script can rely on a stable JSON shape.
	WelcomeSent bool `json:"welcomeSent"`

	// Environment values are returned only by privileged detail/update requests.
	Env         map[string]string `json:"env,omitzero"`
	EnvEditable bool              `json:"envEditable,omitempty"`
}

type ManagerListResponse struct {
	Managers []ManagerResponse `json:"managers"`
	Total    int               `json:"total"`
}

// --- Gateway API types ---

type CreateConsumerRequest struct {
	Name          string `json:"name"`
	CredentialKey string `json:"credential_key,omitempty"`
}

type ConsumerResponse struct {
	Name       string `json:"name"`
	ConsumerID string `json:"consumer_id"`
	APIKey     string `json:"api_key,omitempty"`
	Status     string `json:"status"`
}

// AIRouteListResponse is the read-only AI route catalog returned by
// GET /api/v1/gateway/ai-routes. Each entry is a gateway route: name is the
// route name (NOT a model ID — one route can serve several models),
// upstreams are the providers serving it, and allowedConsumers are the
// gateway consumers authorized on the route.
type AIRouteListResponse struct {
	Routes []gateway.AIRouteInfo `json:"routes"`
	Total  int                   `json:"total"`
}

// --- Lifecycle API types ---

type WorkerLifecycleResponse struct {
	Name  string `json:"name"`
	Phase string `json:"phase"`
}
