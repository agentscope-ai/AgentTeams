package task

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func signedHeaders(secret string, c Claims) http.Header {
	h := http.Header{}
	h.Set("X-Atf-Actor-Type", c.ActorType)
	h.Set("X-Atf-Actor", c.ActorID)
	h.Set("X-Atf-On-Behalf-Of", c.OnBehalfOf)
	h.Set("X-Atf-Team", c.TeamID)
	if len(c.Teams) > 0 {
		h.Set("X-Atf-Teams", strings.Join(c.Teams, ","))
	}
	h.Set("X-Request-Id", c.RequestID)
	h.Set("X-Trace-Id", c.TraceID)
	h.Set("X-Atf-Token-Jti", c.TokenJTI)
	h.Set("X-Atf-Issued-At", "1700000000")
	if c.PrincipalUID != "" {
		h.Set("X-Atf-Principal-UID", c.PrincipalUID)
	}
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

// TestClaimsSignedExternalTeams pins the signed delegated team set: it is
// signature-bound, parsed back into Caller.Teams, and cannot be forged by
// adding/changing the header.
func TestClaimsSignedExternalTeams(t *testing.T) {
	secret := "s3cret"
	now := time.Unix(1700000000, 0)
	c := Claims{
		ActorType: "external", ActorID: "assistant", OnBehalfOf: "alice",
		Teams: []string{"team-a", "team-b"}, RequestID: "req-1", IssuedAt: 1700000000,
	}
	h := signedHeaders(secret, c)
	got, err := ClaimsFromHeader(secret, now, h)
	if err != nil {
		t.Fatalf("teams claims rejected: %v", err)
	}
	if len(got.Teams) != 2 || got.Teams[0] != "team-a" || got.Teams[1] != "team-b" {
		t.Fatalf("parsed Teams = %v", got.Teams)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header = h
	caller := CallerFromRequest(req)
	if !caller.IsExternal() || !caller.HasTeam("team-b") || caller.HasTeam("team-c") {
		t.Fatalf("caller = %+v", caller)
	}
	// Tampering with the team list breaks the signature.
	h2 := h.Clone()
	h2.Set("X-Atf-Teams", "team-a,team-c")
	if _, err := ClaimsFromHeader(secret, now, h2); err == nil {
		t.Fatal("tampered Teams header accepted")
	}
	// Dropping the list also breaks the signature (canonical differs).
	h3 := h.Clone()
	h3.Del("X-Atf-Teams")
	if _, err := ClaimsFromHeader(secret, now, h3); err == nil {
		t.Fatal("dropped Teams header accepted")
	}
	// Existing claims without Teams stay byte-identical.
	legacy := Claims{ActorType: "worker", ActorID: "w1", TeamID: "team-a", RequestID: "req-1", IssuedAt: 1700000000}
	if got, want := legacy.Canonical(), "v1\nworker\nw1\n\nteam-a\nreq-1\n\n\n1700000000"; got != want {
		t.Fatalf("legacy canonical changed: %q, want %q", got, want)
	}
}
