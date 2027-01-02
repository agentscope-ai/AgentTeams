package config

// Route is one declared config-module route: method + pattern only, so the
// operation-catalog drift gate can check catalog <-> route consistency
// without importing the HTTP wiring.
type RouteDecl struct {
	Method  string
	Pattern string
}

// Routes is the declared route table for the config module at its standard
// internal prefix. cmd/agentteams-service mounts RegisterAt at
// /internal/v1/config, so the table entries use that full path.
var Routes = []RouteDecl{
	{Method: "GET", Pattern: "/internal/v1/config/providers"},
	{Method: "POST", Pattern: "/internal/v1/config/providers"},
	{Method: "GET", Pattern: "/internal/v1/config/routes"},
	{Method: "POST", Pattern: "/internal/v1/config/routes"},
	{Method: "GET", Pattern: "/internal/v1/config/grants"},
	{Method: "POST", Pattern: "/internal/v1/config/grants"},
	{Method: "GET", Pattern: "/internal/v1/config/mcp-servers"},
	{Method: "POST", Pattern: "/internal/v1/config/mcp-servers"},
	{Method: "GET", Pattern: "/internal/v1/config/module-pins"},
	{Method: "POST", Pattern: "/internal/v1/config/module-pins"},
	{Method: "GET", Pattern: "/internal/v1/config/runtime/surfaces"},
	{Method: "POST", Pattern: "/internal/v1/config/runtime/surfaces"},
	{Method: "GET", Pattern: "/internal/v1/config/runtime/defaults"},
	{Method: "POST", Pattern: "/internal/v1/config/runtime/defaults"},
	{Method: "GET", Pattern: "/internal/v1/config/policies"},
	{Method: "POST", Pattern: "/internal/v1/config/policies"},
	{Method: "GET", Pattern: "/internal/v1/config/channels"},
	{Method: "POST", Pattern: "/internal/v1/config/channels"},
	{Method: "GET", Pattern: "/internal/v1/config/features"},
	{Method: "POST", Pattern: "/internal/v1/config/features"},
}
