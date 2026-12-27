package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/anchors"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// fakeScopes is a static pc_anchors registry for the seam tests.
type fakeScopes struct{ scopes map[string]string }

func (f fakeScopes) ScopeFor(_ context.Context, t anchors.Type, id string) (string, error) {
	if s, ok := f.scopes[string(t)+":"+id]; ok {
		return s, nil
	}
	return "", errNoRows
}

var errNoRows = &noRowsErr{}

type noRowsErr struct{}

func (*noRowsErr) Error() string { return "no rows" }

// fakePC speaks the REAL PowerContext 1.6.3 Atomic Memory wire contract:
// server-assigned artifact ids,
// "revision:N" ETags, 428/412 CAS, state/state_version, lifecycle and
// restoration routes, search and list. It proves the SERVICE-SIDE path only;
// it is not a substitute for the live-PC acceptance.
type fakePC struct {
	mu          sync.Mutex
	scopes      map[string]bool
	scopeByIkey map[string]string
	artifacts   map[string]*fakeArtifact
	order       []string
	scopeHits   int
	lifecycle   []map[string]any
}

type fakeArtifact struct {
	ScopeID   string
	ID        string
	Kind      string
	Text      string
	Revision  uint64
	State     string
	StateVer  uint64
	CreatedAt time.Time
}

func newFakePC() *fakePC {
	return &fakePC{scopes: map[string]bool{}, scopeByIkey: map[string]string{}, artifacts: map[string]*fakeArtifact{}}
}

func (f *fakePC) writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message}})
}

func (f *fakePC) artifactOf(a *fakeArtifact) map[string]any {
	return map[string]any{
		"scope_id": a.ScopeID, "family": artifactFamily, "artifact_id": a.ID, "revision": a.Revision,
		"content":    map[string]any{"schema": atomicMemorySchema, "kind": a.Kind, "text": a.Text, "description": a.Text},
		"created_at": a.CreatedAt.Format(time.RFC3339Nano),
	}
}

func (f *fakePC) recordOf(a *fakeArtifact) map[string]any {
	return map[string]any{
		"artifact": map[string]any{"family": artifactFamily, "artifact_id": a.ID, "revision": a.Revision},
		"kind":     a.Kind, "text": a.Text, "state": a.State, "state_version": a.StateVer, "merged_into_id": nil,
	}
}

