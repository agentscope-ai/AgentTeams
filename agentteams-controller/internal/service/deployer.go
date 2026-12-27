package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credprovider"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/executor"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/observability"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/skillscan"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// --- Request types ---

// WorkerDeployRequest describes a worker config deployment (create or update).
type WorkerDeployRequest struct {
	// ReconcileChannelPolicy reconciles controller-owned Human entries in
	// standalone allowlists while preserving independently configured entries.
	// Team-owned overlays retain the existing preservation behavior.
	HumanMatrixIDs         []string
	ReconcileChannelPolicy bool
	Name                   string
	PersonalRoomID         string
	Spec                   v1beta1.WorkerSpec
	PromptSource           string
	// SubagentModel is the resolved subagent model for this worker
	// (explicit spec value or the team default, resolved by the caller).
	// Non-empty values take precedence over Spec.SubagentModel.
	SubagentModel  string
	Role           string // "standalone" | "team_leader" | "worker"
	TeamName       string
	TeamLeaderName string
	TeamRoomID     string
	LeaderDMRoomID string
	TeamMembers    []RuntimeConfigTeamMember

	// From provisioning
	MatrixToken    string
	GatewayKey     string
	MatrixPassword string

	// AIGatewayURL overrides the cluster-wide AI Gateway URL when modelProvider is set.
	AIGatewayURL string

	// MCP servers declared in spec.mcpServers. The deployer translates this into
	// config/mcporter.json and injects Authorization: Bearer <GatewayKey>.
	McpServers []v1beta1.MCPServer

	TeamAdminMatrixID  string
	TeamCoordinatorIDs []string

	// Heartbeat config from Team CR leader spec (nil for non-leader workers)
	Heartbeat *agentconfig.HeartbeatConfig

	IsUpdate bool
}

type WorkerDepsPrepareRequest struct {
	WorkerName   string
	TokenSubPath string
	EnvSubPath   string
	DataSubPath  string
	Storage      oss.StorageClient
	Token        string
	Env          map[string]string
	UseToken     bool
	UseEnv       bool
}

// RuntimeProjectionConfig holds non-secret cluster facts projected into
// runtime.yaml for managed runtimes such as QwenPaw.
type RuntimeProjectionConfig struct {
	StorageProvider           string
	StorageBucket             string
	StorageEndpoint           string
	AIGatewayURL              string
	AgentIdentityDataEndpoint string
}

// MemberRuntimeConfigDeployRequest describes one runtime.yaml projection.
// RuntimeName, not Name, is the object-storage member key.
type MemberRuntimeConfigDeployRequest struct {
	Name         string
	RuntimeName  string
	Runtime      string
	Role         string
	Generation   int64
	Spec         v1beta1.WorkerSpec
	PromptSource string

	// SubagentModel is the resolved subagent model for this member (an
	// explicit Worker value wins over the team-wide default; callers pass
	// the merged result). Empty means no subagent override is declared and
	// the runtime keeps its current/unset setting.
	SubagentModel string
	Heartbeat     *agentconfig.HeartbeatConfig
	Observability *observability.WorkerSettings

	MatrixUserID   string
	PersonalRoomID string
	// MatrixAccessToken is projected only for remote-managed local runtimes.
	MatrixAccessToken string

	// GatewayKey is the worker's gateway API key projected only for
	// remote-managed local runtimes.
	GatewayKey string
	// AIGatewayURL overrides the cluster-wide AI Gateway URL when modelProvider is set.
	AIGatewayURL string
	// Skill registry facts are projected for runtime-local skill discovery.
	SkillRegistryURL      string
	SkillRegistryAuthType string

	TeamName           string // Existing display/storage name; not the Team API key.
	TeamResourceName   string // Team metadata.name for API lookups.
	TeamRoomID         string
	LeaderName         string
	LeaderRuntimeName  string
	LeaderDMRoomID     string
	TeamAdminName      string
	TeamAdminMatrixID  string
	TeamCoordinatorIDs []string
	TeamMembers        []RuntimeConfigTeamMember
	MatrixAllowLists   *RuntimeMatrixAllowLists

	// DropTeamContext forces a standalone runtime.yaml even when an older
	// team-scoped runtime.yaml exists for the same runtime name.
	DropTeamContext bool
}

// RuntimeMatrixAllowLists holds the resolved Team policy for one Worker.
type RuntimeMatrixAllowLists struct {
	GroupAllowFrom []string
	DMAllowFrom    []string
}

// RuntimeConfigTeamMember is a non-secret roster entry projected into
// runtime.yaml for worker runtimes that need live team facts.
type RuntimeConfigTeamMember struct {
	Name        string `json:"name,omitempty"`
	RuntimeName string `json:"runtimeName,omitempty"`
	Role        string `json:"role,omitempty"`
	// Kind is "external" for an externally managed, container-less team
	// member. Empty means a platform worker (backwards-compatible default).
	Kind string `json:"kind,omitempty"`
	// OwnerHuman names the Human CR that owns an external member. Empty for
	// platform workers.
	OwnerHuman     string `json:"ownerHuman,omitempty"`
	MatrixUserID   string `json:"matrixUserId,omitempty"`
	PersonalRoomID string `json:"personalRoomId,omitempty"`
}

// CoordinationDeployRequest describes coordination context injection for a team leader.
type CoordinationDeployRequest struct {
	LeaderName         string
	Role               string
	TeamName           string
	TeamRoomID         string
	LeaderDMRoomID     string
	HeartbeatEvery     string
	WorkerIdleTimeout  string
	TeamWorkers        []TeamWorkerEntry
	TeamAdminID        string
	TeamCoordinatorIDs []string
	LeaderSoul         string // from the referenced leader Worker's spec.soul; used as seed if non-empty
	PromptSource       string
}

// TeamWorkerEntry carries worker name + room ID for coordination context rendering.
type TeamWorkerEntry struct {
	Name   string
	RoomID string
}

// WorkerCoordinationRequest describes coordination context injection for a team member worker.
type WorkerCoordinationRequest struct {
	WorkerName         string
	TeamName           string
	TeamLeaderName     string
	TeamAdminID        string
	TeamCoordinatorIDs []string
	PromptSource       string
}

// InjectHeartbeatRequest describes heartbeat config injection into a leader's openclaw.json.
type InjectHeartbeatRequest struct {
	WorkerName string
	Runtime    string
	Enabled    bool
	Every      string // e.g. "30m"
}

// InjectChannelPolicyRequest describes a channel-policy override applied to a
// member worker's openclaw.json. Used by TeamReconciler in the Team-reference flow
// to switch a Worker's Matrix allow-list from [manager, admin] (standalone
// default produced by WorkerReconciler) to the role-aware Team allow-list.
// Reset back to manager-mode on team deletion.
type InjectChannelPolicyRequest struct {
	WorkerName     string
	GroupAllowFrom []string
	DMAllowFrom    []string
}

// SyncTeamLeaderAssetsRequest describes the role-specific, non-credential
// assets that must be overlaid when a standalone Worker is attached as a Team
// Leader in the Team-reference Team path.
type SyncTeamLeaderAssetsRequest struct {
	WorkerName   string
	Runtime      string
	PromptSource string
}

// --- Deployer ---

// DeployerConfig holds configuration for constructing a Deployer.
type DeployerConfig struct {
	AgentConfig    *agentconfig.Generator
	OSS            oss.StorageClient
	Executor       *executor.Shell
	Packages       *executor.PackageResolver
	ManagerConfig  *ManagerConfigStore
	AgentFSDir     string // embedded: /root/agentteams-fs/agents
	WorkerAgentDir string // source for builtin agent files
	MatrixDomain   string

	RuntimeProjection RuntimeProjectionConfig

	// NacosCredClient is used when remoteSkills use sts-agentteams (see CRD authType).
	NacosCredClient credprovider.Client

	// SkillScanner runs scan ② for team-layer skill materialization.
	SkillScanner skillscan.SkillScanner
}

// Deployer orchestrates configuration deployment for workers: package resolution,
// inline config writes, openclaw.json generation, AGENTS.md merging, skill pushing,
// and OSS synchronization.
type Deployer struct {
	agentConfig       *agentconfig.Generator
	oss               oss.StorageClient
	executor          *executor.Shell
	packages          *executor.PackageResolver
	managerConfig     *ManagerConfigStore
	agentFSDir        string
	workerAgentDir    string
	matrixDomain      string
	runtimeProjection RuntimeProjectionConfig
	nacosCredClient   credprovider.Client
	// skillScanner runs scan ② (assign-time content scan, mandatory) for
	// team-layer skills. nil → every team-skill materialization is refused
	// (fail closed, surfaced as a Worker warning).
	skillScanner   skillscan.SkillScanner
	legacyPromptMu sync.Mutex
	// governanceMu serializes controller-owned governance writes for FileSync
	// runtimes (DSH/Pi). DeployMemberRuntimeConfig may already hold
	// legacyPromptMu while seeding, so governance writes must use their own
	// mutex to stay deadlock-free.
	governanceMu sync.Mutex
}

func NewDeployer(cfg DeployerConfig) *Deployer {
	return &Deployer{
		agentConfig:       cfg.AgentConfig,
		oss:               cfg.OSS,
		executor:          cfg.Executor,
		packages:          cfg.Packages,
		managerConfig:     cfg.ManagerConfig,
		agentFSDir:        cfg.AgentFSDir,
		workerAgentDir:    cfg.WorkerAgentDir,
		matrixDomain:      cfg.MatrixDomain,
		runtimeProjection: cfg.RuntimeProjection,
		nacosCredClient:   cfg.NacosCredClient,
		skillScanner:      cfg.SkillScanner,
	}
}

// DeployPackage resolves, downloads, extracts, and deploys a package to OSS.
// No-op if uri is empty.
func (d *Deployer) DeployPackage(ctx context.Context, name, uri string, isUpdate bool) error {
	if uri == "" {
		return nil
	}
	logger := log.FromContext(ctx)
	safeURI := redactPackageURI(uri)
	logger.Info("package parameter detected; starting package deploy", "name", name, "package", safeURI, "isUpdate", isUpdate)
	if d.packages == nil {
		logger.Info("package resolver unavailable; skipping package deploy", "name", name, "package", safeURI)
		return nil
	}

	extractedDir, err := d.packages.ResolveAndExtract(ctx, uri, name)
	if err != nil {
		return fmt.Errorf("package resolve/extract failed: %w", err)
	}
	if extractedDir == "" {
		logger.Info("package resolve/extract returned empty result; skipping package deploy", "name", name, "package", safeURI, "isUpdate", isUpdate)
		return nil
	}
	logger.Info("package resolved and extracted", "name", name, "package", safeURI, "extractedDir", extractedDir, "isUpdate", isUpdate)

	if err := d.packages.DeployToMinIO(ctx, extractedDir, name, isUpdate, d.oss); err != nil {
		return fmt.Errorf("package deploy failed: %w", err)
	}
	logger.Info("package deploy completed", "name", name, "package", safeURI, "isUpdate", isUpdate)

	return nil
}

// WriteInlineConfigs writes inline identity/soul/agents content to the local agent directory.
// No-op if all inline fields are empty.
func (d *Deployer) WriteInlineConfigs(name string, spec v1beta1.WorkerSpec) error {
	if spec.Identity == "" && spec.Soul == "" && spec.Agents == "" {
		return nil
	}
	agentDir := fmt.Sprintf("%s/%s", d.agentFSDir, name)
	if err := executor.WriteInlineConfigs(agentDir, spec.DeploymentRuntime(), spec.Identity, spec.Soul, spec.Agents); err != nil {
		return err
	}
	log.Log.Info("inline configs written", "name", name)
	return nil
}

// resolvedSubagentModel returns the subagent model to write into
// openclaw.json: an explicitly resolved value (team default merged in by the
// caller) wins, falling back to the raw spec field for callers that do not
// pre-resolve.
func resolvedSubagentModel(req WorkerDeployRequest) string {
	if req.SubagentModel != "" {
		return req.SubagentModel
	}
	return req.Spec.SubagentModel
}

