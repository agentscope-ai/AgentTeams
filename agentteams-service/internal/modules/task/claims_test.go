package task

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func signedHeaders(secret string, c Claims) http.Header {
	h := http.Header{}
	h.Set("X-Atf-Actor-Type", c.ActorType)
	h.Set("X-Atf-Actor", c.ActorID)
	h.Set("X-Atf-On-Behalf-Of", c.OnBehalfOf)
	h.Set("X-Atf-Team", c.TeamID)
	h.Set("X-Request-Id", c.RequestID)
	h.Set("X-Trace-Id", c.TraceID)
	h.Set("X-Atf-Token-Jti", c.TokenJTI)
	h.Set("X-Atf-Issued-At", "1700000000")
	if c.Human {
		h.Set("X-Atf-Human", "1")
	}
	h.Set("X-Atf-Signature", Sign(secret, c))
	return h
}

// TestClaimsHumanV0 pins the v0 privileged-human line: the header is parsed
// back into Claims.Human, the signature is checked against the v2 canonical,
// and dropping the header (or flipping the flag) must break verification —
// the human attestation is signature-bound, not header-trusted.
func TestClaimsHumanV0(t *testing.T) {
	secret := "s3cret"
	now := time.Unix(1700000000, 0)
	c := Claims{ActorType: "system", ActorID: "stg-admin", TeamID: "stg-t1", RequestID: "req-1", IssuedAt: 1700000000, Human: true}
	if got, want := c.Canonical(), "v2\nsystem\nstg-admin\n\nstg-t1\nreq-1\n\n\n1700000000\ntrue"; got != want {
		t.Fatalf("v0 human canonical = %q, want %q", got, want)
	}
	h := signedHeaders(secret, c)
	got, err := ClaimsFromHeader(secret, now, h)
	if err != nil {
		t.Fatalf("human claims rejected: %v", err)
	}
	if !got.Human || got.ActorType != "system" {
		t.Fatalf("parsed = %+v", got)
	}
	// Strip the header: signature was computed with Human=true, parse sees
	// Human=false → canonical mismatch → invalid.
	h2 := h.Clone()
	h2.Del("X-Atf-Human")
	if _, err := ClaimsFromHeader(secret, now, h2); err == nil {
		t.Fatal("header-less human signature accepted")
	}
	c2 := Claims{ActorType: "system", ActorID: "stg-admin", TeamID: "stg-t1", RequestID: "req-1", IssuedAt: 1700000000}
	h3 := signedHeaders(secret, c2)
	h3.Set("X-Atf-Human", "1")
	if _, err := ClaimsFromHeader(secret, now, h3); err == nil {
		t.Fatal("forged human header accepted")
	}
}

func TestClaimsGuard(t *testing.T) {
	secret := "s3cret"
	now := time.Unix(1700000000, 0)
	c := Claims{ActorType: "worker", ActorID: "w1", TeamID: "team-a", RequestID: "req-1", IssuedAt: 1700000000}
	ok := ClaimsGuard(secret, func() time.Time { return now }, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header = signedHeaders(secret, c)
	rec := httptest.NewRecorder()
	ok.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("valid claims status = %d", rec.Code)
	}

	bad := signedHeaders(secret, c)
	bad.Set("X-Atf-Signature", "00")
	rec = httptest.NewRecorder()
	ok.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(req.Context()))
	// rebuild request with bad headers
	r2 := httptest.NewRequest(http.MethodGet, "/", nil)
	r2.Header = bad
	rec = httptest.NewRecorder()
	ok.ServeHTTP(rec, r2)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature status = %d", rec.Code)
	}

	old := Claims{ActorType: "worker", ActorID: "w1", IssuedAt: 1600000000}
	r3 := httptest.NewRequest(http.MethodGet, "/", nil)
	r3.Header = signedHeaders(secret, old)
	rec = httptest.NewRecorder()
	ok.ServeHTTP(rec, r3)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired claims status = %d", rec.Code)
	}

	r4 := httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	ok.ServeHTTP(rec, r4)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing claims status = %d", rec.Code)
	}
}
