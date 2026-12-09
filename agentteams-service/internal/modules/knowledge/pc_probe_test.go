package knowledge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// pc_probe_test.go exercises the PowerContext probe client against a fake
// internal face: header shape (bearer + replay-window timestamp + request
// id), page + detail decoding, cursor propagation, and error surfacing.

func TestHTTPPCProbePageAndDetail(t *testing.T) {
	var pageAuth, pageTs, pageReqID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/artifacts/profile") && r.URL.Path == "/scopes/human-42/artifacts/profile":
			pageAuth = r.Header.Get("Authorization")
			pageTs = r.Header.Get("X-AT-Timestamp")
			pageReqID = r.Header.Get("X-AT-Request-Id")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"scope_id":"human-42","family":"profile","artifact_id":"p-1","revision":3,"title":"Profile A","content":{"a":1},"sources":[],"artifacts":[{"family":"handoff","artifact_id":"h-1","revision":1}],"content_digest":"sha256:aa","published_at":"2026-11-20T00:00:00Z"}],"next_cursor":"c2"}`))
		case r.URL.Path == "/scopes/human-42/artifacts/profile/p-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"scope_id":"human-42","family":"profile","artifact_id":"p-1","revision":3,"content":{"a":1,"full":true}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer server.Close()

	probe := NewHTTPPCProbe(server.URL, "secret-token")
	probe.Now = func() time.Time { return time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC) }

	items, next, err := probe.ArtifactPage(context.Background(), "human-42", "profile", "")
	if err != nil {
		t.Fatalf("ArtifactPage: %v", err)
	}
	if len(items) != 1 || next != "c2" {
		t.Fatalf("items = %+v next = %q", items, next)
	}
	item := items[0]
	if item.ArtifactID != "p-1" || item.Revision != 3 || item.Title == nil || *item.Title != "Profile A" {
		t.Fatalf("item = %+v", item)
	}
	if len(item.Artifacts) != 1 || item.Artifacts[0].ArtifactID != "h-1" {
		t.Fatalf("artifact refs = %+v", item.Artifacts)
	}

	det, err := probe.Artifact(context.Background(), "human-42", "profile", "p-1")
	if err != nil {
		t.Fatalf("Artifact: %v", err)
	}
	if det.ArtifactID != "p-1" || len(det.Content) == 0 {
		t.Fatalf("detail = %+v", det)
	}

	if pageAuth != "Bearer secret-token" {
		t.Fatalf("authorization = %q", pageAuth)
	}
	if pageTs != "2026-12-09T00:00:00Z" {
		t.Fatalf("timestamp = %q", pageTs)
	}
	if pageReqID == "" {
		t.Fatal("missing request id header")
	}
	if !strings.HasPrefix(pageReqID, "knowledge-indexer-") {
		t.Fatalf("request id = %q", pageReqID)
	}
}

// TestHTTPPCProbeCursorPropagation sends the continuation cursor on page two.
func TestHTTPPCProbeCursorPropagation(t *testing.T) {
	var secondPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") != "" {
			secondPath = r.URL.String()
			_, _ = w.Write([]byte(`{"items":[],"next_cursor":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"artifact_id":"a","family":"prompt"}],"next_cursor":"page-2"}`))
	}))
	defer server.Close()
	probe := NewHTTPPCProbe(server.URL, "tok")
	_, next, err := probe.ArtifactPage(context.Background(), "human-1", "prompt", "")
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if next != "page-2" {
		t.Fatalf("next = %q", next)
	}
	_, next, err = probe.ArtifactPage(context.Background(), "human-1", "prompt", next)
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if next != "" {
		t.Fatalf("next = %q, want empty", next)
	}
	if !strings.Contains(secondPath, "cursor=page-2") {
		t.Fatalf("second request = %q", secondPath)
	}
}

// TestHTTPPCProbeError surfaces non-2xx with the status and body tail.
func TestHTTPPCProbeError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	defer server.Close()
	probe := NewHTTPPCProbe(server.URL, "tok")
	_, _, err := probe.ArtifactPage(context.Background(), "human-1", "skill", "")
	if err == nil {
		t.Fatal("want error")
	}
	if !strings.Contains(err.Error(), "HTTP 500") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v", err)
	}
}
