package envproxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Server terminates TLS only on the worker-facing listener. The upstream
// transport uses the host trust store, never this worker's signing root.
func (c *Config) Server() (*http.Server, error) {
	return c.server(false)
}

// ProjectServer is the restricted TLS listener for a network-isolated tool.
// The sandbox cannot choose a raw upstream socket. Validate each resolved IP
// at connect time, including after DNS changes.
func (c *Config) ProjectServer() (*http.Server, error) {
	return c.server(true)
}

func projectDestination(_, address string, _ syscall.RawConn) error {
	dst, err := netip.ParseAddrPort(address)
	ip := dst.Addr().Unmap()
	if err != nil || dst.Port() != 443 || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" ||
		netip.MustParsePrefix("100.64.0.0/10").Contains(ip) || netip.MustParsePrefix("64:ff9b::/96").Contains(ip) {
		return errors.New("project destination unavailable")
	}
	return nil
}

func (c *Config) server(project bool) (*http.Server, error) {
	block, _ := pem.Decode(c.Certificate)
	if block == nil || len(c.Replacements)+len(c.Hosts) == 0 {
		return nil, errors.New("invalid proxy configuration")
	}
	root, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, err := x509.ParseECPrivateKey(c.PrivateKey)
	if err != nil || !key.PublicKey.Equal(root.PublicKey) || !root.IsCA || time.Now().After(root.NotAfter) {
		return nil, errors.New("invalid proxy signing key")
	}
	leaf, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	getCertificate := func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if hello.ServerName == "" {
			return nil, errors.New("HTTPS hostname required")
		}
		now := time.Now()
		template := &x509.Certificate{
			SerialNumber: serial(),
			DNSNames:     []string{hello.ServerName},
			NotBefore:    now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage:    x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, template, root, &leaf.PublicKey, key)
		if err != nil {
			return nil, err
		}
		return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: leaf}, nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if project {
		transport.DialContext = (&net.Dialer{Timeout: 15 * time.Second, Control: projectDestination}).DialContext
	}
	transport.DisableCompression = true
	transport.ResponseHeaderTimeout = 5 * time.Minute
	return &http.Server{
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: getCertificate},
		Handler:           c.handler(transport),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}, nil
}

