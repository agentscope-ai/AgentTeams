package task

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// TestVerifierV1Human pins the privileged-human attestation through the v1
// verifier: the X-Atf-Human header is signature-bound (v2 canonical). A
// human claim verifies; stripping or forging the header breaks it. A
// non-human claim keeps the legacy v1 line (rollout compatibility).
func TestVerifierV1Human(t *testing.T) {
	v, now := newV1Verifier()
	c := ClaimsV1{Audience: "agentteams-service", ActorType: "system", ActorID: "stg-admin", TeamID: "stg-t1", ProjectUID: "P", RequestID: "r1", TokenJTI: "hjti-1", IssuedAt: now.Unix(), Human: true}
	want := "v2\nagentteams-service\nsystem\nstg-admin\n\nstg-t1\nP\nr1\n\nhjti-1\n" + strconv.FormatInt(now.Unix(), 10) + "\ntrue"
	if got := c.Canonical(); got != want {
		t.Fatalf("v1 human canonical = %q, want %q", got, want)
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header = v1Headers("current-secret", c)
	if err := v.Verify(r); err != nil {
		t.Fatalf("valid human v1: %v", err)
	}
	// strip the header: signature mismatch
	r2 := httptest.NewRequest(http.MethodGet, "/", nil)
	h2 := v1Headers("current-secret", c)
	h2.Del("X-Atf-Human")
	r2.Header = h2
	if err := v.Verify(r2); err == nil {
		t.Fatal("header-less human signature accepted")
	}
	nh := c
	nh.Human = false
	nh.TokenJTI = "hjti-2"
	r3 := httptest.NewRequest(http.MethodGet, "/", nil)
	h3 := v1Headers("current-secret", nh)
	h3.Set("X-Atf-Human", "1")
	r3.Header = h3
	if err := v.Verify(r3); err == nil {
		t.Fatal("forged human header accepted")
	}
}
