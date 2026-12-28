package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// fakeMATLookup is the service-owned ModelAccessTable read face as seen by the
// controller's indirect grant resolution.
type fakeMATLookup struct {
	tables map[string]*v1beta1.ModelAccessTableSpec
	err    error
	calls  []string
}

func (f *fakeMATLookup) ListModelAccessTableSummaries(_ context.Context) ([]authpkg.ModelAccessTableSummary, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make([]authpkg.ModelAccessTableSummary, 0, len(f.tables))
	for name, spec := range f.tables {
		out = append(out, authpkg.ModelAccessTableSummary{Name: name, Spec: spec})
	}
	return out, nil
}

func (f *fakeMATLookup) GetModelAccessTableSpec(_ context.Context, name string) (*v1beta1.ModelAccessTableSpec, error) {
	f.calls = append(f.calls, name)
	if f.err != nil {
		return nil, f.err
	}
	spec, ok := f.tables[name]
	if !ok {
		return nil, authpkg.ErrModelAccessTableNotFound
	}
	return spec, nil
}

// TestValidateModelAccessUsesServiceTables pins the R3-1 hidden-read cutover:
// with the service table lookup installed a table reference is validated
// against res.model_access_tables even when no ModelAccessTable CR exists; a
// dangling reference keeps the 400 errDanglingReference shape, and a backend
// failure is not silently turned into a dangling reference.
func TestValidateModelAccessUsesServiceTables(t *testing.T) {
	handler := newHumanUpdateRig(t)
	handler.modelAccessTables = &fakeMATLookup{tables: map[string]*v1beta1.ModelAccessTableSpec{
		"shared": {Main: &v1beta1.ModelAccessSurface{Entries: []v1beta1.ModelAccessEntry{{Provider: "openai", Model: "gpt-x"}}}},
	}}

	spec := func(table string) *v1beta1.ModelAccessSpec {
		return &v1beta1.ModelAccessSpec{Scopes: []v1beta1.ModelAccessScope{{Role: "worker", Table: table}}}
	}
	if err := handler.validateModelAccess(context.Background(), spec("shared")); err != nil {
		t.Fatalf("service-known table rejected: %v", err)
	}
	err := handler.validateModelAccess(context.Background(), spec("unknown"))
	if err == nil || !strings.Contains(err.Error(), `unknown model access table "unknown"`) {
		t.Fatalf("err = %v, want dangling-reference error", err)
	}
	handler.modelAccessTables = &fakeMATLookup{err: errors.New("service unavailable")}
	if err := handler.validateModelAccess(context.Background(), spec("shared")); err == nil || !strings.Contains(err.Error(), "service unavailable") {
		t.Fatalf("backend error = %v, want propagated failure", err)
	}
}

// TestResolveHumanScopeUsesServiceTables pins the /api/v1/model-access preview
// read path: the scope's table spec comes from the service lookup, and a
// missing/unreadable table still fails closed to no table rows (never 500).
func TestResolveHumanScopeUsesServiceTables(t *testing.T) {
	handler := newHumanUpdateRig(t)
	table := &v1beta1.ModelAccessTableSpec{Main: &v1beta1.ModelAccessSurface{Entries: []v1beta1.ModelAccessEntry{{Provider: "openai", Model: "gpt-x"}}}}
	handler.modelAccessTables = &fakeMATLookup{tables: map[string]*v1beta1.ModelAccessTableSpec{"shared": table}}
	human := &v1beta1.Human{Spec: v1beta1.HumanSpec{ModelAccess: &v1beta1.ModelAccessSpec{
		Scopes: []v1beta1.ModelAccessScope{{Role: "worker", Table: "shared"}},
	}}}
	scope, got := handler.resolveHumanScope(context.Background(), human, "worker")
	if scope == nil || scope.Table != "shared" {
		t.Fatalf("scope = %+v", scope)
	}
	if got == nil || len(got.Main.Entries) != 1 || got.Main.Entries[0].Model != "gpt-x" {
		t.Fatalf("tableSpec = %+v", got)
	}
	// Dangling table: scope still resolves, no rows.
	human.Spec.ModelAccess.Scopes[0].Table = "gone"
	scope, got = handler.resolveHumanScope(context.Background(), human, "worker")
	if scope == nil || scope.Table != "gone" {
		t.Fatalf("dangling scope = %+v", scope)
	}
	if got != nil {
		t.Fatalf("dangling tableSpec = %+v, want nil", got)
	}
}

