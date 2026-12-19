package resources

// Route is one declared resources-module route: method + pattern only, so the
// operation-catalog drift gate can check catalog <-> route consistency without
// importing the HTTP wiring.
type Route struct {
	Method  string
	Pattern string
}

// Routes is the declared route table for the resources module, as mounted by
// cmd/agentteams-service (public /api/v1 faces + the internal worker status
// writeback). Keeping the table here (next to the handlers) makes the mount
// set reviewable in one place; the drift gate fails when a catalog operation
// or a declared route drifts from the other.
var Routes = []Route{
	{Method: "POST", Pattern: "/api/v1/workers"},
	{Method: "GET", Pattern: "/api/v1/workers"},
	{Method: "GET", Pattern: "/api/v1/workers/{name}"},
	{Method: "PUT", Pattern: "/api/v1/workers/{name}"},
	{Method: "DELETE", Pattern: "/api/v1/workers/{name}"},
	{Method: "POST", Pattern: "/internal/v1/workers/status"},
	{Method: "POST", Pattern: "/internal/v1/resources/import"},
	{Method: "GET", Pattern: "/api/v1/teams"},
	{Method: "GET", Pattern: "/api/v1/teams/{name}"},
	{Method: "POST", Pattern: "/api/v1/teams"},
	{Method: "PUT", Pattern: "/api/v1/teams/{name}"},
	{Method: "DELETE", Pattern: "/api/v1/teams/{name}"},
	{Method: "GET", Pattern: "/api/v1/humans"},
	{Method: "GET", Pattern: "/api/v1/humans/{name}"},
	{Method: "GET", Pattern: "/api/v1/managers"},
	{Method: "GET", Pattern: "/api/v1/managers/{name}"},
	{Method: "POST", Pattern: "/api/v1/managers"},
	{Method: "PUT", Pattern: "/api/v1/managers/{name}"},
	{Method: "DELETE", Pattern: "/api/v1/managers/{name}"},
	{Method: "POST", Pattern: "/api/v1/humans"},
	{Method: "PUT", Pattern: "/api/v1/humans/{name}"},
	{Method: "DELETE", Pattern: "/api/v1/humans/{name}"},
}