func workerChannelPolicy(spec *v1beta1.ChannelPolicySpec) *agentconfig.ChannelPolicy {
	if spec == nil {
		return nil
	}
	return &agentconfig.ChannelPolicy{GroupAllowExtra: spec.GroupAllowExtra, GroupDenyExtra: spec.GroupDenyExtra,
		DMAllowExtra: spec.DmAllowExtra, DMDenyExtra: spec.DmDenyExtra}
}

// DeployWorkerConfig generates and pushes all configuration files to OSS:
// openclaw.json, SOUL.md, mcporter config, Matrix password, agent file sync,
// AGENTS.md merge with builtin section + coordination context, builtin skills.

// governanceSeedRuntime reports whether the controller is the single writer
// of governance files (SOUL.md / AGENTS.md / HEARTBEAT.md) for this runtime.
// DSH and Pi entrypoints pull those files from object storage when missing
// (T-54 FileSync), so the deployer must seed them even under workspace-prompt
// mode; other workspace-prompt runtimes keep their worker-owned prompt.
func governanceSeedRuntime(runtime string) bool {
	return runtime == backend.RuntimeDeepSeekHarness || runtime == backend.RuntimePI
}

func (d *Deployer) DeployWorkerConfig(ctx context.Context, req WorkerDeployRequest) error {
	logger := log.FromContext(ctx)
	agentPrefix := fmt.Sprintf("agents/%s", req.Name)
	localAgentDir := fmt.Sprintf("%s/%s", d.agentFSDir, req.Name)
	seed := governanceSeedFromWorker(req)

	if err := d.ensureDirectoryObject(ctx, agentPrefix+"/"); err != nil {
		return fmt.Errorf("create worker storage prefix: %w", err)
	}
	logger.Info("worker storage prefix marker ensured", "worker", req.Name, "key", agentPrefix+"/.agentteams-keep")

	// --- Seed local agent files to storage FIRST (base layer) ---
	// Local/package files provide defaults only. They must not overwrite
	// runtime-mutated OSS state during reconcile; authoritative files are
	// written explicitly below via the overwrite whitelist.
	//
	// Always exclude SOUL.md, AGENTS.md, HEARTBEAT.md from the mirror — each
	// has a dedicated authoritative writer below (PutObject for SOUL.md,
	// prepareAndPushAgentsMD for AGENTS.md, pushBuiltinTopLevelFiles for
	// HEARTBEAT.md). Mirroring them here would race with that writer when
	// reconcile runs more than once: prepareAndPushAgentsMD only updates OSS
	// (not the local file), so a subsequent reconcile's mirror would push the
	// stale local copy back over OSS, transiently exposing wrapped-empty or
	// pre-merge content (the root cause of test-17 flakes).
	// Ensure the local agent directory exists before mirroring
	if err := os.MkdirAll(localAgentDir, 0755); err != nil {
		return fmt.Errorf("create agent dir: %w", err)
	}
	logger.Info("syncing agent files to storage", "name", req.Name)
	seedExcludes := map[string]struct{}{"SOUL.md": {}, "AGENTS.md": {}, "HEARTBEAT.md": {}}
	if err := d.seedLocalAgentFiles(ctx, localAgentDir, agentPrefix, seedExcludes); err != nil {
		logger.Error(err, "agent file sync failed (non-fatal)")
	}

	// --- openclaw.json ---

	configJSON, err := d.agentConfig.GenerateOpenClawConfig(agentconfig.WorkerConfigRequest{
		WorkerName:          req.Name,
		PersonalRoomID:      req.PersonalRoomID,
		MatrixToken:         req.MatrixToken,
		GatewayKey:          req.GatewayKey,
		ModelName:           req.Spec.Model,
		ModelProvider:       req.Spec.ModelProvider,
		SubagentModelName:   resolvedSubagentModel(req),
		AIGatewayURL:        req.AIGatewayURL,
		TeamLeaderName:      req.TeamLeaderName,
		ChannelPolicy:       workerChannelPolicy(req.Spec.ChannelPolicy),
		Heartbeat:           req.Heartbeat,
		LlmHeartbeatEnabled: req.Spec.LlmHeartbeatEnabled,
		Runtime:             req.Spec.DeploymentRuntime(),
	})
	if err != nil {
		return fmt.Errorf("config generation failed: %w", err)
	}

	// Preserve user-customized plugin entries (e.g. memory-core dreaming
	// schedule) from the existing openclaw.json in storage. This is not
	// limited to IsUpdate: during managerConfig Team migration, Worker CR status is
	// seeded before WorkerReconciler's first pass, and TeamReconciler may have
	// already written a team-mode channel policy. Requiring IsUpdate would let
	// that first standalone Worker pass clobber the Team overlay.
	openclawKey := agentPrefix + "/openclaw.json"
	generatedJSON := configJSON
	var existingJSON []byte
	if existingJSON, err = d.oss.GetObject(ctx, openclawKey); err == nil && len(existingJSON) > 0 {
		if merged, mergeErr := mergeUserPluginConfig(configJSON, existingJSON); mergeErr != nil {
			logger.Error(mergeErr, "plugin config merge failed, using generated config")
		} else {
			configJSON = merged
		}
	}

	var finishHumanAccess func() error
	if req.ReconcileChannelPolicy {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read existing Worker channel policy: %w", err)
		}
		configJSON, finishHumanAccess, err = d.reconcileHumanChannelAccess(ctx, req, generatedJSON, configJSON, existingJSON)
		if err != nil {
			return err
		}
	}

	// No-op guard: a periodic reconcile that produces semantically
	// identical config must not rewrite the object. Every rewrite bumps
	// the object (version/mtime) and wakes the worker-side config
	// watcher, and the resulting in-place agent reload interrupts
	// in-flight turns for no change — the "reconcile no-op" defect
	// (JEV P10: repeated agent.json rewrites correlated with worker
	// session gaps). The comparison is semantic, not byte-wise: the
	// plugin merge above re-marshals through freshly allocated maps, so
	// Go's map-iteration order makes the bytes differ run to run even
	// when the content is identical.
	if openclawConfigEqual(configJSON, existingJSON) {
		logger.V(1).Info("worker openclaw.json unchanged, skipping storage write",
			"worker", req.Name,
			"key", openclawKey,
			"bytes", len(configJSON),
		)
	} else {
		if err := d.oss.PutObject(ctx, openclawKey, configJSON); err != nil {
			return fmt.Errorf("config push to storage failed: %w", err)
		}
		logger.Info("worker openclaw.json pushed to storage",
			"worker", req.Name,
			"key", openclawKey,
			"bytes", len(configJSON),
			"role", req.Role,
			"runtime", req.Spec.DeploymentRuntime(),
			"team", req.TeamName,
			"isUpdate", req.IsUpdate,
		)
	}

	if finishHumanAccess != nil {
		if err := finishHumanAccess(); err != nil {
			return fmt.Errorf("commit Human allowlist ownership: %w", err)
		}
	}

	// --- SOUL.md (seed-only) ---
	// Written once on first deploy; never overwritten so the agent owns it
	// after startup. Team leaders are handled by renderAndPushSoulTemplate
	// in seedGovernancePrompt, so skip here.
	d.seedGovernanceSoul(ctx, seed)

	// --- config/mcporter.json ---
	if len(req.McpServers) > 0 {
		d.deployWorkerMcporterConfig(ctx, agentPrefix, req.GatewayKey, req.McpServers)
	}

	// --- Matrix password to storage for E2EE re-login ---
	if req.MatrixPassword != "" {
		if err := d.oss.PutObject(ctx, agentPrefix+"/credentials/matrix/password", []byte(req.MatrixPassword)); err != nil {
			logger.Error(err, "failed to write Matrix password to storage (non-fatal)")
		}
	}

	// --- HEARTBEAT.md seed + AGENTS.md merge + coordination context ---
	d.seedGovernancePrompt(ctx, seed)

	// --- Push builtin skills from worker-agent template ---
	if err := d.pushBuiltinSkills(ctx, req.Name, agentPrefix, req.Role, req.Spec.DeploymentRuntime()); err != nil {
		logger.Error(err, "builtin skills push failed (non-fatal)")
	}

	return nil
}

// governanceSeed carries the facts for the controller-owned Worker governance
// files (SOUL.md, AGENTS.md, HEARTBEAT.md). DeployWorkerConfig uses it for
// file-configured runtimes and DeployMemberRuntimeConfig for FileSync runtimes
// (DSH/Pi), so both paths merge the same builtin prompt, coordination context
// and role assets.
type governanceSeed struct {
	Name               string
	Role               string
	Runtime            string
	PromptSource       string
	Spec               v1beta1.WorkerSpec
	TeamName           string
	TeamLeaderName     string
	TeamRoomID         string
	LeaderDMRoomID     string
	TeamAdminMatrixID  string
	TeamCoordinatorIDs []string
	TeamMembers        []RuntimeConfigTeamMember
	Heartbeat          *agentconfig.HeartbeatConfig
	IsUpdate           bool
}

func governanceSeedFromWorker(req WorkerDeployRequest) governanceSeed {
	return governanceSeed{
		Name:               req.Name,
		Role:               req.Role,
		Runtime:            req.Spec.Runtime,
		PromptSource:       req.PromptSource,
		Spec:               req.Spec,
		TeamName:           req.TeamName,
		TeamLeaderName:     req.TeamLeaderName,
		TeamRoomID:         req.TeamRoomID,
		LeaderDMRoomID:     req.LeaderDMRoomID,
		TeamAdminMatrixID:  req.TeamAdminMatrixID,
		TeamCoordinatorIDs: req.TeamCoordinatorIDs,
		TeamMembers:        req.TeamMembers,
		Heartbeat:          req.Heartbeat,
		IsUpdate:           req.IsUpdate,
	}
}

// governanceSeedFromMember adapts the member runtime projection request. The
// governance prefix is the member storage identity (runtimeName), matching the
// runtime.yaml object and the entrypoint's REMOTE_WORKER root.
func governanceSeedFromMember(req MemberRuntimeConfigDeployRequest, runtimeName string) governanceSeed {
	runtime := strings.TrimSpace(req.Runtime)
	if runtime == "" {
		runtime = strings.TrimSpace(req.Spec.Runtime)
	}
	teamLeaderName := ""
	if req.Role == "worker" {
		teamLeaderName = req.LeaderRuntimeName
		if teamLeaderName == "" {
			teamLeaderName = req.LeaderName
		}
	}
	return governanceSeed{
		Name:               runtimeName,
		Role:               req.Role,
		Runtime:            runtime,
		PromptSource:       req.PromptSource,
		Spec:               req.Spec,
		TeamName:           req.TeamName,
		TeamLeaderName:     teamLeaderName,
		TeamRoomID:         req.TeamRoomID,
		LeaderDMRoomID:     req.LeaderDMRoomID,
		TeamAdminMatrixID:  req.TeamAdminMatrixID,
		TeamCoordinatorIDs: req.TeamCoordinatorIDs,
		TeamMembers:        req.TeamMembers,
		Heartbeat:          req.Heartbeat,
	}
}

