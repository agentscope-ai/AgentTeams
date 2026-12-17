package matrix

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAdminPasswordChangeUsesAuthenticatedSession(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_matrix/client/v3/account/password" {
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		var body struct {
			Auth struct {
				Type       string
				Identifier struct{ Type, User string }
				Password   string
			}
			New    string `json:"new_password"`
			Logout *bool  `json:"logout_devices"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || r.Method != http.MethodPost ||
			r.Header.Get("Authorization") != "Bearer admin-session" || body.Auth.Type != "m.login.password" ||
			body.Auth.Identifier.Type != "m.id.user" || body.Auth.Identifier.User != "admin" ||
			body.Auth.Password != "old-password" || body.New != "new-password" || body.Logout == nil || *body.Logout {
			t.Error("invalid authenticated password change")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Write([]byte("{}"))
	}))
	defer server.Close()
	c := NewTuwunelClient(Config{ServerURL: server.URL, AdminUser: "admin"}, server.Client())
	c.adminToken.Store("admin-session")
	if err := c.ChangeAdminPassword(t.Context(), "old-password", "new-password"); err != nil {
		t.Fatal(err)
	}
}
