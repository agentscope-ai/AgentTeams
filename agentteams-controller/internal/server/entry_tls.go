package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

type entryConfig struct {
	IP        string `json:"ip"`
	Generate  bool   `json:"generate,omitempty"`
	Generated bool   `json:"generated,omitempty"`
	Cert      string `json:"certificate"`
	Key       string `json:"privateKey"`
}

type entryIdentity struct {
	cert      tls.Certificate
	ip        string
	generated bool
}

type entryTLS struct {
	failed  atomic.Bool
	path    string
	port    string
	mu      sync.Mutex
	current atomic.Pointer[entryIdentity]
}

func (c *entryConfig) generate() error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	leaf := &x509.Certificate{Subject: pkix.Name{CommonName: c.IP},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.AddDate(0, 3, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leaf.IPAddresses = []net.IP{net.ParseIP(c.IP)}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	if err != nil {
		return err
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	c.Cert = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	c.Key = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}))
	c.Generate = false
	return nil
}

func (c entryConfig) identity() (*entryIdentity, error) {
	if net.ParseIP(c.IP) == nil {
		return nil, errors.New("invalid IP")
	}
	pair, err := tls.X509KeyPair([]byte(c.Cert), []byte(c.Key))
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	pair.Leaf = leaf
	if err = leaf.VerifyHostname(c.IP); err != nil {
		return nil, err
	}
	if leaf.IsCA || time.Now().Before(leaf.NotBefore) || !time.Now().Before(leaf.NotAfter) {
		return nil, errors.New("invalid server certificate")
	}
	if len(leaf.ExtKeyUsage) > 0 {
		server := false
		for _, usage := range leaf.ExtKeyUsage {
			if usage == x509.ExtKeyUsageServerAuth || usage == x509.ExtKeyUsageAny {
				server = true
			}
		}
		if !server {
			return nil, errors.New("missing server usage")
		}
	}
	return &entryIdentity{cert: pair, ip: c.IP, generated: c.Generated}, nil
}

func (e *entryTLS) load() error {
	b, err := os.ReadFile(e.path)
	if err != nil {
		return err
	}
	var c entryConfig
	if err = json.Unmarshal(b, &c); err != nil {
		return err
	}
	id, err := c.identity()
	if err != nil {
		return err
	}
	e.current.Store(id)
	return nil
}

func (e *entryTLS) save(c entryConfig, id *entryIdentity) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	dir := filepath.Dir(e.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "entry-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(c)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), e.path); err != nil {
		return err
	}
	e.current.Store(id)
	return nil
}

func (e *entryTLS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	caller := auth.CallerFromContext(r.Context())
	if caller == nil || caller.Role != auth.RoleAdmin {
		writeError(w, 403, "administrator required")
		return
	}
	if e.failed.Load() {
		writeError(w, 503, "HTTPS listener unavailable")
		return
	}
	if r.Method == http.MethodPost {
		var c entryConfig
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
		dec.DisallowUnknownFields()
		if dec.Decode(&c) != nil || net.ParseIP(c.IP) == nil || (c.Generate && (c.Cert != "" || c.Key != "")) {
			writeError(w, 400, "invalid IP or certificate request")
			return
		}
		c.Generated = c.Generate
		if c.Generate {
			if err := c.generate(); err != nil {
				writeError(w, 500, "generation failed")
				return
			}
		}
		id, err := c.identity()
		if err != nil {
			writeError(w, 400, "certificate, validity, IP or private key mismatch")
			return
		}
		if err = e.save(c, id); err != nil {
			writeError(w, 500, "cannot save certificate")
			return
		}
	}
	result := map[string]any{"port": e.port}
	if id := e.current.Load(); id != nil {
		result["ip"] = id.ip
		result["generated"] = id.generated
		ips := make([]string, 0, len(id.cert.Leaf.IPAddresses))
		for _, ip := range id.cert.Leaf.IPAddresses {
			ips = append(ips, ip.String())
		}
		result["ips"] = ips
		result["expires"] = id.cert.Leaf.NotAfter
		result["fingerprint"] = fmt.Sprintf("%X", sha256.Sum256(id.cert.Leaf.Raw))
		result["certificate"] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: id.cert.Leaf.Raw}))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (e *entryTLS) getCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	id := e.current.Load()
	// IP-literal clients normally omit SNI. Do not serve a named host.
	if id == nil || (hello.ServerName != "" && hello.ServerName != id.ip) {
		return nil, errors.New("no certificate for this host")
	}
	return &id.cert, nil
}

// Forward to the existing unified Higress routes only. Never select an upstream from the request.
func (e *entryTLS) proxy(target string) http.Handler {
	dest, err := url.Parse(target)
	if err != nil {
		panic(err)
	}
	return &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(dest)
		p.Out.Host = p.In.Host
		p.SetXForwarded()
	}}
}
