package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

func taskforgeTestGateway(t *testing.T, handler http.HandlerFunc) (*taskforge.Gateway, func()) {
	t.Helper()
	server := httptest.NewServer(handler)
	client, err := taskforge.NewClient(server.URL, "test-secret")
	if err != nil {
		t.Fatalf("taskforge client: %v", err)
	}
	gw := taskforge.NewGateway(client)
	gw.Now = func() time.Time { return time.Unix(1700000000, 0) }
	return gw, server.Close
}

func TestCompleteWithAcceptedArtifactsRegistersAndRewrites(t *testing.T) {
	h, store, leader := taskCompleteFixture(t)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/main/complete", nil)
	r.SetPathValue("id", "main")
	r = withCaller(r, leader)
	accepted, err := h.acceptedChildArtifacts(r, "main")
	if err != nil || len(accepted) == 0 {
		t.Fatalf("fixture accepted artifacts: %v (n=%d)", err, len(accepted))
	}
	var refs []string
	for id := range accepted {
		refs = append(refs, id)
	}

	registered := 0
	var input map[string]any
	gw, closeGateway := taskforgeTestGateway(t, func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/artifacts"):
			_, _ = io.WriteString(w, `{"artifacts":[]}`)
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/artifacts"):
			registered++
			_ = json.NewDecoder(req.Body).Decode(&input)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"artifact_id":"art-registered-1"}`)
		default:
			t.Errorf("unexpected service request: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer closeGateway()

	claims := taskForgeClaims(leader, r, "test")
	body, _ := json.Marshal(map[string]any{"report": "final report", "artifacts": refs})
	nextBody := ""
	next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		nextBody = string(raw)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"main","status":"completed","task_kind":"main"}`)
	})
	req := r.Clone(taskforge.WithClaims(r.Context(), claims))
	req.Body = io.NopCloser(strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	completeWithAcceptedArtifacts(next, h, gw).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if registered != len(refs) {
		t.Fatalf("registered %d artifacts, want %d", registered, len(refs))
	}
	if input["name"] == "" || input["sha256"] == "" || input["object_key"] == "" {
		t.Fatalf("registration input incomplete: %v", input)
	}
	var forwarded struct {
		Artifacts []string `json:"artifacts"`
	}
	if err := json.Unmarshal([]byte(nextBody), &forwarded); err != nil {
		t.Fatalf("forwarded body is not JSON: %v (%s)", err, nextBody)
	}
	for _, ref := range forwarded.Artifacts {
		if ref != "art-registered-1" {
			t.Fatalf("forwarded artifact = %q, want the registered id", ref)
		}
	}
	if !strings.Contains(nextBody, `"report":"final report"`) {
		t.Fatalf("forwarded body lost the report: %s", nextBody)
	}
	_ = store
}

func TestCompleteWithAcceptedArtifactsReusesRegisteredArtifact(t *testing.T) {
	h, _, leader := taskCompleteFixture(t)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/main/complete", nil)
	r.SetPathValue("id", "main")
	r = withCaller(r, leader)
	accepted, err := h.acceptedChildArtifacts(r, "main")
	if err != nil || len(accepted) == 0 {
		t.Fatalf("fixture accepted artifacts: %v", err)
	}
	var refs []string
	for id := range accepted {
		refs = append(refs, id)
	}
	var first acceptedChildArtifact
	for _, artifact := range accepted {
		first = artifact
		break
	}
	listBody, _ := json.Marshal(map[string]any{"artifacts": []map[string]any{{
		"ArtifactID": "art-existing-1", "Name": first.File.Name, "Sha256": first.File.SHA256,
	}}})
	registrations := 0
	gw, closeGateway := taskforgeTestGateway(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/artifacts") {
			_, _ = w.Write(listBody)
			return
		}
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/artifacts") {
			registrations++
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"artifact_id":"art-should-not-be-used"}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	defer closeGateway()

	claims := taskForgeClaims(leader, r, "test")
	body, _ := json.Marshal(map[string]any{"report": "final report", "artifacts": refs})
	nextBody := ""
	next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		nextBody = string(raw)
		w.WriteHeader(http.StatusOK)
	})
	req := r.Clone(taskforge.WithClaims(r.Context(), claims))
	req.Body = io.NopCloser(strings.NewReader(string(body)))
	completeWithAcceptedArtifacts(next, h, gw).ServeHTTP(httptest.NewRecorder(), req)

	if registrations != 0 {
		t.Fatalf("registered %d artifacts, want none (already registered)", registrations)
	}
	if !strings.Contains(nextBody, "art-existing-1") {
		t.Fatalf("forwarded body did not reuse the registered artifact: %s", nextBody)
	}
}

func TestCompleteWithAcceptedArtifactsPassesThroughWithoutArtifacts(t *testing.T) {
	h, _, leader := taskCompleteFixture(t)
	gw, closeGateway := taskforgeTestGateway(t, func(w http.ResponseWriter, req *http.Request) {
		t.Errorf("unexpected service request: %s %s", req.Method, req.URL.Path)
	})
	defer closeGateway()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/main/complete", nil)
	r.SetPathValue("id", "main")
	r = withCaller(r, leader)
	claims := taskForgeClaims(leader, r, "test")
	body := `{"report":"final report"}`
	nextBody := ""
	next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		nextBody = string(raw)
		w.WriteHeader(http.StatusOK)
	})
	req := r.Clone(taskforge.WithClaims(r.Context(), claims))
	req.Body = io.NopCloser(strings.NewReader(body))
	completeWithAcceptedArtifacts(next, h, gw).ServeHTTP(httptest.NewRecorder(), req)
	if nextBody != body {
		t.Fatalf("body changed: %q", nextBody)
	}
}

func TestCompleteWithAcceptedArtifactsLeavesUnknownReferenceUnchanged(t *testing.T) {
	h, _, leader := taskCompleteFixture(t)
	gw, closeGateway := taskforgeTestGateway(t, func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/artifacts"):
			_, _ = io.WriteString(w, `{"artifacts":[]}`)
		default:
			t.Errorf("unexpected service request: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	defer closeGateway()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/main/complete", nil)
	r.SetPathValue("id", "main")
	r = withCaller(r, leader)
	claims := taskForgeClaims(leader, r, "test")
	body := `{"report":"final report","artifacts":["unknown-artifact"]}`
	nextBody := ""
	next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		nextBody = string(raw)
		w.WriteHeader(http.StatusOK)
	})
	req := r.Clone(taskforge.WithClaims(r.Context(), claims))
	req.Body = io.NopCloser(strings.NewReader(body))
	completeWithAcceptedArtifacts(next, h, gw).ServeHTTP(httptest.NewRecorder(), req)
	if nextBody != body {
		t.Fatalf("body changed: %q", nextBody)
	}
}
