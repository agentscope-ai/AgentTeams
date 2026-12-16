package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// serveWithHeaders is serve() with arbitrary extra headers (Idempotency-Key
// and friends) for the contribution/promotion face.
func serveWithHeaders(t *testing.T, gw *Server, method, path, body string, actor Actor, signed bool, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testBearer)
	if signed {
		c := task.Claims{
			ActorType: actor.Type, ActorID: actor.ID, OnBehalfOf: actor.OnBehalfOf,
			TeamID: actor.Team, RequestID: "req-promo-1", TraceID: "trace-promo-1", TokenJTI: "jti-promo-1",
			IssuedAt: testNow.Unix(),
		}
		req.Header.Set("X-Atf-Actor-Type", c.ActorType)
		req.Header.Set("X-Atf-Actor", c.ActorID)
		req.Header.Set("X-Atf-On-Behalf-Of", c.OnBehalfOf)
		req.Header.Set("X-Atf-Team", c.TeamID)
		req.Header.Set("X-Request-Id", c.RequestID)
		req.Header.Set("X-Trace-Id", c.TraceID)
		req.Header.Set("X-Atf-Token-Jti", c.TokenJTI)
		req.Header.Set("X-Atf-Issued-At", strconv.FormatInt(c.IssuedAt, 10))
		req.Header.Set("X-Atf-Signature", task.Sign(testSecret, c))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// TestContributeCapturesSource exercises the 1412 §5.3 contribution happy
// path: 202 with the deterministic source identity, service-set author and
// anchor metadata, and no outbox event (the design event list has no
// contribution type).
func TestContributeCapturesSource(t *testing.T) {
	backend := &stubBackend{}
	out := &fakeOutbox{}
	gw, err := New(Config{Backend: backend, Registry: allowedRegistry(), Meta: out,
		BearerToken: testBearer, ClaimsSecret: testSecret,
		Now: func() time.Time { return testNow }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec := serveWithHeaders(t, gw, http.MethodPost,
		Prefix+"/anchors/"+agentAnchor+"/contributions",
		`{"content":"note from the worker session"}`, workerActor(), true, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["source_id"].(string)[:len("contrib-")] != "contrib-" {
		t.Fatalf("source_id = %v", env["source_id"])
	}
	if env["author"] != "worker:worker-1" {
		t.Fatalf("author = %v", env["author"])
	}
	if env["anchor"] != agentAnchor {
		t.Fatalf("anchor = %v", env["anchor"])
	}
	if len(backend.contributionCalls) != 1 {
		t.Fatalf("contributionCalls = %d, want 1", len(backend.contributionCalls))
	}
	c := backend.contributionCalls[0]
	if c.ScopeID != "scp_agent_worker_1" {
		t.Fatalf("scope = %q", c.ScopeID)
	}
	if c.Metadata["author"] != "worker:worker-1" || c.Metadata["anchor"] != agentAnchor {
		t.Fatalf("metadata = %v", c.Metadata)
	}
	if len(out.events) != 0 {
		t.Fatalf("contributions must emit no outbox event, got %d", len(out.events))
	}
}

// TestContributeIdempotencyKeyIsDeterministic: the same key under the same
// anchor names the same PC source identity (replay converges on one source).
func TestContributeIdempotencyKeyIsDeterministic(t *testing.T) {
	backend := &stubBackend{}
	gw := newTestServer(t, backend, allowedRegistry())
	headers := map[string]string{"Idempotency-Key": "key-42"}
	rec1 := serveWithHeaders(t, gw, http.MethodPost,
		Prefix+"/anchors/"+agentAnchor+"/contributions",
		`{"content":"first"}`, workerActor(), true, headers)
	rec2 := serveWithHeaders(t, gw, http.MethodPost,
		Prefix+"/anchors/"+agentAnchor+"/contributions",
		`{"content":"first"}`, workerActor(), true, headers)
	if rec1.Code != http.StatusAccepted || rec2.Code != http.StatusAccepted {
		t.Fatalf("status = %d / %d (%s)", rec1.Code, rec2.Code, rec1.Body.String()+rec2.Body.String())
	}
	id1 := decodeEnvelope(t, rec1)["source_id"].(string)
	id2 := decodeEnvelope(t, rec2)["source_id"].(string)
	if id1 != id2 {
		t.Fatalf("same key produced different source ids: %q vs %q", id1, id2)
	}
	if len(backend.contributionCalls) != 2 {
		t.Fatalf("contributionCalls = %d, want 2", len(backend.contributionCalls))
	}
	if backend.contributionCalls[0].SourceID != backend.contributionCalls[1].SourceID {
		t.Fatalf("backend saw different source ids: %q vs %q",
			backend.contributionCalls[0].SourceID, backend.contributionCalls[1].SourceID)
	}
}

// TestContributeRejectsBadInput covers empty content, an oversized payload
// (the PC 200000-byte limit mirrored at the gateway) and an invalid
// Idempotency-Key.
func TestContributeRejectsBadInput(t *testing.T) {
	backend := &stubBackend{}
	gw := newTestServer(t, backend, allowedRegistry())

	rec := serve(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/contributions",
		`{}`, workerActor(), true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty content: status = %d, want 400", rec.Code)
	}

	big := strings.Repeat("x", MaxContributionContentBytes+1)
	rec = serve(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/contributions",
		`{"content":"`+big+`"}`, workerActor(), true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized content: status = %d, want 400", rec.Code)
	}

	rec = serveWithHeaders(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/contributions",
		`{"content":"ok"}`, workerActor(), true, map[string]string{"Idempotency-Key": "bad key"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad key: status = %d, want 400", rec.Code)
	}
	if len(backend.contributionCalls) != 0 {
		t.Fatalf("backend must not be called for rejected bodies, got %d", len(backend.contributionCalls))
	}
}

// TestContributeEnforcesActorPolicy: a worker may contribute to its own
// agent anchor but not to a foreign human anchor (403).
func TestContributeEnforcesActorPolicy(t *testing.T) {
	backend := &stubBackend{}
	gw := newTestServer(t, backend, allowedRegistry())
	rec := serve(t, gw, http.MethodPost, Prefix+"/anchors/"+humanAnchor+"/contributions",
		`{"content":"sneaky"}`, workerActor(), true)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	if len(backend.contributionCalls) != 0 {
		t.Fatalf("backend must not be called past authorization")
	}
}

// TestContributeUnwiredBackendIs503.
func TestContributeUnwiredBackendIs503(t *testing.T) {
	gw := newTestServer(t, &UnwiredBackend{}, allowedRegistry())
	rec := serve(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/contributions",
		`{"content":"x"}`, workerActor(), true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
}

// TestPromoteHappyPath is the full 1412 §5.3 act: source read from the
// anchor's own scope, team-fact entry created (pointer fact, no content
// copy), memory_promotions row + memory.promotion.created outbox event in
// one meta transaction, 201 naming both.
func TestPromoteHappyPath(t *testing.T) {
	backend := &stubBackend{
		source: memory.Source{
			SourceID: "contrib-abc123", Content: "the captured content",
			Position: 7, ContentDigest: "sha256:" + strings.Repeat("ab", 32),
		},
	}
	out := &fakeOutbox{}
	gw, err := New(Config{Backend: backend, Registry: allowedRegistry(), Meta: out,
		BearerToken: testBearer, ClaimsSecret: testSecret,
		Now: func() time.Time { return testNow }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec := serveWithHeaders(t, gw, http.MethodPost, Prefix+"/anchors/"+teamAnchor+"/promote",
		`{"source_ref":"contrib-abc123","rationale":"verified in review"}`, managerActor(), true, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	entry := env["entry"].(map[string]any)
	if entry["id"] != "e1" {
		t.Fatalf("entry = %v", entry)
	}
	text := entry["text"].(string)
	if !strings.Contains(text, "source contrib-abc123") || !strings.Contains(text, "Rationale: verified in review") {
		t.Fatalf("fact text = %q", text)
	}
	if strings.Contains(text, "the captured content") {
		t.Fatalf("fact text must not copy the source content: %q", text)
	}
	if env["source_ref"] != "contrib-abc123" || env["actor"] != "manager:mgr-1" {
		t.Fatalf("envelope = %v", env)
	}

	// The promotion audit row and the outbox event committed together.
	if len(out.promotions) != 1 {
		t.Fatalf("promotions = %d, want 1", len(out.promotions))
	}
	p := out.promotions[0]
	if p.Anchor != (memory.Anchor{Kind: memory.KindTeam, ID: "t-1"}) || p.SourceRef != "contrib-abc123" ||
		p.EntryRef != "e1" || p.Actor != "manager:mgr-1" || p.Rationale != "verified in review" {
		t.Fatalf("promotion = %+v", p)
	}
	if len(out.events) != 1 {
		t.Fatalf("events = %d, want 1", len(out.events))
	}
	e := out.events[0]
	if e.AggregateType != "promotion" || e.EventType != EventPromotionCreated {
		t.Fatalf("event = %+v", e)
	}
	var payload struct {
		EventType string `json:"event_type"`
		SourceRef string `json:"source_ref"`
		EntryID   string `json:"entry_id"`
		Actor     string `json:"actor"`
		ScopeID   string `json:"scope_id"`
	}
	if err := json.Unmarshal([]byte(e.Payload), &payload); err != nil {
		t.Fatalf("payload: %v (%s)", err, e.Payload)
	}
	if payload.SourceRef != "contrib-abc123" || payload.EntryID != "e1" || payload.ScopeID != "scp_team_t_1" {
		t.Fatalf("payload = %+v", payload)
	}
}

// TestPromoteSourceNotFound: a source_ref that does not exist in the
// anchor's own scope is a clean 404, no entry, no row, no event.
func TestPromoteSourceNotFound(t *testing.T) {
	backend := &stubBackend{sourceErr: memory.ErrNotFound}
	out := &fakeOutbox{}
	gw, _ := New(Config{Backend: backend, Registry: allowedRegistry(), Meta: out,
		BearerToken: testBearer, ClaimsSecret: testSecret,
		Now: func() time.Time { return testNow }})
	rec := serveWithHeaders(t, gw, http.MethodPost, Prefix+"/anchors/"+teamAnchor+"/promote",
		`{"source_ref":"missing","rationale":"why"}`, managerActor(), true, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	if len(out.promotions) != 0 || len(out.events) != 0 {
		t.Fatalf("failed promotion must leave no rows/events: %+v / %d", out.promotions, len(out.events))
	}
}

// TestPromoteAlreadyPromotedIs409 is the conflict rule: one source promotes
// once per anchor; a second promote naming the same source_ref returns 409
// with the existing promotion, never a silent overwrite.
func TestPromoteAlreadyPromotedIs409(t *testing.T) {
	backend := &stubBackend{
		source: memory.Source{SourceID: "contrib-abc123", Content: "x",
			Position: 1, ContentDigest: "sha256:" + strings.Repeat("cd", 32)},
	}
	out := &fakeOutbox{promotions: []meta.Promotion{{
		ID: 3, Anchor: memory.Anchor{Kind: memory.KindTeam, ID: "t-1"},
		SourceRef: "contrib-abc123", EntryRef: "first-entry",
		Actor: "manager:mgr-1", Rationale: "first pass",
	}}}
	gw, _ := New(Config{Backend: backend, Registry: allowedRegistry(), Meta: out,
		BearerToken: testBearer, ClaimsSecret: testSecret,
		Now: func() time.Time { return testNow }})
	rec := serveWithHeaders(t, gw, http.MethodPost, Prefix+"/anchors/"+teamAnchor+"/promote",
		`{"source_ref":"contrib-abc123","rationale":"again"}`, managerActor(), true, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["code"] != httputil.CodeAlreadyExists {
		t.Fatalf("code = %v", env["code"])
	}
	existing := env["existing"].(map[string]any)
	if existing["entry_ref"] != "first-entry" {
		t.Fatalf("existing = %v", existing)
	}
	// Nothing new was written: still one promotion row, no events.
	if len(out.promotions) != 1 || len(out.events) != 0 {
		t.Fatalf("conflict must not append rows/events: %d / %d", len(out.promotions), len(out.events))
	}
}

// TestPromoteCrossHumanAnchorForbidden: an L2 worker may not promote on a
// human anchor it does not own (the actor -> anchor policy, same as create).
func TestPromoteCrossHumanAnchorForbidden(t *testing.T) {
	backend := &stubBackend{}
	gw := newTestServer(t, backend, allowedRegistry())
	rec := serve(t, gw, http.MethodPost, Prefix+"/anchors/"+humanAnchor+"/promote",
		`{"source_ref":"contrib-x","rationale":"nope"}`, workerActor(), true)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
}

// TestPromoteRejectsBadBody: missing source_ref and an oversized rationale.
func TestPromoteRejectsBadBody(t *testing.T) {
	backend := &stubBackend{}
	gw := newTestServer(t, backend, allowedRegistry())
	rec := serve(t, gw, http.MethodPost, Prefix+"/anchors/"+teamAnchor+"/promote",
		`{}`, managerActor(), true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing source_ref: status = %d, want 400", rec.Code)
	}
	long := strings.Repeat("r", MaxPromotionRationaleBytes+1)
	rec = serve(t, gw, http.MethodPost, Prefix+"/anchors/"+teamAnchor+"/promote",
		`{"source_ref":"contrib-x","rationale":"`+long+`"}`, managerActor(), true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("long rationale: status = %d, want 400", rec.Code)
	}
}

// TestPromoteWritesNothingWhenFactCreateFails: a backend failure inside the
// meta transaction rolls back — no promotion row and no event survive.
func TestPromoteWritesNothingWhenFactCreateFails(t *testing.T) {
	backend := &stubBackend{
		source:    memory.Source{SourceID: "contrib-abc123", Content: "x", Position: 1},
		createErr: memory.ErrNotFound,
	}
	out := &fakeOutbox{}
	gw, _ := New(Config{Backend: backend, Registry: allowedRegistry(), Meta: out,
		BearerToken: testBearer, ClaimsSecret: testSecret,
		Now: func() time.Time { return testNow }})
	rec := serveWithHeaders(t, gw, http.MethodPost, Prefix+"/anchors/"+teamAnchor+"/promote",
		`{"source_ref":"contrib-abc123","rationale":"why"}`, managerActor(), true, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	if len(out.promotions) != 0 || len(out.events) != 0 {
		t.Fatalf("rolled-back promotion must leave no rows/events: %d / %d", len(out.promotions), len(out.events))
	}
}

// TestPromotionBySourceLookupOnFakeOutbox pins the seam semantics the
// gateway relies on (newest match, ok=false when absent).
func TestPromotionBySourceLookupOnFakeOutbox(t *testing.T) {
	out := &fakeOutbox{promotions: []meta.Promotion{
		{ID: 1, Anchor: memory.Anchor{Kind: memory.KindTeam, ID: "t-1"}, SourceRef: "src-a"},
		{ID: 2, Anchor: memory.Anchor{Kind: memory.KindTeam, ID: "t-2"}, SourceRef: "src-a"},
	}}
	p, ok, err := out.PromotionBySource(context.Background(),
		memory.Anchor{Kind: memory.KindTeam, ID: "t-2"}, "src-a")
	if err != nil || !ok || p.ID != 2 {
		t.Fatalf("got %+v ok=%v err=%v", p, ok, err)
	}
	_, ok, _ = out.PromotionBySource(context.Background(),
		memory.Anchor{Kind: memory.KindTeam, ID: "t-9"}, "src-a")
	if ok {
		t.Fatal("expected no promotion for unknown anchor")
	}
}
