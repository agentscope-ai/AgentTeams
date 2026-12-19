package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/anchors"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

const (
	testBearer  = "test-internal-token"
	testSecret  = "test-claims-secret"
	agentAnchor = "agent:worker-1"
	humanAnchor = "human:alice"
	teamAnchor  = "team:t-1"
)

var testNow = time.Unix(1700000000, 0).UTC()

// stubBackend is the test-only content seam. Production wiring never uses a
// fake backend; this stub only exercises the gateway HTTP/authorization
// contract.
type stubBackend struct {
	calls      []string
	createErr  error
	searchErr  error
	exportErr  error
	status     BackendStatus
	created    memory.Entry
	searched   []memory.Entry
	exported   []memory.Entry
	replaceErr error

	ensureCalls int
	ensureErr   error

	// 1412 §5.3 contribution/promotion face
	contributionCalls []memory.Contribution
	contributeErr     error
	contributeFact    memory.SourceFact
	source            memory.Source
	sourceErr         error

	// 1412 §4.1 single-entry read + dedicated search face
	getErr        error
	gotEntry      memory.Entry
	searchQueries []memory.SearchQuery
}

func (b *stubBackend) Create(_ context.Context, in memory.NewEntry) (memory.Entry, error) {
	b.calls = append(b.calls, "create:"+in.Anchor.String())
	if b.createErr != nil {
		return memory.Entry{}, b.createErr
	}
	e := b.created
	if e.ID == "" {
		e = memory.Entry{ID: "e1", Anchor: in.Anchor, ContentType: in.ContentType, Text: in.Text, Revision: 1, ETag: "etag-1"}
	}
	return e, nil
}

func (b *stubBackend) Replace(_ context.Context, a memory.Anchor, id string, _ uint64, _ memory.Patch) (memory.Entry, error) {
	b.calls = append(b.calls, "replace:"+a.String())
	if b.replaceErr != nil {
		return memory.Entry{}, b.replaceErr
	}
	if b.created.ID != "" {
		return b.created, nil
	}
	return memory.Entry{ID: id, Anchor: a, Revision: 2, ETag: "etag-2"}, nil
}

func (b *stubBackend) Forget(_ context.Context, a memory.Anchor, _ string, _ uint64) error {
	b.calls = append(b.calls, "forget:"+a.String())
	return nil
}

func (b *stubBackend) Restore(_ context.Context, a memory.Anchor, id string, _ uint64) (memory.Entry, error) {
	b.calls = append(b.calls, "restore:"+a.String())
	return memory.Entry{ID: id, Anchor: a, Revision: 3, ETag: "etag-3"}, nil
}

func (b *stubBackend) Search(_ context.Context, q memory.SearchQuery) ([]memory.Entry, error) {
	b.calls = append(b.calls, "search:"+q.Anchor.String())
	b.searchQueries = append(b.searchQueries, q)
	if b.searchErr != nil {
		return nil, b.searchErr
	}
	return b.searched, nil
}

func (b *stubBackend) GetEntry(_ context.Context, a memory.Anchor, id string) (memory.Entry, error) {
	b.calls = append(b.calls, "get:"+a.String()+":"+id)
	if b.getErr != nil {
		return memory.Entry{}, b.getErr
	}
	e := b.gotEntry
	if e.ID == "" {
		e = memory.Entry{ID: id, Anchor: a, ContentType: "text/markdown", Text: "entry text", Revision: 1, ETag: "etag-1"}
	}
	return e, nil
}

func (b *stubBackend) Export(_ context.Context, a memory.Anchor) ([]memory.Entry, error) {
	b.calls = append(b.calls, "export:"+a.String())
	if b.exportErr != nil {
		return nil, b.exportErr
	}
	return b.exported, nil
}

func (b *stubBackend) Status(context.Context) BackendStatus {
	if b.status.Kind == "" {
		return BackendStatus{Kind: "stub", Configured: true, Reachable: true}
	}
	return b.status
}

func (b *stubBackend) EnsureScope(_ context.Context, a memory.Anchor) (string, error) {
	b.ensureCalls++
	if b.ensureErr != nil {
		return "", b.ensureErr
	}
	return "scp_stub_" + string(a.Kind) + "_" + a.ID, nil
}

