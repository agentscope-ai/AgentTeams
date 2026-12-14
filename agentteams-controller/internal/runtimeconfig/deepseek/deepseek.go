// Package deepseek exposes the DeepSeek Harness configuration surface.
package deepseek

import "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"

// Adapter is the compiled DeepSeek Harness surface adapter.
type Adapter struct{}

// New builds the adapter.
func New() *Adapter { return &Adapter{} }

// Surface implements runtimeconfig.Adapter.
//
// SurfaceVersion "2026-12-16-v13" is the merged headless configuration plane.
// It declares the keys the managed DSH worker image consumes:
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
// The worker image consumes these from the controller-projected runtime.yaml.
// The entrypoint mirrors that object from shared storage once, and the Matrix
// bridge then re-pulls it per turn (refresh_runtime_config in
// deepseek-harness/scripts/matrix_bridge.py) and spawns a fresh
// `dsh --profile headless` process for every turn. The gateway endpoint, the
// prompt overlay (context.js), the MCP server list (runner.js), the skill list
// (prepare-skills) and heartbeat.enabled are read on that refreshed path, so
// they declare AppliesNextTurn. The write plane therefore reports no
// pendingRestart for these keys.
//
// Container-env bound settings are restart-bound: model.maxTokens and
// model.wire are baked into cordis.patch.yml from the Worker env, and the
// bridge reads runtime.turnTimeoutSeconds once at start. They declare
// AppliesRestart.
//
// The model binding itself (model.model) is a Worker spec field, not a
// runtime.yaml surface key (v4 decision).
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
		// the next reconcile keeps them. The bridge re-pulls runtime.yaml each
		// turn, so the prompt fields are next-turn. The model binding stays the
		// Worker model field (v4 decision).
		// v6 (2026-12-13): the gateway endpoint is a runtime.yaml lever consumed
		// by the worker bridge per turn; the model id stays a Worker field.
		// v9 (2026-12-14): correct the apply contract — the per-turn bridge
		// refresh makes prompt/mcp/skills/gateway next-turn, not restart.
		// v13 (2026-12-16): merge the heartbeat and explicit model/runtime
		// limit keys from the parallel runtimeconfig branch, keeping the
		// next-turn contract for bridge-refreshed fields and restart for the
		// container-env bound limits.
		SurfaceVersion: "2026-12-16-v13",
		Faces: []runtimeconfig.Face{
			{ID: "model", Label: "Model gateway", Fields: []runtimeconfig.Field{
				{Key: KeyModelBaseURL, Label: "Gateway base URL", Type: "string", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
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
				{Key: KeyPromptIdentity, Type: "string", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
				{Key: KeyPromptSoul, Type: "string", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
				{Key: KeyPromptAgents, Type: "string", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
			}},
			{ID: "heartbeat", Label: "Autonomous checks", Fields: []runtimeconfig.Field{
				{Key: KeyHeartbeatEnabled, Type: "bool", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
			}},
			{ID: "mcp", Label: "MCP servers", Fields: []runtimeconfig.Field{
				{Key: KeyMCPServers, Label: "MCP servers", Type: "object", Applies: runtimeconfig.AppliesNextTurn},
			}},
			{ID: "skills", Label: "Skills", Fields: []runtimeconfig.Field{
				{Key: KeySkills, Label: "Enabled skills", Type: "string-list", Applies: runtimeconfig.AppliesNextTurn},
			}},
		},
	}
}