// seedGovernanceSoul writes SOUL.md for a Worker.
//
// SOUL.md is seed-only: an existing file is kept unless the Worker declares an
// inline soul (legacy input). For governance-seed runtimes the controller is
// the single writer, so an absent SOUL.md is seeded even on an update: these
// runtimes never went through the first-deploy branch in DeployWorkerConfig
// before T-54 C3, so an existing Worker still has no SOUL.md. Team leader
// SOUL.md is rendered from the leader template in seedGovernancePrompt.
func (d *Deployer) seedGovernanceSoul(ctx context.Context, g governanceSeed) {
	if g.Role == "team_leader" {
		return
	}
	if g.PromptSource == v1beta1.PromptSourceWorkspace && !governanceSeedRuntime(g.Runtime) {
		return
	}
	if governanceSeedRuntime(g.Runtime) {
		d.governanceMu.Lock()
		defer d.governanceMu.Unlock()
	}
	logger := log.FromContext(ctx)
	agentPrefix := fmt.Sprintf("agents/%s", g.Name)
	localAgentDir := fmt.Sprintf("%s/%s", d.agentFSDir, g.Name)
	soulKey := agentPrefix + "/SOUL.md"
	inlineOwnsSoul := g.Spec.Soul != "" || ((strings.EqualFold(g.Runtime, "copaw") || strings.EqualFold(g.Runtime, "hermes")) && g.Spec.Identity != "")
	if inlineOwnsSoul {
		soulPath := filepath.Join(localAgentDir, "SOUL.md")
		soulContent, readErr := os.ReadFile(soulPath)
		if readErr != nil {
			if g.Spec.Soul != "" {
				soulContent = []byte(g.Spec.Soul)
			} else {
				logger.Error(readErr, "SOUL.md: inline content unavailable, skipping push", "worker", g.Name)
			}
		}
		if len(soulContent) > 0 {
			if err := d.oss.PutObject(ctx, soulKey, soulContent); err != nil {
				logger.Error(err, "SOUL.md push failed (non-fatal)")
			} else {
				logger.Info("SOUL.md: inline config pushed", "worker", g.Name)
			}
		}
		return
	}
	_, err := d.oss.GetObject(ctx, soulKey)
	if err == nil {
		logger.Info("SOUL.md: seed-only, keeping existing version", "worker", g.Name)
		return
	}
	if !os.IsNotExist(err) {
		logger.Error(err, "SOUL.md: check existing failed, skipping seed", "worker", g.Name)
		return
	}
	soulPath := filepath.Join(localAgentDir, "SOUL.md")
	var soulContent []byte
	if data, readErr := os.ReadFile(soulPath); readErr == nil {
		soulContent = data
	} else if !g.IsUpdate || governanceSeedRuntime(g.Runtime) {
		soulContent = []byte(fmt.Sprintf("# %s\n\nYou are %s, an AI worker agent.\n", g.Name, g.Name))
	}
	if len(soulContent) > 0 {
		if err := d.oss.PutObject(ctx, soulKey, soulContent); err != nil {
			logger.Error(err, "SOUL.md push failed (non-fatal)")
		}
	}
}

// seedGovernancePrompt writes HEARTBEAT.md (seed-only), AGENTS.md (builtin
// section merge), the coordination block and the leader SOUL.md template.
//
// AGENTS.md keeps its merge semantics: generated sections live inside markers
// and everything outside them is preserved. For workspace-prompt runtimes the
// prompt file is normally worker-owned, except for governance-seed runtimes
// (DSH/Pi), where the controller is the single writer (T-54 C3 / ATHP v1.1).
func (d *Deployer) seedGovernancePrompt(ctx context.Context, g governanceSeed) {
	logger := log.FromContext(ctx)
	agentPrefix := fmt.Sprintf("agents/%s", g.Name)
	seedAgents := g.PromptSource != v1beta1.PromptSourceWorkspace || governanceSeedRuntime(g.Runtime)
	if governanceSeedRuntime(g.Runtime) {
		// Serialize the governance read-merge-write sequence. DeployWorkerConfig
		// and a Team reconcile may both run for the same Worker during a Team
		// attach/detach transition.
		d.governanceMu.Lock()
		defer d.governanceMu.Unlock()
	}

	// --- Builtin top-level files (e.g. HEARTBEAT.md for team leaders) ---
	if err := d.pushBuiltinTopLevelFiles(ctx, g.Name, agentPrefix, g.Role, g.Runtime); err != nil {
		logger.Error(err, "builtin top-level file sync failed (non-fatal)")
	}
	if !seedAgents {
		return
	}

	// --- AGENTS.md: merge builtin section + inject coordination context ---
	if err := d.prepareAndPushAgentsMD(ctx, g.Name, agentPrefix, g.Role, g.Runtime, g.TeamName, g.TeamLeaderName, g.TeamAdminMatrixID, g.TeamCoordinatorIDs, g.Spec.Agents); err != nil {
		logger.Error(err, "AGENTS.md prepare failed (non-fatal)")
	}

	teamWorkers := governanceTeamWorkers(g.TeamMembers)
	leaderCoord := CoordinationDeployRequest{
		LeaderName:         g.Name,
		Role:               g.Role,
		TeamName:           g.TeamName,
		TeamRoomID:         g.TeamRoomID,
		LeaderDMRoomID:     g.LeaderDMRoomID,
		HeartbeatEvery:     heartbeatEvery(g.Heartbeat),
		TeamWorkers:        teamWorkers,
		TeamAdminID:        g.TeamAdminMatrixID,
		TeamCoordinatorIDs: g.TeamCoordinatorIDs,
		LeaderSoul:         g.Spec.Soul,
	}
	switch {
	case governanceSeedRuntime(g.Runtime) && g.Role == "team_leader" && g.TeamName != "" && g.TeamRoomID != "":
		// Single governance writer: leader coordination and the SOUL template
		// also apply under workspace-v1 and after the prompt-migration fence,
		// because the Team context is the only source of room IDs and peers.
		if err := d.injectGovernanceCoordination(ctx, GovernanceCoordinationRequest{
			WorkerName:         g.Name,
			Role:               "team_leader",
			TeamName:           g.TeamName,
			TeamRoomID:         g.TeamRoomID,
			LeaderDMRoomID:     g.LeaderDMRoomID,
			HeartbeatEvery:     heartbeatEvery(g.Heartbeat),
			TeamWorkers:        teamWorkers,
			TeamAdminID:        g.TeamAdminMatrixID,
			TeamCoordinatorIDs: g.TeamCoordinatorIDs,
		}); err != nil {
			logger.Error(err, "leader coordination context inject failed (non-fatal)", "worker", g.Name)
		}
		if err := d.renderAndPushSoulTemplate(ctx, agentPrefix, leaderCoord); err != nil {
			logger.Error(err, "SOUL.md template rendering failed (non-fatal)", "worker", g.Name)
		}
	case g.Role == "team_leader" && g.TeamName != "" && g.TeamRoomID != "":
		if err := d.InjectCoordinationContext(ctx, leaderCoord); err != nil {
			logger.Error(err, "leader coordination context inject failed (non-fatal)", "worker", g.Name)
		}
	case governanceSeedRuntime(g.Runtime) && g.Role == "standalone":
		// A detached governance worker can still carry a stale Team coordination
		// block: prepareAndPushAgentsMD preserves existing team context for the
		// standalone role. Re-assert the standalone block so AGENTS.md matches
		// the reset runtime.yaml.
		if err := d.injectGovernanceCoordination(ctx, GovernanceCoordinationRequest{
			WorkerName: g.Name,
			Role:       "standalone",
		}); err != nil {
			logger.Error(err, "worker coordination context inject failed (non-fatal)", "worker", g.Name)
		}
	}
}

// governanceTeamWorkers lists the platform Worker members for the leader
// coordination block. External Agents and Humans are not Worker peers.
func governanceTeamWorkers(members []RuntimeConfigTeamMember) []TeamWorkerEntry {
	entries := make([]TeamWorkerEntry, 0, len(members))
	for _, member := range members {
		if member.Role != "worker" || member.Kind != "" {
			continue
		}
		name := member.RuntimeName
		if name == "" {
			name = member.Name
		}
		if name == "" {
			continue
		}
		entries = append(entries, TeamWorkerEntry{Name: name, RoomID: member.PersonalRoomID})
	}
	return entries
}

// GovernanceCoordinationRequest describes the role-aware coordination block
// merged into a governance-seed runtime's AGENTS.md. The controller is the
// single writer of governance files for these runtimes, so the merge runs
// under workspace-v1 and after prompt migration; content outside the
// coordination markers is preserved.
type GovernanceCoordinationRequest struct {
	WorkerName         string
	Role               string // "team_leader" | "worker" | "standalone"
	TeamName           string
	TeamRoomID         string
	LeaderDMRoomID     string
	HeartbeatEvery     string
	TeamWorkers        []TeamWorkerEntry
	TeamLeaderName     string
	TeamAdminID        string
	TeamCoordinatorIDs []string
}

// injectGovernanceCoordination merges the coordination block into the Worker's
// AGENTS.md. It intentionally skips the legacy prompt-source early return and
// the prompt-migration fence: for DSH/Pi the controller is the single writer
// of governance files (T-54 C3), and the marker merge preserves user content.
// Callers hold governanceMu.
func (d *Deployer) injectGovernanceCoordination(ctx context.Context, req GovernanceCoordinationRequest) error {
	if req.WorkerName == "" {
		return nil
	}
	agentPrefix := fmt.Sprintf("agents/%s", req.WorkerName)
	existing, err := d.oss.GetObject(ctx, agentPrefix+"/AGENTS.md")
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read existing AGENTS.md: %w", err)
	}
	teamWorkers := make([]agentconfig.TeamWorkerInfo, 0, len(req.TeamWorkers))
	for _, tw := range req.TeamWorkers {
		teamWorkers = append(teamWorkers, agentconfig.TeamWorkerInfo{Name: tw.Name, RoomID: tw.RoomID})
	}
	coordCtx := agentconfig.CoordinationContext{
		WorkerName:         req.WorkerName,
		Role:               req.Role,
		MatrixDomain:       d.matrixDomain,
		TeamName:           req.TeamName,
		TeamLeaderName:     req.TeamLeaderName,
		TeamAdminID:        req.TeamAdminID,
		TeamCoordinatorIDs: req.TeamCoordinatorIDs,
		TeamRoomID:         req.TeamRoomID,
		LeaderDMRoomID:     req.LeaderDMRoomID,
		HeartbeatEvery:     req.HeartbeatEvery,
		TeamWorkers:        teamWorkers,
	}
	injected := agentconfig.InjectCoordinationContext(string(existing), coordCtx)
	if injected == string(existing) {
		return nil
	}
	return d.oss.PutObject(ctx, agentPrefix+"/AGENTS.md", []byte(injected))
}

// seedMemberGovernance writes the controller-owned governance files for a
// member-runtime Worker. FileSync runtimes (DSH/Pi) consume the runtime
// projection through DeployMemberRuntimeConfig and ReconcileMemberConfig
// returns before DeployWorkerConfig, so this is the entry point that makes
// governance files reachable for them (T-54 C3). TeamReconciler also routes
// member runtimes here, which covers Team attach, steady state and detach.
func (d *Deployer) seedMemberGovernance(ctx context.Context, req MemberRuntimeConfigDeployRequest, runtimeName string) {
	g := governanceSeedFromMember(req, runtimeName)
	if !governanceSeedRuntime(g.Runtime) {
		return
	}
	d.seedGovernanceSoul(ctx, g)
	d.seedGovernancePrompt(ctx, g)
}

func heartbeatEvery(cfg *agentconfig.HeartbeatConfig) string {
	if cfg == nil || !cfg.Enabled {
		return ""
	}
	return cfg.Every
}

func (d *Deployer) deployWorkerMcporterConfig(ctx context.Context, agentPrefix, gatewayKey string, mcpServers []v1beta1.MCPServer) {
	logger := log.FromContext(ctx)
	mcporterJSON, err := d.agentConfig.GenerateMcporterConfig(gatewayKey, mcpServers)
	if err != nil {
		logger.Error(err, "mcporter config generation failed (non-fatal)")
		return
	}
	if mcporterJSON == nil {
		return
	}

	for _, s := range mcpServers {
		if strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.URL) == "" {
			continue
		}
		if !d.agentConfig.IsTrustedMCPHost(s.URL) {
			logger.Info("mcporter entry not on the trusted gateway host; gateway credential not attached",
				"server", s.Name, "url", s.URL)
		}
	}

	mergedJSON, err := d.mergeExistingWorkerMcporterConfig(ctx, agentPrefix, mcporterJSON)
	if err != nil {
		logger.Error(err, "mcporter config merge failed, using generated config")
		mergedJSON = mcporterJSON
	}

	key := agentPrefix + "/config/mcporter.json"
	if err := d.oss.PutObject(ctx, key, mergedJSON); err != nil {
		logger.Error(err, "mcporter config push failed (non-fatal)", "key", key)
	}
}