// TestResolveCallerGrantUsesServiceTables pins the worker/CLI model-write
// check: the caller's table-scoped grant resolves through the service lookup,
// while the Human row still comes from the controller's reference (R3-2
// rewrites that read separately).
func TestResolveCallerGrantUsesServiceTables(t *testing.T) {
	scheme := newServerTestScheme(t)
	human := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"},
		Spec: v1beta1.HumanSpec{ModelAccess: &v1beta1.ModelAccessSpec{
			Scopes: []v1beta1.ModelAccessScope{{Role: "worker", Table: "shared"}},
		}},
	}
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "current-model", ModelProvider: "cur-prov"},
	}
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(human, worker).Build()
	h := NewResourceHandler(k8s, "default", nil, "", nil)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"team-a"}}

	// Before the cutover (nil lookup, no CR table): dangling -> only the
	// current worker value is usable.
	set, err := h.resolveCallerGrant(context.Background(), caller, worker, "team-a", "worker")
	if err != nil {
		t.Fatalf("resolve (CR path): %v", err)
	}
	if hasGrantModel(set, "gpt-x") {
		t.Fatalf("CR fallback unexpectedly resolved a service table: %+v", set.main)
	}

	h.modelAccessTables = &fakeMATLookup{tables: map[string]*v1beta1.ModelAccessTableSpec{
		"shared": {Main: &v1beta1.ModelAccessSurface{Entries: []v1beta1.ModelAccessEntry{
			{Provider: "openai", Model: "gpt-x"},
		}}},
	}}
	set, err = h.resolveCallerGrant(context.Background(), caller, worker, "team-a", "worker")
	if err != nil {
		t.Fatalf("resolve (service path): %v", err)
	}
	if !hasGrantModel(set, "gpt-x") {
		t.Fatalf("service table grant missing: %+v", set.main)
	}
	if !hasGrantModel(set, "current-model") {
		t.Fatalf("current worker model lost: %+v", set.main)
	}
}

func hasGrantModel(set *modelGrantSet, model string) bool {
	if set == nil {
		return false
	}
	for _, e := range set.main {
		if e.Model == model {
			return true
		}
	}
	return false
}

// TestModelAccessTableRoutesCutoverToService pins the public CRUD cutover: the
// default-on flag forwards every model-access-table route to the service and
// never touches a ModelAccessTable CR. With the flag off the legacy CRD
// handler keeps serving (rollback path).
func TestModelAccessTableRoutesCutoverToService(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/model-access-tables":
			_, _ = w.Write([]byte(`{"tables":[{"name":"svc-table"}],"total":1}`))
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"name":"svc-table"}`))
		default:
			_, _ = w.Write([]byte(`{"name":"svc-table"}`))
		}
	}))
	defer stub.Close()

	scheme := newServerTestScheme(t)
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&v1beta1.ModelAccessTable{
		ObjectMeta: metav1.ObjectMeta{Name: "cr-only", Namespace: "default"},
	}).Build()
	mw := authpkg.NewMiddleware(&internalStaticAuth{
		token: "public-token",
		id: &authpkg.CallerIdentity{
			MatrixUserID: "@admin:matrix.local", Role: authpkg.RoleAdmin,
			Username: "admin", Teams: []string{"team-a"}, Team: "team-a",
		},
	}, nil, authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{
		Client: k8s, Namespace: "default", KubeMode: "embedded",
		AuthMw: mw, OSS: &mcLikeOSS{Memory: ossfake.NewMemory()},
		ServiceURL: stub.URL, ServiceModelAccessTableCutover: true,
	})
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer public-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Mux.ServeHTTP(rec, req)
		return rec
	}
	rec := do(http.MethodGet, "/api/v1/model-access-tables", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "svc-table") {
		t.Fatalf("cutover GET = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPost, "/api/v1/model-access-tables", `{"name":"svc-table"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("cutover POST = %d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	got := strings.Join(calls, ",")
	mu.Unlock()
	if !strings.Contains(got, "GET /api/v1/model-access-tables") || !strings.Contains(got, "POST /api/v1/model-access-tables") {
		t.Fatalf("service calls = %q", got)
	}

	// Flag off: the same route answers from the CRD fallback.
	off := NewHTTPServer(":0", ServerDeps{
		Client: k8s, Namespace: "default", KubeMode: "embedded",
		AuthMw: mw, OSS: &mcLikeOSS{Memory: ossfake.NewMemory()},
		ServiceURL: stub.URL, ServiceModelAccessTableCutover: false,
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/model-access-tables", nil)
	req.Header.Set("Authorization", "Bearer public-token")
	rec = httptest.NewRecorder()
	off.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cr-only") {
		t.Fatalf("legacy GET = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestModelAccessTableResponseDecodesServiceWire(t *testing.T) {
	// Guard: the controller's ModelAccessTableResponse and the service's table
	// response share the name/main/spawn/codingCli spelling the lookup maps.
	var resp ModelAccessTableResponse
	if err := json.Unmarshal([]byte(`{"name":"t","main":{"entries":[{"provider":"p","model":"m"}]}}`), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Name != "t" || resp.Main == nil || resp.Main.Entries[0].Model != "m" {
		t.Fatalf("resp = %+v", resp)
	}
}
