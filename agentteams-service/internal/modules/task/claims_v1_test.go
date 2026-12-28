package task

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func v1Headers(secret string, c ClaimsV1) http.Header {
	h := http.Header{}
	h.Set("X-Atf-Audience", c.Audience)
	h.Set("X-Atf-Actor-Type", c.ActorType)
	h.Set("X-Atf-Actor", c.ActorID)
	h.Set("X-Atf-On-Behalf-Of", c.OnBehalfOf)
	h.Set("X-Atf-Team", c.TeamID)
	h.Set("X-Atf-Project", c.ProjectUID)
	h.Set("X-Request-Id", c.RequestID)
	h.Set("X-Trace-Id", c.TraceID)
	h.Set("X-Atf-Token-Jti", c.TokenJTI)
	h.Set("X-Atf-Issued-At", strconv.FormatInt(c.IssuedAt, 10))
	if c.PrincipalUID != "" {
		h.Set("X-Atf-Principal-UID", c.PrincipalUID)
	}
	if c.Human {
		h.Set("X-Atf-Human", "1")
	}
	h.Set("X-Atf-Signature", SignV1(secret, c))
	return h
}

func newV1Verifier() (*ClaimsVerifier, time.Time) {
	now := time.Unix(1700000000, 0)
	return &ClaimsVerifier{Audience: "agentteams-service", Secret: "current-secret", Previous: "previous-secret", Now: func() time.Time { return now }, Replay: NewReplayCache()}, now
}

func TestVerifierV1(t *testing.T) {
	v, now := newV1Verifier()
	c := ClaimsV1{Audience: "agentteams-service", ActorType: "worker", ActorID: "w1", TeamID: "team-a", ProjectUID: "01ARZ", RequestID: "r1", TokenJTI: "jti-1", IssuedAt: now.Unix()}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header = v1Headers("current-secret", c)
	if err := v.Verify(r); err != nil {
		t.Fatalf("valid v1: %v", err)
	}
	r2 := httptest.NewRequest(http.MethodGet, "/", nil)
	r2.Header = v1Headers("current-secret", c)
	if err := v.Verify(r2); err == nil {
		t.Fatalf("replay should fail")
	}
	// no jti is not tracked
	c.TokenJTI = ""
	for i := 0; i < 2; i++ {
		rj := httptest.NewRequest(http.MethodGet, "/", nil)
		rj.Header = v1Headers("current-secret", c)
		if err := v.Verify(rj); err != nil {
			t.Fatalf("no-jti request %d: %v", i, err)
		}
	}
	// previous key overlaps a rotation
	c.TokenJTI = "jti-2"
	rp := httptest.NewRequest(http.MethodGet, "/", nil)
	rp.Header = v1Headers("previous-secret", c)
	if err := v.Verify(rp); err != nil {
		t.Fatalf("previous key: %v", err)
	}
	bad := c
	bad.Audience = "other-module"
	rb := httptest.NewRequest(http.MethodGet, "/", nil)
	rb.Header = v1Headers("current-secret", bad)
	if err := v.Verify(rb); !errors.Is(err, ErrAudience) {
		t.Fatalf("audience error = %v", err)
	}
	rs := httptest.NewRequest(http.MethodGet, "/", nil)
	rs.Header = v1Headers("current-secret", c)
	rs.Header.Set("X-Atf-Signature", "00")
	if err := v.Verify(rs); err == nil {
		t.Fatalf("bad signature should fail")
	}
}

func TestVerifierDenyHook(t *testing.T) {
	v, _ := newV1Verifier()
	denied := 0
	var gotErr error
	v.Deny = func(_ context.Context, _ *http.Request, err error) {
		denied++
		gotErr = err
	}
	ts := httptest.NewServer(v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })))
	defer ts.Close()
	resp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || denied != 1 || gotErr == nil {
		t.Fatalf("status=%d denied=%d err=%v", resp.StatusCode, denied, gotErr)
	}
}

func TestVerifierV1Expired(t *testing.T) {
	v, now := newV1Verifier()
	c := ClaimsV1{Audience: "agentteams-service", ActorType: "worker", ActorID: "w1", IssuedAt: now.Add(-2 * time.Minute).Unix()}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header = v1Headers("current-secret", c)
	if err := v.Verify(r); !errors.Is(err, ErrClaimsExpired) {
		t.Fatalf("expired error = %v", err)
	}
}

func TestVerifierLegacyV0(t *testing.T) {
	v, now := newV1Verifier()
	// legacy claims have no audience header; reuse the v0 signer
	c := Claims{ActorType: "worker", ActorID: "w1", IssuedAt: now.Unix()}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header = signedHeaders("current-secret", c)
	if err := v.Verify(r); err != nil {
		t.Fatalf("legacy v0: %v", err)
	}
}

func TestVerifierLegacyV0Disabled(t *testing.T) {
	v, now := newV1Verifier()
	v.V0Disabled = true
	c := Claims{ActorType: "worker", ActorID: "w1", IssuedAt: now.Unix()}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header = signedHeaders("current-secret", c)
	if err := v.Verify(r); err == nil {
		t.Fatal("v0 accepted with V0Disabled=true")
	}
	c1 := ClaimsV1{Audience: "agentteams-service", ActorType: "worker", ActorID: "w1", IssuedAt: now.Unix()}
	r2 := httptest.NewRequest(http.MethodGet, "/", nil)
	r2.Header = v1Headers("current-secret", c1)
	if err := v.Verify(r2); err != nil {
		t.Fatalf("v1 with V0Disabled: %v", err)
	}
}
