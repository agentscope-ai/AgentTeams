package gateway

import (
	"net/http"
	"testing"
)

// TestRoutePatternsCoexist pins the invariant that the anchor registry
// routes (registered in cmd/agentteams-service/main.go) and the memory
// gateway routes can all be registered on one mux. This bug class sank the
// service at startup on first gateway enablement: with the reverse-lookup
// route under /anchors/, GET .../anchors/by-scope/{pc_scope_id} and
// GET .../anchors/{anchor}/entries both matched .../anchors/by-scope/entries
// without either being more specific, so net/http panicked at registration
// (conflict) time. The reverse-lookup route now lives at
// /internal/v1/mem/anchors-by-scope/{pc_scope_id}, outside the /anchors/
// subtree owned by the gateway entry-resource routes.
func TestRoutePatternsCoexist(t *testing.T) {
	mux := http.NewServeMux()
	// Anchor registry routes (main.go; registration order preserved).
	mux.Handle("POST "+Prefix+"/anchors", http.NotFoundHandler())
	mux.Handle("GET "+Prefix+"/anchors-by-scope/{pc_scope_id}", http.NotFoundHandler())
	mux.Handle("GET "+Prefix+"/anchors/{anchor_type}/{anchor_id}", http.NotFoundHandler())
	// Memory gateway routes (Server.Mount).
	mux.Handle("GET "+Prefix+"/anchors", http.NotFoundHandler())
	mux.Handle("GET "+Prefix+"/backend", http.NotFoundHandler())
	mux.Handle("POST "+Prefix+"/anchors/{anchor}/entries", http.NotFoundHandler())
	mux.Handle("GET "+Prefix+"/anchors/{anchor}/entries", http.NotFoundHandler())
	mux.Handle("PUT "+Prefix+"/anchors/{anchor}/entries/{id}", http.NotFoundHandler())
	mux.Handle("DELETE "+Prefix+"/anchors/{anchor}/entries/{id}", http.NotFoundHandler())
	mux.Handle("POST "+Prefix+"/anchors/{anchor}/entries/{id}/restore", http.NotFoundHandler())
	mux.Handle("GET "+Prefix+"/anchors/{anchor}/export", http.NotFoundHandler())
}
