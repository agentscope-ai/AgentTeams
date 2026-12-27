package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/observability"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"
	"sigs.k8s.io/yaml"
)

const (
	memberRuntimeConfigKind = "MemberRuntimeConfig"
	nativeConfigModel       = "native-config"
	// runtimeGatewayProviderID is the only provider id projected into a
	// managed member's runtime config. The gateway provider named by
	// spec.modelProvider is resolved separately for the AI route, gateway
	// URL and consumer authorization; forwarding that name as a runtime
	// provider id can collide with a QwenPaw built-in provider (for example
	// "deepseek") and make the worker fail its base-URL readback.
	runtimeGatewayProviderID = "agentteams-gateway"
)

// runtimeEnvInt reads a positive integer mirrored into the Worker env by the
// runtime-config mirror. Zero means unset; malformed values are treated as
// unset so a corrupt env entry cannot fail a whole deploy.
func runtimeEnvInt(env map[string]string, key string) int {
	raw := strings.TrimSpace(env[key])
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// normalizeDSHWire maps the historical surface values onto the canonical DSH
// model API families consumed by the adapter patch:
//
//	openai-responses   -> Responses API (llm-pi-ai path)
//	openai-completions -> chat-completions (llm-deepseek path)
//
// Legacy persisted values (agentteams-gateway / deepseek-official) are read as
// chat-completions until re-written; they never select the responses branch.
func normalizeDSHWire(raw string) string {
	switch strings.TrimSpace(raw) {
	case "openai-responses":
		return "openai-responses"
	case "", "agentteams-gateway", "deepseek-official", runtimeconfig.DefaultModelWire:
		return runtimeconfig.DefaultModelWire
	default:
		return runtimeconfig.DefaultModelWire
	}
}

// preserveRuntimeNativeFields carries runtime-native values that a reconcile
// cannot reconstruct from the Worker spec alone. The Worker env mirror is the
// first fallback; this merge covers values written before the mirror existed,
// Pi's settings.json managed values, and the model context-window/reasoning
// overrides that have no Worker spec carrier.
func preserveRuntimeNativeFields(previous, next *memberRuntimeConfigDocument) {
	if previous == nil || next == nil {
		return
	}
	if next.Desired.Model != nil && previous.Desired.Model != nil {
		if next.Desired.Model.MaxTokens == 0 {
			next.Desired.Model.MaxTokens = previous.Desired.Model.MaxTokens
		}
		if next.Desired.Model.Wire == "" {
			next.Desired.Model.Wire = previous.Desired.Model.Wire
		}
		if next.Desired.Model.ContextWindow == 0 {
			next.Desired.Model.ContextWindow = previous.Desired.Model.ContextWindow
		}
		if next.Desired.Model.CatalogContextWindow == 0 {
			next.Desired.Model.CatalogContextWindow = previous.Desired.Model.CatalogContextWindow
		}
		if next.Desired.Model.Reasoning == nil {
			next.Desired.Model.Reasoning = previous.Desired.Model.Reasoning
		}
	}
	if next.Desired.Runtime == nil {
		next.Desired.Runtime = previous.Desired.Runtime
	}
	if next.Desired.PI == nil {
		next.Desired.PI = previous.Desired.PI
	} else if previous.Desired.PI != nil {
		if next.Desired.PI.PackageOpTimeoutSeconds == 0 {
			next.Desired.PI.PackageOpTimeoutSeconds = previous.Desired.PI.PackageOpTimeoutSeconds
		}
		next.Desired.PI.Settings = mergePISettings(previous.Desired.PI.Settings, next.Desired.PI.Settings)
	}
}

// mergePISettings carries Pi settings.json managed values that the reconcile
// cannot reconstruct from the Worker spec. The stored previous document is
// authoritative for fields the reconciler did not populate (it never writes
// settings itself), so explicit false/0 values survive.
func mergePISettings(previous, next *memberRuntimeConfigPISettings) *memberRuntimeConfigPISettings {
	if previous == nil {
		return next
	}
	if next == nil {
		return previous
	}
	merged := *next
	if merged.DefaultTools == nil {
		merged.DefaultTools = previous.DefaultTools
	}
	if merged.DefaultThinkingLevel == "" {
		merged.DefaultThinkingLevel = previous.DefaultThinkingLevel
	}
	merged.Compaction = mergePICompaction(previous.Compaction, merged.Compaction)
	merged.Retry = mergePIRetry(previous.Retry, merged.Retry)
	return &merged
}

func mergePICompaction(previous, next *memberRuntimeConfigPICompaction) *memberRuntimeConfigPICompaction {
	if previous == nil {
		return next
	}
	if next == nil {
		return previous
	}
	merged := *next
	if merged.Enabled == nil {
		merged.Enabled = previous.Enabled
	}
	if merged.ReserveTokens == nil {
		merged.ReserveTokens = previous.ReserveTokens
	}
	if merged.KeepRecentTokens == nil {
		merged.KeepRecentTokens = previous.KeepRecentTokens
	}
	return &merged
}

func mergePIRetry(previous, next *memberRuntimeConfigPIRetry) *memberRuntimeConfigPIRetry {
	if previous == nil {
		return next
	}
	if next == nil {
		return previous
	}
	merged := *next
	if merged.Enabled == nil {
		merged.Enabled = previous.Enabled
	}
	if merged.MaxRetries == nil {
		merged.MaxRetries = previous.MaxRetries
	}
	if merged.BaseDelayMs == nil {
		merged.BaseDelayMs = previous.BaseDelayMs
	}
	return &merged
}

func memberRuntimeConfigObjectKey(runtimeName string) string {
	return fmt.Sprintf("agents/%s/runtime/runtime.yaml", runtimeName)
}

// WorkerRuntimeConfigGeneration binds a native cache to the Controller's
// current desired config. Never infer it from a Harness-private config file.
func WorkerRuntimeConfigGeneration(ctx context.Context, store oss.StorageClient, name, runtime string) (int64, error) {
	doc, err := readWorkerRuntimeConfig(ctx, store, name, runtime)
	return doc.Metadata.Generation, err
}

// RequireWorkspacePromptRuntimeConfig prevents the replacement from starting
// before the Team has published the workspace prompt selector.
func RequireWorkspacePromptRuntimeConfig(ctx context.Context, store oss.StorageClient, name, runtime string) error {
	doc, err := readWorkerRuntimeConfig(ctx, store, name, runtime)
	if err != nil {
		return err
	}
	if doc.Desired.PromptSource != v1beta1.PromptSourceWorkspace {
		return fmt.Errorf("workspace prompt runtime configuration is not published")
	}
	return nil
}

func readWorkerRuntimeConfig(ctx context.Context, store oss.StorageClient, name, runtime string) (memberRuntimeConfigDocument, error) {
	if _, err := workerMatrixPrefix(name); err != nil {
		return memberRuntimeConfigDocument{}, err
	}
	data, err := store.GetObject(ctx, memberRuntimeConfigObjectKey(name))
	if err != nil {
		return memberRuntimeConfigDocument{}, err
	}
	var doc memberRuntimeConfigDocument
	if yaml.Unmarshal(data, &doc) != nil || doc.APIVersion != "agentteams.io/v1beta1" || doc.Kind != memberRuntimeConfigKind || doc.Member.RuntimeName != name || doc.Member.Runtime != WorkerHarnessRuntime(runtime) || doc.Storage.MemberPrefix != "agents/"+name || doc.Metadata.Generation < 0 {
		return memberRuntimeConfigDocument{}, fmt.Errorf("Worker runtime configuration identity unavailable")
	}
	return doc, nil
}

// A Worker CR generation also changes for lifecycle operations such as restart.
// The public configuration version changes only when its effective content does.
// preserveRuntimeConfigGeneration reports whether the effective content
// (metadata excluded) differs from the stored object.
func preserveRuntimeConfigGeneration(ctx context.Context, store oss.StorageClient, key string, doc *memberRuntimeConfigDocument) (bool, error) {
	data, err := store.GetObject(ctx, key)
	if os.IsNotExist(err) {
		// Nothing stored yet: the document is new and must be written.
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var previous memberRuntimeConfigDocument
	if err := yaml.Unmarshal(data, &previous); err != nil {
		return false, err
	}
	preserveRuntimeNativeFields(&previous, doc)
	oldGeneration := previous.Metadata.Generation
	old, next := previous, *doc
	old.Metadata, next.Metadata = memberRuntimeConfigMetadata{}, memberRuntimeConfigMetadata{}
	a, err := json.Marshal(old)
	if err != nil {
		return false, err
	}
	b, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	if bytes.Equal(a, b) {
		doc.Metadata.Generation = oldGeneration
		return false, nil
	}
	if doc.Metadata.Generation <= oldGeneration {
		doc.Metadata.Generation = oldGeneration + 1
	}
	return true, nil
}

// Managers use the same desired-state contract as team members. The CR name
// and Matrix/storage identity remain separate (default versus manager).
func (d *Deployer) deployManagerRuntimeConfig(ctx context.Context, req ManagerDeployRequest) error {
	spec := v1beta1.WorkerSpec{
		NativeModel: req.Spec.NativeModel, NativeEffort: req.Spec.NativeEffort,
		Runtime: req.Spec.DeploymentRuntime(), Model: req.Spec.Model, ModelProvider: req.Spec.ModelProvider,
		Soul: req.Spec.Soul, Agents: req.Spec.Agents, Skills: req.Spec.Skills,
		ApprovalMode: req.Spec.ApprovalMode, McpServers: req.Spec.McpServers, Package: req.Spec.Package, State: req.Spec.State,
	}
	doc, err := d.memberRuntimeConfigDocument(MemberRuntimeConfigDeployRequest{
		Name: req.Name, RuntimeName: "manager", Role: "manager", Spec: spec,
		PromptSource:  req.PromptSource,
		Observability: req.Observability,
		Generation:    req.Generation, MatrixUserID: req.MatrixUserID,
		PersonalRoomID: req.RoomID, AIGatewayURL: req.AIGatewayURL,
	}, "manager")
	if err != nil {
		return err
	}
	doc.Credentials.MatrixTokenEnv = "AGENTTEAMS_MANAGER_MATRIX_TOKEN"
	doc.Credentials.GatewayKeyEnv = "AGENTTEAMS_MANAGER_GATEWAY_KEY"
	store := d.managerConfig
	if store == nil {
		store = NewManagerConfigStore(ManagerConfigStoreConfig{OSS: d.oss})
	}
	// Read the policy, derive its transport and persist both under the
	// same lock as membership changes.
	return store.putManagerRuntimeConfig(ctx, doc, func(current *memberRuntimeConfigDocument) error {
		return d.projectRuntimeMatrixTransport(ctx, "manager", current, nil)
	})
}

type memberRuntimeConfigDocument struct {
	APIVersion        string                                `json:"apiVersion"`
	Kind              string                                `json:"kind"`
	Metadata          memberRuntimeConfigMetadata           `json:"metadata"`
	Team              *memberRuntimeConfigTeam              `json:"team,omitempty"`
	Member            memberRuntimeConfigMember             `json:"member"`
	Matrix            *memberRuntimeConfigMatrix            `json:"matrix,omitempty"`
	Desired           memberRuntimeConfigDesired            `json:"desired"`
	Storage           memberRuntimeConfigStorage            `json:"storage"`
	AgentIdentityData *memberRuntimeConfigAgentIdentityData `json:"agentIdentityData,omitempty"`
	Credentials       memberRuntimeConfigCredentials        `json:"credentials"`
}

type memberRuntimeConfigMetadata struct {
	Generation int64  `json:"generation,omitempty"`
	UpdatedAt  string `json:"updatedAt"`
}

type memberRuntimeConfigTeam struct {
	ResourceName      string                        `json:"resourceName,omitempty"`
	Name              string                        `json:"name,omitempty"`
	StorageID         string                        `json:"storageId,omitempty"`
	TeamRoomID        string                        `json:"teamRoomId,omitempty"`
	LeaderName        string                        `json:"leaderName,omitempty"`
	LeaderRuntimeName string                        `json:"leaderRuntimeName,omitempty"`
	LeaderDMRoomID    string                        `json:"leaderDmRoomId,omitempty"`
	Admin             *memberRuntimeConfigTeamAdmin `json:"admin,omitempty"`
	Members           []RuntimeConfigTeamMember     `json:"members,omitempty"`
}

type memberRuntimeConfigTeamAdmin struct {
	Name         string `json:"name,omitempty"`
	MatrixUserID string `json:"matrixUserId,omitempty"`
}

type memberRuntimeConfigMember struct {
	Name           string `json:"name,omitempty"`
	RuntimeName    string `json:"runtimeName"`
	Role           string `json:"role,omitempty"`
	Runtime        string `json:"runtime"`
	MatrixUserID   string `json:"matrixUserId,omitempty"`
	PersonalRoomID string `json:"personalRoomId,omitempty"`
}

type memberRuntimeConfigMatrix struct {
	AccessToken string `json:"accessToken,omitempty"`
	// Transport is the Controller-resolved endpoint/policy, independent of
	// native device state. Credentials are resolved through their bindings.
	Transport map[string]any `json:"transport,omitempty"`
}

type memberRuntimeConfigDesired struct {
	NativeModel        string                            `json:"nativeModel,omitempty"`
	NativeEffort       string                            `json:"nativeEffort,omitempty"`
	PromptSource       string                            `json:"promptSource,omitempty"`
	ApprovalMode       string                            `json:"approvalMode,omitempty"`
	Model              *memberRuntimeConfigModel         `json:"model,omitempty"`
	Runtime            *memberRuntimeConfigRuntime       `json:"runtime,omitempty"`
	PI                 *memberRuntimeConfigPI            `json:"pi,omitempty"`
	SubagentModel      *memberRuntimeConfigModel         `json:"subagentModel,omitempty"`
	AgentPackage       *memberRuntimeConfigAgentPackage  `json:"agentPackage,omitempty"`
	InlineConfig       *memberRuntimeConfigInlineConfig  `json:"inlineConfig,omitempty"`
	SkillRegistry      *memberRuntimeConfigSkillRegistry `json:"skillRegistry,omitempty"`
	MCPServers         []v1beta1.MCPServer               `json:"mcpServers,omitempty"`
	ChannelPolicy      *v1beta1.ChannelPolicySpec        `json:"channelPolicy,omitempty"`
	AgentIdentity      *v1beta1.AgentIdentitySpec        `json:"agentIdentity,omitempty"`
	CredentialBindings []v1beta1.CredentialBinding       `json:"credentialBindings,omitempty"`
	Channels           *memberRuntimeConfigChannels      `json:"channels,omitempty"`
	Skills             []string                          `json:"skills,omitempty"`
	State              string                            `json:"state"`
	Heartbeat          *memberRuntimeConfigHeartbeat     `json:"heartbeat,omitempty"`
	AutonomousChecks   *memberRuntimeConfigHeartbeat     `json:"autonomousChecks,omitempty"`
	Observability      *observability.WorkerSettings     `json:"observability,omitempty"`
}

type memberRuntimeConfigHeartbeat struct {
	Enabled bool   `json:"enabled"`
	Every   string `json:"every"`
}

type memberRuntimeConfigModel struct {
	ProviderID string   `json:"providerId"`
	Model      string   `json:"model"`
	GatewayURL string   `json:"gatewayUrl,omitempty"`
	GatewayKey string   `json:"gatewayKey,omitempty"`
	Input      []string `json:"input,omitempty"` // model input modalities, e.g. ["text", "image"]
	// ContextWindow is the optional per-worker model context-window override
	// written by the runtime surface. Pi writes the effective value (this
	// override or CatalogContextWindow) into models.json so compaction and
	// context accounting match the real model.
	ContextWindow int `json:"contextWindow,omitempty"`
	// CatalogContextWindow carries the controller model-catalog default next
	// to the optional ContextWindow override; the Pi entrypoint uses the
	// override when present and otherwise this catalog value.
	CatalogContextWindow int `json:"catalogContextWindow,omitempty"`
	// Reasoning advertises the reasoning capability in models.json. It is nil
	// unless the runtime surface explicitly set it: the controller does not
	// flip it on from the catalog because the gateway must accept the Pi
	// thinking parameters first.
	Reasoning *bool `json:"reasoning,omitempty"`
	// MaxTokens is the output budget consumed by the runtime adapter; it is
	// declared by the runtime surface and must survive reconcile re-renders.
	MaxTokens int `json:"maxTokens,omitempty"`
	// Wire is the model API family declared by the runtime surface. The
	// canonical values are openai-completions / openai-responses; adapters
	// branch on the responses value.
	Wire string `json:"wire,omitempty"`
}

// memberRuntimeConfigRuntime carries DSH runtime limits into runtime.yaml.
type memberRuntimeConfigRuntime struct {
	TurnTimeoutSeconds int `json:"turnTimeoutSeconds,omitempty"`
}

// memberRuntimeConfigPI carries Pi bridge limits and image-consumed native
// settings into runtime.yaml. The bridge reads the limits at startup; mirrors
// to Worker env keep them durable. Settings are merged from the previous
// document by preserveRuntimeNativeFields because the Worker spec has no
// field for them.
type memberRuntimeConfigPI struct {
	MaxRoomProcesses        int                            `json:"maxRoomProcesses,omitempty"`
	IdleReapMinutes         int                            `json:"idleReapMinutes,omitempty"`
	TurnTimeoutSeconds      int                            `json:"turnTimeoutSeconds,omitempty"`
	MirrorIntervalSeconds   int                            `json:"mirrorIntervalSeconds,omitempty"`
	PackageOpTimeoutSeconds int                            `json:"packageOpTimeoutSeconds,omitempty"`
	Settings                *memberRuntimeConfigPISettings `json:"settings,omitempty"`
}

// memberRuntimeConfigPISettings mirrors the managed subset of Pi 1.7.0
// settings.json. Field names are the Pi-native settings keys; pointers keep
// explicit false/0 values distinguishable from "not configured".
type memberRuntimeConfigPISettings struct {
	// DefaultTools is a pointer so the explicit empty list (Pi: disable all
	// built-in tools) survives reconcile re-marshalling; nil means unset.
	DefaultTools         *[]string                        `json:"defaultTools,omitempty"`
	DefaultThinkingLevel string                           `json:"defaultThinkingLevel,omitempty"`
	Compaction           *memberRuntimeConfigPICompaction `json:"compaction,omitempty"`
	Retry                *memberRuntimeConfigPIRetry      `json:"retry,omitempty"`
}

type memberRuntimeConfigPICompaction struct {
	Enabled          *bool `json:"enabled,omitempty"`
	ReserveTokens    *int  `json:"reserveTokens,omitempty"`
	KeepRecentTokens *int  `json:"keepRecentTokens,omitempty"`
}

type memberRuntimeConfigPIRetry struct {
	Enabled     *bool `json:"enabled,omitempty"`
	MaxRetries  *int  `json:"maxRetries,omitempty"`
	BaseDelayMs *int  `json:"baseDelayMs,omitempty"`
}

type memberRuntimeConfigAgentPackage struct {
	Ref string `json:"ref"`
}

type memberRuntimeConfigInlineConfig struct {
	Identity string `json:"identity,omitempty"`
	Soul     string `json:"soul,omitempty"`
	Agents   string `json:"agents,omitempty"`
}

type memberRuntimeConfigSkillRegistry struct {
	Provider string `json:"provider,omitempty"`
	URL      string `json:"url,omitempty"`
	AuthType string `json:"authType,omitempty"`
}

type memberRuntimeConfigChannels struct {
	DingTalk *memberRuntimeConfigDingTalkChannel `json:"dingtalk,omitempty"`
	Matrix   *memberRuntimeConfigMatrixChannel   `json:"matrix,omitempty"`
}

type memberRuntimeConfigMatrixChannel struct {
	FilterThinking     bool `json:"filter_thinking"`
	FilterToolMessages bool `json:"filter_tool_messages"`
}

type memberRuntimeConfigDingTalkChannel struct {
	Enabled            bool   `json:"enabled"`
	ClientID           string `json:"client_id,omitempty"`
	ClientSecret       string `json:"client_secret,omitempty"`
	RobotCode          string `json:"robot_code,omitempty"`
	FilterThinking     bool   `json:"filter_thinking"`
	FilterToolMessages bool   `json:"filter_tool_messages"`
	StreamingEnabled   bool   `json:"streaming_enabled"`
	MessageType        string `json:"message_type,omitempty"`
	CardTemplateID     string `json:"card_template_id,omitempty"`
	CardTemplateKey    string `json:"card_template_key,omitempty"`
	CardAutoLayout     bool   `json:"card_auto_layout"`
}

type memberRuntimeConfigStorage struct {
	Provider           string `json:"provider,omitempty"`
	Bucket             string `json:"bucket,omitempty"`
	Endpoint           string `json:"endpoint,omitempty"`
	TeamPrefix         string `json:"teamPrefix,omitempty"`
	SharedPrefix       string `json:"sharedPrefix"`
	GlobalSharedPrefix string `json:"globalSharedPrefix"`
	MemberPrefix       string `json:"memberPrefix"`
}

type memberRuntimeConfigAgentIdentityData struct {
	Endpoint string `json:"endpoint,omitempty"`
}

type memberRuntimeConfigCredentials struct {
	MatrixTokenEnv          string `json:"matrixTokenEnv"`
	GatewayKeyEnv           string `json:"gatewayKeyEnv"`
	TraceHeadersEnv         string `json:"traceHeadersEnv,omitempty"`
	StorageAccessKeyEnv     string `json:"storageAccessKeyEnv"`
	StorageSecretKeyEnv     string `json:"storageSecretKeyEnv"`
	ServiceAccountTokenPath string `json:"serviceAccountTokenPath"`
}

// DeployMemberRuntimeConfig writes the controller-to-runtime desired-state
// snapshot consumed by managed worker runtimes such as QwenPaw.
func (d *Deployer) DeployMemberRuntimeConfig(ctx context.Context, req MemberRuntimeConfigDeployRequest) error {
	if d.oss == nil {
		return fmt.Errorf("OSS client is required to deploy runtime config")
	}
	runtimeName := strings.TrimSpace(req.RuntimeName)
	if runtimeName == "" {
		runtimeName = strings.TrimSpace(req.Name)
	}
	if runtimeName == "" {
		return fmt.Errorf("runtimeName is required")
	}
	if req.PromptSource != v1beta1.PromptSourceWorkspace {
		d.legacyPromptMu.Lock()
		defer d.legacyPromptMu.Unlock()
		if fenced, err := d.legacyPromptFenced(ctx, runtimeName); fenced || err != nil {
			return err
		}
	}
	if err := validateRuntimeCredentialContract(req.Spec); err != nil {
		return err
	}

	doc, err := d.memberRuntimeConfigDocument(req, runtimeName)
	if err != nil {
		return err
	}
	if doc.Team == nil && !req.DropTeamContext {
		d.preserveExistingRuntimeTeamContext(ctx, runtimeName, &doc)
	}
	if err := d.projectRuntimeMatrixTransport(ctx, runtimeName, &doc, req.MatrixAllowLists); err != nil {
		return err
	}
	changed, err := preserveRuntimeConfigGeneration(ctx, d.oss, memberRuntimeConfigObjectKey(runtimeName), &doc)
	if err != nil {
		return fmt.Errorf("read runtime config generation: %w", err)
	}
	if changed {
		payload, err := yaml.Marshal(doc)
		if err != nil {
			return fmt.Errorf("marshal runtime config: %w", err)
		}
		key := memberRuntimeConfigObjectKey(runtimeName)
		if err := d.oss.PutObject(ctx, key, payload); err != nil {
			return fmt.Errorf("write runtime config: %w", err)
		}
	}
	// Governance files are separate objects from runtime.yaml. Seed them even
	// when the runtime projection is unchanged: an existing Worker that predates
	// T-54 C3 has no SOUL.md/AGENTS.md/HEARTBEAT.md, and a Team reconcile must be
	// able to catch it up without a runtime-config version bump. Seeds are
	// create-only / marker-merged, so a steady-state pass writes nothing new.
	d.seedMemberGovernance(ctx, req, runtimeName)
	return nil
}

// MergeMemberRuntimeTeamContext updates only the team-facing part of an
// existing runtime.yaml. It is used for remote-managed local workers whose
// WorkerReconciler owns sensitive runtime fields such as matrix tokens and
// gateway keys.
func (d *Deployer) MergeMemberRuntimeTeamContext(ctx context.Context, req MemberRuntimeConfigDeployRequest) error {
	if d.oss == nil {
		return fmt.Errorf("OSS client is required to deploy runtime config")
	}
	runtimeName := strings.TrimSpace(req.RuntimeName)
	if runtimeName == "" {
		runtimeName = strings.TrimSpace(req.Name)
	}
	if runtimeName == "" {
		return fmt.Errorf("runtimeName is required")
	}

	key := memberRuntimeConfigObjectKey(runtimeName)
	existingPayload, err := d.oss.GetObject(ctx, key)
	if err != nil {
		return fmt.Errorf("read runtime config: %w", err)
	}
	var doc memberRuntimeConfigDocument
	if err := yaml.Unmarshal(existingPayload, &doc); err != nil {
		return fmt.Errorf("unmarshal runtime config: %w", err)
	}
	if doc.APIVersion == "" {
		doc.APIVersion = "agentteams.io/v1beta1"
	}
	if doc.Kind == "" {
		doc.Kind = memberRuntimeConfigKind
	}
	if req.Generation != 0 {
		doc.Metadata.Generation = req.Generation
	}
	doc.Metadata.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if req.Name != "" {
		doc.Member.Name = req.Name
	}
	doc.Member.RuntimeName = runtimeName
	if req.Role != "" {
		doc.Member.Role = req.Role
	}
	if req.MatrixUserID != "" {
		doc.Member.MatrixUserID = req.MatrixUserID
	}
	if req.PersonalRoomID != "" {
		doc.Member.PersonalRoomID = req.PersonalRoomID
	}
	applyRuntimeTeamContext(&doc, req)
	if err := d.projectRuntimeMatrixTransport(ctx, runtimeName, &doc, req.MatrixAllowLists); err != nil {
		return err
	}
	changed, err := preserveRuntimeConfigGeneration(ctx, d.oss, key, &doc)
	if err != nil {
		return fmt.Errorf("read runtime config generation: %w", err)
	}
	if !changed {
		return nil // Effective content unchanged: no rewrite, no version bump, no storage churn.
	}

	payload, err := yaml.Marshal(doc)
	if err != nil {
		return fmt.Errorf("marshal runtime config: %w", err)
	}
	if err := d.oss.PutObject(ctx, key, payload); err != nil {
		return fmt.Errorf("write runtime config: %w", err)
	}
	return nil
}

func (d *Deployer) projectRuntimeMatrixTransport(ctx context.Context, name string, doc *memberRuntimeConfigDocument, policy *RuntimeMatrixAllowLists) error {
	var config struct {
		Channels struct {
			Matrix map[string]any `json:"matrix"`
		} `json:"channels"`
		Messages struct {
			GroupChat struct {
				HistoryLimit *int `json:"historyLimit"`
			} `json:"groupChat"`
		} `json:"messages"`
	}
	if backend.UsesMemberRuntimeConfig(doc.Member.Runtime) && d.agentConfig != nil {
		// A fresh YAML-native Worker has no OpenClaw file. Generate its
		// transport from the same Controller settings as file-based Workers.
		channel := d.agentConfig.WorkerMatrixChannel(agentconfig.WorkerConfigRequest{
			WorkerName: name, PersonalRoomID: doc.Member.PersonalRoomID,
			ChannelPolicy: workerChannelPolicy(doc.Desired.ChannelPolicy),
		})
		if policy != nil {
			channel["groupAllowFrom"] = append([]string{}, policy.GroupAllowFrom...)
			channel["dm"].(map[string]any)["allowFrom"] = append([]string{}, policy.DMAllowFrom...)
		} else if doc.Team != nil && doc.Matrix != nil && doc.Matrix.Transport != nil {
			// A standalone reconcile may preserve the Team controller's last
			// document. Its Team membership and resolved allowlists stay together.
			for _, key := range []string{"groupAllowFrom", "dm"} {
				if previous, ok := doc.Matrix.Transport[key]; ok {
					channel[key] = previous
				}
			}
		}
		config.Channels.Matrix = channel
	} else {
		// File-based Workers can also carry Human grants and operator-owned
		// entries in their existing Worker-level compatibility projection.
		body, err := d.oss.GetObject(ctx, "agents/"+name+"/openclaw.json")
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read Worker Matrix projection: %w", err)
		}
		if err := json.Unmarshal(body, &config); err != nil {
			return fmt.Errorf("decode Worker Matrix projection: %w", err)
		}
	}
	if config.Channels.Matrix == nil {
		return nil
	}
	transport := map[string]any{}
	for _, key := range []string{"homeserver", "encryption", "groupPolicy", "groupAllowFrom", "requireMention", "freeResponseRooms", "autoThread", "dmMentionThreads", "historyLimit"} {
		if value, ok := config.Channels.Matrix[key]; ok {
			transport[key] = value
		}
	}
	if dm, ok := config.Channels.Matrix["dm"].(map[string]any); ok {
		policy := map[string]any{}
		for _, key := range []string{"policy", "allowFrom"} {
			if value, ok := dm[key]; ok {
				policy[key] = value
			}
		}
		transport["dm"] = policy
	}
	if _, ok := transport["historyLimit"]; !ok && config.Messages.GroupChat.HistoryLimit != nil {
		transport["historyLimit"] = *config.Messages.GroupChat.HistoryLimit
	}
	if len(transport) != 0 {
		if doc.Matrix == nil {
			doc.Matrix = &memberRuntimeConfigMatrix{}
		}
		doc.Matrix.Transport = transport
		// QwenPaw derives its own default allowlist from the role, including
		// @manager for standalone Workers and Leaders. Project the actual
		// account through its channel policy without changing the Worker CR.
		if doc.Member.Runtime == backend.RuntimeQwenPaw && doc.Member.Role != "manager" &&
			d.agentConfig.ManagerLocalpart() == "teami" && (doc.Team == nil || doc.Member.Role == "team_leader" || doc.Member.Role == "leader") {
			access := doc.Desired.ChannelPolicy.DeepCopy()
			if access == nil {
				access = &v1beta1.ChannelPolicySpec{}
			}
			access.GroupAllowExtra = appendUniqueStrings(access.GroupAllowExtra, "teami")
			access.DmAllowExtra = appendUniqueStrings(access.DmAllowExtra, "teami")
			access.GroupDenyExtra = appendUniqueStrings(access.GroupDenyExtra, "manager")
			access.DmDenyExtra = appendUniqueStrings(access.DmDenyExtra, "manager")
			doc.Desired.ChannelPolicy = access
		}
	}
	return nil
}

func (d *Deployer) memberRuntimeConfigDocument(req MemberRuntimeConfigDeployRequest, runtimeName string) (memberRuntimeConfigDocument, error) {
	runtime := strings.TrimSpace(req.Runtime)
	if runtime == "" {
		runtime = req.Spec.DeploymentRuntime()
	}
	if runtime == "" {
		runtime = backend.ResolveRuntime("", "")
	}
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = "worker"
	}

	desired := memberRuntimeConfigDesired{
		ApprovalMode:       req.Spec.ApprovalMode,
		MCPServers:         req.Spec.McpServers,
		ChannelPolicy:      req.Spec.ChannelPolicy,
		AgentIdentity:      runtimeAgentIdentity(req.Spec),
		CredentialBindings: copyCredentialBindings(req.Spec.CredentialBindings),
		Skills:             runtimeSkillNames(req.Spec),
		State:              req.Spec.DesiredState(),
		Observability:      req.Observability,
	}
	if role != "manager" {
		heartbeat := agentconfig.ResolveLLMHeartbeat(req.Spec.LlmHeartbeatEnabled, req.Heartbeat)
		desired.Heartbeat = &memberRuntimeConfigHeartbeat{Enabled: heartbeat.Enabled, Every: heartbeat.Every}
		desired.AutonomousChecks = desired.Heartbeat
	}
	if backend.IsSubscription(runtime) {
		desired.NativeModel, desired.NativeEffort = req.Spec.NativeModel, req.Spec.NativeEffort
	}
	if backend.BrowserSubscription(runtime) {
		model := req.Spec.NativeModel
		if model == "" {
			model = "gpt-6.3-astra"
		}
		desired.Model = &memberRuntimeConfigModel{ProviderID: "agentteams-gateway", Model: model, GatewayURL: "http://127.0.0.1:16487/v1", Input: d.agentConfig.ResolveModelInput(model)}
	}
	if !backend.IsSubscription(runtime) && req.Spec.Model != "" && !isNativeConfigModel(req.Spec.Model) {
		gatewayURL := strings.TrimSpace(req.AIGatewayURL)
		if gatewayURL == "" {
			gatewayURL = d.runtimeProjection.AIGatewayURL
		}
		desired.Model = &memberRuntimeConfigModel{
			ProviderID: providerIDFromSpec(req.Spec.ModelProvider),
			Model:      req.Spec.Model,
			GatewayURL: gatewayURL,
			GatewayKey: strings.TrimSpace(req.GatewayKey),
			Input:      d.agentConfig.ResolveModelInput(req.Spec.Model),
		}
		if maxTokens := runtimeEnvInt(req.Spec.Env, "AGENTTEAMS_MODEL_MAX_TOKENS"); maxTokens > 0 {
			desired.Model.MaxTokens = maxTokens
		}
		if runtime == backend.RuntimeDeepSeekHarness {
			if rawWire := strings.TrimSpace(req.Spec.Env["DSH_MODEL_API"]); rawWire != "" {
				desired.Model.Wire = normalizeDSHWire(rawWire)
			}
		}
		if runtime == backend.RuntimePI {
			// v8: models.json capability metadata. The context window default
			// comes from the controller model catalog; an explicit surface
			// override in the stored document wins and is preserved across
			// reconciles. The wire and output budget are mirrored into Worker
			// env by member_config.go so a reconcile cannot drop them.
			if spec := d.agentConfig.ResolveModelSpec(req.Spec.Model); spec.ContextWindow > 0 {
				desired.Model.CatalogContextWindow = spec.ContextWindow
			}
			if desired.Model.MaxTokens == 0 {
				desired.Model.MaxTokens = runtimeconfig.DefaultModelMaxTokens
			}
			if rawWire := strings.TrimSpace(req.Spec.Env["AGENTTEAMS_PI_MODEL_WIRE"]); rawWire != "" {
				desired.Model.Wire = normalizeDSHWire(rawWire)
			} else {
				desired.Model.Wire = runtimeconfig.DefaultModelWire
			}
		}
	}
	if runtime == backend.RuntimeDeepSeekHarness {
		if timeout := runtimeEnvInt(req.Spec.Env, "AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS"); timeout > 0 {
			desired.Runtime = &memberRuntimeConfigRuntime{TurnTimeoutSeconds: timeout}
		}
	}
	if runtime == backend.RuntimePI {
		pi := &memberRuntimeConfigPI{
			MaxRoomProcesses:        runtimeEnvInt(req.Spec.Env, "AGENTTEAMS_PI_MAX_ROOM_PROCESSES"),
			IdleReapMinutes:         runtimeEnvInt(req.Spec.Env, "AGENTTEAMS_PI_IDLE_REAP_MINUTES"),
			TurnTimeoutSeconds:      runtimeEnvInt(req.Spec.Env, "AGENTTEAMS_PI_TURN_TIMEOUT_SECONDS"),
			MirrorIntervalSeconds:   runtimeEnvInt(req.Spec.Env, "AGENTTEAMS_PI_MIRROR_INTERVAL_SECONDS"),
			PackageOpTimeoutSeconds: runtimeEnvInt(req.Spec.Env, "AGENTTEAMS_PI_PACKAGE_OP_TIMEOUT_SECONDS"),
		}
		if pi.MaxRoomProcesses > 0 || pi.IdleReapMinutes > 0 || pi.TurnTimeoutSeconds > 0 || pi.MirrorIntervalSeconds > 0 || pi.PackageOpTimeoutSeconds > 0 {
			desired.PI = pi
		}
	}
	// Subagent model: callers pass the resolved value (worker value wins
	// over the team default). Mirrors the openclaw.json projection so
	// runtimes that consume this document apply the override at
	// startup/recreation, not only through the controller hot apply.
	if !backend.IsSubscription(runtime) && req.SubagentModel != "" {
		desired.SubagentModel = &memberRuntimeConfigModel{
			ProviderID: providerIDFromSpec(req.Spec.ModelProvider),
			Model:      req.SubagentModel,
			Input:      d.agentConfig.ResolveModelInput(req.SubagentModel),
		}
	}
	if req.Spec.Package != "" {
		desired.AgentPackage = &memberRuntimeConfigAgentPackage{Ref: req.Spec.Package}
	}
	if backend.SupportsWorkspacePrompt(runtime) && req.PromptSource == v1beta1.PromptSourceWorkspace {
		desired.PromptSource = v1beta1.PromptSourceWorkspace
	} else if req.Spec.Identity != "" || req.Spec.Soul != "" || req.Spec.Agents != "" {
		desired.InlineConfig = &memberRuntimeConfigInlineConfig{
			Identity: req.Spec.Identity,
			Soul:     req.Spec.Soul,
			Agents:   req.Spec.Agents,
		}
	}
	if req.SkillRegistryURL != "" || req.SkillRegistryAuthType != "" {
		desired.SkillRegistry = &memberRuntimeConfigSkillRegistry{
			Provider: "nacos",
			URL:      req.SkillRegistryURL,
			AuthType: req.SkillRegistryAuthType,
		}
	}
	channels, err := memberRuntimeConfigChannelsFromSpec(req.Spec)
	if err != nil {
		return memberRuntimeConfigDocument{}, err
	}
	desired.Channels = channels

	doc := memberRuntimeConfigDocument{
		APIVersion: "agentteams.io/v1beta1",
		Kind:       memberRuntimeConfigKind,
		Metadata: memberRuntimeConfigMetadata{
			Generation: req.Generation,
			UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
		},
		Member: memberRuntimeConfigMember{
			Name:           req.Name,
			RuntimeName:    runtimeName,
			Role:           role,
			Runtime:        WorkerHarnessRuntime(runtime),
			MatrixUserID:   req.MatrixUserID,
			PersonalRoomID: req.PersonalRoomID,
		},
		Desired: desired,
		Storage: memberRuntimeConfigStorage{
			Provider:           d.runtimeProjection.StorageProvider,
			Bucket:             d.runtimeProjection.StorageBucket,
			Endpoint:           d.runtimeProjection.StorageEndpoint,
			SharedPrefix:       "shared",
			GlobalSharedPrefix: "shared",
			MemberPrefix:       "agents/" + runtimeName,
		},
		AgentIdentityData: runtimeAgentIdentityData(req.Spec, d.runtimeProjection),
		Credentials: memberRuntimeConfigCredentials{
			MatrixTokenEnv:          "AGENTTEAMS_WORKER_MATRIX_TOKEN",
			GatewayKeyEnv:           "AGENTTEAMS_WORKER_GATEWAY_KEY",
			TraceHeadersEnv:         "OTEL_EXPORTER_OTLP_HEADERS",
			StorageAccessKeyEnv:     "AGENTTEAMS_FS_ACCESS_KEY",
			StorageSecretKeyEnv:     "AGENTTEAMS_FS_SECRET_KEY",
			ServiceAccountTokenPath: "/var/run/secrets/agentteams/token",
		},
	}
	if req.MatrixAccessToken != "" {
		doc.Matrix = &memberRuntimeConfigMatrix{AccessToken: req.MatrixAccessToken}
	}

	applyRuntimeTeamContext(&doc, req)

	return doc, nil
}