func (b *stubBackend) Contribute(_ context.Context, c memory.Contribution) (memory.SourceFact, error) {
	b.contributionCalls = append(b.contributionCalls, c)
	b.calls = append(b.calls, "contribute:"+c.SourceID)
	if b.contributeErr != nil {
		return memory.SourceFact{}, b.contributeErr
	}
	if b.contributeFact.SourceID == "" {
		return memory.SourceFact{SourceID: c.SourceID, Position: 1}, nil
	}
	return b.contributeFact, nil
}

func (b *stubBackend) ReadSource(_ context.Context, _, sourceID string) (memory.Source, error) {
	b.calls = append(b.calls, "readsource:"+sourceID)
	if b.sourceErr != nil {
		return memory.Source{}, b.sourceErr
	}
	if b.source.SourceID == "" {
		return memory.Source{SourceID: sourceID, Content: "stub source content",
			Position: 1, ContentDigest: "sha256:" + strings.Repeat("0", 64)}, nil
	}
	return b.source, nil
}

type stubRegistry struct {
	rows map[string]anchors.Anchor
	err  error
}

func newStubRegistry(scopes map[string]string) *stubRegistry {
	r := &stubRegistry{rows: map[string]anchors.Anchor{}}
	for key, scope := range scopes {
		i := strings.IndexByte(key, ':')
		if i <= 0 {
			continue
		}
		r.rows[key] = anchors.Anchor{Type: anchors.Type(key[:i]), ID: key[i+1:], PCScopeID: scope, BackendKind: "powercontext"}
	}
	return r
}

func (r *stubRegistry) ScopeFor(_ context.Context, t anchors.Type, id string) (string, error) {
	if r.err != nil {
		return "", r.err
	}
	a, ok := r.rows[string(t)+":"+id]
	if !ok {
		return "", sql.ErrNoRows
	}
	return a.PCScopeID, nil
}

func (r *stubRegistry) Get(_ context.Context, t anchors.Type, id string) (anchors.Anchor, error) {
	a, ok := r.rows[string(t)+":"+id]
	if !ok {
		return anchors.Anchor{}, sql.ErrNoRows
	}
	return a, nil
}

func (r *stubRegistry) List(context.Context) ([]anchors.Anchor, error) {
	out := make([]anchors.Anchor, 0, len(r.rows))
	for _, a := range r.rows {
		out = append(out, a)
	}
	return out, nil
}

func (r *stubRegistry) Upsert(_ context.Context, a anchors.Anchor) (anchors.Anchor, error) {
	r.rows[string(a.Type)+":"+a.ID] = a
	return a, nil
}

