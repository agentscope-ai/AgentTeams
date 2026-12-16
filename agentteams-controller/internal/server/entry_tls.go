package server

import (
	"bytes"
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

// localRoot is called under the rotation lock. Keep the signing key separate
// from the active server key so uploading a certificate does not replace it.
func (e *entryTLS) localRoot(now time.Time) (*tls.Certificate, error) {
	path := filepath.Join(filepath.Dir(e.path), "ca.json")
	var root entryConfig
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &root); err != nil {
			return nil, err
		}
	case os.IsNotExist(err):
		if id := e.current.Load(); id != nil && id.generated && len(id.cert.Certificate) > 1 {
			return nil, errors.New("local CA key missing")
		}
		ca := &x509.Certificate{
			Subject:   pkix.Name{CommonName: "AgentTeams Local Root CA"},
			NotBefore: now.Add(-5 * time.Minute), NotAfter: now.AddDate(10, 0, 0),
			IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
			KeyUsage: x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		if err := root.issue(ca, nil); err != nil {
			return nil, err
		}
		if err := saveEntryConfig(path, root); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	pair, err := tls.X509KeyPair([]byte(root.Cert), []byte(root.Key))
	if err != nil {
		return nil, err
	}
	ca, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || ca.CheckSignatureFrom(ca) != nil || now.Before(ca.NotBefore) || !now.Before(ca.NotAfter) {
		return nil, errors.New("invalid local CA")
	}
	if id := e.current.Load(); id != nil && id.generated && len(id.cert.Certificate) > 1 && !bytes.Equal(id.cert.Certificate[1], ca.Raw) {
		return nil, errors.New("local CA does not match the active certificate")
	}
	pair.Leaf = ca
	return &pair, nil
}

func (e *entryTLS) generate(c *entryConfig) error {
	now := time.Now()
	root, err := e.localRoot(now)
	if err != nil {
		return err
	}
	leaf := &x509.Certificate{
		Subject: pkix.Name{CommonName: c.IP}, IPAddresses: []net.IP{net.ParseIP(c.IP)},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.AddDate(0, 3, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if leaf.NotAfter.After(root.Leaf.NotAfter) {
		leaf.NotAfter = root.Leaf.NotAfter
	}
	return c.issue(leaf, root)
}

func (c *entryConfig) issue(cert *x509.Certificate, root *tls.Certificate) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	parent, signer := cert, any(key)
	if root != nil {
		parent, signer = root.Leaf, root.PrivateKey
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, parent, &key.PublicKey, signer)
	if err != nil {
		return err
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	c.Cert = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	if root != nil {
		c.Cert += string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: parent.Raw}))
	}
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

func saveEntryConfig(path string, c entryConfig) error {
	dir := filepath.Dir(path)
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
	return os.Rename(f.Name(), path)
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
		e.mu.Lock()
		defer e.mu.Unlock()
		c.Generated = c.Generate
		if c.Generate {
			if err := e.generate(&c); err != nil {
				writeError(w, 500, "generation failed")
				return
			}
		}
		id, err := c.identity()
		if err != nil {
			writeError(w, 400, "certificate, validity, IP or private key mismatch")
			return
		}
		if err = saveEntryConfig(e.path, c); err != nil {
			writeError(w, 500, "cannot save certificate")
			return
		}
		e.current.Store(id)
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
		if id.generated && len(id.cert.Certificate) > 1 {
			root := id.cert.Certificate[1]
			result["rootCertificate"] = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root}))
			result["rootFingerprint"] = fmt.Sprintf("%X", sha256.Sum256(root))
		}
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