func (d *Deployer) mergeExistingWorkerMcporterConfig(ctx context.Context, agentPrefix string, desiredJSON []byte) ([]byte, error) {
	existingJSON, ok := d.readExistingWorkerMcporterConfig(ctx, agentPrefix)
	if !ok {
		return desiredJSON, nil
	}
	return mergeMcporterConfigPreservingExternal(existingJSON, desiredJSON)
}

func (d *Deployer) readExistingWorkerMcporterConfig(ctx context.Context, agentPrefix string) ([]byte, bool) {
	data, err := d.oss.GetObject(ctx, agentPrefix+"/config/mcporter.json")
	if err == nil && len(data) > 0 {
		return data, true
	}
	return nil, false
}

type rawMcporterConfig struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
}

type rawMcporterServer struct {
	URL string `json:"url"`
}

func mergeMcporterConfigPreservingExternal(existingJSON, desiredJSON []byte) ([]byte, error) {
	var existing rawMcporterConfig
	if err := json.Unmarshal(existingJSON, &existing); err != nil {
		return nil, err
	}
	var desired rawMcporterConfig
	if err := json.Unmarshal(desiredJSON, &desired); err != nil {
		return nil, err
	}
	if len(desired.MCPServers) == 0 {
		return desiredJSON, nil
	}

	currentGatewayOrigins := mcporterGatewayOrigins(desired.MCPServers)
	merged := rawMcporterConfig{MCPServers: map[string]json.RawMessage{}}
	for name, server := range existing.MCPServers {
		if _, managed := desired.MCPServers[name]; managed {
			continue
		}
		if mcporterServerBelongsToGateway(server, currentGatewayOrigins) {
			continue
		}
		merged.MCPServers[name] = server
	}
	for name, server := range desired.MCPServers {
		merged.MCPServers[name] = server
	}
	return json.MarshalIndent(merged, "", "  ")
}

func mcporterGatewayOrigins(servers map[string]json.RawMessage) map[string]struct{} {
	origins := map[string]struct{}{}
	for _, server := range servers {
		parsed := parseMcporterServerURL(server)
		if parsed == nil || !strings.Contains(parsed.Path, "/mcp-servers/") {
			continue
		}
		origins[mcporterURLOrigin(parsed)] = struct{}{}
	}
	return origins
}

func mcporterServerBelongsToGateway(server json.RawMessage, gatewayOrigins map[string]struct{}) bool {
	if len(gatewayOrigins) == 0 {
		return false
	}
	parsed := parseMcporterServerURL(server)
	if parsed == nil || !strings.Contains(parsed.Path, "/mcp-servers/") {
		return false
	}
	_, ok := gatewayOrigins[mcporterURLOrigin(parsed)]
	return ok
}

func parseMcporterServerURL(server json.RawMessage) *url.URL {
	var decoded rawMcporterServer
	if err := json.Unmarshal(server, &decoded); err != nil {
		return nil
	}
	rawURL := strings.TrimSpace(decoded.URL)
	if rawURL == "" {
		return nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil
	}
	return parsed
}

func mcporterURLOrigin(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// InjectCoordinationContext writes team coordination context into the leader's AGENTS.md.
func (d *Deployer) InjectCoordinationContext(ctx context.Context, req CoordinationDeployRequest) error {
	if req.PromptSource == v1beta1.PromptSourceWorkspace {
		return nil
	}
	d.legacyPromptMu.Lock()
	defer d.legacyPromptMu.Unlock()
	if fenced, err := d.legacyPromptFenced(ctx, req.LeaderName); fenced || err != nil {
		return err
	}
	leaderAgentPrefix := fmt.Sprintf("agents/%s", req.LeaderName)

	teamWorkers := make([]agentconfig.TeamWorkerInfo, 0, len(req.TeamWorkers))
	for _, tw := range req.TeamWorkers {
		teamWorkers = append(teamWorkers, agentconfig.TeamWorkerInfo{Name: tw.Name, RoomID: tw.RoomID})
	}

	coordCtx := agentconfig.CoordinationContext{
		ManagerLocalpart:   d.agentConfig.ManagerLocalpart(),
		WorkerName:         req.LeaderName,
		Role:               req.Role,
		MatrixDomain:       d.matrixDomain,
		TeamName:           req.TeamName,
		TeamRoomID:         req.TeamRoomID,
		LeaderDMRoomID:     req.LeaderDMRoomID,
		HeartbeatEvery:     req.HeartbeatEvery,
		WorkerIdleTimeout:  req.WorkerIdleTimeout,
		TeamWorkers:        teamWorkers,
		TeamAdminID:        req.TeamAdminID,
		TeamCoordinatorIDs: req.TeamCoordinatorIDs,
	}

	existing, _ := d.oss.GetObject(ctx, leaderAgentPrefix+"/AGENTS.md")
	injected := agentconfig.InjectCoordinationContext(string(existing), coordCtx)
	if injected != string(existing) {
		if err := d.oss.PutObject(ctx, leaderAgentPrefix+"/AGENTS.md", []byte(injected)); err != nil {
			return err
		}
	}

	// --- Render SOUL.md from template ---
	// Team leader uses SOUL.md.tmpl with ${VAR} placeholders; render and push.
	if err := d.renderAndPushSoulTemplate(ctx, leaderAgentPrefix, req); err != nil {
		log.FromContext(ctx).Error(err, "SOUL.md template rendering failed (non-fatal)")
	}
	return nil
}

// renderAndPushSoulTemplate merges the team leader's SOUL.md template into OSS.
// The rendered template is wrapped in markers; existing content (from package or
// prior runs) is preserved outside the markers. Priority: referenced leader Worker spec.soul > template.
func (d *Deployer) renderAndPushSoulTemplate(ctx context.Context, agentPrefix string, req CoordinationDeployRequest) error {
	soulKey := agentPrefix + "/SOUL.md"

	if req.LeaderSoul != "" {
		existing, err := d.oss.GetObject(ctx, soulKey)
		if err == nil && string(existing) == req.LeaderSoul {
			return nil
		}
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("SOUL.md read existing failed: %w", err)
		}
		return d.oss.PutObject(ctx, soulKey, []byte(req.LeaderSoul))
	}

	tmplPath := filepath.Join(d.builtinAgentDir("team_leader", ""), "SOUL.md.tmpl")
	tmplData, err := os.ReadFile(tmplPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read SOUL.md.tmpl: %w", err)
	}

	workerNames := make([]string, 0, len(req.TeamWorkers))
	for _, tw := range req.TeamWorkers {
		workerNames = append(workerNames, tw.Name)
	}

	rendered := string(tmplData)
	rendered = strings.ReplaceAll(rendered, "${TEAM_LEADER_NAME}", req.LeaderName)
	rendered = strings.ReplaceAll(rendered, "${TEAM_NAME}", req.TeamName)
	rendered = strings.ReplaceAll(rendered, "${TEAM_WORKERS}", strings.Join(workerNames, ", "))

	existing, err := d.oss.GetObject(ctx, soulKey)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("SOUL.md read existing failed: %w", err)
	}
	merged := agentconfig.MergeSoulTemplate(string(existing), rendered)
	if merged == string(existing) {
		return nil
	}
	return d.oss.PutObject(ctx, soulKey, []byte(merged))
}

// InjectWorkerCoordination writes team coordination context into a team member
// worker's AGENTS.md. This is the worker-side counterpart to
// InjectCoordinationContext, which targets the leader.
func (d *Deployer) InjectWorkerCoordination(ctx context.Context, req WorkerCoordinationRequest) error {
	if req.PromptSource == v1beta1.PromptSourceWorkspace {
		return nil
	}
	d.legacyPromptMu.Lock()
	defer d.legacyPromptMu.Unlock()
	if fenced, err := d.legacyPromptFenced(ctx, req.WorkerName); fenced || err != nil {
		return err
	}
	agentPrefix := fmt.Sprintf("agents/%s", req.WorkerName)
	// Tolerate a not-yet-provisioned worker (no AGENTS.md yet) but fail on a
	// transient storage fault: an unreadable existing file must never be
	// replaced by a coordination-only document (same pattern as
	// SyncSoulTemplate below).
	existing, err := d.oss.GetObject(ctx, agentPrefix+"/AGENTS.md")
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read existing AGENTS.md: %w", err)
	}
	coordCtx := agentconfig.CoordinationContext{
		ManagerLocalpart:   d.agentConfig.ManagerLocalpart(),
		WorkerName:         req.WorkerName,
		Role:               "worker",
		MatrixDomain:       d.matrixDomain,
		TeamName:           req.TeamName,
		TeamLeaderName:     req.TeamLeaderName,
		TeamAdminID:        req.TeamAdminID,
		TeamCoordinatorIDs: req.TeamCoordinatorIDs,
	}
	injected := agentconfig.InjectCoordinationContext(string(existing), coordCtx)
	if injected == string(existing) {
		return nil
	}
	return d.oss.PutObject(ctx, agentPrefix+"/AGENTS.md", []byte(injected))
}

// InjectHeartbeatConfig reads the leader's existing openclaw.json from OSS,
// injects or updates the heartbeat configuration, and writes it back.
func (d *Deployer) InjectHeartbeatConfig(ctx context.Context, req InjectHeartbeatRequest) error {
	agentPrefix := fmt.Sprintf("agents/%s", req.WorkerName)
	// Tolerate a not-yet-provisioned leader (no openclaw.json yet) but fail on
	// a transient storage fault: writing back after a failed read would drop
	// the LLM provider/key/model config and leave only the heartbeat section
	// (same pattern as SyncSoulTemplate and InjectChannelPolicy below).
	existing, err := d.oss.GetObject(ctx, agentPrefix+"/openclaw.json")
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read existing openclaw.json: %w", err)
	}
	updated := agentconfig.InjectHeartbeat(existing, req.Enabled, req.Every, req.Runtime)
	return d.oss.PutObject(ctx, agentPrefix+"/openclaw.json", updated)
}

// InjectChannelPolicy reads a member worker's existing openclaw.json from OSS,
// patches channels.matrix.groupAllowFrom and channels.matrix.dm.allowFrom to
// the caller-computed final allow-lists, and writes it back. WorkerReconciler
// regenerates openclaw.json with standalone semantics; when a Worker is
// referenced into a Team via spec.workerMembers, TeamReconciler calls this to
// apply the role-aware Team policy. On Team deletion, the caller resets the
// lists to standalone manager/admin semantics.
func (d *Deployer) InjectChannelPolicy(ctx context.Context, req InjectChannelPolicyRequest) error {
	if req.WorkerName == "" || len(req.GroupAllowFrom) == 0 || len(req.DMAllowFrom) == 0 {
		return nil
	}
	agentPrefix := fmt.Sprintf("agents/%s", req.WorkerName)
	existing, err := d.oss.GetObject(ctx, agentPrefix+"/openclaw.json")
	if err != nil {
		return fmt.Errorf("read existing Worker channel config: %w", err)
	}
	updated := agentconfig.InjectChannelPolicy(existing, req.GroupAllowFrom, req.DMAllowFrom)
	return d.oss.PutObject(ctx, agentPrefix+"/openclaw.json", updated)
}

// SyncTeamLeaderAssets overlays the Team Leader built-in AGENTS.md section,
// built-in skills, and seed-only top-level files onto an already-provisioned
// Worker. It intentionally does not rewrite openclaw.json or credentials:
// Team-reference Teams do not own Worker lifecycle/config wholesale.
func (d *Deployer) SyncTeamLeaderAssets(ctx context.Context, req SyncTeamLeaderAssetsRequest) error {
	if req.WorkerName == "" {
		return nil
	}
	agentPrefix := fmt.Sprintf("agents/%s", req.WorkerName)
	role := "team_leader"
	if req.PromptSource != v1beta1.PromptSourceWorkspace {
		if err := d.syncLegacyLeaderPrompt(ctx, req, agentPrefix); err != nil {
			return err
		}
	}
	if err := d.pushBuiltinSkills(ctx, req.WorkerName, agentPrefix, role, req.Runtime); err != nil {
		return err
	}
	if err := d.pushBuiltinTopLevelFiles(ctx, req.WorkerName, agentPrefix, role, req.Runtime); err != nil {
		return err
	}
	return nil
}