func runtimeSkillNames(spec v1beta1.WorkerSpec) []string {
	seen := make(map[string]struct{})
	var names []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for _, name := range spec.Skills {
		add(name)
	}
	for _, source := range spec.RemoteSkills {
		for _, skill := range source.Skills {
			add(skill.Name)
		}
	}
	return names
}

func isNativeConfigModel(model string) bool {
	return strings.EqualFold(strings.TrimSpace(model), nativeConfigModel)
}

// providerIDFromSpec returns the runtime provider id projected into the
// member's runtime config. It is intentionally independent of the gateway
// provider name: spec.modelProvider is resolved by the controller for the AI
// route and gateway URL, but the runtime always uses the non-built-in gateway
// provider entry. This keeps arbitrary gateway provider names (including
// names that match QwenPaw built-ins) from leaking into the runtime.
func providerIDFromSpec(_ string) string {
	return runtimeGatewayProviderID
}

func memberRuntimeConfigChannelsFromSpec(spec v1beta1.WorkerSpec) (*memberRuntimeConfigChannels, error) {
	if spec.Channels == nil {
		return nil, nil
	}
	channels := &memberRuntimeConfigChannels{}
	if spec.Channels.DingTalk != nil {
		dingtalk, err := memberRuntimeConfigDingTalkFromSpec(spec.Channels.DingTalk)
		if err != nil {
			return nil, err
		}
		channels.DingTalk = dingtalk
	}
	if spec.Channels.Matrix != nil {
		channels.Matrix = memberRuntimeConfigMatrixFromSpec(spec.Channels.Matrix)
	}
	if channels.DingTalk == nil && channels.Matrix == nil {
		return nil, nil
	}
	return channels, nil
}