func newTestServer(t *testing.T, b Backend, r AnchorStore) *Server {
	t.Helper()
	gw, err := New(Config{
		Backend: b, Registry: r, Meta: &fakeOutbox{}, BearerToken: testBearer, ClaimsSecret: testSecret,
		ClaimsAudience: "", Now: func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return gw
}

type testMounter struct{ mux *http.ServeMux }

func (m testMounter) Mount(pattern string, h http.Handler) { m.mux.Handle(pattern, h) }

func serve(t *testing.T, gw *Server, method, path, body string, actor Actor, signed bool) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Authorization", "Bearer "+testBearer)
	if signed {
		c := task.Claims{
			ActorType: actor.Type, ActorID: actor.ID, OnBehalfOf: actor.OnBehalfOf,
			TeamID: actor.Team, RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1",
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
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func decodeEnvelope(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

func humanActor() Actor   { return Actor{Type: "human", ID: "alice", Team: "t-1"} }
func workerActor() Actor  { return Actor{Type: "worker", ID: "worker-1"} }
func managerActor() Actor { return Actor{Type: "manager", ID: "mgr-1"} }
func leaderActor() Actor  { return Actor{Type: "team_leader", ID: "lead-1", Team: "t-1"} }
func systemActor() Actor  { return Actor{Type: "system", ID: "sys-1"} }
func allowedRegistry() *stubRegistry {
	return newStubRegistry(map[string]string{
		agentAnchor: "scp_agent_worker_1",
		humanAnchor: "scp_human_alice",
		teamAnchor:  "scp_team_t_1",
	})
}

// --- authentication --------------------------------------------------

func TestGuardRejectsMissingBearerOrClaims(t *testing.T) {
	gw := newTestServer(t, &stubBackend{}, allowedRegistry())
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	for _, tc := range []struct {
		name, path string
		mutate     func(*http.Request)
		want       int
	}{
		{"no-bearer", Prefix + "/anchors", func(r *http.Request) {}, http.StatusUnauthorized},
		{"bad-bearer", Prefix + "/anchors", func(r *http.Request) { r.Header.Set("Authorization", "Bearer nope") }, http.StatusUnauthorized},
		{"no-claims", Prefix + "/anchors", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testBearer) }, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			tc.mutate(req)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			env := decodeEnvelope(t, rec)
			if env["code"] != httputil.CodeUnauthenticated {
				t.Fatalf("code = %v, want %s", env["code"], httputil.CodeUnauthenticated)
			}
		})
	}
}

// --- authorization policy --------------------------------------------

func TestActorPolicyMatrix(t *testing.T) {
	cases := []struct {
		name  string
		actor Actor
		kind  memory.Kind
		id    string
		want  bool
	}{
		{"l1-system-any", systemActor(), memory.KindHuman, "someone", true},
		{"l1-manager-any", managerActor(), memory.KindAgent, "someone", true},
		{"privileged-human-any", Actor{Type: "human", ID: "vip", Human: true}, memory.KindProject, "p-9", true},
		{"human-own-human", humanActor(), memory.KindHuman, "alice", true},
		{"human-other-human", humanActor(), memory.KindHuman, "bob", false},
		{"human-team-claim", humanActor(), memory.KindTeam, "t-1", true},
		{"human-other-team", humanActor(), memory.KindTeam, "t-2", false},
		{"human-project-claim-denied", Actor{Type: "human", ID: "alice", Team: "t-1", Project: "p-1"}, memory.KindProject, "p-1", false},
		{"human-agent-denied", humanActor(), memory.KindAgent, "worker-1", false},
		{"worker-own-agent", workerActor(), memory.KindAgent, "worker-1", true},
		{"worker-other-agent", workerActor(), memory.KindAgent, "worker-2", false},
		{"worker-human-denied", workerActor(), memory.KindHuman, "alice", false},
		{"leader-team", leaderActor(), memory.KindTeam, "t-1", true},
		{"leader-other-team", leaderActor(), memory.KindTeam, "t-2", false},
		{"leader-project-claim-denied", Actor{Type: "team_leader", ID: "lead-1", Team: "t-1", Project: "p-1"}, memory.KindProject, "p-1", false},
		{"unknown-actor", Actor{Type: "service", ID: "svc"}, memory.KindHuman, "alice", false},
		{"empty-actor", Actor{Type: "human"}, memory.KindHuman, "alice", false},
		{"invalid-kind", managerActor(), memory.Kind("global"), "g", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.actor.Allowed(tc.kind, tc.id); got != tc.want {
				t.Fatalf("Allowed(%s,%s,%q) = %v, want %v", tc.actor.Type, tc.kind, tc.id, got, tc.want)
			}
		})
	}
}

func TestAuthorizedAnchors(t *testing.T) {
	list, all := workerActor().AuthorizedAnchors()
	if all || len(list) != 1 || list[0].String() != agentAnchor {
		t.Fatalf("worker anchors = %v all=%v", list, all)
	}
	list, all = humanActor().AuthorizedAnchors()
	if all || len(list) != 2 || list[0].String() != humanAnchor || list[1].String() != teamAnchor {
		t.Fatalf("human anchors = %v all=%v", list, all)
	}
	list, all = managerActor().AuthorizedAnchors()
	if !all || len(list) != 0 {
		t.Fatalf("manager anchors = %v all=%v", list, all)
	}
	list, all = Actor{Type: "human", ID: "alice", Team: "t-1", Project: "p-1"}.AuthorizedAnchors()
	if all || len(list) != 2 || list[0].String() != humanAnchor || list[1].String() != teamAnchor {
		t.Fatalf("human-with-project-claim anchors = %v all=%v", list, all)
	}
}

func TestListAnchorsRoute(t *testing.T) {
	gw := newTestServer(t, &stubBackend{}, allowedRegistry())
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors", "", humanActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var out anchorsEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.All || len(out.Anchors) != 2 || out.Anchors[0] != humanAnchor {
		t.Fatalf("anchors = %+v", out)
	}
}

