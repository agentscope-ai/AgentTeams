// Package pi exposes the Pi harness configuration surface.
package pi

import "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"

// Adapter is the compiled Pi harness surface adapter.
type Adapter struct{}

// New builds the adapter.
func New() *Adapter { return &Adapter{} }

// Surface implements runtimeconfig.Adapter.
//
// The Pi worker has no console and no worker-side config API: the entrypoint
// materialises runtime.yaml into $PI_CODING_AGENT_DIR/{models.json,settings.json,mcp.json}
// once at start, and the bridge re-runs the same renderer when it refreshes
// runtime.yaml (scripts/pi_matrix_bridge.py). It then recycles idle room
// processes, so model/settings/MCP fields are applies=next-turn. Runtime
// limits are read by the bridge at start and remain applies=restart. The
// Worker model id/provider stay on the unified model selector (PUT /workers).
//
// Surface history: v4 declared only the model binding; v5/v6 added the gateway
// endpoint and the four bridge limits; v7 kept those while claiming nothing
// else was consumed. v8 (2026-12-14) adds the Pi 1.7.0 native surfaces the
// audit confirmed are consumed by a headless worker: settings.json (tools,
// thinking, compaction, retry), mcp.json (Worker spec mcpServers -> desired
// mcpServers) and the models.json capability metadata derived from the
// controller model catalog (input, contextWindow) or overridable here
// (maxTokens, contextWindow, reasoning). Credentials, TUI/display settings,
// sessionDir and per-package extension schemas are deliberately not exposed.
func (*Adapter) Surface() runtimeconfig.Surface {
	return runtimeconfig.Surface{
		Runtime:        "pi",
		RuntimeVersion: "0.1",
		SurfaceVersion: "2026-12-15-v10",
		Faces: []runtimeconfig.Face{
			{ID: "model", Label: "Model gateway", Fields: []runtimeconfig.Field{
				// The override is optional and can be cleared with an empty
				// string; the entrypoint writes the resolved URL into
				// models.json. A non-empty value must share the origin of the
				// gateway route already resolved for the member (see
				// runtimeconfig.ParseGatewayURL / SameGatewayOrigin).
				{Key: KeyModelBaseURL, Label: "Gateway base URL (optional override)", Type: "string", Applies: runtimeconfig.AppliesNextTurn, Class: runtimeconfig.ClassDefinition},
				{Key: KeyModelWire, Label: "Model API wire", Type: "enum", Default: runtimeconfig.DefaultModelWire, Enum: []string{"openai-completions", "openai-responses"}, Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeyModelMaxTokens, Label: "Max output tokens", Type: "int", Default: runtimeconfig.DefaultModelMaxTokens, Unit: "tokens", Applies: runtimeconfig.AppliesNextTurn},
				// contextWindow defaults to the controller model catalog; setting
				// it here overrides that per worker. 0 clears the override.
				{Key: KeyModelContextWindow, Label: "Context window", Type: "int", Unit: "tokens", Applies: runtimeconfig.AppliesNextTurn},
				// Pi marks a model as reasoning-capable from this flag. It stays
				// off unless the gateway/model is verified to accept thinking
				// parameters; enabling it is an explicit choice.
				{Key: KeyModelReasoning, Label: "Model supports reasoning", Type: "bool", Default: false, Applies: runtimeconfig.AppliesNextTurn},
			}},
			{ID: "settings", Label: "Pi settings", Fields: []runtimeconfig.Field{
				{Key: KeySettingsDefaultTools, Label: "Default tools", Type: "string-list", Default: []string{"read", "bash", "edit", "write"}, Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsDefaultThinkingLevel, Label: "Default thinking level", Type: "enum", Default: "medium", Enum: []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}, Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsCompactionEnabled, Label: "Compaction enabled", Type: "bool", Default: true, Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsCompactionReserveTokens, Label: "Compaction reserve tokens", Type: "int", Default: runtimeconfig.DefaultPiCompactionReserveTokens, Unit: "tokens", Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsCompactionKeepRecentTokens, Label: "Compaction keep recent tokens", Type: "int", Default: 20000, Unit: "tokens", Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsRetryEnabled, Label: "Retry enabled", Type: "bool", Default: true, Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsRetryMaxRetries, Label: "Retry max attempts", Type: "int", Default: 3, Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsRetryBaseDelayMs, Label: "Retry base delay", Type: "int", Default: 2000, Unit: "ms", Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsRetryMaxAgentDelayMs, Label: "Retry max agent delay", Type: "int", Default: 60000, Unit: "ms", Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsRetryProviderMaxRetryDelayMs, Label: "Retry provider max delay", Type: "int", Default: 60000, Unit: "ms", Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsBranchSummaryReserveTokens, Label: "Branch summary reserve tokens", Type: "int", Default: 16384, Unit: "tokens", Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsBranchSummarySkipPrompt, Label: "Branch summary skip prompt", Type: "bool", Default: false, Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsCodemodeMode, Label: "Codemode mode", Type: "enum", Default: "on", Enum: []string{"on", "only"}, Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsCodemodeInlineBudget, Label: "Codemode inline budget", Type: "int", Default: 3000, Unit: "tokens", Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsEnableSkillCommands, Label: "Enable skill commands", Type: "bool", Default: true, Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsSteeringMode, Label: "Steering mode", Type: "enum", Default: "one-at-a-time", Enum: []string{"all", "one-at-a-time"}, Applies: runtimeconfig.AppliesNextTurn},
				{Key: KeySettingsFollowUpMode, Label: "Follow-up mode", Type: "enum", Default: "one-at-a-time", Enum: []string{"all", "one-at-a-time"}, Applies: runtimeconfig.AppliesNextTurn},
			}},
			{ID: "mcp", Label: "MCP servers", Fields: []runtimeconfig.Field{
				{Key: KeyMCPServers, Label: "MCP servers", Type: "object", Applies: runtimeconfig.AppliesNextTurn},
			}},
			{ID: "runtime", Label: "Runtime limits", Fields: []runtimeconfig.Field{
				{Key: KeyRuntimeMaxRoomProcesses, Label: "Max room processes", Type: "int", Default: 16, Unit: "processes", Applies: runtimeconfig.AppliesRestart},
				{Key: KeyRuntimeIdleReapMinutes, Label: "Idle reap minutes", Type: "int", Default: 30, Unit: "min", Applies: runtimeconfig.AppliesRestart},
				{Key: KeyRuntimeTurnTimeoutSeconds, Label: "Turn timeout seconds", Type: "int", Default: 1800, Unit: "s", Applies: runtimeconfig.AppliesRestart},
				{Key: KeyRuntimeMirrorIntervalSeconds, Label: "Mirror interval seconds", Type: "int", Default: 60, Unit: "s", Applies: runtimeconfig.AppliesRestart},
				{Key: KeyRuntimePackageOpTimeoutSeconds, Label: "Package operation timeout", Type: "int", Default: runtimeconfig.DefaultPiPackageOpTimeoutSeconds, Unit: "s", Applies: runtimeconfig.AppliesRestart},
			}},
		},
	}
}