func memberRuntimeConfigMatrixFromSpec(spec *v1beta1.MatrixChannelSpec) *memberRuntimeConfigMatrixChannel {
	return &memberRuntimeConfigMatrixChannel{
		FilterThinking:     !spec.ShowThinking,
		FilterToolMessages: !spec.ShowToolCalls,
	}
}

func memberRuntimeConfigDingTalkFromSpec(spec *v1beta1.DingTalkChannelSpec) (*memberRuntimeConfigDingTalkChannel, error) {
	enabled := false
	if spec.Enabled != nil {
		enabled = *spec.Enabled
	}
	if !enabled {
		return &memberRuntimeConfigDingTalkChannel{Enabled: false}, nil
	}

	clientID := strings.TrimSpace(spec.ClientID)
	if clientID == "" {
		return nil, fmt.Errorf("channels.dingtalk.clientId is required when enabled")
	}
	clientSecret := strings.TrimSpace(spec.ClientSecret)
	if clientSecret == "" {
		return nil, fmt.Errorf("channels.dingtalk.clientSecret is required when enabled")
	}
	messageType := strings.TrimSpace(spec.MessageType)
	if messageType == "" {
		messageType = "markdown"
	}
	if messageType != "markdown" && messageType != "card" {
		return nil, fmt.Errorf("channels.dingtalk.messageType must be markdown or card")
	}
	cardTemplateID := strings.TrimSpace(spec.CardTemplateID)
	if messageType == "card" && cardTemplateID == "" {
		return nil, fmt.Errorf("channels.dingtalk.cardTemplateId is required when messageType is card")
	}

	return &memberRuntimeConfigDingTalkChannel{
		Enabled:            true,
		ClientID:           clientID,
		ClientSecret:       clientSecret,
		RobotCode:          strings.TrimSpace(spec.RobotCode),
		FilterThinking:     !spec.ShowThinking,
		FilterToolMessages: !spec.ShowToolCalls,
		StreamingEnabled:   spec.StreamingEnabled,
		MessageType:        messageType,
		CardTemplateID:     cardTemplateID,
		CardTemplateKey:    "content",
		CardAutoLayout:     false,
	}, nil
}