func (d *Deployer) syncLegacyLeaderPrompt(ctx context.Context, req SyncTeamLeaderAssetsRequest, agentPrefix string) error {
	d.legacyPromptMu.Lock()
	defer d.legacyPromptMu.Unlock()
	if fenced, err := d.legacyPromptFenced(ctx, req.WorkerName); fenced || err != nil {
		return err
	}
	return d.prepareAndPushAgentsMD(ctx, req.WorkerName, agentPrefix, "team_leader", req.Runtime, "", "", "", nil, "")
}

// FenceLegacyPromptWriters waits for any Team prompt write already in progress
// and persists the fence so stale Team requests cannot overwrite the cutover.
func (d *Deployer) FenceLegacyPromptWriters(ctx context.Context, name string) error {
	d.legacyPromptMu.Lock()
	defer d.legacyPromptMu.Unlock()
	strict, ok := d.oss.(interface {
		PutObjectIfNoneMatchStrict(context.Context, string, []byte) error
	})
	if !ok {
		return oss.ErrConditionalUnsupported
	}
	err := strict.PutObjectIfNoneMatchStrict(ctx, "prompt-migrations/"+name+"/writer-fence", []byte("workspace-v1"))
	if errors.Is(err, oss.ErrPreconditionFailed) {
		return nil
	}
	return err
}

func (d *Deployer) legacyPromptFenced(ctx context.Context, name string) (bool, error) {
	_, err := d.oss.GetObject(ctx, "prompt-migrations/"+name+"/writer-fence")
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

// PushOnDemandSkills pushes on-demand skills to a worker.
// Built-in skills are pushed via push-worker-skills.sh. Remote skills are
// fetched from source registries (currently nacos://) and mirrored to OSS.
func (d *Deployer) PushOnDemandSkills(ctx context.Context, workerName, teamName string, skills []string, remoteSkills []v1beta1.RemoteSkillSource) error {
	if len(skills) == 0 && len(remoteSkills) == 0 {
		return nil
	}

	agentPrefix := fmt.Sprintf("agents/%s", workerName)
	var remoteWarning error
	if err := d.pushRemoteSkills(ctx, workerName, agentPrefix, remoteSkills); err != nil {
		remoteNames := remoteSkillNames(remoteSkills)
		refreshFailure := remoteSkillRefreshFailure(remoteSkills)
		if len(remoteNames) == 0 {
			remoteWarning = errors.New(refreshFailure)
		} else {
			missing, verifyErr := d.missingWorkerSkills(ctx, workerName, remoteNames)
			switch {
			case verifyErr != nil:
				remoteWarning = fmt.Errorf("%s; could not verify existing Worker copies: %v", refreshFailure, verifyErr)
			case len(missing) > 0:
				remoteWarning = fmt.Errorf("%s; Worker copies missing: %s", refreshFailure, strings.Join(missing, ", "))
			default:
				remoteWarning = fmt.Errorf("%s; retained existing Worker copies", refreshFailure)
			}
		}
	}

	if len(skills) == 0 {
		return remoteWarning
	}

	// Team packages take precedence. A deployment package seeds a missing
	// Worker copy even before the Worker belongs to a Team. Preserve local edits.
	var builtin []string
	warning := remoteWarning
	for _, skill := range skills {
		src, err := d.skillSource(ctx, teamName, skill)
		if err != nil {
			warning = combineSkillAssignmentErrors(warning, err)
			continue
		}
		if src == "" {
			builtin = append(builtin, skill)
			continue
		}
		if err := d.materializeSkill(ctx, workerName, src, skill, ""); err != nil {
			warning = combineSkillAssignmentErrors(warning, err)
		}
	}
	if len(builtin) == 0 {
		return warning
	}
	return d.recoverDeclaredBuiltinSkills(ctx, workerName, builtin, warning)
}

// recoverDeclaredBuiltinSkills runs the builtin-skill recovery flow (the
// Manager push script, or Worker-copy verification when the script/executor
// is unavailable). Its returned error already carries remoteWarning (each
// failure branch combines it).
func (d *Deployer) recoverDeclaredBuiltinSkills(ctx context.Context, workerName string, skills []string, remoteWarning error) error {
	logger := log.FromContext(ctx)
	if d.executor == nil {
		missing, err := d.missingWorkerSkills(ctx, workerName, skills)
		if err != nil {
			return combineSkillAssignmentErrors(remoteWarning, fmt.Errorf("verify declared Worker skills without Manager executor: %w", err))
		}
		if len(missing) > 0 {
			return combineSkillAssignmentErrors(remoteWarning, fmt.Errorf("Manager skill recovery is unavailable and Worker copies are missing: %s", strings.Join(missing, ", ")))
		}
		return remoteWarning
	}
	scriptPath := "/opt/agentteams/agent/skills/worker-management/scripts/push-worker-skills.sh"
	if _, err := os.Stat(scriptPath); os.IsNotExist(err) {
		missing, verifyErr := d.missingWorkerSkills(ctx, workerName, skills)
		if verifyErr != nil {
			return combineSkillAssignmentErrors(remoteWarning, fmt.Errorf("verify declared Worker skills without Manager push script: %w", verifyErr))
		}
		if len(missing) > 0 {
			return combineSkillAssignmentErrors(remoteWarning, fmt.Errorf("Manager push script is unavailable and Worker copies are missing: %s", strings.Join(missing, ", ")))
		}
		logger.Info("push-worker-skills.sh not found; existing Worker copies satisfy the assignments",
			"worker", workerName, "skills", skills)
		return remoteWarning
	}
	for _, skill := range skills {
		if _, err := d.executor.RunSimple(
			ctx,
			scriptPath,
			"--worker", workerName,
			"--skill", skill,
			"--no-notify",
		); err != nil {
			missing, verifyErr := d.missingWorkerSkills(ctx, workerName, []string{skill})
			if verifyErr != nil {
				return combineSkillAssignmentErrors(remoteWarning, fmt.Errorf("push skill %q to worker %q: %w (verify existing Worker copy: %v)", skill, workerName, err, verifyErr))
			}
			if len(missing) > 0 {
				return combineSkillAssignmentErrors(remoteWarning, fmt.Errorf("push skill %q to worker %q: %w (Worker copy missing)", skill, workerName, err))
			}
			logger.Info("Skill recovery failed but existing Worker copy is intact",
				"worker", workerName,
				"skill", skill,
				"error", err.Error())
		}
	}
	return remoteWarning
}

func (d *Deployer) skillSource(ctx context.Context, teamName, skill string) (string, error) {
	if d.oss == nil {
		return "", nil
	}
	if skill == "" || skill == "." || skill == ".." || strings.ContainsAny(skill, "/\\") {
		return "", fmt.Errorf("invalid skill name %q", skill)
	}
	if teamName != "" {
		prefix := "teams/" + teamName + "/skills/" + skill + "/"
		if err := d.oss.Stat(ctx, prefix+"SKILL.md"); err == nil {
			return prefix, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("check team skill %q in team %q: %w", skill, teamName, err)
		}
	}
	prefix := "agents/global/skills/" + skill + "/"
	if err := d.oss.Stat(ctx, prefix+"SKILL.md"); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("check shared skill %q: %w", skill, err)
	}
	return prefix, nil
}

// listAllObjects enumerates every object under prefix, returning FULL keys.
// It follows the production listing contract: ListObjects wraps `mc ls
// <prefix>`, is non-recursive, and reports names RELATIVE to the requested
// prefix (directory entries carry a trailing slash). First-level directory
// entries are descended into recursively; the fake-storage listing reports
// the whole prefix subtree at once, so results are de-duplicated by full
// key. Callers must never pass a listed name straight to GetObject — that
// would read the bucket root instead of the prefixed path.
func listAllObjects(ctx context.Context, client interface {
	ListObjects(ctx context.Context, prefix string) ([]string, error)
}, prefix string) ([]string, error) {
	names, err := client.ListObjects(ctx, prefix)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(names))
	var out []string
	add := func(full string) {
		if !seen[full] {
			seen[full] = true
			out = append(out, full)
		}
	}
	var descend func(p string) error
	descend = func(p string) error {
		entries, err := client.ListObjects(ctx, p)
		if err != nil {
			return err
		}
		for _, name := range entries {
			if name == "" {
				continue
			}
			full := p + name
			if strings.HasSuffix(name, "/") {
				if err := descend(full); err != nil {
					return err
				}
				continue
			}
			add(full)
		}
		return nil
	}
	if err := descend(prefix); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// materializeSkill scans the complete team or shared package before mirroring it.
// Listing follows the production `mc ls` contract (relative names,
// non-recursive): nested skill files (e.g. scripts/) are enumerated by
// recursing into first-level directory entries, and every GetObject call
// gets the full key with the skill prefix re-attached.
func (d *Deployer) materializeSkill(ctx context.Context, workerName, srcPrefix, skill, previous string) error {
	logger := log.FromContext(ctx)
	dstPrefix := fmt.Sprintf("agents/%s/skills/%s/", workerName, skill)

	// Keep ownership metadata out of the executable Skill directory.
	var baselineKey, source string
	if strings.HasPrefix(srcPrefix, "agents/global/skills/") {
		baselineKey = fmt.Sprintf("agents/%s/runtime/shared-skills/%s.sha256", workerName, skill)
		var err error
		source, err = SkillFingerprint(ctx, d.oss, srcPrefix)
		if err != nil {
			return fmt.Errorf("skill %q: list source: %w", skill, err)
		}
		current, err := SkillFingerprint(ctx, d.oss, dstPrefix)
		if err != nil {
			return fmt.Errorf("skill %q: list Worker copy: %w", skill, err)
		}
		if current != "" {
			baseline, err := d.oss.GetObject(ctx, baselineKey)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("skill %q: read baseline: %w", skill, err)
			}
			if string(baseline) == source+":"+current {
				return nil
			}
			if current == source {
				return d.oss.PutObject(ctx, baselineKey, []byte(source+":"+current))
			}
			expected := previous
			if len(baseline) > 0 {
				_, expected, _ = strings.Cut(string(baseline), ":")
			} else if previous == "" {
				// An untracked pre-upgrade copy may be maintained by the Worker.
				return nil
			}
			if current != expected {
				return fmt.Errorf("skill %q: Worker copy modified independently; keeping local edits", skill)
			}
		}
	}
	keys, err := listAllObjects(ctx, d.oss, srcPrefix)
	if err != nil {
		return fmt.Errorf("skill %q (%s): list: %w", skill, srcPrefix, err)
	}
	if len(keys) == 0 {
		return fmt.Errorf("skill %q (%s): no files found", skill, srcPrefix)
	}

	// Stage the payload locally (the scan input and the mirror source).
	stage, err := os.MkdirTemp("", "team-skill-")
	if err != nil {
		return fmt.Errorf("skill %q (%s): stage: %w", skill, srcPrefix, err)
	}
	defer os.RemoveAll(stage)
	files := make(map[string][]byte, len(keys))
	for _, key := range keys {
		rel := strings.TrimPrefix(key, srcPrefix)
		if rel == "" || rel == "." {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(rel)) {
			return fmt.Errorf("skill %q: invalid package path", skill)
		}
		// listAllObjects already returns full keys; this stays the single
		// place that pairs a relative path with its storage key.
		data, err := d.oss.GetObject(ctx, key)
		if err != nil {
			return fmt.Errorf("skill %q (%s): get %q: %w", skill, srcPrefix, rel, err)
		}
		full := filepath.Join(stage, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return fmt.Errorf("skill %q (%s): stage: %w", skill, srcPrefix, err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			return fmt.Errorf("skill %q (%s): stage: %w", skill, srcPrefix, err)
		}
		files[rel] = data
	}

	// Scan ② — mandatory.
	if d.skillScanner == nil {
		return fmt.Errorf("skill %q (%s) not materialized: content scan unavailable (no scan backend)", skill, srcPrefix)
	}
	verdict, err := d.skillScanner.ScanSkill(ctx, skill, files)
	if err != nil {
		return fmt.Errorf("skill %q (%s) not materialized: content scan unavailable: %v", skill, srcPrefix, err)
	}
	if verdict.Status == "block" {
		return fmt.Errorf("skill %q (%s) not materialized: content scan blocked: %s", skill, srcPrefix, skillFindingSummary(verdict.Findings))
	}

	if err := d.oss.Mirror(ctx, stage, dstPrefix, oss.MirrorOptions{Overwrite: true, Remove: true}); err != nil {
		return fmt.Errorf("skill %q (%s): mirror: %w", skill, srcPrefix, err)
	}
	if baselineKey != "" {
		current, err := SkillFingerprint(ctx, d.oss, dstPrefix)
		if err != nil {
			return fmt.Errorf("skill %q: verify Worker copy: %w", skill, err)
		}
		if current == "" {
			return fmt.Errorf("skill %q: empty Worker copy", skill)
		}
		if err := d.oss.PutObject(ctx, baselineKey, []byte(source+":"+current)); err != nil {
			return fmt.Errorf("skill %q: record baseline: %w", skill, err)
		}
	}
	// Audit seam (PR-A parallel form: structured log line; switches to
	// audit.Record once the capability foundation lands): what/where/how.
	logger.Info("skill materialized at assign",
		"worker", workerName, "source", srcPrefix, "skill", skill,
		"scan", verdict.Status, "files", len(files))
	return nil
}

