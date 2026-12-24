package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeHumanWriter struct {
	upserts []HumanResponse
	deletes []string
	err     error
}

func (f *fakeHumanWriter) UpsertHumanFromResponse(_ context.Context, resp HumanResponse) error {
	f.upserts = append(f.upserts, resp)
	return f.err
}

func (f *fakeHumanWriter) MarkHumanDeleted(_ context.Context, username string) error {
	f.deletes = append(f.deletes, username)
	return f.err
}

func TestHumanProxyPassthroughAndWriteThrough(t *testing.T) {
	resp := HumanResponse{
		Name: "proxy-human", DisplayName: "Proxy Human", Phase: "Active",
		PermissionLevel: 2, SystemAdmin: true, InitialPassword: "one-shot",
	}
	body, _ := json.Marshal(resp)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer controller.Close()

	writer := &fakeHumanWriter{}
	proxy := &HumanProxy{Store: writer, ControllerURL: controller.URL}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/humans", strings.NewReader(`{"name":"proxy-human"}`))
	rec := httptest.NewRecorder()
	proxy.CreateHTTP().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(body) {
		t.Fatalf("create = %d %q", rec.Code, rec.Body.String())
	}
	if len(writer.upserts) != 1 || writer.upserts[0].Name != "proxy-human" {
		t.Fatalf("upserts = %+v", writer.upserts)
	}

	req = httptest.NewRequest(http.MethodPut, "/api/v1/humans/proxy-human", strings.NewReader("{}"))
	req.SetPathValue("name", "proxy-human")
	rec = httptest.NewRecorder()
	proxy.UpdateHTTP().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(writer.upserts) != 2 {
		t.Fatalf("update = %d upserts=%d", rec.Code, len(writer.upserts))
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/v1/humans/proxy-human", nil)
	req.SetPathValue("name", "proxy-human")
	rec = httptest.NewRecorder()
	proxy.DeleteHTTP().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || len(writer.deletes) != 1 || writer.deletes[0] != "proxy-human" {
		t.Fatalf("delete = %d deletes=%+v", rec.Code, writer.deletes)
	}
}

func TestHumanProxyRefresh(t *testing.T) {
	resp := HumanResponse{Name: "proxy-human", DisplayName: "Proxy Human", Phase: "Active", InitialPassword: "one-shot"}
	body, _ := json.Marshal(resp)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/humans/missing" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/humans" {
			_, _ = w.Write([]byte(`{"humans":[` + string(body) + `],"total":1}`))
			return
		}
		_, _ = w.Write(body)
	}))
	defer controller.Close()

	writer := &fakeHumanWriter{}
	proxy := &HumanProxy{Store: writer, ControllerURL: controller.URL}
	if err := proxy.RefreshHuman(context.Background(), "proxy-human", ""); err != nil {
		t.Fatalf("refresh one: %v", err)
	}
	if len(writer.upserts) != 1 || writer.upserts[0].Name != "proxy-human" {
		t.Fatalf("upserts = %+v", writer.upserts)
	}
	if err := proxy.RefreshHumans(context.Background(), ""); err != nil {
		t.Fatalf("refresh list: %v", err)
	}
	if len(writer.upserts) != 2 {
		t.Fatalf("upserts = %d", len(writer.upserts))
	}
	if err := proxy.RefreshHuman(context.Background(), "missing", ""); err != nil {
		t.Fatalf("refresh missing: %v", err)
	}
	if len(writer.deletes) != 1 || writer.deletes[0] != "missing" {
		t.Fatalf("deletes = %+v", writer.deletes)
	}
}

func TestHumanProxyErrorsDoNotWriteThrough(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
	}))
	defer controller.Close()
	writer := &fakeHumanWriter{}
	proxy := &HumanProxy{Store: writer, ControllerURL: controller.URL}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/humans", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	proxy.CreateHTTP().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || len(writer.upserts) != 0 {
		t.Fatalf("error passthrough = %d upserts=%d", rec.Code, len(writer.upserts))
	}
}

func TestHumanProxyUnavailable(t *testing.T) {
	writer := &fakeHumanWriter{}
	proxy := &HumanProxy{Store: writer, ControllerURL: "http://127.0.0.1:1"}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/humans", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	proxy.CreateHTTP().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "upstream_unavailable") {
		t.Fatalf("unavailable = %d %s", rec.Code, rec.Body.String())
	}
}