func validateRuntimeCredentialContract(spec v1beta1.WorkerSpec) error {
	if len(spec.CredentialBindings) == 0 {
		return nil
	}
	if spec.AgentIdentity == nil || strings.TrimSpace(spec.AgentIdentity.WorkloadIdentityName) == "" {
		return fmt.Errorf("agentIdentity.workloadIdentityName is required when credentialBindings are set")
	}
	return nil
}

func runtimeAgentIdentity(spec v1beta1.WorkerSpec) *v1beta1.AgentIdentitySpec {
	if spec.AgentIdentity == nil {
		return nil
	}
	name := strings.TrimSpace(spec.AgentIdentity.WorkloadIdentityName)
	if name == "" {
		return nil
	}
	return &v1beta1.AgentIdentitySpec{WorkloadIdentityName: name}
}

func runtimeAgentIdentityData(spec v1beta1.WorkerSpec, projection RuntimeProjectionConfig) *memberRuntimeConfigAgentIdentityData {
	if len(spec.CredentialBindings) == 0 {
		return nil
	}
	endpoint := strings.TrimSpace(projection.AgentIdentityDataEndpoint)
	if endpoint == "" {
		return nil
	}
	return &memberRuntimeConfigAgentIdentityData{Endpoint: endpoint}
}

func copyCredentialBindings(in []v1beta1.CredentialBinding) []v1beta1.CredentialBinding {
	if len(in) == 0 {
		return nil
	}
	out := make([]v1beta1.CredentialBinding, len(in))
	for i := range in {
		in[i].DeepCopyInto(&out[i])
	}
	return out
}