// --- gateway semantics -----------------------------------------------

func TestCreateAllowsOwnAnchorAndRejectsForeign(t *testing.T) {
	backend := &stubBackend{}
	gw := newTestServer(t, backend, allowedRegistry())

	rec := serve(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/entries",
		`{"content_type":"fact","text":"hello"}`, workerActor(), true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("allowed create status = %d (%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("ETag") != "etag-1" {
		t.Fatalf("ETag = %q", rec.Header().Get("ETag"))
	}
	if len(backend.calls) != 1 || backend.calls[0] != "create:"+agentAnchor {
		t.Fatalf("backend calls = %v", backend.calls)
	}

	rec = serve(t, gw, http.MethodPost, Prefix+"/anchors/human:alice/entries",
		`{"content_type":"fact","text":"hello"}`, workerActor(), true)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("denied create status = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(backend.calls) != 1 {
		t.Fatalf("denied request reached the backend: %v", backend.calls)
	}
	env := decodeEnvelope(t, rec)
	if env["code"] != httputil.CodeForbidden {
		t.Fatalf("code = %v", env["code"])
	}
}

func TestUnknownAnchorReadIs404AndWriteRegisters(t *testing.T) {
	backend := &stubBackend{}
	reg := newStubRegistry(nil)
	gw := newTestServer(t, backend, reg)
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/agent:ghost/export", "", managerActor(), true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown anchor read status = %d (%s)", rec.Code, rec.Body.String())
	}
	if env := decodeEnvelope(t, rec); env["code"] != httputil.CodeNotFound {
		t.Fatalf("code = %v", env["code"])
	}
	rec = serve(t, gw, http.MethodPost, Prefix+"/anchors/agent:ghost/entries",
		`{"content_type":"fact","text":"x"}`, managerActor(), true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first write should register the anchor, got %d (%s)", rec.Code, rec.Body.String())
	}
	if _, err := reg.ScopeFor(context.Background(), memory.KindAgent, "ghost"); err != nil {
		t.Fatalf("anchor not registered: %v", err)
	}
	rec = serve(t, gw, http.MethodPost, Prefix+"/anchors/not-an-anchor/entries",
		`{"content_type":"fact","text":"x"}`, managerActor(), true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad anchor status = %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestMissingIfMatchMapsTo428(t *testing.T) {
	gw := newTestServer(t, &stubBackend{}, allowedRegistry())
	for _, tc := range []struct{ method, path string }{
		{http.MethodPut, Prefix + "/anchors/" + humanAnchor + "/entries/e1"},
		{http.MethodDelete, Prefix + "/anchors/" + humanAnchor + "/entries/e1"},
		{http.MethodPost, Prefix + "/anchors/" + humanAnchor + "/entries/e1/restore"},
	} {
		rec := serve(t, gw, tc.method, tc.path, `{"text":"x"}`, humanActor(), true)
		if rec.Code != http.StatusPreconditionRequired {
			t.Fatalf("%s %s status = %d, want 428 (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		env := decodeEnvelope(t, rec)
		if env["code"] != httputil.CodeInvalidRequest {
			t.Fatalf("428 code = %v, want frozen %s", env["code"], httputil.CodeInvalidRequest)
		}
	}
}

func TestConflictMapsTo409WithCurrent(t *testing.T) {
	backend := &stubBackend{replaceErr: &memory.ErrConflict{Current: memory.Entry{
		ID: "e1", Anchor: memory.Anchor{Kind: memory.KindHuman, ID: "alice"},
		Revision: 4, ETag: "etag-4", Text: "winner",
	}}}
	gw := newTestServer(t, backend, allowedRegistry())
	req := httptest.NewRequest(http.MethodPut, Prefix+"/anchors/"+humanAnchor+"/entries/e1",
		strings.NewReader(`{"text":"loser"}`))
	req.Header.Set("Authorization", "Bearer "+testBearer)
	req.Header.Set("If-Match", "3")
	c := task.Claims{ActorType: "human", ActorID: "alice", TeamID: "t-1", RequestID: "r", TraceID: "t", TokenJTI: "j", IssuedAt: testNow.Unix()}
	req.Header.Set("X-Atf-Actor-Type", c.ActorType)
	req.Header.Set("X-Atf-Actor", c.ActorID)
	req.Header.Set("X-Atf-Team", c.TeamID)
	req.Header.Set("X-Request-Id", c.RequestID)
	req.Header.Set("X-Trace-Id", c.TraceID)
	req.Header.Set("X-Atf-Token-Jti", c.TokenJTI)
	req.Header.Set("X-Atf-Issued-At", strconv.FormatInt(c.IssuedAt, 10))
	req.Header.Set("X-Atf-Signature", task.Sign(testSecret, c))
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var env struct {
		Code    string       `json:"code"`
		Current *currentView `json:"current"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Code != httputil.CodeAlreadyExists {
		t.Fatalf("code = %q, want %q", env.Code, httputil.CodeAlreadyExists)
	}
	if env.Current == nil || env.Current.Revision != 4 || env.Current.ETag != "etag-4" || env.Current.Text != "winner" {
		t.Fatalf("current = %+v", env.Current)
	}
}

func TestBackendUnwiredIsHonest503(t *testing.T) {
	gw := newTestServer(t, NewUnwiredBackend("proxy disabled"), allowedRegistry())
	rec := serve(t, gw, http.MethodPost, Prefix+"/anchors/"+humanAnchor+"/entries",
		`{"content_type":"fact","text":"x"}`, humanActor(), true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if env := decodeEnvelope(t, rec); env["code"] != httputil.CodeUpstreamUnavailable {
		t.Fatalf("code = %v", env["code"])
	}
	rec = serve(t, gw, http.MethodGet, Prefix+"/backend", "", humanActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("backend status = %d", rec.Code)
	}
	var st BackendStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Kind != "unwired" || st.Writable {
		t.Fatalf("status = %+v", st)
	}
}

func TestSearchExportAndWriteHeaders(t *testing.T) {
	backend := &stubBackend{
		searched: []memory.Entry{{ID: "e1", Anchor: memory.Anchor{Kind: memory.KindTeam, ID: "t-1"}, Text: "a", Revision: 1, ETag: "x"}},
		exported: []memory.Entry{},
	}
	gw := newTestServer(t, backend, allowedRegistry())
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/entries?q=a", "", humanActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("search status = %d (%s)", rec.Code, rec.Body.String())
	}
	var env entriesEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || len(env.Entries) != 1 {
		t.Fatalf("entries = %+v err=%v", env, err)
	}
	rec = serve(t, gw, http.MethodGet, Prefix+"/anchors/"+teamAnchor+"/export", "", humanActor(), true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "\"entries\":[]") {
		t.Fatalf("export = %d %s", rec.Code, rec.Body.String())
	}

	// replace/restore keep the write ETag; forget is 204.
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	mk := func(method, path, ifMatch, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testBearer)
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		c := task.Claims{ActorType: "human", ActorID: "alice", TeamID: "t-1", RequestID: "r", TraceID: "t", TokenJTI: "j", IssuedAt: testNow.Unix()}
		req.Header.Set("X-Atf-Actor-Type", c.ActorType)
		req.Header.Set("X-Atf-Actor", c.ActorID)
		req.Header.Set("X-Atf-Team", c.TeamID)
		req.Header.Set("X-Request-Id", c.RequestID)
		req.Header.Set("X-Trace-Id", c.TraceID)
		req.Header.Set("X-Atf-Token-Jti", c.TokenJTI)
		req.Header.Set("X-Atf-Issued-At", strconv.FormatInt(c.IssuedAt, 10))
		req.Header.Set("X-Atf-Signature", task.Sign(testSecret, c))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	rec = mk(http.MethodPut, Prefix+"/anchors/"+teamAnchor+"/entries/e1", "1", `{"text":"b"}`)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != "etag-2" {
		t.Fatalf("replace = %d etag=%q", rec.Code, rec.Header().Get("ETag"))
	}
	rec = mk(http.MethodPost, Prefix+"/anchors/"+teamAnchor+"/entries/e1/restore", "2", "")
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != "etag-3" {
		t.Fatalf("restore = %d etag=%q", rec.Code, rec.Header().Get("ETag"))
	}
	rec = mk(http.MethodDelete, Prefix+"/anchors/"+teamAnchor+"/entries/e1", "3", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("forget = %d (%s)", rec.Code, rec.Body.String())
	}
}

// --- anchor ensure + L1 inventory -----------------------------------

func TestAnchorEnsureIsIdempotentOnDoubleWrite(t *testing.T) {
	backend := &stubBackend{}
	reg := newStubRegistry(nil)
	gw := newTestServer(t, backend, reg)
	for i := 0; i < 2; i++ {
		rec := serve(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/entries",
			`{"content_type":"fact","text":"x"}`, workerActor(), true)
		if rec.Code != http.StatusCreated {
			t.Fatalf("write %d status = %d (%s)", i, rec.Code, rec.Body.String())
		}
	}
	if backend.ensureCalls != 1 {
		t.Fatalf("EnsureScope calls = %d, want 1 (idempotent registration)", backend.ensureCalls)
	}
	scope, err := reg.ScopeFor(context.Background(), memory.KindAgent, "worker-1")
	if err != nil || scope != "scp_stub_agent_worker-1" {
		t.Fatalf("registered scope = %q, %v", scope, err)
	}
	if len(reg.rows) != 1 {
		t.Fatalf("registry rows = %d, want 1", len(reg.rows))
	}
}

func TestL1InventoryListsRegistry(t *testing.T) {
	backend := &stubBackend{}
	reg := newStubRegistry(map[string]string{humanAnchor: "scp_h", teamAnchor: "scp_t"})
	gw := newTestServer(t, backend, reg)
	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors", "", managerActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("L1 anchors status = %d (%s)", rec.Code, rec.Body.String())
	}
	var out anchorsEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.All || len(out.Anchors) != 2 {
		t.Fatalf("L1 inventory = %+v, want all=true and 2 anchors", out)
	}
}

// --- PC proxy seam ----------------------------------------------------

func TestPCProxyBackendProbesAndStaysHonest(t *testing.T) {
	var gotAuth, gotTS, gotReqID string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/internal/v1/mem/capabilities" {
			t.Errorf("unexpected probe %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		gotTS = r.Header.Get("X-AT-Timestamp")
		gotReqID = r.Header.Get("X-AT-Request-Id")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	b := NewPCProxyBackend(PCProxyConfig{
		BaseURL: upstream.URL + "/internal/v1/mem",
		Token:   testBearer,
		Now:     func() time.Time { return testNow },
	})
	st := b.Status(context.Background())
	if !st.Configured || !st.Reachable || !st.Writable {
		t.Fatalf("status = %+v", st)
	}
	if gotAuth != "Bearer "+testBearer || gotTS != testNow.Format(time.RFC3339) || gotReqID == "" {
		t.Fatalf("probe headers auth=%q ts=%q reqid=%q", gotAuth, gotTS, gotReqID)
	}
	if _, err := b.Create(context.Background(), memory.NewEntry{}); err != ErrBackendUnwired {
		t.Fatalf("Create err = %v, want ErrBackendUnwired", err)
	}
	if err := b.Forget(context.Background(), memory.Anchor{}, "", 0); err != ErrBackendUnwired {
		t.Fatalf("Forget err = %v", err)
	}
}

func TestPCProxyBackendUnreachable(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer upstream.Close()
	b := NewPCProxyBackend(PCProxyConfig{BaseURL: upstream.URL, Token: testBearer})
	if st := b.Status(context.Background()); st.Reachable {
		t.Fatalf("status = %+v, want unreachable", st)
	}
	if st := NewPCProxyBackend(PCProxyConfig{}).Status(context.Background()); st.Configured {
		t.Fatalf("unconfigured status = %+v", st)
	}
}

func TestLoopbackBaseURL(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{":18080", "http://127.0.0.1:18080/internal/v1/mem"},
		{"0.0.0.0:18080", "http://127.0.0.1:18080/internal/v1/mem"},
		{"127.0.0.1:9000", "http://127.0.0.1:9000/internal/v1/mem"},
	} {
		got, err := LoopbackBaseURL(tc.in, "/internal/v1/mem")
		if err != nil || got != tc.want {
			t.Fatalf("LoopbackBaseURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{"", "nope"} {
		if _, err := LoopbackBaseURL(in, "/internal/v1/mem"); err == nil {
			t.Fatalf("LoopbackBaseURL(%q) accepted", in)
		}
	}
}

// --- route coexistence ------------------------------------------------

func TestGatewayRoutesCoexistWithPCProxySubtree(t *testing.T) {
	mux := http.NewServeMux()
	// The A5 PowerContext proxy keeps its subtree mount (exact routes are
	// handled by its own handler; this stub stands in for it).
	mux.Handle("/internal/v1/mem/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test-PC-Proxy", "1")
		w.WriteHeader(http.StatusTeapot)
	}))
	gw := newTestServer(t, &stubBackend{}, allowedRegistry())
	gw.Mount(testMounter{mux})

	pcReq := httptest.NewRequest(http.MethodGet, "/internal/v1/mem/scopes", nil)
	pcRec := httptest.NewRecorder()
	mux.ServeHTTP(pcRec, pcReq)
	if pcRec.Code != http.StatusTeapot || pcRec.Header().Get("X-Test-PC-Proxy") != "1" {
		t.Fatalf("PC proxy subtree shadowed: %d %q", pcRec.Code, pcRec.Header().Get("X-Test-PC-Proxy"))
	}

	rec := serve(t, gw, http.MethodGet, Prefix+"/anchors", "", humanActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("gateway route status = %d", rec.Code)
	}
}

// --- fail-closed construction ----------------------------------------

func TestNewFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"no-backend", Config{Registry: allowedRegistry(), BearerToken: testBearer, ClaimsSecret: testSecret}},
		{"no-registry", Config{Backend: &stubBackend{}, BearerToken: testBearer, ClaimsSecret: testSecret}},
		{"no-bearer", Config{Backend: &stubBackend{}, Registry: allowedRegistry(), ClaimsSecret: testSecret}},
		{"no-claims", Config{Backend: &stubBackend{}, Registry: allowedRegistry(), BearerToken: testBearer}},
	} {
		if _, err := New(tc.cfg); err == nil {
			t.Fatalf("%s: New accepted an incomplete config", tc.name)
		}
	}
}

// setActorHeaders installs the signed X-Atf-* claims for an actor.
func setActorHeaders(req *http.Request, actor Actor) {
	c := task.Claims{
		ActorType: actor.Type, ActorID: actor.ID, OnBehalfOf: actor.OnBehalfOf,
		TeamID: actor.Team, RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1",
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

func TestActorPolicyExternalAssistantOwnerAnchors(t *testing.T) {
	ext := Actor{
		Type: "external", ID: "e2e-secretary-qp002", OwnerHuman: "admin",
		Team: "deepteam", Teams: []string{"deepteam", "dsh-lab"},
	}
	cases := []struct {
		kind memory.Kind
		id   string
		want bool
	}{
		{memory.KindHuman, "admin", true},
		{memory.KindHuman, "other", false},
		{memory.KindTeam, "deepteam", true},
		{memory.KindTeam, "dsh-lab", true},
		{memory.KindTeam, "other", false},
		{memory.KindAgent, "admin", false},
		{memory.KindProject, "p1", false},
	}
	for _, tc := range cases {
		if got := ext.Allowed(tc.kind, tc.id); got != tc.want {
			t.Fatalf("Allowed(%s,%s) = %v, want %v", tc.kind, tc.id, got, tc.want)
		}
	}
	anchors, all := ext.AuthorizedAnchors()
	if all {
		t.Fatal("external assistant must not get the L1 inventory")
	}
	found := map[string]bool{}
	for _, a := range anchors {
		found[string(a.Kind)+":"+a.ID] = true
	}
	for _, want := range []string{"human:admin", "team:deepteam", "team:dsh-lab"} {
		if !found[want] {
			t.Fatalf("authorized anchors missing %s (got %v)", want, found)
		}
	}
	worker := Actor{Type: "external", ID: "e2e-worker-1217", Teams: []string{"deepteam"}}
	if worker.Allowed(memory.KindTeam, "deepteam") {
		t.Fatal("external worker without an owner must not inherit owner anchors")
	}
}