// skillFindingSummary compacts scan findings into an error fragment
// (severity + rule id; never file contents).
func skillFindingSummary(findings []skillscan.SkillUploadFinding) string {
	if len(findings) == 0 {
		return "no findings reported"
	}
	parts := make([]string, 0, len(findings))
	for _, f := range findings {
		parts = append(parts, f.Severity+":"+f.RuleID)
	}
	return strings.Join(parts, ", ")
}

func combineSkillAssignmentErrors(first, second error) error {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return fmt.Errorf("%v; %v", first, second)
}

func remoteSkillNames(sources []v1beta1.RemoteSkillSource) []string {
	seen := make(map[string]struct{})
	names := make([]string, 0)
	for _, source := range sources {
		for _, skill := range source.Skills {
			if skill.Name == "" {
				continue
			}
			if _, ok := seen[skill.Name]; ok {
				continue
			}
			seen[skill.Name] = struct{}{}
			names = append(names, skill.Name)
		}
	}
	sort.Strings(names)
	return names
}

func remoteSkillRefreshFailure(sources []v1beta1.RemoteSkillSource) string {
	seen := make(map[string]struct{})
	requests := make([]string, 0)
	for _, source := range sources {
		for _, skill := range source.Skills {
			name := strings.TrimSpace(skill.Name)
			if name == "" {
				continue
			}
			description := name
			switch {
			case skill.Version != "":
				description += fmt.Sprintf(" (version=%q)", skill.Version)
			case skill.Label != "":
				description += fmt.Sprintf(" (label=%q)", skill.Label)
			}
			if _, ok := seen[description]; ok {
				continue
			}
			seen[description] = struct{}{}
			requests = append(requests, description)
		}
	}
	sort.Strings(requests)
	if len(requests) == 0 {
		return "remote Skill refresh failed"
	}
	return "remote Skill refresh failed for " + strings.Join(requests, ", ")
}

func redactRemoteSkillSource(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid remote source>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// missingWorkerSkills checks the canonical object-storage contract consumed by
// every Worker runtime. Runtime-specific workspaces are derived from this
// prefix by the Worker sync layer and are not authoritative distribution
// targets.
func (d *Deployer) missingWorkerSkills(ctx context.Context, workerName string, skills []string) ([]string, error) {
	if d.oss == nil {
		return nil, fmt.Errorf("object storage is not configured")
	}
	missing := make([]string, 0)
	for _, skill := range skills {
		key := fmt.Sprintf("agents/%s/skills/%s/SKILL.md", workerName, skill)
		if err := d.oss.Stat(ctx, key); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				missing = append(missing, skill)
				continue
			}
			return nil, fmt.Errorf("stat %s: %w", key, err)
		}
	}
	return missing, nil
}

func (d *Deployer) PrepareWorkerDeps(ctx context.Context, req WorkerDepsPrepareRequest) error {
	if req.WorkerName == "" {
		return fmt.Errorf("worker deps: workerName is required")
	}
	if req.TokenSubPath == "" && req.EnvSubPath == "" && req.DataSubPath == "" {
		return fmt.Errorf("worker deps: at least one subPath is required")
	}
	store := req.Storage
	if store == nil {
		store = d.oss
	}
	if store == nil {
		return fmt.Errorf("worker deps: object storage client is required")
	}
	objects := map[string][]byte{}
	if req.DataSubPath != "" {
		objects[workerDepsObjectKey(req.DataSubPath, ".agentteams-keep")] = nil
	}
	if req.UseToken {
		if req.TokenSubPath == "" {
			return fmt.Errorf("worker deps: tokenSubPath is required")
		}
		if req.Token == "" {
			return fmt.Errorf("worker deps: token is required")
		}
		objects[workerDepsObjectKey(req.TokenSubPath, "token")] = []byte(req.Token)
	}
	if req.UseEnv {
		if req.EnvSubPath == "" {
			return fmt.Errorf("worker deps: envSubPath is required")
		}
		objects[workerDepsObjectKey(req.EnvSubPath, "env")] = []byte(workerDepsEnvFile(req.Env))
	}
	keys := make([]string, 0, len(objects))
	for key := range objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := store.PutObject(ctx, key, objects[key]); err != nil {
			return fmt.Errorf("write worker deps %s: %w", key, err)
		}
	}
	for _, key := range keys {
		if err := store.Stat(ctx, key); err != nil {
			return fmt.Errorf("verify worker deps %s: %w", key, err)
		}
	}
	return nil
}

func workerDepsObjectKey(subPath, fileName string) string {
	return strings.Trim(subPath, "/") + "/" + fileName
}

func workerDepsEnvFile(env map[string]string) string {
	keys := make([]string, 0, len(env))
	for key := range env {
		if validEnvKey(key) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		b.WriteString("export ")
		b.WriteString(key)
		b.WriteString("=")
		b.WriteString(shellSingleQuote(env[key]))
		b.WriteByte('\n')
	}
	return b.String()
}

func validEnvKey(key string) bool {
	if key == "" {
		return false
	}
	first := key[0]
	if !((first >= 'A' && first <= 'Z') || (first >= 'a' && first <= 'z') || first == '_') {
		return false
	}
	for i := 1; i < len(key); i++ {
		ch := key[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' {
			continue
		}
		return false
	}
	return true
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func (d *Deployer) seedLocalAgentFiles(ctx context.Context, localAgentDir, agentPrefix string, excludedTopLevel map[string]struct{}) error {
	info, err := os.Stat(localAgentDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}

	logger := log.FromContext(ctx)
	var seeded []string
	err = filepath.WalkDir(localAgentDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}

		rel, err := filepath.Rel(localAgentDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if _, excluded := excludedTopLevel[rel]; excluded {
			return nil
		}

		key := agentPrefix + "/" + rel
		if _, err := d.oss.GetObject(ctx, key); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := d.oss.PutFile(ctx, path, key); err != nil {
			return err
		}
		seeded = append(seeded, rel)
		return nil
	})
	if err != nil {
		return err
	}
	if len(seeded) > 0 {
		logger.Info("agent seed-only files pushed to storage", "target", agentPrefix, "files", seeded)
	}
	return nil
}

type nacosClientKey struct {
	nacosAddr string
	namespace string
	authType  string
	resources string
}

func (d *Deployer) pushRemoteSkills(ctx context.Context, workerName, agentPrefix string, remoteSkills []v1beta1.RemoteSkillSource) error {
	if len(remoteSkills) == 0 {
		return nil
	}

	logger := log.FromContext(ctx)
	logger.Info("pushing remote skills", "worker", workerName, "sources", len(remoteSkills))
	clients := map[nacosClientKey]*executor.NacosAIClient{}

	for _, source := range remoteSkills {
		safeSource := redactRemoteSkillSource(source.Source)
		if len(source.Skills) == 0 {
			return fmt.Errorf("remoteSkills source %q has empty skills list", safeSource)
		}
		for _, skill := range source.Skills {
			if strings.TrimSpace(skill.Name) == "" {
				return fmt.Errorf("remoteSkills source %q has an entry with empty name", safeSource)
			}
			if skill.Version != "" && skill.Label != "" {
				return fmt.Errorf("remote skill %q in source %q cannot set both version and label", skill.Name, safeSource)
			}
		}

		nacosAddr, namespace, err := parseNacosRemoteSource(source.Source)
		if err != nil {
			return fmt.Errorf("invalid remoteSkills.source %q: %w", safeSource, err)
		}

		authType, err := mapRemoteSkillAuthType(source.AuthType)
		if err != nil {
			return fmt.Errorf("invalid remoteSkills.authType for source %q: %w", safeSource, err)
		}

		stsResources := remoteSkillSTSResources(source.Skills)
		key := nacosClientKey{nacosAddr: nacosAddr, namespace: namespace, authType: authType}
		var opts []executor.NacosAIClientOption
		if authType == "sts-agentteams" {
			key.resources = strings.Join(stsResources, ",")
			opts = append(opts, executor.WithNacosSTSResources(stsResources))
		}
		client, ok := clients[key]
		if !ok {
			logger.Info("connecting to nacos", "worker", workerName, "source", safeSource, "authType", authType)
			client, err = executor.NewNacosAIClient(ctx, nacosAddr, namespace, authType, d.nacosCredClient, opts...)
			if err != nil {
				return fmt.Errorf("connect to nacos source %q: %w", safeSource, err)
			}
			clients[key] = client
		}

		for _, skill := range source.Skills {
			tmpDir, err := os.MkdirTemp("", "nacos-skill-")
			if err != nil {
				return fmt.Errorf("create temp dir for skill %q: %w", skill.Name, err)
			}
			defer os.RemoveAll(tmpDir)

			if err := client.GetSkill(ctx, skill.Name, tmpDir, skill.Version, skill.Label); err != nil {
				return fmt.Errorf("fetch remote skill %q from %q: %w", skill.Name, safeSource, err)
			}
			logger.Info("remote skill fetched, mirroring to OSS",
				"worker", workerName,
				"source", safeSource,
				"skill", skill.Name,
				"version", skill.Version,
				"label", skill.Label)

			src := filepath.Join(tmpDir, skill.Name) + "/"
			dst := agentPrefix + "/skills/" + skill.Name + "/"
			if err := d.oss.Mirror(ctx, src, dst, oss.MirrorOptions{Overwrite: true}); err != nil {
				return fmt.Errorf("mirror remote skill %q from %q to OSS: %w", skill.Name, safeSource, err)
			}
			logger.Info("remote skill pushed",
				"worker", workerName,
				"source", safeSource,
				"skill", skill.Name,
				"version", skill.Version,
				"label", skill.Label)
		}
	}

	return nil
}

func mapRemoteSkillAuthType(raw string) (string, error) {
	authType := strings.TrimSpace(raw)
	switch authType {
	case "", "sts-agentteams", "nacos", "none":
		return authType, nil
	default:
		return "", fmt.Errorf("unsupported authType %q", raw)
	}
}

func remoteSkillSTSResources(skills []v1beta1.RemoteSkill) []string {
	seen := make(map[string]struct{}, len(skills))
	for _, skill := range skills {
		name := strings.TrimSpace(skill.Name)
		if name == "" {
			continue
		}
		seen["skill/"+name] = struct{}{}
	}
	resources := make([]string, 0, len(seen))
	for res := range seen {
		resources = append(resources, res)
	}
	sort.Strings(resources)
	return resources
}

