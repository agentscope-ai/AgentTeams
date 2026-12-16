package gateway

// 1412-02 §4.1 single-entry read + dedicated search face (round-731):
//
//   - GET /anchors/{anchor}/entries/{id} reads one live entry by its
//     platform id (404 when forgotten or under another anchor).
//   - GET /anchors/{anchor}/search?q=&mode=keyword|hybrid is the design's
//     dedicated search route (keyword = PC FTS "text", hybrid = PC
//     "hybrid"; unknown modes are 400 before any backend call).

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// --- single-entry read ------------------------------------------------

func TestReadEntryLiveReturnsTheEntry(t *testing.T) {
	backend := &stubBackend{}
	gw := newTestServer(t, backend, allowedRegistry())
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/entries/e1", "", humanActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var e memory.Entry
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if e.ID != "e1" || e.Text != "entry text" || e.Anchor.String() != teamAnchor {
		t.Fatalf("entry = %+v", e)
	}
}

func TestReadEntryNotFoundIs404(t *testing.T) {
	backend := &stubBackend{getErr: memory.ErrNotFound}
	gw := newTestServer(t, backend, allowedRegistry())
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/entries/ghost", "", humanActor(), true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["code"] != "not_found" || env["message"] != "entry not found" {
		t.Fatalf("envelope = %v", env)
	}
}

func TestReadEntryUnregisteredAnchorIs404(t *testing.T) {
	gw := newTestServer(t, &stubBackend{}, newStubRegistry(nil))
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/entries/e1", "", humanActor(), true)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "not registered") {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestReadEntryForbiddenForForeignActor(t *testing.T) {
	// A worker may only name its own agent anchor, never a team anchor.
	gw := newTestServer(t, &stubBackend{}, allowedRegistry())
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/entries/e1", "", workerActor(), true)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestReadEntryUnwiredBackendIs503(t *testing.T) {
	gw := newTestServer(t, NewUnwiredBackend("proxy disabled"), allowedRegistry())
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/entries/e1", "", humanActor(), true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["code"] != "upstream_unavailable" {
		t.Fatalf("envelope = %v", env)
	}
}

// --- dedicated search face ---------------------------------------------

func TestSearchFaceDefaultModeIsKeyword(t *testing.T) {
	backend := &stubBackend{searched: []memory.Entry{{ID: "e1", Anchor: teamAnchorValue(), Text: "hit", Revision: 1}}}
	gw := newTestServer(t, backend, allowedRegistry())
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/search?q=hit", "", humanActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(backend.searchQueries) != 1 {
		t.Fatalf("search calls = %d", len(backend.searchQueries))
	}
	q := backend.searchQueries[0]
	if q.Query != "hit" || q.Mode != "" {
		t.Fatalf("query = %+v (empty Mode must mean keyword)", q)
	}
}

func TestSearchFaceHybridModeIsPassedThrough(t *testing.T) {
	backend := &stubBackend{}
	gw := newTestServer(t, backend, allowedRegistry())
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/search?q=hit&mode=hybrid", "", humanActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(backend.searchQueries) != 1 || backend.searchQueries[0].Mode != "hybrid" {
		t.Fatalf("query = %+v, want Mode=hybrid", backend.searchQueries)
	}
}

func TestSearchFaceInvalidModeIs400WithoutBackendCall(t *testing.T) {
	backend := &stubBackend{}
	gw := newTestServer(t, backend, allowedRegistry())
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/search?q=hit&mode=vector", "", humanActor(), true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["code"] != "invalid_request" || !strings.Contains(env["message"].(string), "mode must be one of") {
		t.Fatalf("envelope = %v", env)
	}
	if len(backend.searchQueries) != 0 || len(backend.calls) != 0 {
		t.Fatalf("backend was called: %v", backend.calls)
	}
}

func TestSearchFaceForbiddenForForeignActor(t *testing.T) {
	gw := newTestServer(t, &stubBackend{}, allowedRegistry())
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/search?q=hit&mode=hybrid", "", workerActor(), true)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
}

func teamAnchorValue() memory.Anchor { return memory.Anchor{Kind: memory.KindTeam, ID: "t-1"} }
