// Package deepseek exposes the DeepSeek Harness configuration surface.
package deepseek

import "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"

// Adapter is the compiled DeepSeek Harness surface adapter.
type Adapter struct{}

// New builds the adapter.
func New() *Adapter { return &Adapter{} }

// Surface implements runtimeconfig.Adapter.
//
// SurfaceVersion "2026-12-13-v12" is the current headless configuration
// plane. It declares the keys the managed DSH worker image consumes:
//
//   - model:     model.baseUrl   -> desired.model.gatewayUrl
//     model.maxTokens -> desired.model.maxTokens
//     model.wire      -> desired.model.wire
//   - runtime:   runtime.turnTimeoutSeconds -> desired.runtime.turnTimeoutSeconds
//   - prompt:    prompt.identity/soul/agents -> desired.inlineConfig.*
//   - heartbeat: heartbeat.enabled -> desired.heartbeat.enabled and
//     desired.autonomousChecks.enabled
//   - mcp:       mcp.servers -> desired.mcpServers
//   - skills:    skills -> desired.skills
//
// The model binding itself (model.model) is a Worker spec field, not a
// runtime.yaml surface key (v4 decision). The worker image mirrors
// agents/<worker>/runtime/ from shared storage ONCE, in its entrypoint
// (mc mirror of agents/<worker>/runtime/), and the Matrix bridge then re-reads
// the LOCAL file per turn — so most fields declare Applies: restart and the
// write plane reports the written keys as pendingRestart. heartbeat.enabled is
// the exception: it declares AppliesNextTurn and is mirrored onto the Worker
// spec (member_config.go), so it applies on the next reconcile.
//
// v2 (2026-12-11) additionally declared model.provider, runtime.profile,
// runtime.permissionMode, runtime.maxTokens, plugins.profileDir,
// plugins.packages and sessions.retentionDays. None of them is read by the
// worker image: model.provider is fixed by the gateway route, the DSH profile
// patch layer hard-codes llm maxTokens (16384), the profile plugin channel
// owns plugins.*, and permission mode is a container-env lever
// (DSH_PERMISSION_MODE, re-applied by the adapter runner every turn), not a
// runtime.yaml field. Declaring them produced editable controls that silently
// did nothing, so they are removed; the values already stored in existing
// documents are left untouched.
func (*Adapter) Surface() runtimeconfig.Surface {
	return runtimeconfig.Surface{
		Runtime:        "deepseek-harness",
		RuntimeVersion: "0.1",
		// v5 (2026-12-12): the first runtime-native face. The prompt overlay is
		// read from desired.inlineConfig by the adapter context (context.js) and
		// rendered by the reconcile from the Worker spec identity/soul/agents, so
		// the write path mirrors the values onto the Worker (member_config.go) and
		// the next reconcile keeps them. runtime.yaml is materialised only at
		// container start, hence applies=restart for every field. The model
		// binding stays the Worker model field (v4 decision).
		SurfaceVersion: "2026-12-13-v12",
		Faces: []runtimeconfig.Face{
			{ID: "model", Label: "Model gateway", Fields: []runtimeconfig.Field{
				{Key: KeyModelBaseURL, Label: "Gateway base URL", Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassDefinition},
				{Key: KeyModelMaxTokens, Label: "Max output tokens", Type: "int", Default: runtimeconfig.DefaultModelMaxTokens, Unit: "tokens", Applies: runtimeconfig.AppliesRestart},
				{Key: KeyModelWire, Label: "Model API wire", Type: "enum", Default: runtimeconfig.DefaultModelWire, Enum: []string{"openai-completions", "openai-responses"}, Applies: runtimeconfig.AppliesRestart},
			}},
			// v10: the bridge kills a hung agent turn after this timeout. The value
			// travels as Worker env AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS; the bridge
			// re-reads it only at start, so the write reports pendingRestart.
			{ID: "runtime", Label: "Runtime limits", Fields: []runtimeconfig.Field{
				{Key: KeyRuntimeTurnTimeoutSeconds, Label: "Turn timeout seconds", Type: "int", Default: 1800, Unit: "s", Applies: runtimeconfig.AppliesRestart},
			}},
			{ID: "prompt", Label: "Prompt", Fields: []runtimeconfig.Field{
				{Key: KeyPromptIdentity, Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassDefinition},
				{Key: KeyPromptSoul, Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassDefinition},
				{Key: KeyPromptAgents, Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassDefinition},
			}},
			{ID: "heartbeat", Label: "Autonomous checks", Fields: []runtimeconfig.Field{
				{Key: KeyHeartbeatEnabled, Type: "bool", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
			}},
			{ID: "mcp", Label: "MCP servers", Fields: []runtimeconfig.Field{
				{Key: KeyMCPServers, Label: "MCP servers", Type: "object", Applies: runtimeconfig.AppliesRestart},
			}},
			{ID: "skills", Label: "Skills", Fields: []runtimeconfig.Field{
				{Key: KeySkills, Label: "Enabled skills", Type: "string-list", Applies: runtimeconfig.AppliesRestart},
			}},
		},
	}
}