func parseNacosRemoteSource(raw string) (nacosAddr, namespace string, err error) {
	if !strings.HasPrefix(raw, "nacos://") {
		return "", "", fmt.Errorf("source must use nacos:// scheme")
	}

	parsed, err := url.Parse("http://" + strings.TrimPrefix(raw, "nacos://"))
	if err != nil {
		return "", "", err
	}
	if parsed.Host == "" {
		return "", "", fmt.Errorf("missing host")
	}

	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 1 || parts[0] == "" {
		return "", "", fmt.Errorf("expected nacos://host:port/{namespace-id}")
	}

	nacosAddr = parsed.Host
	if parsed.User != nil {
		nacosAddr = parsed.User.String() + "@" + parsed.Host
	}
	return nacosAddr, parts[0], nil
}

// CleanupOSSData removes all agent data from OSS for a deleted worker.
// CleanLegacyPasswordFiles removes credentials/matrix/password from OSS for
// all listed agents. Called when switching from managerConfig password mode to
// AppService mode to prevent stale password files from lingering.
func (d *Deployer) CleanLegacyPasswordFiles(ctx context.Context, names []string) error {
	logger := log.FromContext(ctx).WithName("password-cleanup")
	for _, name := range names {
		key := fmt.Sprintf("agents/%s/credentials/matrix/password", name)
		if err := d.oss.DeleteObject(ctx, key); err != nil {
			logger.Error(err, "failed to delete managerConfig password file (non-fatal)", "name", name)
		}
	}
	return nil
}

func (d *Deployer) CleanupOSSData(ctx context.Context, workerName string) error {
	agentPrefix := fmt.Sprintf("agents/%s/", workerName)
	return d.oss.DeletePrefix(ctx, agentPrefix)
}

// EnsureTeamStorage creates the shared storage directories for a team.
func (d *Deployer) EnsureTeamStorage(ctx context.Context, teamName string) error {
	prefix := fmt.Sprintf("teams/%s/", teamName)
	if err := d.ensureDirectoryObject(ctx, prefix); err != nil {
		return fmt.Errorf("create %s: %w", prefix, err)
	}
	if err := d.ensureDirectoryObject(ctx, prefix+"shared/"); err != nil {
		return fmt.Errorf("create %sshared/: %w", prefix, err)
	}
	// skills/ is the team-skill layer (catalog ?team= half, materialize-at-
	// assign source); the .keep makes it explicit in listings. List-on-read
	// tolerates its absence, so the seed is cosmetic for the API.
	for _, subdir := range []string{"shared/tasks/", "shared/projects/", "shared/knowledge/", "skills/"} {
		if err := d.oss.PutObject(ctx, prefix+subdir+".keep", []byte("")); err != nil {
			return fmt.Errorf("create %s%s: %w", prefix, subdir, err)
		}
	}
	return nil
}

func (d *Deployer) ensureDirectoryObject(ctx context.Context, key string) error {
	if key == "" || !strings.HasSuffix(key, "/") {
		return fmt.Errorf("directory object key must end with /: %q", key)
	}
	return d.oss.PutObject(ctx, key+".agentteams-keep", []byte(""))
}

// EnsureHumanStorage creates the per-human file area (#1414 P1) under
// humans/<username>/: a files/ directory (the human's working files,
// served by the human-file API) and a .trash/ directory (soft-deleted
// files). Idempotent — marker objects are re-put on every reconcile.
// memory/ and digest/ are deliberately NOT created in P1.
func (d *Deployer) EnsureHumanStorage(ctx context.Context, human *v1beta1.Human) error {
	username := human.Spec.EffectiveUsername(human.Name)
	prefix := fmt.Sprintf("humans/%s/", username)
	for _, subdir := range []string{"files/", ".trash/"} {
		if err := d.oss.PutObject(ctx, prefix+subdir+".keep", []byte("")); err != nil {
			return fmt.Errorf("create %s%s: %w", prefix, subdir, err)
		}
	}
	return nil
}

// --- Manager Config Deployment ---

// ManagerDeployRequest describes a Manager config deployment (create or update).
type ManagerDeployRequest struct {
	Observability  *observability.WorkerSettings
	Name           string
	Generation     int64
	MatrixUserID   string
	RoomID         string
	Spec           v1beta1.ManagerSpec
	PromptSource   string
	MatrixToken    string
	GatewayKey     string
	MatrixPassword string

	// MCP servers declared in spec.mcpServers. The deployer translates this into
	// mcporter-servers.json and injects Authorization: Bearer <GatewayKey>.
	McpServers []v1beta1.MCPServer

	// AIGatewayURL overrides the cluster-wide AI Gateway URL when modelProvider is set.
	AIGatewayURL string

	IsUpdate bool
}

// DeployManagerConfig generates and pushes Manager configuration files to OSS.
// Role identity is shared across Harnesses. Legacy adapters also receive their
// native config projection and the common Manager prompt/skills.
func (d *Deployer) DeployManagerConfig(ctx context.Context, req ManagerDeployRequest) error {
	if req.Spec.DeploymentRuntime() == "qwenpaw" || req.Spec.DeploymentRuntime() == "copaw" {
		req.Spec.Runtime = "qwenpaw"
	}
	if backend.UsesMemberRuntimeConfig(req.Spec.DeploymentRuntime()) {
		return d.deployManagerRuntimeConfig(ctx, req)
	}
	logger := log.FromContext(ctx)
	agentPrefix := "agents/manager"

	// --- openclaw.json ---
	// The generator maps the runtime name to the persisted Matrix account.
	var managerHeartbeat *agentconfig.HeartbeatConfig
	if req.Spec.DeploymentRuntime() == "openclaw" || req.Spec.DeploymentRuntime() == "" {
		managerHeartbeat = &agentconfig.HeartbeatConfig{
			Enabled: req.Spec.Config.HeartbeatInterval != "0m",
			Every:   req.Spec.Config.HeartbeatInterval,
		}
	}
	configJSON, err := d.agentConfig.GenerateOpenClawConfig(agentconfig.WorkerConfigRequest{
		WorkerName:    "manager",
		Heartbeat:     managerHeartbeat,
		MatrixToken:   req.MatrixToken,
		GatewayKey:    req.GatewayKey,
		ModelName:     req.Spec.Model,
		ModelProvider: req.Spec.ModelProvider,
		AIGatewayURL:  req.AIGatewayURL,
		Runtime:       req.Spec.DeploymentRuntime(),
	})
	if err != nil {
		return fmt.Errorf("config generation failed: %w", err)
	}
	// Use ManagerConfigStore to write Manager config with mutex protection,
	// merging groupAllowFrom to avoid overwriting team leader additions.
	if d.managerConfig != nil && d.managerConfig.Enabled() {
		if err := d.managerConfig.PutManagerConfig(configJSON); err != nil {
			return fmt.Errorf("config push to storage failed: %w", err)
		}
	} else {
		if err := d.oss.PutObject(ctx, agentPrefix+"/openclaw.json", configJSON); err != nil {
			return fmt.Errorf("config push to storage failed: %w", err)
		}
	}

	if req.PromptSource != v1beta1.PromptSourceWorkspace || !backend.SupportsWorkspacePrompt(req.Spec.DeploymentRuntime()) {
		// --- SOUL.md: inline > external ref ---
		soulContent := req.Spec.Soul
		if soulContent != "" {
			if err := d.oss.PutObject(ctx, agentPrefix+"/SOUL.md", []byte(soulContent)); err != nil {
				logger.Error(err, "SOUL.md push failed (non-fatal)")
			}
		}

		agentsContent := req.Spec.Agents
		if agentsContent == "" && req.Spec.Package != "" {
			if content, err := d.oss.GetObject(ctx, agentPrefix+"/AGENTS.md"); err == nil {
				agentsContent = string(content)
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		if err := d.prepareAndPushAgentsMD(ctx, "manager", agentPrefix, "manager", req.Spec.DeploymentRuntime(), "", "", "", nil, agentsContent); err != nil {
			return err
		}
		if _, err := d.oss.GetObject(ctx, agentPrefix+"/SOUL.md"); os.IsNotExist(err) {
			if err := d.oss.PutObject(ctx, agentPrefix+"/SOUL.md", []byte("You coordinate resources and teams for your administrator.\n")); err != nil {
				return err
			}
		}
	}
	if err := d.pushBuiltinSkills(ctx, "manager", agentPrefix, "manager", req.Spec.DeploymentRuntime()); err != nil {
		return err
	}
	if err := d.pushBuiltinTopLevelFiles(ctx, "manager", agentPrefix, "manager", req.Spec.DeploymentRuntime()); err != nil {
		return err
	}

	// --- mcporter-servers.json ---
	if len(req.McpServers) > 0 {
		mcporterJSON, err := d.agentConfig.GenerateMcporterConfig(req.GatewayKey, req.McpServers)
		if err != nil {
			logger.Error(err, "mcporter config generation failed (non-fatal)")
		} else if mcporterJSON != nil {
			for _, s := range req.McpServers {
				if strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.URL) == "" {
					continue
				}
				if !d.agentConfig.IsTrustedMCPHost(s.URL) {
					logger.Info("mcporter entry not on the trusted gateway host; gateway credential not attached",
						"server", s.Name, "url", s.URL)
				}
			}
			if err := d.oss.PutObject(ctx, agentPrefix+"/mcporter-servers.json", mcporterJSON); err != nil {
				logger.Error(err, "mcporter config push failed (non-fatal)")
			}
		}
	}

	// --- Matrix password for E2EE re-login ---
	if req.MatrixPassword != "" {
		if err := d.oss.PutObject(ctx, agentPrefix+"/credentials/matrix/password", []byte(req.MatrixPassword)); err != nil {
			logger.Error(err, "failed to write Matrix password to storage (non-fatal)")
		}
	}

	return d.deployManagerRuntimeConfig(ctx, req)
}

// --- Internal helpers ---

func redactPackageURI(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	if username := u.User.Username(); username != "" {
		u.User = url.User(username)
	} else {
		u.User = nil
	}
	return u.String()
}

// prepareAndPushAgentsMD merges the builtin AGENTS.md section and injects
// coordination context in a single OSS read-write cycle.
func (d *Deployer) prepareAndPushAgentsMD(ctx context.Context, workerName, agentPrefix, role, runtime, teamName, teamLeaderName, teamAdminMatrixID string, teamCoordinatorIDs []string, inlineAgents string) error {
	logger := log.FromContext(ctx)
	builtinPath := filepath.Join(d.builtinAgentDir(role, runtime), "AGENTS.md")
	builtinContent, err := os.ReadFile(builtinPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read builtin AGENTS.md: %w", err)
	}
	if len(builtinContent) > 0 {
		logger.Info("AGENTS.md builtin template loaded", "worker", workerName, "role", role, "runtime", runtime, "path", builtinPath, "bytes", len(builtinContent))
	} else {
		logger.Info("AGENTS.md builtin template not found", "worker", workerName, "role", role, "runtime", runtime, "path", builtinPath)
	}
	if len(builtinContent) > 0 && role != "manager" && runtime != backend.RuntimeCodex && runtime != backend.RuntimeAntigravity && backend.SupportsDockerWorkerVolume(runtime) {
		builtinContent = append(builtinContent, []byte("\n\nWhen /opt/agent-data is available, keep your personal persistent files there. Install persistent tools and dependencies under /opt/agent-data/tools, with executables in /opt/agent-data/tools/bin. Keep Task deliverables in the Task output directory.\n")...)
	}

	// Priority: inline spec (user intent) > OSS (from package).
	// Read inline directly from memory to avoid local file race with background mc mirror.
	var content string
	var existing []byte
	existingLoaded := false
	source := "oss"
	if inlineAgents != "" {
		content = inlineAgents
		source = "inline spec.agents"
		if current, readErr := d.oss.GetObject(ctx, agentPrefix+"/AGENTS.md"); readErr == nil {
			existing = current
			existingLoaded = true
		}
	}
	if content == "" && source == "oss" {
		existing, err = d.oss.GetObject(ctx, agentPrefix+"/AGENTS.md")
		if err != nil {
			if os.IsNotExist(err) {
				logger.Info("AGENTS.md package/OSS source not found", "worker", workerName, "key", agentPrefix+"/AGENTS.md")
			} else {
				logger.Error(err, "AGENTS.md package/OSS source read failed; continuing with empty content", "worker", workerName, "key", agentPrefix+"/AGENTS.md")
			}
		} else {
			existingLoaded = true
			logger.Info("AGENTS.md package/OSS source loaded", "worker", workerName, "key", agentPrefix+"/AGENTS.md", "bytes", len(existing), "hasBuiltinMarkers", strings.Contains(string(existing), "<!-- agentteams-builtin-start -->"))
		}
		content = string(existing)
		// Old Manager builtins can name a different Harness's CLI. Replace
		// those instructions while preserving custom text outside marked builtins.
		if role == "manager" && !strings.Contains(content, "<!-- agentteams-builtin-end -->") {
			content = ""
		}
	}
	logger.Info("AGENTS.md source selected", "worker", workerName, "source", source, "bytes", len(content), "hasBuiltinMarkers", strings.Contains(content, "<!-- agentteams-builtin-start -->"))
	if len(builtinContent) > 0 {
		sourceBytes := len(content)
		content = agentconfig.MergeBuiltinSection(content, string(builtinContent))
		logger.Info("AGENTS.md builtin section merged", "worker", workerName, "source", source, "builtinBytes", len(builtinContent), "sourceBytes", sourceBytes, "resultBytes", len(content))
	}
	// A steady-state reconcile re-renders the same markers. Skipping the write
	// keeps the object version stable and avoids waking a worker-side watcher
	// for content that did not change.
	writeAgents := func() error {
		if existingLoaded && string(existing) == content {
			logger.Info("AGENTS.md unchanged, skipping storage write", "worker", workerName, "key", agentPrefix+"/AGENTS.md")
			return nil
		}
		return d.oss.PutObject(ctx, agentPrefix+"/AGENTS.md", []byte(content))
	}

	// Team leaders get their coordination context from TeamReconciler.InjectCoordinationContext
	// which has the full context (room IDs, worker list). Skip here to avoid overwriting.
	if role != "team_leader" && role != "manager" {
		if role == "standalone" && hasTeamContext(content) {
			logger.Info("AGENTS.md team coordination context preserved", "worker", workerName, "role", role, "reason", "worker is likely referenced by a Team-reference Team")
			if err := writeAgents(); err != nil {
				return err
			}
			logger.Info("AGENTS.md pushed to storage", "worker", workerName, "key", agentPrefix+"/AGENTS.md", "bytes", len(content), "source", source)
			return nil
		}
		coordCtx := agentconfig.CoordinationContext{
			ManagerLocalpart:   d.agentConfig.ManagerLocalpart(),
			WorkerName:         workerName,
			MatrixDomain:       d.matrixDomain,
			TeamName:           teamName,
			TeamLeaderName:     teamLeaderName,
			TeamAdminID:        teamAdminMatrixID,
			TeamCoordinatorIDs: teamCoordinatorIDs,
		}
		if teamLeaderName != "" {
			coordCtx.Role = "worker"
		} else {
			coordCtx.Role = "standalone"
		}
		content = agentconfig.InjectCoordinationContext(content, coordCtx)
		logger.Info("AGENTS.md coordination context injected", "worker", workerName, "role", coordCtx.Role, "team", teamName, "teamLeader", teamLeaderName, "coordinatorCount", len(teamCoordinatorIDs), "resultBytes", len(content))
	} else {
		logger.Info("AGENTS.md coordination context skipped", "worker", workerName, "role", role, "reason", "team leader context is injected after room IDs are known")
	}

	if err := writeAgents(); err != nil {
		return err
	}
	logger.Info("AGENTS.md pushed to storage", "worker", workerName, "key", agentPrefix+"/AGENTS.md", "bytes", len(content), "source", source)
	return nil
}

func hasTeamContext(content string) bool {
	if !strings.Contains(content, "<!-- agentteams-team-context-start -->") {
		return false
	}
	return strings.Contains(content, "Do NOT @mention Manager") ||
		strings.Contains(content, "- **Team Workers**:") ||
		strings.Contains(content, "- **Team Room**:")
}

// pushBuiltinSkills copies builtin skill directories to the worker's OSS prefix.
// Skills are read from the local agent template directory baked into the controller image.
func (d *Deployer) pushBuiltinSkills(ctx context.Context, workerName, agentPrefix, role, runtime string) error {
	skillsDir := filepath.Join(d.builtinAgentDir(role, runtime), "skills")
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // no builtin skills for this role/runtime
		}
		return err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillName := entry.Name()
		src := skillsDir + "/" + skillName + "/"
		dst := agentPrefix + "/skills/" + skillName + "/"
		if err := d.oss.Mirror(ctx, src, dst, oss.MirrorOptions{Overwrite: true}); err != nil {
			return fmt.Errorf("push skill %s: %w", skillName, err)
		}
	}
	return nil
}

