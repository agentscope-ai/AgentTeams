package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUnifiedEntryLanding(t *testing.T) {
	t.Setenv("AGENTTEAMS_UNIFIED_ENTRY_ENABLED", "true")
	t.Setenv("AGENTTEAMS_DASHBOARD_URL", "http://dashboard:3000")
	s, _ := etagRouteServer(t)
	for _, tc := range []struct{ method, path, want string }{
		{"GET", "/", "/dashboard/"}, {"HEAD", "/", "/dashboard/"}, {"GET", "/?lang=zh", "/dashboard/?lang=zh"},
		{"GET", "/index.html", ""}, {"POST", "/", ""}, {"GET", "/unrelated", ""},
	} {
		w := httptest.NewRecorder()
		s.Mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Header().Get("Location") != tc.want || tc.want != "" && w.Code != http.StatusFound {
			t.Errorf("%s %s: %d %q", tc.method, tc.path, w.Code, w.Header().Get("Location"))
		}
	}
}
