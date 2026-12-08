package taskforge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestClientForwardsIdempotencyAndIfMatch(t *testing.T) {
	const secret = "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Idempotency-Key") != "idem-1" || r.Header.Get("If-Match") != "etag-1" {
			t.Errorf("headers = %q/%q", r.Header.Get("Idempotency-Key"), r.Header.Get("If-Match"))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	cl := Claims{ActorType: ActorHuman, ActorID: "h-1", IssuedAt: time.Now().Unix()}
	h := http.Header{"Idempotency-Key": []string{"idem-1"}, "If-Match": []string{"etag-1"}}
	resp, err := client.DoWithHeaders(context.Background(), cl, http.MethodPost, "/internal/v1/tasks/t1/claim", nil, []byte("{}"), h)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestClientRejectsNonInternalPath(t *testing.T) {
	client, err := NewClient("http://taskforge:8099", "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	cl := Claims{ActorType: ActorHuman, ActorID: "h-1", IssuedAt: time.Now().Unix()}
	if _, err := client.Do(context.Background(), cl, http.MethodGet, "/api/v1/tasks", nil, nil); err == nil {
		t.Fatal("non-internal path accepted")
	}
	if _, err := client.Do(context.Background(), cl, http.MethodGet, "/internal/v1/../escape", nil, nil); err == nil {
		t.Fatal("traversal path accepted")
	}
}

func TestClientHealthSignsHeaders(t *testing.T) {
	const secret = "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := Claims{
			ActorType: ActorType(r.Header.Get("X-Atf-Actor-Type")), ActorID: r.Header.Get("X-Atf-Actor"),
			OnBehalfOf: r.Header.Get("X-Atf-On-Behalf-Of"), TeamID: r.Header.Get("X-Atf-Team"),
			RequestID: r.Header.Get("X-Request-Id"), TraceID: r.Header.Get("X-Trace-Id"),
			TokenJTI: r.Header.Get("X-Atf-Token-Jti"),
		}
		c.IssuedAt, _ = strconv.ParseInt(r.Header.Get("X-Atf-Issued-At"), 10, 64)
		if r.Header.Get("X-AT-Actor-Type") != "human" || r.Header.Get("X-AT-Actor-UID") != "h-1" {
			t.Errorf("actor headers = %q/%q", r.Header.Get("X-AT-Actor-Type"), r.Header.Get("X-AT-Actor-UID"))
		}
		if err := Verify(secret, c, r.Header.Get("X-Atf-Signature"), time.Now()); err != nil {
			t.Errorf("verify: %v", err)
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	cl := Claims{ActorType: ActorHuman, ActorID: "h-1", TeamID: "t-1", RequestID: "req", TraceID: "trace", TokenJTI: "jti", IssuedAt: time.Now().Unix()}
	got, err := client.Health(context.Background(), cl)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "ok" {
		t.Fatalf("health = %+v", got)
	}
}

func TestClientV1ClaimsHeaders(t *testing.T) {
	const secret = "0123456789abcdef"
	var gotAudience, gotProject, gotJTI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAudience = r.Header.Get("X-Atf-Audience")
		gotProject = r.Header.Get("X-Atf-Project")
		gotJTI = r.Header.Get("X-Atf-Token-Jti")
		c := Claims{
			Audience: r.Header.Get("X-Atf-Audience"), ProjectUID: r.Header.Get("X-Atf-Project"),
			ActorType: ActorType(r.Header.Get("X-Atf-Actor-Type")), ActorID: r.Header.Get("X-Atf-Actor"),
			TeamID: r.Header.Get("X-Atf-Team"), RequestID: r.Header.Get("X-Request-Id"),
			TraceID: r.Header.Get("X-Trace-Id"), TokenJTI: r.Header.Get("X-Atf-Token-Jti"),
		}
		c.IssuedAt, _ = strconv.ParseInt(r.Header.Get("X-Atf-Issued-At"), 10, 64)
		if err := Verify(secret, c, r.Header.Get("X-Atf-Signature"), time.Now()); err != nil {
			t.Errorf("verify v1: %v", err)
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	cl := Claims{Audience: "agentteams-service", ActorType: ActorHuman, ActorID: "h-1", ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", TeamID: "t-1", RequestID: "req", TraceID: "trace", IssuedAt: time.Now().Unix()}
	if _, err := client.Health(context.Background(), cl); err != nil {
		t.Fatalf("health: %v", err)
	}
	if gotAudience != "agentteams-service" || gotProject != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Fatalf("headers = %q/%q", gotAudience, gotProject)
	}
	if len(gotJTI) != 32 {
		t.Fatalf("auto jti = %q", gotJTI)
	}
}

func TestClientSyncWorkflow(t *testing.T) {
	const secret = "0123456789abcdef"
	var gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		cl := Claims{
			Audience: r.Header.Get("X-Atf-Audience"), ProjectUID: r.Header.Get("X-Atf-Project"),
			ActorType: ActorType(r.Header.Get("X-Atf-Actor-Type")), ActorID: r.Header.Get("X-Atf-Actor"),
			TokenJTI: r.Header.Get("X-Atf-Token-Jti"),
		}
		cl.IssuedAt, _ = strconv.ParseInt(r.Header.Get("X-Atf-Issued-At"), 10, 64)
		if err := Verify(secret, cl, r.Header.Get("X-Atf-Signature"), time.Now()); err != nil {
			t.Errorf("verify: %v", err)
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/internal/v1/workflows/bad/sync" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"instance_created": true})
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	cl := Claims{Audience: "agentteams-service", ActorType: ActorSystem, ActorID: "controller", IssuedAt: time.Now().Unix()}
	if err := client.SyncWorkflow(context.Background(), cl, "p1", []byte(`{"project_id":"p1","status":"paused"}`)); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if gotPath != "/internal/v1/workflows/p1/sync" || gotBody == "" {
		t.Fatalf("path/body = %q/%q", gotPath, gotBody)
	}
	if err := client.SyncWorkflow(context.Background(), cl, "bad", []byte(`{}`)); err == nil {
		t.Fatal("non-2xx sync accepted")
	}
}

func TestClientGetWorkflow(t *testing.T) {
	const secret = "0123456789abcdef"
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.URL.Path == "/internal/v1/workflows/missing" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"instance_id": "wf-1", "status": "active",
			"nodes": []map[string]string{{"node_key": "n1", "title": "N1", "status": "planned"}},
			"edges": []map[string]string{{"from": "n1", "to": "n2"}},
		})
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	cl := Claims{Audience: "agentteams-service", ActorType: ActorSystem, ActorID: "controller", IssuedAt: time.Now().Unix()}
	wf, err := client.GetWorkflow(context.Background(), cl, "p1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if gotPath != "/internal/v1/workflows/p1" || wf.InstanceID != "wf-1" || len(wf.Nodes) != 1 || len(wf.Edges) != 1 {
		t.Fatalf("path=%q view=%+v", gotPath, wf)
	}
	if _, err := client.GetWorkflow(context.Background(), cl, "missing"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing = %v", err)
	}
}
