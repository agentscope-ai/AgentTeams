package taskforge

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type projectOrgObserved struct {
	mu      sync.Mutex
	method  string
	path    string
	ifMatch string
	body    string
	headers http.Header
}

func (o *projectOrgObserved) record(r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.method = r.Method
	o.path = r.URL.Path
	o.ifMatch = r.Header.Get("If-Match")
	o.body = string(raw)
	o.headers = r.Header.Clone()
}

func (o *projectOrgObserved) snapshot() (method, path, ifMatch, body string, headers http.Header) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.method, o.path, o.ifMatch, o.body, o.headers
}

func newProjectOrgGateway(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, observed *projectOrgObserved)) (*Gateway, *httptest.Server, *projectOrgObserved) {
	t.Helper()
	observed := &projectOrgObserved{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		handle(w, r, observed)
	}))
	client, err := NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	gw := NewGateway(client)
	gw.Health.TTL = time.Minute
	return gw, upstream, observed
}

func TestGatewayProjectOrgForwardPreservesIfMatchAndETag(t *testing.T) {
	gw, upstream, observed := newProjectOrgGateway(t, func(w http.ResponseWriter, r *http.Request, observed *projectOrgObserved) {
		observed.record(r)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", "org-4")
		_, _ = w.Write([]byte(`{"version":4,"etag":"org-4","groups":[]}`))
	})
	defer upstream.Close()
	claims := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/project-org", nil)
		return req.WithContext(WithClaims(req.Context(), Claims{
			ActorType: ActorHuman, ActorID: "alice", IssuedAt: time.Now().Unix(),
		}))
	}
	req := claims()
	rec := httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("ETag") != "org-4" {
		t.Fatalf("GET ETag = %q, want org-4", rec.Header().Get("ETag"))
	}
	method, path, ifMatch, _, _ := observed.snapshot()
	if method != http.MethodGet || path != "/internal/v1/project-org" || ifMatch != "" {
		t.Fatalf("GET upstream = %s %s If-Match=%q", method, path, ifMatch)
	}
	body := `{"groups":[],"assignments":{},"archived":[],"sort":"recent","custom_order":[],"group_orders":{}}`
	req = httptest.NewRequest(http.MethodPut, "/api/v1/project-org", strings.NewReader(body))
	req.Header.Set("If-Match", `W/"org-4"`)
	req = req.WithContext(WithClaims(req.Context(), Claims{
		ActorType: ActorHuman, ActorID: "alice", IssuedAt: time.Now().Unix(),
	}))
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("ETag") != "org-4" {
		t.Fatalf("PUT ETag = %q, want org-4", rec.Header().Get("ETag"))
	}
	method, path, ifMatch, gotBody, _ := observed.snapshot()
	if method != http.MethodPut || path != "/internal/v1/project-org" || ifMatch != `W/"org-4"` {
		t.Fatalf("PUT upstream = %s %s If-Match=%q", method, path, ifMatch)
	}
	if gotBody != body {
		t.Fatalf("PUT body = %q, want %q", gotBody, body)
	}
}

func TestGatewayProjectOrgPassesThroughConflictAndNotFound(t *testing.T) {
	gw, upstream, observed := newProjectOrgGateway(t, func(w http.ResponseWriter, r *http.Request, observed *projectOrgObserved) {
		observed.record(r)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"task: not found"}}`))
			return
		}
		w.Header().Set("ETag", "org-2")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"conflict_version","message":"task: project org: version conflict (current etag org-2)"}}`))
	})
	defer upstream.Close()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/project-org", nil)
	req = req.WithContext(WithClaims(req.Context(), Claims{
		ActorType: ActorHuman, ActorID: "alice", IssuedAt: time.Now().Unix(),
	}))
	rec := httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("404 passthrough status = %d body=%s", rec.Code, rec.Body.String())
	}
	var notFound struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &notFound); err != nil || notFound.Error.Code != "not_found" {
		t.Fatalf("404 body = %s (%v)", rec.Body.String(), err)
	}
	req = httptest.NewRequest(http.MethodPut, "/api/v1/project-org", strings.NewReader(`{"groups":[]}`))
	req.Header.Set("If-Match", "org-1")
	req = req.WithContext(WithClaims(req.Context(), Claims{
		ActorType: ActorHuman, ActorID: "alice", IssuedAt: time.Now().Unix(),
	}))
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("409 passthrough status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("ETag") != "org-2" {
		t.Fatalf("409 ETag = %q, want org-2", rec.Header().Get("ETag"))
	}
	var conflict struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &conflict); err != nil || conflict.Error.Code != "conflict_version" {
		t.Fatalf("409 body = %s (%v)", rec.Body.String(), err)
	}
	_, _, ifMatch, _, _ := observed.snapshot()
	if ifMatch != "org-1" {
		t.Fatalf("upstream If-Match = %q, want org-1", ifMatch)
	}
}

func TestGatewayProjectOrgForwardsHumanClaims(t *testing.T) {
	gw, upstream, observed := newProjectOrgGateway(t, func(w http.ResponseWriter, r *http.Request, observed *projectOrgObserved) {
		observed.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":0,"etag":"org-0"}`))
	})
	defer upstream.Close()
	cases := []struct {
		name      string
		claims    Claims
		wantType  string
		wantActor string
		wantHuman string
	}{
		{
			name:      "L2 human",
			claims:    Claims{ActorType: ActorHuman, ActorID: "alice", TeamID: "team-a", IssuedAt: time.Now().Unix()},
			wantType:  string(ActorHuman),
			wantActor: "alice",
		},
		{
			name:      "L1 human admin attested",
			claims:    Claims{ActorType: ActorSystem, ActorID: "root", Human: true, IssuedAt: time.Now().Unix()},
			wantType:  string(ActorSystem),
			wantActor: "root",
			wantHuman: "1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/project-org", nil)
			req = req.WithContext(WithClaims(req.Context(), tc.claims))
			rec := httptest.NewRecorder()
			gw.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			_, _, _, _, headers := observed.snapshot()
			if got := headers.Get("X-Atf-Actor-Type"); got != tc.wantType {
				t.Fatalf("X-Atf-Actor-Type = %q, want %q", got, tc.wantType)
			}
			if got := headers.Get("X-Atf-Actor"); got != tc.wantActor {
				t.Fatalf("X-Atf-Actor = %q, want %q", got, tc.wantActor)
			}
			if got := headers.Get("X-Atf-Human"); got != tc.wantHuman {
				t.Fatalf("X-Atf-Human = %q, want %q", got, tc.wantHuman)
			}
		})
	}
}
