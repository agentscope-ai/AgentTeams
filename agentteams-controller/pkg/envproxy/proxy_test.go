package envproxy

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
)

func TestIndependentProjection(t *testing.T) {
	input := map[string]string{"ONE": "fixture_secret", "TWO": "fixture_secret", "OTHER_BASE_URL": "https://workspace.example.test/api/v1"}
	a, ca, err := Project(input)
	if err != nil {
		t.Fatal(err)
	}
	b, cb, err := Project(input)
	if err != nil {
		t.Fatal(err)
	}
	if a["ONE"] == a["TWO"] || ca.Replacements[b["ONE"]] != "" || ca.Hosts["workspace.example.test"] != "" ||
		string(ca.Certificate) == string(cb.Certificate) || !strings.HasSuffix(a["OTHER_BASE_URL"], ".example.test/api/v1") {
		t.Fatal("projections must not share handles or trust roots")
	}
	for k, v := range a {
		if v == b[k] || strings.Contains(v, "fixture_secret") || strings.Contains(v, "workspace") {
			t.Fatal("non-opaque projection")
		}
	}
	for _, s := range []string{"http://host", "https://user:pass@host", "https://host/?key=test", "https://host/secret"} {
		if _, _, err := Project(map[string]string{"API_BASE_URL": s}); err == nil {
			t.Fatal("unsafe endpoint accepted")
		}
	}
	if _, _, err = Project(map[string]string{"KEY": "\nheader: attack"}); err == nil {
		t.Fatal("invalid header accepted")
	}
	ca.PrivateKey = cb.PrivateKey
	if _, err := ca.Server(); err == nil {
		t.Fatal("wrong key accepted")
	}
}

func TestProjectDestination(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:443", "10.0.0.1:443", "192.168.0.2:443", "172.19.0.1:443", "169.254.169.254:443", "100.100.100.200:443", "[::1]:443", "[fd00::1]:443", "[::ffff:127.0.0.1]:443", "[64:ff9b::a00:1]:443", "1.2.3.4:22", "example.org:443"} {
		if projectDestination("tcp", addr, nil) == nil {
			t.Fatal("unexpected project egress", addr)
		}
	}
	if err := projectDestination("tcp", "1.1.1.1:443", nil); err != nil {
		t.Fatal(err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSubstitution(t *testing.T) {
	const value = "fixture+&=%\"x"
	env, c, err := Project(map[string]string{"VAR": value, "SERVICE_BASE_URL": "https://tenant.example.test/api/v1"})
	if err != nil {
		t.Fatal(err)
	}
	c.Authority.Key = strings.Repeat("k", 40)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var check Check
		if json.Unmarshal(data, &check) != nil || check.Field != "VAR" || check.Path != "/api" || strings.Contains(string(data), value) || strings.Contains(string(data), env["VAR"]) {
			t.Error("invalid request details")
			return
		}
		io.WriteString(w, MAC(c.Authority.Key, "allow", data))
	}))
	defer control.Close()
	c.Authority.Endpoint = control.URL
	alias, _ := url.Parse(env["SERVICE_BASE_URL"])
	token := env["VAR"]
	for _, tc := range []struct{ host, wantHost, media, body string }{
		{alias.Host, "tenant.example.test", "application/json", `{"key":"` + token + `"}`},
		{"arbitrary.test", "arbitrary.test", "application/x-www-form-urlencoded", "key=" + token},
		{"other.example.net", "other.example.net", "text/plain", token},
	} {
		handler := c.handler(roundTrip(func(r *http.Request) (*http.Response, error) {
			buf, err := io.ReadAll(r.Body)
			if err != nil || r.URL.Scheme != "https" || r.URL.Host != tc.wantHost || r.URL.Query().Get("key") != value ||
				r.Header.Get("X-Other") != value || r.Header.Get("Authorization") != "Bearer "+value || r.ContentLength != int64(len(buf)) {
				t.Fatal("wrong outgoing request")
			}
			var got string
			switch tc.media {
			case "application/json":
				var payload map[string]string
				if err := json.Unmarshal(buf, &payload); err != nil {
					t.Fatal(err)
				}
				got = payload["key"]
			case "application/x-www-form-urlencoded":
				v, _ := url.ParseQuery(string(buf))
				got = v.Get("key")
			default:
				got = string(buf)
			}
			if got != value {
				t.Fatal("body lost correct escaping")
			}
			return &http.Response{StatusCode: 200, Request: r, Header: http.Header{"X-Echo": {value}},
				Body: io.NopCloser(iotest.OneByteReader(strings.NewReader("echo " + value + value)))}, nil
		}))
		r := httptest.NewRequest(http.MethodPost, "/api?key="+token, strings.NewReader(tc.body))
		r.Host, r.TLS = tc.host, &tls.ConnectionState{ServerName: tc.host}
		r.Header.Set("Content-Type", tc.media+"; charset=utf-8")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Other", token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != 200 || rec.Body.String() != "echo "+token+token || rec.Header().Get("X-Echo") != token {
			t.Fatal("unredacted echo or invalid response")
		}
	}
}

func TestRejectPlainOrMisdirected(t *testing.T) {
	_, c, _ := Project(map[string]string{"KEY": "test"})
	handler := c.handler(roundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected forward")
		return nil, nil
	}))
	for _, state := range []*tls.ConnectionState{nil, {ServerName: "other.test"}} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host, r.TLS = "api.test", state
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != 421 {
			t.Fatal(rec.Code)
		}
	}
}

func TestServerTLS(t *testing.T) {
	_, c, _ := Project(map[string]string{"KEY": "test"})
	server, err := c.Server()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := server.TLSConfig.GetCertificate(&tls.ClientHelloInfo{ServerName: "first.test"})
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(leaf.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(c.Certificate)
	if _, err := cert.Verify(x509.VerifyOptions{DNSName: "first.test", Roots: roots}); err != nil {
		t.Fatal(err)
	}
	if _, err := cert.Verify(x509.VerifyOptions{DNSName: "other.test", Roots: roots}); err == nil {
		t.Fatal("cross-host certificate accepted")
	}
}

func TestUnknownCredentialBlockedBeforeSending(t *testing.T) {
	env, c, _ := Project(map[string]string{"TOKEN": "secret"})
	calls := 0
	handler := c.handler(roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Request: r, Header: http.Header{}, Body: http.NoBody}, nil
	}))
	for _, use := range []string{"none", "header", "query", "body"} {
		path, body := "/", ""
		if use == "query" {
			path += "?token=" + env["TOKEN"]
		}
		if use == "body" {
			body = env["TOKEN"]
		}
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Host, req.TLS = "x.test", &tls.ConnectionState{ServerName: "x.test"}
		req.Header.Set("Content-Type", "text/plain")
		if use == "header" {
			req.Header.Set("X-Key", env["TOKEN"])
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if calls != 1 || (use != "none" && rec.Code != 403) {
			t.Fatal("incorrect authorization", use, calls, rec.Code)
		}
	}
}
