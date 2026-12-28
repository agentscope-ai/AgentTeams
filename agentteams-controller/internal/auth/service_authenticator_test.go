package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeIdentityServer emulates the service /internal/v1/identity face.
func fakeIdentityServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/v1/identity/verify", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer internal-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Token == "at1.good.token" {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"subject": "subject:admin", "username": "admin", "role": "admin",
			})
			return
		}
		http.Error(w, "invalid", http.StatusUnauthorized)
	})
	mux.HandleFunc("/internal/v1/identity/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer internal-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "at1.issued.token", "expires_at": int64(4102444800)})
	})
	return httptest.NewServer(mux)
}

func TestServiceAuthenticatorVerify(t *testing.T) {
	srv := fakeIdentityServer(t)
	defer srv.Close()
	a := NewServiceAuthenticator(srv.URL, "internal-token")
	id, err := a.Authenticate(context.Background(), "at1.good.token")
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if id.Username != "admin" || id.Role != "admin" || id.Subject != "subject:admin" {
		t.Fatalf("identity mismatch: %+v", id)
	}
	if _, err := a.Authenticate(context.Background(), "at1.bad.token"); err == nil {
		t.Fatal("bad token accepted")
	}
	if _, err := a.Authenticate(context.Background(), "sa-token-not-at1"); err == nil {
		t.Fatal("non-at1 token accepted")
	}
}

func TestServiceAuthenticatorIssue(t *testing.T) {
	srv := fakeIdentityServer(t)
	defer srv.Close()
	a := NewServiceAuthenticator(srv.URL, "internal-token")
	token, _, err := a.IssueSubjectToken(context.Background(), "admin", "admin", "admin", 3600)
	if err != nil {
		t.Fatalf("IssueSubjectToken: %v", err)
	}
	if token != "at1.issued.token" {
		t.Fatalf("token = %q", token)
	}
}

func TestServiceAuthenticatorUnconfiguredFailsClosed(t *testing.T) {
	a := NewServiceAuthenticator("", "")
	if _, err := a.Authenticate(context.Background(), "at1.good.token"); err == nil {
		t.Fatal("unconfigured authenticator accepted a token")
	}
	if _, _, err := a.IssueSubjectToken(context.Background(), "admin", "admin", "", 3600); err == nil {
		t.Fatal("unconfigured authenticator issued a token")
	}
}

func TestServiceAuthenticatorServerDownFailsClosed(t *testing.T) {
	srv := fakeIdentityServer(t)
	url := srv.URL
	srv.Close()
	a := NewServiceAuthenticator(url, "internal-token")
	if _, err := a.Authenticate(context.Background(), "at1.good.token"); err == nil {
		t.Fatal("authenticate against down service accepted a token")
	}
	_ = strings.TrimSpace(url)
}