func (f *fakePC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := splitPath(r.URL.Path)
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/mem/scopes":
		// Real PC contract (CreateScopeRequest): title/summary/idempotency_key
		// required, additionalProperties=false, scope id server-assigned in the
		// 201 ScopeDescriptor; same-key replay returns the existing scope.
		f.scopeHits++
		var body struct {
			Title          string `json:"title"`
			Summary        string `json:"summary"`
			IdempotencyKey string `json:"idempotency_key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Title == "" || body.Summary == "" || body.IdempotencyKey == "" {
			f.writeError(w, http.StatusUnprocessableEntity, "invalid_request", "title, summary and idempotency_key are required")
			return
		}
		scope, ok := f.scopeByIkey[body.IdempotencyKey]
		if !ok {
			scope = fmt.Sprintf("scp_srv_%03d", len(f.scopeByIkey)+1)
			f.scopeByIkey[body.IdempotencyKey] = scope
			f.scopes[scope] = true
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"scope_id": scope, "title": body.Title, "summary": body.Summary, "context_references": []any{}, "external_references": []any{}, "version": 1})
	case r.Method == http.MethodGet && r.URL.Path == "/internal/v1/mem/scopes":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
	case r.Method == http.MethodPost && len(parts) == 6 && parts[3] == "scopes" && parts[5] == "artifacts":
		// /internal/v1/mem/scopes/{scope}/artifacts
		scope := parts[4]
		var body struct {
			Family  string       `json:"family"`
			Content writeContent `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Family != artifactFamily || body.Content.Kind == "" || body.Content.Text == "" {
			f.writeError(w, http.StatusUnprocessableEntity, "invalid_request", "bad artifact create")
			return
		}
		id := fmt.Sprintf("art_%032x", time.Now().UnixNano())
		a := &fakeArtifact{ScopeID: scope, ID: id, Kind: body.Content.Kind, Text: body.Content.Text, Revision: 1, State: "active", CreatedAt: time.Now().UTC()}
		f.artifacts[id] = a
		f.order = append(f.order, id)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", pcETag(1))
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"scope_id": scope, "family": artifactFamily, "artifact_id": id, "revision": 1, "sources": []any{}, "artifacts": []any{}})
	case len(parts) == 9 && parts[3] == "scopes" && parts[5] == "artifacts" && parts[8] == "state" && r.Method == http.MethodGet:
		// /internal/v1/mem/scopes/{scope}/artifacts/atomic-memory/{id}/state
		a := f.artifacts[parts[7]]
		if a == nil {
			f.writeError(w, http.StatusNotFound, "not_found", "artifact not found")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", fmt.Sprintf("\"revision:%d:state:%d\"", a.Revision, a.StateVer))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"artifact": map[string]any{"family": artifactFamily, "artifact_id": a.ID, "revision": a.Revision},
			"state":    a.State, "state_version": a.StateVer, "merged_into_id": nil,
		})
	case len(parts) == 8 && parts[3] == "scopes" && parts[5] == "artifacts" && r.Method == http.MethodGet:
		a := f.artifacts[parts[7]]
		if a == nil {
			f.writeError(w, http.StatusNotFound, "not_found", "artifact not found")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", pcETag(a.Revision))
		_ = json.NewEncoder(w).Encode(f.artifactOf(a))
	case len(parts) == 8 && parts[3] == "scopes" && parts[5] == "artifacts" && r.Method == http.MethodPut:
		a := f.artifacts[parts[7]]
		if a == nil {
			f.writeError(w, http.StatusNotFound, "not_found", "artifact not found")
			return
		}
		im := r.Header.Get("If-Match")
		if im == "" {
			f.writeError(w, http.StatusPreconditionRequired, "precondition_required", "If-Match required")
			return
		}
		if im != pcETag(a.Revision) {
			f.writeError(w, http.StatusPreconditionFailed, "precondition_failed", "stale revision")
			return
		}
		if a.State == "merged" || a.State == "retired" {
			// 1.6.3 documents 409 invalid_memory_state for merged/retired
			// Atomic Memory replacement (a raw replace of a forgotten entry is
			// still accepted by PC; the gateway rejects it via the state read).
			f.writeError(w, http.StatusConflict, "invalid_memory_state", "merged and retired Artifacts cannot be edited")
			return
		}
		var body struct {
			Content writeContent `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.Revision++
		a.Kind = body.Content.Kind
		a.Text = body.Content.Text
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", pcETag(a.Revision))
		_ = json.NewEncoder(w).Encode(f.artifactOf(a))
	case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/mem/memory/lifecycle":
		var body struct {
			ScopeID string         `json:"scope_id"`
			Target  map[string]any `json:"target"`
			State   string         `json:"state"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.lifecycle = append(f.lifecycle, map[string]any{"body": body.Target, "state": body.State})
		artifact, _ := body.Target["artifact"].(map[string]any)
		id, _ := artifact["artifact_id"].(string)
		stateVersion, _ := body.Target["state_version"].(float64)
		a := f.artifacts[id]
		if a == nil {
			f.writeError(w, http.StatusNotFound, "not_found", "artifact not found")
			return
		}
		if a.State != "active" || uint64(stateVersion) != a.StateVer {
			f.writeError(w, http.StatusConflict, "conflict", "state version mismatch")
			return
		}
		if body.State != "forgotten" {
			f.writeError(w, http.StatusUnprocessableEntity, "invalid_request", "unsupported state")
			return
		}
		a.State = "forgotten"
		a.StateVer++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"changed": true, "records": []any{f.recordOf(a)}})
	case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/mem/memory/restorations":
		var body struct {
			ScopeID   string         `json:"scope_id"`
			Target    map[string]any `json:"target"`
			Operation string         `json:"operation"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		id, _ := body.Target["artifact_id"].(string)
		a := f.artifacts[id]
		if a == nil {
			f.writeError(w, http.StatusNotFound, "not_found", "artifact not found")
			return
		}
		if a.State != "forgotten" {
			f.writeError(w, http.StatusNotFound, "not_found", "nothing to restore")
			return
		}
		if body.Operation != "restore" {
			f.writeError(w, http.StatusUnprocessableEntity, "invalid_request", "unsupported operation")
			return
		}
		a.Revision++
		a.State = "active"
		a.StateVer++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"changed":  true,
			"restored": []any{map[string]any{"family": artifactFamily, "artifact_id": a.ID, "revision": a.Revision}},
			"retired":  []any{}, "undo_merge_results": []any{},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/mem/search":
		var body struct {
			ScopeID string `json:"scope_id"`
			Query   string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		hits := []any{}
		for _, id := range f.order {
			a := f.artifacts[id]
			if a.ScopeID != body.ScopeID || a.State != "active" {
				continue
			}
			if !strings.Contains(strings.ToLower(a.Text), strings.ToLower(body.Query)) {
				continue
			}
			hits = append(hits, map[string]any{"memory": f.recordOf(a), "score": 1.0, "matched_by": []string{"text"}})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"mode": "text", "hits": hits})
	case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/mem/memory/list":
		var body struct {
			ScopeID string   `json:"scope_id"`
			States  []string `json:"states"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		want := map[string]bool{}
		for _, st := range body.States {
			want[st] = true
		}
		items := []any{}
		for _, id := range f.order {
			a := f.artifacts[id]
			if a.ScopeID != body.ScopeID {
				continue
			}
			if len(want) > 0 && !want[a.State] {
				continue
			}
			items = append(items, f.recordOf(a))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "next_cursor": nil})
	default:
		f.writeError(w, http.StatusNotFound, "not_found", "route not found")
	}
}