func (c *Config) handler(transport http.RoundTripper) http.Handler {
	type injected struct{}
	var forward, reverse, escaped, quoted []string
	for token, value := range c.Replacements {
		forward = append(forward, token, value)
		reverse = append(reverse, value, token)
		escaped = append(escaped, token, url.QueryEscape(value))
		s, _ := json.Marshal(value)
		quoted = append(quoted, token, string(s[1:len(s)-1]))
	}
	inject, redact := strings.NewReplacer(forward...), strings.NewReplacer(reverse...)
	params, jsonBody := strings.NewReplacer(escaped...), strings.NewReplacer(quoted...)
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		ErrorLog:  log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "upstream request failed", http.StatusBadGateway)
		},
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host = "https", r.In.Host
			if host := c.Hosts[strings.ToLower(strings.TrimSuffix(r.In.Host, ":443"))]; host != "" {
				r.Out.URL.Host, r.Out.Host = host, host
			}
			if r.In.Context().Value(injected{}) != nil {
				r.Out.Header.Set("Accept-Encoding", "identity")
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.Request.Context().Value(injected{}) == nil {
				return nil
			}
			// Best effort protection against accidental literal echoes. An
			// arbitrary recipient can always encode or store a credential.
			replaceHeaders(resp.Header, redact)
			if resp.StatusCode != http.StatusSwitchingProtocols && resp.Body != http.NoBody && resp.Header.Get("Content-Encoding") == "" {
				resp.Header.Del("Content-Length")
				resp.ContentLength = -1
				resp.Body = &redactingBody{ReadCloser: resp.Body, secrets: c.Replacements}
			}
			return nil
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.ServerName == "" || r.Method == http.MethodConnect ||
			r.URL.IsAbs() || !strings.EqualFold(strings.TrimSuffix(r.Host, ":443"), r.TLS.ServerName) ||
			strings.ContainsAny(r.TLS.ServerName, ":/@\\") {
			http.Error(w, "invalid HTTPS authority", http.StatusMisdirectedRequest)
			return
		}
		// Authorize the resolved origin, including any private base-URL alias.
		host := strings.ToLower(strings.TrimSuffix(r.Host, ":443"))
		if target := c.Hosts[host]; target != "" {
			host = strings.ToLower(target)
		}
		fields := make([]string, 0)
		seen := map[string]bool{}
		scan := func(text string) {
			for token := range c.Replacements {
				if !seen[token] && strings.Contains(text, token) {
					fields = append(fields, c.Fields[token])
					seen[token] = true
				}
			}
		}
		scan(r.URL.RawQuery)
		for _, values := range r.Header {
			for _, value := range values {
				scan(value)
			}
		}
		var buffered []byte
		var replacer *strings.Replacer
		// Buffer only bounded textual requests. Stream file uploads and
		// unknown-length bodies unchanged.
		if r.ContentLength > 0 && r.ContentLength <= 4<<20 && r.Header.Get("Content-Encoding") == "" {
			media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
			switch strings.ToLower(strings.TrimSpace(media)) {
			case "application/json":
				replacer = jsonBody
			case "application/x-www-form-urlencoded":
				replacer = params
			case "text/plain":
				replacer = inject
			}
			if replacer != nil {
				data, err := io.ReadAll(io.LimitReader(r.Body, r.ContentLength))
				if err != nil || int64(len(data)) != r.ContentLength {
					http.Error(w, "incomplete request body", http.StatusBadRequest)
					return
				}
				scan(string(data))
				buffered = data
			}
		}
		sort.Strings(fields)
		for _, field := range fields {
			if !c.Authority.permit(r.Context(), field, host, r.Method, r.URL.EscapedPath()) {
				http.Error(w, "credential destination not authorized", http.StatusForbidden)
				return
			}
		}
		if r.Context().Err() != nil {
			return
		}
		// Substitute only on the exact bytes checked above, before any
		// ReverseProxy URL normalization or forwarding-header rewriting.
		if len(fields) > 0 {
			r = r.Clone(context.WithValue(r.Context(), injected{}, true))
			r.URL.RawQuery = params.Replace(r.URL.RawQuery)
			replaceHeaders(r.Header, inject)
			r.RequestURI = r.URL.RequestURI()
		}
		if buffered != nil {
			body := replacer.Replace(string(buffered))
			r.Body = io.NopCloser(strings.NewReader(body))
			r.ContentLength = int64(len(body))
			r.Header.Del("Content-Length")
		}
		proxy.ServeHTTP(w, r)
	})
}

func replaceHeaders(h http.Header, replacer *strings.Replacer) bool {
	changed := false
	for _, values := range h {
		for i, v := range values {
			if s := replacer.Replace(v); s != v {
				values[i], changed = s, true
			}
		}
	}
	return changed
}

// Retain only suffixes that could begin a split credential. Flushing every
// other byte matters for streams such as server-sent events.
type redactingBody struct {
	io.ReadCloser
	secrets        map[string]string
	pending, ready string
	err            error
}

func (b *redactingBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(b.ready) == 0 && b.err == nil {
		n, err := b.ReadCloser.Read(p)
		b.err = err
		s := b.pending + string(p[:n])
		var out strings.Builder
		for len(s) > 0 {
			at, size, mask := len(s), 0, ""
			for token, value := range b.secrets {
				if i := strings.Index(s, value); i >= 0 {
					if i < at || i == at && len(value) > size {
						at, size, mask = i, len(value), token
					}
				} else if err == nil {
					for i := max(0, len(s)-len(value)+1); i < at; i++ {
						if strings.HasPrefix(value, s[i:]) {
							at, size, mask = i, 0, ""
							break
						}
					}
				}
			}
			out.WriteString(s[:at])
			out.WriteString(mask)
			s = s[at+size:]
			if size == 0 {
				break
			}
		}
		b.ready, b.pending = out.String(), s
	}
	n := copy(p, b.ready)
	b.ready = b.ready[n:]
	if len(b.ready) == 0 {
		return n, b.err
	}
	return n, nil
}
