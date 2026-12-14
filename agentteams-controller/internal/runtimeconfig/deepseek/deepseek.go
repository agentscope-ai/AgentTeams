// Package deepseek exposes the DeepSeek Harness configuration surface.
package deepseek

import "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"

// Adapter is the compiled DeepSeek Harness surface adapter.
type Adapter struct{}

// New builds the adapter.
func New() *Adapter { return &Adapter{} }

// Surface implements runtimeconfig.Adapter.
//
// SurfaceVersion "2026-12-14-v9" is the current headless configuration plane
// and declares ONLY the keys the managed DSH worker image actually consumes:
//
//   - model.model   -> desired.model.model
//   - model.baseUrl -> desired.model.gatewayUrl
//
// The worker image consumes these from the controller-projected runtime.yaml.
// The entrypoint mirrors that object from shared storage once, and the Matrix
// bridge then re-pulls it per turn (refresh_runtime_config in
// deepseek-harness/scripts/matrix_bridge.py) and spawns a fresh
// `dsh --profile headless` process for every turn. The gateway endpoint, the
// prompt overlay (context.js), the MCP server list (runner.js) and the skill
// list (prepare-skills) are all read from that refreshed document, so v9
// declares AppliesNextTurn for every field this surface exposes. The write
// plane therefore reports no pendingRestart for these keys.
//
// Container-env bound settings are the only restart-bound class: model.maxTokens
// and model.wire are baked into cordis.patch.yml from the Worker env, and the
// bridge reads runtime.turnTimeoutSeconds once at start. Those keys are not
// declared by this surface version; a surface that declares them must keep
// AppliesRestart.
//
// v2 (2026-12-11) additionally declared model.provider, runtime.profile,
// runtime.permissionMode, runtime.maxTokens, plugins.profileDir,
// plugins.packages, mcp.servers and sessions.retentionDays. None of them is
// read by the worker image: model.provider is fixed by the gateway route,
// the DSH profile patch layer hard-codes llm maxTokens (16384), the profile
// plugin channel owns plugins.*, the adapter wires exactly one hard-coded
// stdio TeamHarness MCP server (desired.mcpServers is never read), and
// permission mode is a container-env lever (DSH_PERMISSION_MODE, re-applied
// by the adapter runner every turn), not a runtime.yaml field. Declaring
// them produced editable controls that silently did nothing, so they are
// removed; the values already stored in existing documents are left
// untouched.
func (*Adapter) Surface() runtimeconfig.Surface {
	return runtimeconfig.Surface{
		Runtime:        "deepseek-harness",
		RuntimeVersion: "0.1",
		// v5 (2026-12-12): the first runtime-native face. The prompt overlay is
		// read from desired.inlineConfig by the adapter context (context.js) and
		// rendered by the reconcile from the Worker spec identity/soul/agents, so
		// the write path mirrors the values onto the Worker (member_config.go) and
		// the next reconcile keeps them. The bridge re-pulls runtime.yaml each
		// turn, so these fields are next-turn (v9). The model binding stays the
		// Worker model field (v4 decision).
		// v6 (2026-12-13): the gateway endpoint is a runtime.yaml lever consumed
		// by the worker bridge per turn; the model id stays a Worker field.
		// v9 (2026-12-14): correct the apply contract — the per-turn bridge
		// refresh makes prompt/mcp/skills/gateway next-turn, not restart.
		SurfaceVersion: "2026-12-14-v9",
		Faces: []runtimeconfig.Face{
			{ID: "model", Label: "Model gateway", Fields: []runtimeconfig.Field{
				{Key: KeyModelBaseURL, Label: "Gateway base URL", Type: "string", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
			}},
			{ID: "prompt", Label: "Prompt", Fields: []runtimeconfig.Field{
				{Key: KeyPromptIdentity, Type: "string", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
				{Key: KeyPromptSoul, Type: "string", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
				{Key: KeyPromptAgents, Type: "string", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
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