func splitPath(p string) []string {
	var out []string
	cur := ""
	for _, r := range p {
		if r == '/' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func newSeamBackend(t *testing.T) (*PCProxyBackend, *fakePC) {
	t.Helper()
	pc := newFakePC()
	srv := httptest.NewServer(pc)
	t.Cleanup(srv.Close)
	b := NewPCProxyBackend(PCProxyConfig{
		BaseURL: srv.URL + "/internal/v1/mem",
		Token:   testBearer,
		Scopes:  fakeScopes{scopes: map[string]string{agentAnchor: "scp_agent_worker_1"}},
		Now:     func() time.Time { return testNow },
	})
	return b, pc
}

// TestArtifactMappingRoundTrip is the end-to-end gate against the real PC wire
// shapes: create (server-assigned id) -> replace with If-Match CAS ->
// conflict current -> forget with state_version -> restore -> search/list.
func TestArtifactMappingRoundTrip(t *testing.T) {
	b, pc := newSeamBackend(t)
	ctx := context.Background()
	anchor := memory.Anchor{Kind: memory.KindAgent, ID: "worker-1"}
	scope, err := b.EnsureScope(ctx, anchor)
	if err != nil || scope == "" {
		t.Fatalf("EnsureScope = %q, %v", scope, err)
	}
	if _, err := b.EnsureScope(ctx, anchor); err != nil {
		t.Fatalf("idempotent EnsureScope: %v", err)
	}
	created, err := b.Create(ctx, memory.NewEntry{Anchor: anchor, ContentType: "fact", Text: "alpha original"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !strings.HasPrefix(created.ID, "art_") || created.Revision != 1 || created.Text != "alpha original" || created.ContentType != "fact" {
		t.Fatalf("created = %+v", created)
	}
	if created.ETag != memory.ETagForRevision(1) {
		t.Fatalf("created ETag = %q", created.ETag)
	}
	text := "alpha v2"
	replaced, err := b.Replace(ctx, anchor, created.ID, 1, memory.Patch{Text: &text})
	if err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if replaced.Revision != 2 || replaced.Text != "alpha v2" {
		t.Fatalf("replaced = %+v", replaced)
	}
	if _, err := b.Replace(ctx, anchor, created.ID, 1, memory.Patch{Text: &text}); !memory.IsConflict(err) {
		t.Fatalf("stale Replace err = %v, want conflict", err)
	} else if cur := memory.ConflictOf(err); cur == nil || cur.Current.Revision != 2 || cur.Current.Text != "alpha v2" {
		t.Fatalf("conflict current = %+v", cur)
	}
	if err := b.Forget(ctx, anchor, created.ID, 2); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	// Platform contract: replacing a forgotten Atomic Memory must be
	// ErrNotFound, not a 409/CAS conflict (the state read happens before the
	// revision check; PC itself accepts a raw PUT on a forgotten artifact).
	if _, err := b.Replace(ctx, anchor, created.ID, 3, memory.Patch{Text: &text}); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("replace forgotten err = %v, want ErrNotFound", err)
	}
	if len(pc.lifecycle) != 1 {
		t.Fatalf("lifecycle calls = %+v", pc.lifecycle)
	}
	// Platform semantics: forget consumed If-Match=2 and recorded the
	// tombstone at revision 3, so restore names platform revision 3.
	// Naming the raw PC content revision (2) is stale -> conflict.
	if _, err := b.Restore(ctx, anchor, created.ID, 2); !memory.IsConflict(err) {
		t.Fatalf("restore with stale platform revision err = %v, want conflict", err)
	}
	restored, err := b.Restore(ctx, anchor, created.ID, 3)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if restored.Revision != 3 || restored.Text != "alpha v2" {
		t.Fatalf("restored = %+v", restored)
	}
	hits, err := b.Search(ctx, memory.SearchQuery{Anchor: anchor, Query: "alpha"})
	if err != nil || len(hits) != 1 || hits[0].ID != created.ID || hits[0].Revision != 3 {
		t.Fatalf("search = %+v, %v", hits, err)
	}
	all, err := b.Search(ctx, memory.SearchQuery{Anchor: anchor})
	if err != nil || len(all) != 1 {
		t.Fatalf("empty-query search (list fallback) = %+v, %v", all, err)
	}
	exported, err := b.Export(ctx, anchor)
	if err != nil || len(exported) != 1 || exported[0].ID != created.ID {
		t.Fatalf("export = %+v, %v", exported, err)
	}
}

// TestSeamHonestWhenDisabled pins the no-fake-persistence rule.
func TestSeamHonestWhenDisabled(t *testing.T) {
	unwired := NewUnwiredBackend("proxy disabled")
	anchor := memory.Anchor{Kind: memory.KindHuman, ID: "alice"}
	if _, err := unwired.EnsureScope(context.Background(), anchor); err != ErrBackendUnwired {
		t.Fatalf("EnsureScope err = %v", err)
	}
	if _, err := unwired.Create(context.Background(), memory.NewEntry{Anchor: anchor, Text: "x", ContentType: "fact"}); err != ErrBackendUnwired {
		t.Fatalf("Create err = %v", err)
	}
	if st := unwired.Status(context.Background()); st.Writable {
		t.Fatalf("unwired status reports writable: %+v", st)
	}
}
