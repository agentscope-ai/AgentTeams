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
	for _, host := range []string{"192.168.1.20", "fd00::1234"} {
		t.Run(host, func(t *testing.T) { testEntryTLSRotation(t, host) })
	}
}

func testEntryTLSRotation(t *testing.T, host string) {
	path := filepath.Join(t.TempDir(), "entry.json")
	e := &entryTLS{path: path}
	post := func(role string, in entryConfig, code int) {
		b, _ := json.Marshal(in)
		req := httptest.NewRequest("POST", "/", bytes.NewReader(b))
		w := httptest.NewRecorder()
		e.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{Role: role})))
		if code == 200 {
			var meta struct {
				Generated bool     `json:"generated"`
				IPs       []string `json:"ips"`
			}
			if json.Unmarshal(w.Body.Bytes(), &meta) != nil || meta.Generated != in.Generate || len(meta.IPs) != 1 || meta.IPs[0] != host {
				t.Fatal("incorrect certificate origin or IPs")
			}
		}
		if w.Code != code || bytes.Contains(w.Body.Bytes(), []byte("PRIVATE KEY")) {
			t.Fatalf("status %d expected %d", w.Code, code)
		}
	}
	cfg := entryConfig{IP: host, Generate: true}
	post(auth.RoleWorker, cfg, 403)
	post(auth.RoleAdmin, entryConfig{IP: "http://example.com", Generate: true}, 400)
	post(auth.RoleAdmin, entryConfig{IP: "192.168.1.255:443", Generate: true}, 400)
	post(auth.RoleAdmin, entryConfig{IP: "192.168.1.300", Generate: true}, 400)
	post(auth.RoleAdmin, entryConfig{IP: "teams.example.test", Generate: true}, 400)
	post(auth.RoleAdmin, cfg, 200)
	before := e.current.Load()
	if before == nil || before.cert.Leaf.VerifyHostname(cfg.IP) != nil {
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
	post(auth.RoleAdmin, entryConfig{IP: "192.168.1.21", Cert: upload.Cert, Key: upload.Key}, 400)
	if _, err := e.getCertificate(&tls.ClientHelloInfo{ServerName: "other.test"}); err == nil {
		t.Fatal("unexpected SNI accepted")
	}
	post(auth.RoleAdmin, entryConfig{IP: "other.test", Cert: upload.Cert, Key: upload.Key}, 400)
	post(auth.RoleAdmin, entryConfig{IP: cfg.IP, Cert: upload.Cert, Key: "invalid"}, 400)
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
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: cfg.IP, MinVersion: tls.VersionTLS12}}}
	resp, err := client.Get("https://" + server.Listener.Addr().String() + "/dashboard/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.Status)
	}
}

func TestEntryTLSLocalRoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "certificate.json")
	e := &entryTLS{path: path}
	request := func(method, body string, status int) map[string]string {
		t.Helper()
		r := httptest.NewRequest(method, "/", bytes.NewBufferString(body))
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{Role: auth.RoleAdmin})))
		if w.Code != status || bytes.Contains(w.Body.Bytes(), []byte("PRIVATE KEY")) {
			t.Fatalf("unsafe or unexpected response, status %d", w.Code)
		}
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		root, _ := result["rootCertificate"].(string)
		fp, _ := result["rootFingerprint"].(string)
		return map[string]string{"root": root, "fp": fp}
	}
	first := request("POST", `{"ip":"192.168.1.2","generate":true}`, 200)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(first["root"])) || len(first["fp"]) != 64 {
		t.Fatal("missing root or fingerprint")
	}
	check := func(ip string) {
		t.Helper()
		leaf := e.current.Load().cert.Leaf
		chain, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: ip})
		if err != nil || len(chain[0]) != 2 || leaf.IsCA {
			t.Fatalf("bad chain for %v: %v", ip, err)
		}
	}
	check("192.168.1.2")
	e = &entryTLS{path: path}
	if err := e.load(); err != nil {
		t.Fatal(err)
	}
	if request("GET", "", 200)["root"] != first["root"] {
		t.Fatal("root changed on restart")
	}
	next := request("POST", `{"ip":"192.168.1.3","generate":true}`, 200)
	check("192.168.1.3")
	if next["root"] != first["root"] || e.current.Load().cert.Leaf.VerifyHostname("192.168.1.2") == nil {
		t.Fatal("incorrect IP rotation")
	}
	rootPath := filepath.Join(filepath.Dir(path), "ca.json")
	if st, err := os.Stat(rootPath); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("unprotected CA")
	}
	if err := os.Remove(rootPath); err != nil {
		t.Fatal(err)
	}
	request("POST", `{"ip":"192.168.1.4","generate":true}`, 500)
	check("192.168.1.3")
	if err := os.WriteFile(rootPath, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	request("POST", `{"ip":"192.168.1.4","generate":true}`, 500)
	check("192.168.1.3")
}
