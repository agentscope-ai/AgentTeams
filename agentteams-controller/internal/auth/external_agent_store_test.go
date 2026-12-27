package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

func TestCanonicalExternalAgentRole(t *testing.T) {
	cases := map[string]string{
		"assistant": "secretary",
		"secretary": "secretary",
		"worker":    "worker",
		"":          "",
	}
	for in, want := range cases {
		if got := CanonicalExternalAgentRole(in); got != want {
			t.Errorf("CanonicalExternalAgentRole(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeEAService is a minimal in-memory controller->service EA API used to
// exercise the HTTP store's role mapping, headers and fail-closed behavior.
type fakeEAService struct {
	mu       sync.Mutex
	agents   map[string]*v1beta1.ExternalAgent
	roles    []string // spec.role values seen on POST/PUT
	paths    []string
	headers  []http.Header
	scopeErr int
}

func newFakeEAService(t *testing.T) (*fakeEAService, *httptest.Server) {
	t.Helper()
	f := &fakeEAService{agents: map[string]*v1beta1.ExternalAgent{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/external-agents", func(w http.ResponseWriter, r *http.Request) {
		f.note(r, "")
		f.mu.Lock()
		items := make([]v1beta1.ExternalAgent, 0, len(f.agents))
		for _, a := range f.agents {
			items = append(items, *a.DeepCopy())
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "count": len(items)})
	})
	mux.HandleFunc("GET /internal/v1/external-agent-bindings/{hash}", func(w http.ResponseWriter, r *http.Request) {
		f.note(r, "")
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, a := range f.agents {
			if a.Status.BindingTokenHash == r.PathValue("hash") {
				_ = json.NewEncoder(w).Encode(a)
				return
			}
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("GET /internal/v1/external-agents/{name}", func(w http.ResponseWriter, r *http.Request) {
		f.note(r, "")
		f.mu.Lock()
		defer f.mu.Unlock()
		a, ok := f.agents[r.PathValue("name")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(a)
	})
	mux.HandleFunc("POST /internal/v1/external-agents", func(w http.ResponseWriter, r *http.Request) {
		var a v1beta1.ExternalAgent
		_ = json.NewDecoder(r.Body).Decode(&a)
		f.note(r, a.Spec.Role)
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.agents[a.Name]; ok {
			http.Error(w, "exists", http.StatusConflict)
			return
		}
		a.ResourceVersion = "1"
		f.agents[a.Name] = &a
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&a)
	})
	mux.HandleFunc("PUT /internal/v1/external-agents/{name}", func(w http.ResponseWriter, r *http.Request) {
		var a v1beta1.ExternalAgent
		_ = json.NewDecoder(r.Body).Decode(&a)
		f.note(r, a.Spec.Role)
		f.mu.Lock()
		defer f.mu.Unlock()
		cur, ok := f.agents[a.Name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if a.ResourceVersion == "" || a.ResourceVersion != cur.ResourceVersion {
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		a.ResourceVersion = "2"
		f.agents[a.Name] = &a
		_ = json.NewEncoder(w).Encode(&a)
	})
	mux.HandleFunc("DELETE /internal/v1/external-agents/{name}", func(w http.ResponseWriter, r *http.Request) {
		f.note(r, "")
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.agents[r.PathValue("name")]; !ok {
			http.NotFound(w, r)
			return
		}
		delete(f.agents, r.PathValue("name"))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /internal/v1/external-agents/{name}/scope", func(w http.ResponseWriter, r *http.Request) {
		f.note(r, "")
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.scopeErr != 0 {
			http.Error(w, "scope failed", f.scopeErr)
			return
		}
		a, ok := f.agents[r.PathValue("name")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"agent": a.Name, "role": a.Spec.Role, "ownerHuman": a.Spec.OwnerHuman,
			"teams": []string{"team1"},
		})
	})
	mux.HandleFunc("POST /internal/v1/teams/{name}/external-agents", func(w http.ResponseWriter, r *http.Request) {
		f.note(r, "")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"in_roster"}`))
	})
	mux.HandleFunc("DELETE /internal/v1/teams/{name}/external-agents/{agent}", func(w http.ResponseWriter, r *http.Request) {
		f.note(r, "")
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeEAService) note(r *http.Request, role string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	f.headers = append(f.headers, r.Header.Clone())
	if role != "" {
		f.roles = append(f.roles, role)
	}
}

func newServiceEAStore(t *testing.T) (*fakeEAService, ExternalAgentStore) {
	t.Helper()
	f, srv := newFakeEAService(t)
	store := NewServiceExternalAgentStore(srv.URL, "internal-token")
	return f, store
}

func TestServiceExternalAgentStoreRoleMapping(t *testing.T) {
	f, store := newServiceEAStore(t)
	ctx := context.Background()

	// Create: CR slot "assistant" goes to the service as canonical "secretary".
	obj := &v1beta1.ExternalAgent{}
	obj.Name = "sec-1"
	obj.Spec = v1beta1.ExternalAgentSpec{Name: "sec-1", Type: "external", Role: v1beta1.ExternalAgentRoleAssistant, OwnerHuman: "alice"}
	obj.Status.Status = v1beta1.ExternalAgentStatusUnbound
	if err := store.CreateExternalAgent(ctx, obj); err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(f.roles) != 1 || f.roles[0] != "secretary" {
		t.Fatalf("service saw role %v, want secretary", f.roles)
	}
	if obj.Spec.Role != v1beta1.ExternalAgentRoleAssistant {
		t.Fatalf("returned role = %q, want controller slot assistant", obj.Spec.Role)
	}
	// Request carries the internal auth headers.
	h := f.headers[0]
	if h.Get("Authorization") != "Bearer internal-token" || h.Get("X-AT-Timestamp") == "" || h.Get("X-AT-Request-Id") == "" {
		t.Fatalf("internal auth headers missing: %v", h)
	}

	// Get / List / binding lookup map the service value back to "assistant".
	got, err := store.GetExternalAgent(ctx, "sec-1")
	if err != nil || got.Spec.Role != v1beta1.ExternalAgentRoleAssistant {
		t.Fatalf("get = %+v, %v", got, err)
	}
	items, err := store.ListExternalAgents(ctx)
	if err != nil || len(items) != 1 || items[0].Spec.Role != v1beta1.ExternalAgentRoleAssistant {
		t.Fatalf("list = %+v, %v", items, err)
	}
	// Worker role passes through unchanged.
	worker := &v1beta1.ExternalAgent{}
	worker.Name = "android-dev"
	worker.Spec = v1beta1.ExternalAgentSpec{Name: "android-dev", Type: "external", Role: v1beta1.ExternalAgentRoleWorker, Team: "mobiledev"}
	if err := store.CreateExternalAgent(ctx, worker); err != nil {
		t.Fatalf("worker create: %v", err)
	}
	if f.roles[len(f.roles)-1] != "worker" {
		t.Fatalf("service saw worker role %v", f.roles)
	}
}

func TestServiceExternalAgentStoreBindingAndScope(t *testing.T) {
	f, store := newServiceEAStore(t)
	ctx := context.Background()
	obj := &v1beta1.ExternalAgent{}
	obj.Name = "android-dev"
	obj.Spec = v1beta1.ExternalAgentSpec{Name: "android-dev", Type: "external", Role: v1beta1.ExternalAgentRoleWorker, Team: "mobiledev"}
	obj.Status = v1beta1.ExternalAgentStatus{Status: v1beta1.ExternalAgentStatusBound, BindingTokenHash: strings.Repeat("a", 64)}
	obj.ResourceVersion = "1"
	f.agents[obj.Name] = obj

	hash := strings.Repeat("a", 64)
	if got, err := store.FindExternalAgentByBindingToken(ctx, hash); err != nil || got == nil || got.Name != "android-dev" {
		t.Fatalf("find by binding token = %+v, %v", got, err)
	}
	if got, err := store.FindExternalAgentByBindingToken(ctx, strings.Repeat("b", 64)); err != nil || got != nil {
		t.Fatalf("unknown token = %+v, %v, want nil/no error", got, err)
	}
	teams, err := store.ExternalAgentTeamScope(ctx, obj)
	if err != nil || len(teams) != 1 || teams[0] != "team1" {
		t.Fatalf("team scope = %v, %v", teams, err)
	}
	// Secretary scope resolves the owner from the service.
	sec := &v1beta1.ExternalAgent{}
	sec.Name = "sec-1"
	sec.Spec = v1beta1.ExternalAgentSpec{Name: "sec-1", Type: "external", Role: v1beta1.ExternalAgentRoleAssistant, OwnerHuman: "alice"}
	f.agents[sec.Name] = sec
	owner, err := store.ResolveExternalAgentOwner(ctx, sec)
	if err != nil || owner != "alice" {
		t.Fatalf("owner = %q, %v", owner, err)
	}
	// A scope failure is an error, never a CR fallback.
	f.scopeErr = http.StatusUnprocessableEntity
	if _, err := store.ExternalAgentTeamScope(ctx, obj); err == nil {
		t.Fatal("scope 422 must be an error")
	}
	f.scopeErr = 0
}

func TestServiceExternalAgentStoreFailClosedAndConflicts(t *testing.T) {
	f, store := newServiceEAStore(t)
	ctx := context.Background()
	obj := &v1beta1.ExternalAgent{}
	obj.Name = "ea1"
	obj.Spec = v1beta1.ExternalAgentSpec{Name: "ea1", Role: v1beta1.ExternalAgentRoleWorker, Team: "team-a"}
	obj.ResourceVersion = "1"
	f.agents["ea1"] = obj.DeepCopy()

	// Stale version -> typed conflict (the handler's retry loop relies on it).
	stale := obj.DeepCopy()
	stale.ResourceVersion = "0"
	if err := store.UpdateExternalAgent(ctx, stale); err == nil || !apierrors.IsConflict(err) {
		t.Fatalf("stale update = %v, want conflict", err)
	}
	// Already exists -> typed already-exists.
	if err := store.CreateExternalAgent(ctx, obj.DeepCopy()); err == nil || !apierrors.IsAlreadyExists(err) {
		t.Fatalf("duplicate create = %v, want already-exists", err)
	}
	// Missing -> typed not-found.
	missing := &v1beta1.ExternalAgent{}
	missing.Name = "nope"
	if err := store.UpdateExternalAgent(ctx, missing); err == nil || !apierrors.IsNotFound(err) {
		t.Fatalf("missing update = %v, want not-found", err)
	}
	if _, err := store.GetExternalAgent(ctx, "nope"); err == nil || !apierrors.IsNotFound(err) {
		t.Fatalf("missing get = %v, want not-found", err)
	}
	// Roster call reaches the service endpoint.
	if err := store.AddExternalAgentToTeamRoster(ctx, "team-a", "ea1"); err != nil {
		t.Fatalf("roster add: %v", err)
	}
	found := false
	for _, p := range f.paths {
		if p == "POST /internal/v1/teams/team-a/external-agents" {
			found = true
		}
	}
	if !found {
		t.Fatalf("roster path not called: %v", f.paths)
	}

	// Unreachable service: every operation errors (fail closed, no CR fallback).
	dead := NewServiceExternalAgentStore("http://127.0.0.1:1", "token")
	if _, err := dead.GetExternalAgent(ctx, "ea1"); err == nil {
		t.Fatal("unreachable service get must error")
	}
	if _, err := dead.ListExternalAgents(ctx); err == nil {
		t.Fatal("unreachable service list must error")
	}
	if err := dead.UpdateExternalAgent(ctx, obj.DeepCopy()); err == nil {
		t.Fatal("unreachable service update must error")
	}
	if _, err := dead.ExternalAgentTeamScope(ctx, obj); err == nil {
		t.Fatal("unreachable service scope must error")
	}
	// Unconfigured service store also errors.
	if err := NewServiceExternalAgentStore("", "").CreateExternalAgent(ctx, obj.DeepCopy()); err == nil {
		t.Fatal("unconfigured service store must error")
	}
}

func TestServiceExternalAgentStoreDecodesWithoutLeaking(t *testing.T) {
	// A malformed service body is an error, not a nil object.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "not-json")
	}))
	defer srv.Close()
	store := NewServiceExternalAgentStore(srv.URL, "token")
	if _, err := store.GetExternalAgent(context.Background(), "ea1"); err == nil {
		t.Fatal("malformed body must error")
	}
}

func TestServiceBackedBindingTokenAuthenticator(t *testing.T) {
	f, store := newServiceEAStore(t)
	ctx := context.Background()
	hashOf := func(token string) string {
		sum := sha256.Sum256([]byte(token))
		return hex.EncodeToString(sum[:])
	}
	workerToken := "bt-worker-token"
	worker := &v1beta1.ExternalAgent{}
	worker.Name = "android-dev"
	worker.ResourceVersion = "1"
	worker.Spec = v1beta1.ExternalAgentSpec{Name: "android-dev", Type: "external", Role: v1beta1.ExternalAgentRoleWorker, Team: "team1"}
	worker.Status = v1beta1.ExternalAgentStatus{
		Status: v1beta1.ExternalAgentStatusBound, MatrixUserID: "@android-dev:matrix",
		BindingTokenHash: hashOf(workerToken), BindingExpiresAt: "2099-01-01T00:00:00Z",
	}
	f.agents[worker.Name] = worker

	secretaryToken := "bt-secretary-token"
	sec := &v1beta1.ExternalAgent{}
	sec.Name = "sec-1"
	sec.ResourceVersion = "1"
	sec.Spec = v1beta1.ExternalAgentSpec{Name: "sec-1", Type: "external", Role: v1beta1.ExternalAgentRoleAssistant, OwnerHuman: "alice"}
	sec.Status = v1beta1.ExternalAgentStatus{
		Status: v1beta1.ExternalAgentStatusBound, MatrixUserID: "@sec-1:matrix",
		BindingTokenHash: hashOf(secretaryToken), BindingExpiresAt: "2099-01-01T00:00:00Z",
	}
	f.agents[sec.Name] = sec

	auth := NewExternalAgentTokenAuthenticatorWithLookup(store)

	// Worker: bt- resolves through the service; scope comes from the service
	// scope endpoint; the principal is the team-owned worker, not the owner.
	id, err := auth.Authenticate(ctx, workerToken)
	if err != nil {
		t.Fatalf("worker authenticate: %v", err)
	}
	if id.Role != RoleExternalAgent || id.Username != "android-dev" || id.ExternalAgentRole != "worker" {
		t.Fatalf("worker identity = %+v", id)
	}
	if len(id.Teams) != 1 || id.Teams[0] != "team1" || id.OnBehalfOf != "team1" || id.OwnerHuman != "" {
		t.Fatalf("worker scope = %+v", id)
	}

	// Secretary: owner comes from the service scope response; the role stays
	// the controller's assistant slot for the permission matrix.
	id, err = auth.Authenticate(ctx, secretaryToken)
	if err != nil {
		t.Fatalf("secretary authenticate: %v", err)
	}
	if id.ExternalAgentRole != v1beta1.ExternalAgentRoleAssistant || id.OwnerHuman != "alice" || id.OnBehalfOf != "alice" {
		t.Fatalf("secretary identity = %+v", id)
	}
	if len(id.Teams) != 1 || id.Teams[0] != "team1" {
		t.Fatalf("secretary scope = %+v", id)
	}

	// Invalid token, unbound state, expired binding and service failure all
	// fail closed.
	if _, err := auth.Authenticate(ctx, "bt-unknown"); err == nil {
		t.Fatal("unknown bt- token must fail")
	}
	expired := worker.DeepCopy()
	expired.Status.BindingExpiresAt = "2000-01-01T00:00:00Z"
	f.agents[worker.Name] = expired
	if _, err := auth.Authenticate(ctx, workerToken); err == nil {
		t.Fatal("expired binding must fail")
	}
	unbound := worker.DeepCopy()
	unbound.Status.Status = v1beta1.ExternalAgentStatusUnbound
	unbound.Status.BindingTokenHash = ""
	f.agents[worker.Name] = unbound
	if _, err := auth.Authenticate(ctx, workerToken); err == nil {
		t.Fatal("unbound agent must fail")
	}
	// Service unreachable: no CR fallback, the request fails.
	dead := NewExternalAgentTokenAuthenticatorWithLookup(NewServiceExternalAgentStore("http://127.0.0.1:1", "token"))
	if _, err := dead.Authenticate(ctx, secretaryToken); err == nil {
		t.Fatal("unreachable service must fail closed for bt- auth")
	}
}

func TestServiceExternalAgentStorePruneRosters(t *testing.T) {
	f, store := newServiceEAStore(t)
	ctx := context.Background()
	agent := &v1beta1.ExternalAgent{}
	agent.Name = "android-dev"
	agent.Spec = v1beta1.ExternalAgentSpec{
		Name: "android-dev", Type: "external", Role: v1beta1.ExternalAgentRoleWorker,
		Team: "mobiledev", DelegatedTeams: []string{"team1"},
	}
	f.agents[agent.Name] = agent.DeepCopy()

	pruned, err := store.PruneExternalAgentFromTeamRosters(ctx, agent)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	// Scope team (team1) + spec Team (mobiledev); DelegatedTeams team1 deduped.
	if pruned != 2 {
		t.Fatalf("pruned = %d, want 2", pruned)
	}
	var deletes []string
	for _, p := range f.paths {
		if strings.HasPrefix(p, "DELETE /internal/v1/teams/") {
			deletes = append(deletes, p)
		}
	}
	if len(deletes) != 2 {
		t.Fatalf("roster DELETE calls = %v, want 2", deletes)
	}

	if _, err := store.PruneExternalAgentFromTeamRosters(ctx, nil); err == nil {
		t.Fatal("nil agent must error")
	}
	dead := NewServiceExternalAgentStore("http://127.0.0.1:1", "token")
	if _, err := dead.PruneExternalAgentFromTeamRosters(ctx, agent); err == nil {
		t.Fatal("unreachable service must fail closed on prune")
	}
}
