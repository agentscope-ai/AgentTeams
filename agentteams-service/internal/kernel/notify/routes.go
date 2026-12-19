package notify

// HTTPRoute is one internal HTTP route registered by Handler.RegisterAt.
type HTTPRoute struct {
	Method  string
	Pattern string
}

// Routes is the static route list used by the catalog<->mux drift gate.
var Routes = []HTTPRoute{
	{Method: "GET", Pattern: "/internal/v1/notifications/routes"},
	{Method: "POST", Pattern: "/internal/v1/notifications/routes"},
	{Method: "GET", Pattern: "/internal/v1/notifications/deliveries"},
	{Method: "POST", Pattern: "/internal/v1/notifications/deliveries/{id}/ack"},
}