func applyRuntimeTeamContext(doc *memberRuntimeConfigDocument, req MemberRuntimeConfigDeployRequest) {
	if doc == nil {
		return
	}
	if req.TeamName == "" && req.TeamResourceName == "" && req.TeamRoomID == "" && req.LeaderRuntimeName == "" && req.LeaderDMRoomID == "" && req.TeamAdminName == "" && req.TeamAdminMatrixID == "" && len(req.TeamMembers) == 0 {
		return
	}
	doc.Team = &memberRuntimeConfigTeam{
		Name:              req.TeamName,
		ResourceName:      req.TeamResourceName,
		StorageID:         req.TeamName,
		TeamRoomID:        req.TeamRoomID,
		LeaderName:        req.LeaderName,
		LeaderRuntimeName: req.LeaderRuntimeName,
		LeaderDMRoomID:    req.LeaderDMRoomID,
		Members:           req.TeamMembers,
	}
	if doc.Team.LeaderName == "" {
		doc.Team.LeaderName = req.LeaderRuntimeName
	}
	if req.TeamAdminName != "" || req.TeamAdminMatrixID != "" {
		doc.Team.Admin = &memberRuntimeConfigTeamAdmin{
			Name:         req.TeamAdminName,
			MatrixUserID: req.TeamAdminMatrixID,
		}
	}
	if req.TeamName != "" {
		doc.Storage.TeamPrefix = "teams/" + req.TeamName
		doc.Storage.SharedPrefix = "teams/" + req.TeamName + "/shared"
	}
}

