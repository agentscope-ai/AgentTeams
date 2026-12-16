package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestEntryTLSRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "entry.json")
	e := &entryTLS{path: path}
	post := func(role string, in entryConfig, code int) {
		b, _ := json.Marshal(in)
		req := httptest.NewRequest("POST", "/", bytes.NewReader(b))
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{Role: role})))
		if w.Code != code || bytes.Contains(w.Body.Bytes(), []byte("PRIVATE KEY")) {
			t.Fatalf("status %d expected %d", w.Code, code)
		}
	}
	cfg := entryConfig{Domain: "teams.example.test", Generate: true}
	post(auth.RoleWorker, cfg, 403)
	post(auth.RoleAdmin, entryConfig{Domain: "http://example.com", Generate: true}, 400)
	post(auth.RoleAdmin, cfg, 200)
	before := e.current.Load()
	if before == nil || before.cert.Leaf.VerifyHostname(cfg.Domain) != nil {
		t.Fatal("invalid generated identity")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0600 {
		t.Fatal("unprotected key file")
	}
	var upload entryConfig
	if json.Unmarshal(data, &upload) != nil || upload.Generate {
		t.Fatal("cannot reuse saved identity")
	}
	post(auth.RoleAdmin, entryConfig{Domain: "other.test", Cert: upload.Cert, Key: upload.Key}, 400)
	post(auth.RoleAdmin, entryConfig{Domain: cfg.Domain, Cert: upload.Cert, Key: "invalid"}, 400)
	if e.current.Load() != before {
		t.Fatal("failed replacement changed live certificate")
	}
	post(auth.RoleAdmin, upload, 200)
	restored := &entryTLS{path: path}
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored.current.Load().cert.Certificate[0], before.cert.Certificate[0]) {
		t.Fatal("certificate changed on restart")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/dashboard/" || r.Header.Get("X-Forwarded-Proto") != "https" {
			t.Error("wrong route")
		}
	}))
	defer upstream.Close()
	server := httptest.NewUnstartedServer(restored.proxy(upstream.URL))
	defer server.Close()
	server.Listener = tls.NewListener(server.Listener, &tls.Config{GetCertificate: restored.getCertificate, MinVersion: tls.VersionTLS12})
	server.Start()
	roots := x509.NewCertPool()
	roots.AddCert(before.cert.Leaf)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: cfg.Domain, MinVersion: tls.VersionTLS12}}}
	resp, err := client.Get("https://" + server.Listener.Addr().String() + "/dashboard/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.Status)
	}
}
