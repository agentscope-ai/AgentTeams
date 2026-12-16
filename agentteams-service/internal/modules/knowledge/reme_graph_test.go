package knowledge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseGraphSnapshotDirectAndEnvelope(t *testing.T) {
	direct := []byte(`{
		"version":1,
		"nodes":[
			{"id":"virtual:wiki","path":"digest/wiki","name":"wiki","description":"","indexed":false,"virtual":true,"section":null,"relative_path":null},
			{"id":"digest/wiki/a.md","path":"digest/wiki/a.md","name":"A","description":"desc","indexed":true,"virtual":false,"section":"digest","relative_path":"wiki/a.md"}
		],
		"edges":[{"source":"virtual:wiki","target":"digest/wiki/a.md","target_anchor":null}]
	}`)
	snapshot, err := ParseGraphSnapshot(direct)
	if err != nil {
		t.Fatalf("ParseGraphSnapshot direct: %v", err)
	}
	if snapshot.Version != 1 || len(snapshot.Nodes) != 2 || len(snapshot.Edges) != 1 {
		t.Fatalf("direct snapshot = %+v", snapshot)
	}
	if snapshot.Nodes[1].Section != "digest" || snapshot.Nodes[1].RelativePath != "wiki/a.md" {
		t.Fatalf("QwenPaw annotations lost: %+v", snapshot.Nodes[1])
	}

	envelope := []byte(`{
		"answer":{
			"version":1,
			"nodes":[{"id":"virtual:wiki","path":"digest/wiki","name":"wiki","indexed":false,"virtual":true}],
			"edges":[{"source":"virtual:wiki","target":"digest/wiki/a.md","target_anchor":"intro"}]
		},
		"success":true,
		"metadata":{"source":"reme-http"}
	}`)
	snapshot, err = ParseGraphSnapshot(envelope)
	if err != nil {
		t.Fatalf("ParseGraphSnapshot envelope: %v", err)
	}
	if len(snapshot.Nodes) != 1 || snapshot.Edges[0].TargetAnchor != "intro" {
		t.Fatalf("envelope snapshot = %+v", snapshot)
	}

	if _, err := ParseGraphSnapshot([]byte(`{"version":1,"nodes":[],"edges":[]}`)); err != nil {
		t.Fatalf("empty version-1 snapshot should parse: %v", err)
	}
}

func TestParseGraphSnapshotErrors(t *testing.T) {
	for name, raw := range map[string]string{
		"malformed":       `{`,
		"wrong version":   `{"version":2,"nodes":[],"edges":[]}`,
		"missing version": `{"nodes":[],"edges":[]}`,
		"success false":   `{"success":false,"answer":"ReMe graph failed"}`,
		"bad answer":      `{"success":true,"answer":"not-an-object"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseGraphSnapshot([]byte(raw)); err == nil {
				t.Fatalf("ParseGraphSnapshot(%s) succeeded, want error", name)
			}
		})
	}
}

func TestHTTPGraphSnapshotClientQwenPawGet(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		if r.URL.Query().Get("owner") != "w1" {
			t.Errorf("owner query = %q", r.URL.Query().Get("owner"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":1,"nodes":[{"id":"virtual:wiki","path":"digest/wiki","name":"wiki","indexed":false,"virtual":true}],"edges":[]}`)
	}))
	defer server.Close()

	client, err := NewHTTPGraphSnapshotClient(HTTPGraphSnapshotConfig{
		URLTemplate: server.URL + "/api/agents/{agent_id}/memory/graph?owner={owner}",
		AgentID:     "default",
		Timeout:     2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewHTTPGraphSnapshotClient: %v", err)
	}
	snapshot, err := client.GraphSnapshot(context.Background(), "w1")
	if err != nil {
		t.Fatalf("GraphSnapshot: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/agents/default/memory/graph" || gotBody != "" {
		t.Fatalf("request = %s %s body=%q", gotMethod, gotPath, gotBody)
	}
	if len(snapshot.Nodes) != 1 || snapshot.Nodes[0].ID != "virtual:wiki" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

func TestHTTPGraphSnapshotClientReMePostEnvelope(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"answer":{"version":1,"nodes":[{"id":"digest/wiki/a.md","path":"digest/wiki/a.md","name":"A","indexed":true,"virtual":false}],"edges":[]},"success":true,"metadata":{}}`)
	}))
	defer server.Close()

	client, err := NewHTTPGraphSnapshotClient(HTTPGraphSnapshotConfig{
		URLTemplate: server.URL + "/graph_snapshot?owner={owner}",
		Method:      http.MethodPost,
		BearerToken: "synthetic-token",
	})
	if err != nil {
		t.Fatalf("NewHTTPGraphSnapshotClient: %v", err)
	}
	snapshot, err := client.GraphSnapshot(context.Background(), "agent-a")
	if err != nil {
		t.Fatalf("GraphSnapshot: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/graph_snapshot" || gotBody != "{}" {
		t.Fatalf("request = %s %s body=%q", gotMethod, gotPath, gotBody)
	}
	if gotAuth != "Bearer synthetic-token" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if len(snapshot.Nodes) != 1 || snapshot.Nodes[0].ID != "digest/wiki/a.md" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

func TestHTTPGraphSnapshotClientErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not supported", http.StatusBadRequest)
	}))
	defer server.Close()

	client, err := NewHTTPGraphSnapshotClient(HTTPGraphSnapshotConfig{
		URLTemplate: server.URL + "/agents/{owner}/graph",
	})
	if err != nil {
		t.Fatalf("NewHTTPGraphSnapshotClient: %v", err)
	}
	if _, err := client.GraphSnapshot(context.Background(), "w1"); err == nil {
		t.Fatal("HTTP 400: want error")
	} else {
		var httpErr *GraphSnapshotHTTPError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadRequest {
			t.Fatalf("error = %v, want GraphSnapshotHTTPError(400)", err)
		}
	}

	for _, owner := range []string{"", "a/b", "..", "a b", "a%2fb"} {
		if _, err := client.GraphSnapshot(context.Background(), owner); err == nil {
			t.Errorf("owner %q: want validation error", owner)
		}
	}
}

func TestNewHTTPGraphSnapshotClientValidation(t *testing.T) {
	for name, cfg := range map[string]HTTPGraphSnapshotConfig{
		"empty template":      {},
		"missing owner":       {URLTemplate: "http://127.0.0.1:2333/graph_snapshot"},
		"unsupported scheme":  {URLTemplate: "ftp://host/{owner}/graph"},
		"bad method":          {URLTemplate: "http://host/{owner}/graph", Method: "PUT"},
		"invalid agent id":    {URLTemplate: "http://host/{owner}/graph", AgentID: "../x"},
		"invalid host sample": {URLTemplate: "not-a-url/{owner}"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewHTTPGraphSnapshotClient(cfg); err == nil {
				t.Fatalf("config %+v should be rejected", cfg)
			}
		})
	}
	client, err := NewHTTPGraphSnapshotClient(HTTPGraphSnapshotConfig{URLTemplate: "http://host/{owner}/graph"})
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if client.method != http.MethodGet || client.agentID != "default" || client.client.Timeout != defaultGraphSnapshotTimeout {
		t.Fatalf("defaults wrong: %+v", client)
	}
	if !strings.Contains(client.urlTemplate, "{owner}") {
		t.Fatal("template lost")
	}
}