func (d *Deployer) preserveExistingRuntimeTeamContext(ctx context.Context, runtimeName string, doc *memberRuntimeConfigDocument) {
	if d.oss == nil || doc == nil {
		return
	}
	existingPayload, err := d.oss.GetObject(ctx, memberRuntimeConfigObjectKey(runtimeName))
	if err != nil || len(existingPayload) == 0 {
		return
	}
	var existing memberRuntimeConfigDocument
	if err := yaml.Unmarshal(existingPayload, &existing); err != nil || existing.Team == nil {
		return
	}
	doc.Team = existing.Team
	if existing.Matrix != nil && existing.Matrix.Transport != nil && backend.UsesMemberRuntimeConfig(doc.Member.Runtime) {
		if doc.Matrix == nil {
			doc.Matrix = &memberRuntimeConfigMatrix{}
		}
		doc.Matrix.Transport = existing.Matrix.Transport
	}
	if existing.Member.Role != "" {
		doc.Member.Role = existing.Member.Role
	}
	if existing.Storage.TeamPrefix != "" {
		doc.Storage.TeamPrefix = existing.Storage.TeamPrefix
	}
	if existing.Storage.SharedPrefix != "" {
		doc.Storage.SharedPrefix = existing.Storage.SharedPrefix
	}
}

func WorkerHarnessRuntime(runtime string) string {
	switch runtime {
	case backend.RuntimeQwenChatGPT:
		return backend.RuntimeQwenPaw
	case backend.RuntimeQoderSubscription:
		return backend.RuntimeQoder
	case backend.RuntimeDSHChatGPT:
		return backend.RuntimeDeepSeekHarness
	}
	return runtime
}
