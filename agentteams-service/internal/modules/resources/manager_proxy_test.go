package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeManagerWriter struct {
	upserts []ManagerResponse
	deletes []string
	err     error
}

func (f *fakeManagerWriter) UpsertManagerFromResponse(_ context.Context, resp ManagerResponse) error {
	f.upserts = append(f.upserts, resp)
	return f.err
}

func (f *fakeManagerWriter) MarkManagerDeleted(_ context.Context, name string) error {
	f.deletes = append(f.deletes, name)
	return f.err
}

func TestManagerProxyPassthroughAndWriteThrough(t *testing.T) {
	resp := ManagerResponse{Name: "manager", Model: "model-m", Runtime: "qwenpaw", Phase: "Running", State: "Running"}
	body, _ := json.Marshal(resp)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/managers":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(append(body, '\n'))
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/managers/manager":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/managers/manager":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer controller.Close()

	writer := &fakeManagerWriter{}
	proxy := &ManagerProxy{Store: writer, ControllerURL: controller.URL}

	t.Run("create", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/managers", strings.NewReader(`{"name":"manager","model":"model-m"}`))
		rec := httptest.NewRecorder()
		proxy.CreateHTTP().ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
		}
		if rec.Body.String() != string(body)+"\n" {
			t.Fatalf("body = %q, want controller bytes", rec.Body.String())
		}
		if len(writer.upserts) != 1 || writer.upserts[0].Name != "manager" {
			t.Fatalf("upserts = %+v", writer.upserts)
		}
	})

	t.Run("update", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/managers/manager", strings.NewReader("{}"))
		req.SetPathValue("name", "manager")
		rec := httptest.NewRecorder()
		proxy.UpdateHTTP().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != string(body) {
			t.Fatalf("update = %d %q", rec.Code, rec.Body.String())
		}
		if len(writer.upserts) != 2 {
			t.Fatalf("upserts = %d, want 2", len(writer.upserts))
		}
	})

	t.Run("delete", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/managers/manager", nil)
		req.SetPathValue("name", "manager")
		rec := httptest.NewRecorder()
		proxy.DeleteHTTP().ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delete = %d", rec.Code)
		}
		if len(writer.deletes) != 1 || writer.deletes[0] != "manager" {
			t.Fatalf("deletes = %+v", writer.deletes)
		}
	})
}

func TestManagerProxyErrorsDoNotWriteThrough(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
	}))
	defer controller.Close()

	writer := &fakeManagerWriter{}
	proxy := &ManagerProxy{Store: writer, ControllerURL: controller.URL}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/managers", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	proxy.CreateHTTP().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Body.String() != `{"error":"forbidden"}`+"\n" {
		t.Fatalf("error passthrough = %d %q", rec.Code, rec.Body.String())
	}
	if len(writer.upserts) != 0 {
		t.Fatalf("write-through on error: %+v", writer.upserts)
	}
}

func TestManagerProxyRefresh(t *testing.T) {
	resp := ManagerResponse{Name: "manager", Model: "model-m", Runtime: "qwenpaw", Phase: "Running", State: "Running"}
	body, _ := json.Marshal(resp)
	var gotAuth string
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/api/v1/managers/missing":
			http.NotFound(w, r)
		case "/api/v1/managers":
			_, _ = w.Write([]byte(`{"managers":[` + string(body) + `],"total":1}`))
		default:
			_, _ = w.Write(body)
		}
	}))
	defer controller.Close()

	writer := &fakeManagerWriter{}
	proxy := &ManagerProxy{Store: writer, ControllerURL: controller.URL}
	if err := proxy.RefreshManager(context.Background(), "manager", "token"); err != nil {
		t.Fatalf("refresh one: %v", err)
	}
	if len(writer.upserts) != 1 || writer.upserts[0].Name != "manager" || gotAuth != "Bearer token" {
		t.Fatalf("upserts=%+v auth=%q", writer.upserts, gotAuth)
	}
	if err := proxy.RefreshManagers(context.Background(), "token"); err != nil {
		t.Fatalf("refresh list: %v", err)
	}
	if len(writer.upserts) != 2 {
		t.Fatalf("upserts = %d, want 2", len(writer.upserts))
	}
	if err := proxy.RefreshManager(context.Background(), "missing", "token"); err != nil {
		t.Fatalf("refresh missing: %v", err)
	}
	if len(writer.deletes) != 1 || writer.deletes[0] != "missing" {
		t.Fatalf("deletes = %+v", writer.deletes)
	}
}

func TestManagerProxyUnavailable(t *testing.T) {
	writer := &fakeManagerWriter{}
	proxy := &ManagerProxy{Store: writer, ControllerURL: "http://127.0.0.1:1"}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/managers", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	proxy.CreateHTTP().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "upstream_unavailable") {
		t.Fatalf("unavailable = %d %s", rec.Code, rec.Body.String())
	}
}

func TestManagerDocumentFromResponse(t *testing.T) {
	state := "Sleeping"
	doc := managerDocumentFromResponse(ManagerResponse{
		Name: "manager", Model: "m2", ModelProvider: "provider", Runtime: "qwenpaw",
		State: state, Env: map[string]string{"FOO": "bar"}, Phase: "Running",
		MatrixUserID: "@mgr:example", RoomID: "!dm:example", WelcomeSent: true,
	})
	if doc.Metadata.Name != "manager" || doc.Spec.Model != "m2" || doc.Spec.ModelProvider != "provider" ||
		doc.Spec.Runtime != "qwenpaw" || doc.Spec.State == nil || *doc.Spec.State != state ||
		doc.Spec.Env["FOO"] != "bar" || doc.Status.Phase != "Running" ||
		doc.Status.MatrixUserID != "@mgr:example" || doc.Status.RoomID != "!dm:example" || !doc.Status.WelcomeSent {
		t.Fatalf("manager document = %+v", doc)
	}
}

func TestMergeJSONDocumentsPreservesUnreturnedFields(t *testing.T) {
	merged, err := mergeJSONDocuments(
		[]byte(`{"metadata":{"name":"manager"},"spec":{"model":"m1","soul":"old-soul","agents":"old-agents","env":{"A":"1"}},"status":{"phase":"Running"}}`),
		[]byte(`{"metadata":{"name":"manager"},"spec":{"model":"m2","env":{"B":"2"}},"status":{"phase":"Sleeping"}}`),
		"env",
	)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	var got struct {
		Spec struct {
			Model  string            `json:"model"`
			Soul   string            `json:"soul"`
			Agents string            `json:"agents"`
			Env    map[string]string `json:"env"`
		} `json:"spec"`
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
	}
	if err := json.Unmarshal(merged, &got); err != nil {
		t.Fatalf("decode merged: %v", err)
	}
	if got.Spec.Model != "m2" || got.Spec.Soul != "old-soul" || got.Spec.Agents != "old-agents" ||
		got.Spec.Env["A"] != "" || got.Spec.Env["B"] != "2" || got.Status.Phase != "Sleeping" {
		t.Fatalf("merged document = %+v", got)
	}
}
