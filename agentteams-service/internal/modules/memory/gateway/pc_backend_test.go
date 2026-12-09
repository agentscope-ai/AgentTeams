package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

// fakePC stores artifacts in memory and implements the mapped PC surface:
// scope create, artifact PUT (create/If-Match CAS) and GET, and lifecycle.
type fakePC struct {
	mu        sync.Mutex
	scopes    map[string]bool
	artifacts map[string]fakeArtifact
	scopeHits int
	lifecycle []map[string]any
}

type fakeArtifact struct {
	ID      string `json:"artifact_id"`
	Family  string `json:"family"`
	Version uint64 `json:"version"`
	Request artifactWire
}

func newFakePC() *fakePC {
	return &fakePC{scopes: map[string]bool{}, artifacts: map[string]fakeArtifact{}}
}

func (f *fakePC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/mem/scopes":
		f.scopeHits++
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		scope := body["scope_id"]
		if f.scopes[scope] {
			w.WriteHeader(http.StatusConflict)
			return
		}
		f.scopes[scope] = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"scope_id":"` + scope + `"}`))
	case r.Method == http.MethodGet && r.URL.Path == "/internal/v1/mem/scopes":
		_, _ = w.Write([]byte(`{"scopes":[]}`))
	case r.Method == http.MethodPut && len(r.URL.Path) > 0 && containsSeg(r.URL.Path, "artifacts"):
		key := r.URL.Path
		var req artifactWire
		_ = json.NewDecoder(r.Body).Decode(&req)
		cur, exists := f.artifacts[key]
		if exists {
			want := memory.ETagForRevision(cur.Version)
			if r.Header.Get("If-Match") != want {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			cur.Version++
			cur.Request = req
			f.artifacts[key] = cur
		} else {
			cur = fakeArtifact{ID: req.ArtifactID, Family: "memory", Version: 1, Request: req}
			f.artifacts[key] = cur
			w.WriteHeader(http.StatusCreated)
		}
		w.Header().Set("ETag", memory.ETagForRevision(cur.Version))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"artifact_id": cur.ID, "family": "memory", "version": cur.Version,
			"content_type": req.ContentType, "text": req.Text,
		})
	case r.Method == http.MethodGet && containsSeg(r.URL.Path, "artifacts"):
		cur, ok := f.artifacts[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", memory.ETagForRevision(cur.Version))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"artifact_id": cur.ID, "family": "memory", "version": cur.Version,
			"content_type": cur.Request.ContentType, "text": cur.Request.Text,
		})
	case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/mem/memory/lifecycle":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.lifecycle = append(f.lifecycle, body)
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func containsSeg(path, seg string) bool {
	for _, p := range splitPath(path) {
		if p == seg {
			return true
		}
	}
	return false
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

// TestArtifactMappingRoundTrip is the W2 G1 gate: platform entry fields map
// onto the PC scope/artifact objects and back (create -> replace CAS ->
// conflict current -> forget/restore).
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
	created, err := b.Create(ctx, memory.NewEntry{Anchor: anchor, ContentType: "fact", Text: "v1"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.ID == "" || created.Revision != 1 || created.Text != "v1" || created.ContentType != "fact" {
		t.Fatalf("created = %+v", created)
	}
	if created.ETag != memory.ETagForRevision(1) {
		t.Fatalf("created ETag = %q", created.ETag)
	}
	text := "v2"
	replaced, err := b.Replace(ctx, anchor, created.ID, 1, memory.Patch{Text: &text})
	if err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if replaced.Revision != 2 || replaced.Text != "v2" {
		t.Fatalf("replaced = %+v", replaced)
	}
	_, err = b.Replace(ctx, anchor, created.ID, 1, memory.Patch{Text: &text})
	if !memory.IsConflict(err) {
		t.Fatalf("stale Replace err = %v, want conflict", err)
	}
	if cur := memory.ConflictOf(err); cur == nil || cur.Current.Revision != 2 || cur.Current.Text != "v2" {
		t.Fatalf("conflict current = %+v", cur)
	}
	if err := b.Forget(ctx, anchor, created.ID, 2); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if len(pc.lifecycle) != 1 || pc.lifecycle[0]["action"] != "forget" {
		t.Fatalf("lifecycle = %+v", pc.lifecycle)
	}
	restored, err := b.Restore(ctx, anchor, created.ID, 3)
	if err != nil || restored.Revision != 4 {
		t.Fatalf("Restore = %+v, %v", restored, err)
	}
}

// TestSeamHonestWhenDisabled pins the no-fake-persistence rule: without a
// proxy/config the backend answers ErrBackendUnwired, never a local write.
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
