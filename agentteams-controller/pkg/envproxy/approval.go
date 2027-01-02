package envproxy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

const CheckPath = "/internal/envproxy/check"
const DecisionTimeout = 90 * time.Second

type Identity struct{ Worker, UID, Revision string }
type Authority struct {
	Identity
	Endpoint string
	Key      string
}
type Check struct {
	Identity
	Nonce                     string
	Timestamp                 int64
	Field, Host, Method, Path string
}

var dnsLabel = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
var methodName = regexp.MustCompile("^[A-Z]{1,20}$")

func ValidHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// Bind both directions to the exact request and a fresh nonce. A network
// intermediary cannot turn a denial, redirect, or stale reply into a grant.
func MAC(key, direction string, body []byte) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(direction + "\n"))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

var approvals = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 4},
	Timeout: DecisionTimeout + 2*time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (a Authority) permit(ctx context.Context, field, host, method, path string) bool {
	if len(a.Key) < 32 || a.Endpoint == "" || field == "" || !ValidHost(host) || !methodName.MatchString(method) || len(path) > 1024 {
		return false
	}
	body, err := json.Marshal(Check{Identity: a.Identity, Timestamp: time.Now().Unix(), Nonce: rand.Text(), Field: field, Host: host, Method: method, Path: path})
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(a.Endpoint, "/")+CheckPath, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("X-Envproxy-Check", MAC(a.Key, "check", body))
	resp, err := approvals.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(io.LimitReader(resp.Body, 65))
	return err == nil && resp.StatusCode == 200 && hmac.Equal(got, []byte(MAC(a.Key, "allow", body))) && ctx.Err() == nil
}
