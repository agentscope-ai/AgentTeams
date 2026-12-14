package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeTeamWriter struct {
	upserts []TeamResponse
	deletes []string
	err     error
}

func (f *fakeTeamWriter) UpsertTeamFromResponse(_ context.Context, resp TeamResponse) error {
	f.upserts = append(f.upserts, resp)
	return f.err
}

func (f *fakeTeamWriter) MarkTeamDeleted(_ context.Context, slug string) error {
	f.deletes = append(f.deletes, slug)
	return f.err
}

func TestTeamProxyPassthroughAndWriteThrough(t *testing.T) {
	resp := TeamResponse{Name: "proxy-team", TeamName: "Proxy Team", Phase: "Active"}
	body, _ := json.Marshal(resp)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/teams":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(append(body, '\n'))
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/teams/proxy-team":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/teams/proxy-team":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer controller.Close()

	writer := &fakeTeamWriter{}
	proxy := &TeamProxy{Store: writer, ControllerURL: controller.URL}

	t.Run("create", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/teams", strings.NewReader(`{"name":"proxy-team"}`))
		rec := httptest.NewRecorder()
		proxy.CreateHTTP().ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
		}
		if rec.Body.String() != string(body)+"\n" {
			t.Fatalf("body = %q, want controller bytes", rec.Body.String())
		}
		if len(writer.upserts) != 1 || writer.upserts[0].Name != "proxy-team" {
			t.Fatalf("upserts = %+v", writer.upserts)
		}
	})

	t.Run("update", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/teams/proxy-team", strings.NewReader("{}"))
		req.SetPathValue("name", "proxy-team")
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
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/teams/proxy-team", nil)
		req.SetPathValue("name", "proxy-team")
		rec := httptest.NewRecorder()
		proxy.DeleteHTTP().ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delete = %d", rec.Code)
		}
		if len(writer.deletes) != 1 || writer.deletes[0] != "proxy-team" {
			t.Fatalf("deletes = %+v", writer.deletes)
		}
	})
}

func TestTeamProxyRefresh(t *testing.T) {
	resp := TeamResponse{Name: "proxy-team", TeamName: "Proxy Team", Phase: "Active"}
	body, _ := json.Marshal(resp)
	var gotAuth string
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path == "/api/v1/teams/missing" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/teams" {
			_, _ = w.Write([]byte(`{"teams":[` + string(body) + `],"total":1}`))
			return
		}
		_, _ = w.Write(body)
	}))
	defer controller.Close()

	writer := &fakeTeamWriter{}
	proxy := &TeamProxy{Store: writer, ControllerURL: controller.URL}
	if err := proxy.RefreshTeam(context.Background(), "proxy-team", "token"); err != nil {
		t.Fatalf("refresh one: %v", err)
	}
	if len(writer.upserts) != 1 || writer.upserts[0].Name != "proxy-team" || gotAuth != "Bearer token" {
		t.Fatalf("upserts=%+v auth=%q", writer.upserts, gotAuth)
	}
	if err := proxy.RefreshTeams(context.Background(), "token"); err != nil {
		t.Fatalf("refresh list: %v", err)
	}
	if len(writer.upserts) != 2 {
		t.Fatalf("upserts = %d, want 2", len(writer.upserts))
	}
	if err := proxy.RefreshTeam(context.Background(), "missing", "token"); err != nil {
		t.Fatalf("refresh missing: %v", err)
	}
	if len(writer.deletes) != 1 || writer.deletes[0] != "missing" {
		t.Fatalf("deletes = %+v", writer.deletes)
	}
}

func TestTeamProxyErrorsDoNotWriteThrough(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
	}))
	defer controller.Close()

	writer := &fakeTeamWriter{}
	proxy := &TeamProxy{Store: writer, ControllerURL: controller.URL}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/teams", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	proxy.CreateHTTP().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Body.String() != `{"error":"forbidden"}`+"\n" {
		t.Fatalf("error passthrough = %d %q", rec.Code, rec.Body.String())
	}
	if len(writer.upserts) != 0 {
		t.Fatalf("write-through on error: %+v", writer.upserts)
	}
}

func TestTeamProxyUnavailable(t *testing.T) {
	writer := &fakeTeamWriter{}
	proxy := &TeamProxy{Store: writer, ControllerURL: "http://127.0.0.1:1"}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/teams", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	proxy.CreateHTTP().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "upstream_unavailable") {
		t.Fatalf("unavailable = %d %s", rec.Code, rec.Body.String())
	}
}
