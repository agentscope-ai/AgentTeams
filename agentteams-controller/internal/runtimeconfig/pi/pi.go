// Package pi exposes the Pi harness configuration surface.
package pi

import "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"

// Adapter is the compiled Pi harness surface adapter.
type Adapter struct{}

// New builds the adapter.
func New() *Adapter { return &Adapter{} }

// Surface implements runtimeconfig.Adapter.
func (*Adapter) Surface() runtimeconfig.Surface {
	return runtimeconfig.Surface{
		Runtime:        "pi",
		RuntimeVersion: "0.1",
		SurfaceVersion: "2026-12-06",
		Faces: []runtimeconfig.Face{
			{ID: "model", Label: "Model", Fields: []runtimeconfig.Field{
				{Key: "model.provider", Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassSelection},
				{Key: "model.model", Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassSelection},
				{Key: "model.baseUrl", Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassDefinition},
				{Key: "model.apiKey", Type: "string", Applies: runtimeconfig.AppliesRestart, Class: runtimeconfig.ClassDefinition, Sensitive: true},
			}},
			{ID: "runtime", Label: "Runtime", Fields: []runtimeconfig.Field{
				{Key: "runtime.configDir", Type: "string", Applies: runtimeconfig.AppliesRestart},
				{Key: "runtime.permissionMode", Type: "enum", Enum: []string{"safe", "danger-full-access"}, Applies: runtimeconfig.AppliesRestart},
				{Key: "runtime.maxSteps", Type: "int", Applies: runtimeconfig.AppliesNextTurn},
			}},
			{ID: "plugins", Label: "Plugins", Fields: []runtimeconfig.Field{
				{Key: "plugins.dir", Type: "string", Applies: runtimeconfig.AppliesRestart},
				{Key: "plugins.packages", Type: "string-list", Applies: runtimeconfig.AppliesRestart},
			}},
			{ID: "mcp", Label: "MCP", Fields: []runtimeconfig.Field{
				{Key: "mcp.servers", Type: "object", Applies: runtimeconfig.AppliesRestart},
			}},
			{ID: "sessions", Label: "Sessions", Fields: []runtimeconfig.Field{
				{Key: "sessions.retentionDays", Type: "int", Applies: runtimeconfig.AppliesNextTurn},
			}},
		},
	}
}