func (d *Deployer) pushBuiltinTopLevelFiles(ctx context.Context, workerName, agentPrefix, role, runtime string) error {
	agentDir := d.builtinAgentDir(role, runtime)
	for _, name := range []string{"HEARTBEAT.md"} {
		ossKey := agentPrefix + "/" + name
		if existing, _ := d.oss.GetObject(ctx, ossKey); existing != nil {
			log.FromContext(ctx).Info("seed-only: skipping (already in MinIO)", "file", name, "worker", workerName)
			continue
		}
		src := filepath.Join(agentDir, name)
		content, err := os.ReadFile(src)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if err := d.oss.PutObject(ctx, ossKey, content); err != nil {
			return err
		}
	}
	return nil
}

func (d *Deployer) builtinAgentDir(role, runtime string) string {
	return BuiltinAgentDir(d.workerAgentDir, role, runtime)
}

// mergeUserPluginConfig preserves user-customized plugin entries from an
// existing openclaw.json when regenerating config on update. The generated
// config provides defaults for any new entries; existing user-modified
// entries override generated values so that customizations (e.g. memory-core
// dreaming schedule) survive controller reconciles.
//
// It also preserves channels.matrix.groupAllowFrom and channels.matrix.dm.allowFrom
// from the existing config, because TeamReconciler in the Team-reference flow
// overrides these to [leader, admin] for team members. WorkerReconciler is
// team-agnostic and would otherwise revert them to standalone [manager, admin]
// on every reconcile, breaking team-scoped task delivery.
// openclawConfigEqual reports whether two openclaw.json payloads carry the
// same configuration. The comparison is on unmarshaled values: the storage
// merge path re-marshals through new maps, so byte order is not stable even
// for identical content.
func openclawConfigEqual(a, b []byte) bool {
	var av, bv interface{}
	if err := json.Unmarshal(a, &av); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

func mergeUserPluginConfig(generatedJSON, existingJSON []byte) ([]byte, error) {
	var generated, existing map[string]interface{}
	if err := json.Unmarshal(generatedJSON, &generated); err != nil {
		return generatedJSON, err
	}
	if err := json.Unmarshal(existingJSON, &existing); err != nil {
		return generatedJSON, err
	}

	preserveChannelMatrixAllowFrom(generated, existing)

	genPlugins, _ := generated["plugins"].(map[string]interface{})
	existPlugins, _ := existing["plugins"].(map[string]interface{})
	if genPlugins == nil || existPlugins == nil {
		return json.MarshalIndent(generated, "", "  ")
	}

	// Merge plugin entries: generated provides base/defaults, existing
	// user-modified values override. This preserves user customizations
	// of memory-core, diagnostics-otel, etc. while letting the controller
	// inject new default entries on upgrade.
	genEntries, _ := genPlugins["entries"].(map[string]interface{})
	existEntries, _ := existPlugins["entries"].(map[string]interface{})
	if existEntries != nil && genEntries != nil {
		merged := make(map[string]interface{})
		for k, v := range genEntries {
			merged[k] = v
		}
		for k, v := range existEntries {
			if genV, has := merged[k]; has {
				merged[k] = deepMergeMap(toMap(genV), toMap(v))
			} else {
				merged[k] = v
			}
		}
		genPlugins["entries"] = merged
	}

	// Union plugin load paths so user-added extension directories survive.
	genLoad, _ := genPlugins["load"].(map[string]interface{})
	existLoad, _ := existPlugins["load"].(map[string]interface{})
	if genLoad != nil && existLoad != nil {
		genPaths := toStringSliceCompat(genLoad["paths"])
		existPaths := toStringSliceCompat(existLoad["paths"])
		seen := make(map[string]bool, len(genPaths)+len(existPaths))
		var unionPaths []string
		for _, p := range genPaths {
			if !seen[p] {
				seen[p] = true
				unionPaths = append(unionPaths, p)
			}
		}
		for _, p := range existPaths {
			if !seen[p] {
				seen[p] = true
				unionPaths = append(unionPaths, p)
			}
		}
		genLoad["paths"] = unionPaths
	}

	return json.MarshalIndent(generated, "", "  ")
}

func toMap(v interface{}) map[string]interface{} {
	if m, ok := v.(map[string]interface{}); ok {
		return m
	}
	return nil
}

// preserveChannelMatrixAllowFrom copies channels.matrix.groupAllowFrom and
// channels.matrix.dm.allowFrom from existing into generated when the existing
// values are non-empty. This ensures TeamReconciler-injected team-mode
// channel policies are not reverted to standalone defaults on every Worker
// reconcile.
func preserveChannelMatrixAllowFrom(generated, existing map[string]interface{}) {
	existChannels, _ := existing["channels"].(map[string]interface{})
	if existChannels == nil {
		return
	}
	existMatrix, _ := existChannels["matrix"].(map[string]interface{})
	if existMatrix == nil {
		return
	}

	genChannels, _ := generated["channels"].(map[string]interface{})
	if genChannels == nil {
		genChannels = make(map[string]interface{})
		generated["channels"] = genChannels
	}
	genMatrix, _ := genChannels["matrix"].(map[string]interface{})
	if genMatrix == nil {
		genMatrix = make(map[string]interface{})
		genChannels["matrix"] = genMatrix
	}

	if existAllow, ok := existMatrix["groupAllowFrom"].([]interface{}); ok && len(existAllow) > 0 {
		genMatrix["groupAllowFrom"] = existAllow
	}
	if existDM, ok := existMatrix["dm"].(map[string]interface{}); ok {
		genDM, _ := genMatrix["dm"].(map[string]interface{})
		if genDM == nil {
			genDM = make(map[string]interface{})
			genMatrix["dm"] = genDM
		}
		if existDMAllow, ok := existDM["allowFrom"].([]interface{}); ok && len(existDMAllow) > 0 {
			genDM["allowFrom"] = existDMAllow
		}
	}
}

// deepMergeMap recursively merges override into base; override wins on
// leaf-level conflicts. Both inputs must be non-nil (caller guards).
func deepMergeMap(base, override map[string]interface{}) map[string]interface{} {
	if base == nil {
		return override
	}
	if override == nil {
		return base
	}
	result := make(map[string]interface{}, len(base)+len(override))
	for k, v := range base {
		result[k] = v
	}
	for k, ov := range override {
		bv, exists := result[k]
		if !exists {
			result[k] = ov
			continue
		}
		bMap, bIsMap := bv.(map[string]interface{})
		oMap, oIsMap := ov.(map[string]interface{})
		if bIsMap && oIsMap {
			result[k] = deepMergeMap(bMap, oMap)
		} else {
			result[k] = ov
		}
	}
	return result
}

func toStringSliceCompat(v interface{}) []string {
	if v == nil {
		return nil
	}
	switch arr := v.(type) {
	case []interface{}:
		var result []string
		for _, item := range arr {
			if s, ok := item.(string); ok {
				result = append(result, s)
			}
		}
		return result
	case []string:
		return arr
	}
	return nil
}
