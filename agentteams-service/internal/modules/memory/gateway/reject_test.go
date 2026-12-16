package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

func newTestServerWithOutbox(t *testing.T, b Backend, r AnchorStore, out *fakeOutbox) *Server {
	t.Helper()
	gw, err := New(Config{
		Backend: b, Registry: r, Meta: out, BearerToken: testBearer, ClaimsSecret: testSecret,
		ClaimsAudience: "", Now: func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return gw
}

func serveRejectWithHeaders(t *testing.T, gw *Server, method, path, body string, actor Actor, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testBearer)
	setActorHeaders(req, actor)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// TestCreateRejectsIdempotencyKey pins the fail-closed contract: the
// PowerContext content backend has no create-idempotency replay, so a
// non-empty Idempotency-Key is rejected before any anchor registration,
// backend call or outbox event instead of creating duplicates on retry.
func TestCreateRejectsIdempotencyKey(t *testing.T) {
	backend := &stubBackend{}
	reg := newStubRegistry(nil)
	out := &fakeOutbox{}
	gw := newTestServerWithOutbox(t, backend, reg, out)

	rec := serveRejectWithHeaders(t, gw, http.MethodPost, Prefix+"/anchors/agent:worker-1/entries",
		`{"content_type":"fact","text":"hello"}`, managerActor(), map[string]string{"Idempotency-Key": "retry-1"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if env := decodeEnvelope(t, rec); env["code"] != httputil.CodeInvalidRequest {
		t.Fatalf("code = %v, want %s", env["code"], httputil.CodeInvalidRequest)
	}
	if len(backend.calls) != 0 || backend.ensureCalls != 0 {
		t.Fatalf("rejected create reached the backend: calls=%v ensureCalls=%d", backend.calls, backend.ensureCalls)
	}
	if len(out.events) != 0 {
		t.Fatalf("rejected create emitted outbox events: %v", out.events)
	}
	if len(reg.rows) != 0 {
		t.Fatalf("rejected create registered the anchor: %v", reg.rows)
	}
}

// TestCreateRejectsProvenance pins the fail-closed contract for provenance:
// the PowerContext backend does not persist it, so a non-empty provenance is
// rejected before any write instead of being silently dropped.
func TestCreateRejectsProvenance(t *testing.T) {
	backend := &stubBackend{}
	out := &fakeOutbox{}
	gw := newTestServerWithOutbox(t, backend, allowedRegistry(), out)

	rec := serveRejectWithHeaders(t, gw, http.MethodPost, Prefix+"/anchors/agent:worker-1/entries",
		`{"content_type":"fact","text":"hello","provenance":{"actor":"worker-1"}}`, workerActor(), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if env := decodeEnvelope(t, rec); env["code"] != httputil.CodeInvalidRequest {
		t.Fatalf("code = %v, want %s", env["code"], httputil.CodeInvalidRequest)
	}
	if len(backend.calls) != 0 {
		t.Fatalf("rejected create reached the backend: %v", backend.calls)
	}
	if len(out.events) != 0 {
		t.Fatalf("rejected create emitted outbox events: %v", out.events)
	}
}

// TestReplaceRejectsProvenance pins that a replace carrying provenance is
// refused before the backend, including a provenance-only replace that must
// not bump the content revision.
func TestReplaceRejectsProvenance(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"provenance-only", `{"provenance":{"actor":"worker-1"}}`},
		{"provenance-with-text", `{"text":"v2","provenance":{"actor":"worker-1"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &stubBackend{}
			out := &fakeOutbox{}
			gw := newTestServerWithOutbox(t, backend, allowedRegistry(), out)
			rec := serveRejectWithHeaders(t, gw, http.MethodPut, Prefix+"/anchors/"+agentAnchor+"/entries/e1",
				tc.body, workerActor(), map[string]string{"If-Match": "1"})
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
			}
			if env := decodeEnvelope(t, rec); env["code"] != httputil.CodeInvalidRequest {
				t.Fatalf("code = %v, want %s", env["code"], httputil.CodeInvalidRequest)
			}
			if len(backend.calls) != 0 {
				t.Fatalf("rejected replace reached the backend: %v", backend.calls)
			}
			if len(out.events) != 0 {
				t.Fatalf("rejected replace emitted outbox events: %v", out.events)
			}
		})
	}
}

func TestReplaceWithoutPatchContentRejected(t *testing.T) {
	backend := &stubBackend{}
	gw := newTestServerWithOutbox(t, backend, allowedRegistry(), &fakeOutbox{})
	rec := serveRejectWithHeaders(t, gw, http.MethodPut, Prefix+"/anchors/"+agentAnchor+"/entries/e1",
		`{"provenance":{}}`, workerActor(), map[string]string{"If-Match": "1"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if len(backend.calls) != 0 {
		t.Fatalf("empty patch reached the backend: %v", backend.calls)
	}
}
