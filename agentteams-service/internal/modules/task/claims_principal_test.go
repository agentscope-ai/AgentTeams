package task

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// workerUID is the shape of the service-issued res.workers.worker_uid
// (CHAR(26) ULID) the controller puts in X-Atf-Principal-UID for worker
// actors (T-55 R4b G1 B+).
const workerUID = "01MAW3G3GKQ1RR4N3G54HC6KQA"

// rawSign signs arbitrary canonical bytes. The principal tests use it to
// sign the controller-format canonical string directly, so a divergence in
// the service's own Canonical() cannot hide behind Sign().
func rawSign(secret, canonical string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

// TestClaimsPrincipalUIDV0 pins the v0 worker-actor line: the controller
// appends "\nprincipal:<worker_uid>" after the ea-role line (taskforge.
// Claims.Canonical), so the legacy verifier must parse the header and
// reconstruct exactly those bytes. Before the fix every RoleWorker service
// call got 401 invalid caller claims.
func TestClaimsPrincipalUIDV0(t *testing.T) {
	const secret = "s3cret"
	now := time.Unix(1700000000, 0)
	c := Claims{
		ActorType: "worker", ActorID: "w-1", TeamID: "team-a",
		RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1",
		IssuedAt: 1700000000, PrincipalUID: workerUID,
	}
	// Controller canonical (taskforge.Claims.Canonical), byte for byte:
	// v1\nactor-type\nactor-id\non-behalf-of\nteam\nreq\ntrace\njti\nissued\nprincipal:<uid>
	controllerCanonical := "v1\nworker\nw-1\n\nteam-a\nreq-1\ntrace-1\njti-1\n1700000000\nprincipal:" + workerUID
	if got := c.Canonical(); got != controllerCanonical {
		t.Fatalf("v0 principal canonical = %q, want %q", got, controllerCanonical)
	}
	if got, want := Sign(secret, c), rawSign(secret, controllerCanonical); got != want {
		t.Fatalf("Sign = %q, want controller-format signature %q", got, want)
	}
	// Cross-check against the actual controller signer: the hex below is
	// taskforge.Sign("s3cret", Claims{worker,w-1,team-a,req-1,trace-1,jti-1,
	// 1700000000, PrincipalUID=workerUID}) produced by the live controller
	// code (T-55 R4b claims.go). If the two canonicals ever diverge, this
	// constant (and the service signature) mismatch.
	const controllerSig = "c8ed011a421037eee47b8a2cbfc26d4bf4b25d0bd584022000acab27270bfc1e"
	if got := Sign(secret, c); got != controllerSig {
		t.Fatalf("Sign = %q, want controller signature %q", got, controllerSig)
	}

	h := signedHeaders(secret, c)
	h.Set("X-Atf-Signature", controllerSig)
	got, err := ClaimsFromHeader(secret, now, h)
	if err != nil {
		t.Fatalf("worker principal v0 claims rejected: %v", err)
	}
	if got.PrincipalUID != workerUID || got.ActorID != "w-1" {
		t.Fatalf("parsed claims = %+v", got)
	}

	// The principal is signature-bound: dropping the header changes the
	// canonical and must fail (an unsigned worker claim is not the same caller).
	strip := h.Clone()
	strip.Del("X-Atf-Principal-UID")
	if _, err := ClaimsFromHeader(secret, now, strip); !errors.Is(err, ErrClaims) {
		t.Fatalf("stripped principal error = %v, want ErrClaims", err)
	}
	// Tampering with the principal (or using another worker's uid) fails.
	tamper := h.Clone()
	tamper.Set("X-Atf-Principal-UID", "01MAW3G3GKQ1RR4N3G54HC6KQB")
	if _, err := ClaimsFromHeader(secret, now, tamper); !errors.Is(err, ErrClaims) {
		t.Fatalf("tampered principal error = %v, want ErrClaims", err)
	}
	// Adding a principal to a claim signed without one fails too.
	plain := Claims{ActorType: "worker", ActorID: "w-1", TeamID: "team-a", RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1", IssuedAt: 1700000000}
	forged := signedHeaders(secret, plain)
	forged.Set("X-Atf-Principal-UID", workerUID)
	if _, err := ClaimsFromHeader(secret, now, forged); !errors.Is(err, ErrClaims) {
		t.Fatalf("forged principal error = %v, want ErrClaims", err)
	}
	// Empty principal keeps the legacy canonical byte-identical (rollout).
	if got, want := plain.Canonical(), "v1\nworker\nw-1\n\nteam-a\nreq-1\ntrace-1\njti-1\n1700000000"; got != want {
		t.Fatalf("principal-less canonical changed: %q, want %q", got, want)
	}
	// A newline in the principal is rejected before signature verification.
	nl := signedHeaders(secret, c)
	nl.Set("X-Atf-Principal-UID", workerUID+"\nea-role:secretary")
	if _, err := ClaimsFromHeader(secret, now, nl); !errors.Is(err, ErrClaims) {
		t.Fatalf("newline principal error = %v, want ErrClaims", err)
	}
}

// TestClaimsV1PrincipalUID pins the v1 worker-actor line (the controller's
// audience-scoped claims used by the task service gateway) and the ordering
// of all optional canonical lines: teams, owner, ea-role, principal.
func TestClaimsV1PrincipalUID(t *testing.T) {
	v, now := newV1Verifier()
	c := ClaimsV1{
		Audience: "agentteams-service", ActorType: "worker", ActorID: "w-1",
		TeamID: "team-a", ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1",
		IssuedAt: now.Unix(), PrincipalUID: workerUID,
	}
	// Controller canonical (taskforge.Claims.Canonical, IsV1):
	// v1\naudience\nactor-type\nactor-id\non-behalf-of\nteam\nproject\nreq\ntrace\njti\nissued\nprincipal:<uid>
	controllerCanonical := "v1\nagentteams-service\nworker\nw-1\n\nteam-a\n01ARZ3NDEKTSV4RRFFQ69G5FAV\nreq-1\ntrace-1\njti-1\n1700000000\nprincipal:" + workerUID
	if got := c.Canonical(); got != controllerCanonical {
		t.Fatalf("v1 principal canonical = %q, want %q", got, controllerCanonical)
	}
	if got, want := SignV1("current-secret", c), rawSign("current-secret", controllerCanonical); got != want {
		t.Fatalf("SignV1 = %q, want controller-format signature %q", got, want)
	}
	// Cross-check against the actual controller signer: this is
	// taskforge.Sign("current-secret", Claims{v1 worker w-1 ...,
	// PrincipalUID=workerUID}) produced by the live controller claims.go.
	const controllerSig = "a3d0f3ef7c8fc72d135df4ee50359c0d6d95a1ee7b9792593637e2f3be127495"
	if got := SignV1("current-secret", c); got != controllerSig {
		t.Fatalf("SignV1 = %q, want controller signature %q", got, controllerSig)
	}

	// Sign the controller-format bytes directly, then verify through the
	// service middleware + verifier: this is the cross-check that the two
	// sides agree on the signed bytes.
	headers := v1Headers("current-secret", c)
	headers.Set("X-Atf-Signature", controllerSig)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header = headers
	if err := v.Verify(r); err != nil {
		t.Fatalf("worker principal v1 claims rejected: %v", err)
	}

	// Dropping the unsigned principal header breaks verification.
	strip := v1Headers("current-secret", c)
	strip.Del("X-Atf-Principal-UID")
	rs := httptest.NewRequest(http.MethodGet, "/", nil)
	rs.Header = strip
	if err := v.Verify(rs); !errors.Is(err, ErrClaims) {
		t.Fatalf("stripped principal error = %v, want ErrClaims", err)
	}
	// A principal for another worker must not verify.
	tamper := v1Headers("current-secret", c)
	tamper.Set("X-Atf-Principal-UID", "01MAW3G3GKQ1RR4N3G54HC6KQB")
	rt := httptest.NewRequest(http.MethodGet, "/", nil)
	rt.Header = tamper
	if err := v.Verify(rt); !errors.Is(err, ErrClaims) {
		t.Fatalf("tampered principal error = %v, want ErrClaims", err)
	}
	// Non-worker claims without a principal keep working (legacy v1).
	legacy := c
	legacy.PrincipalUID = ""
	legacy.TokenJTI = "jti-legacy"
	rl := httptest.NewRequest(http.MethodGet, "/", nil)
	rl.Header = v1Headers("current-secret", legacy)
	if err := v.Verify(rl); err != nil {
		t.Fatalf("principal-less v1 claims rejected: %v", err)
	}
	if got, want := legacy.Canonical(), "v1\nagentteams-service\nworker\nw-1\n\nteam-a\n01ARZ3NDEKTSV4RRFFQ69G5FAV\nreq-1\ntrace-1\njti-legacy\n1700000000"; got != want {
		t.Fatalf("principal-less v1 canonical changed: %q, want %q", got, want)
	}
}

// TestClaimsPrincipalUIDCanonicalOrder pins the controller's optional-line
// order for both claim generations: Teams -> owner -> ea-role -> principal.
// The principal must come last; an implementation that appends it earlier
// would still pass single-field tests but fail real claims carrying teams.
func TestClaimsPrincipalUIDCanonicalOrder(t *testing.T) {
	base := "v1\nexternal\nsec-1\nalice\nteam-a"
	v1Base := "v1\nagentteams-service\nexternal\nsec-1\nalice\nteam-a"
	suffix := "\nteam-a,team-b\nowner:alice\nea-role:secretary\nprincipal:" + workerUID
	v0 := Claims{
		ActorType: "external", ActorID: "sec-1", OnBehalfOf: "alice", TeamID: "team-a",
		Teams: []string{"team-a", "team-b"}, OwnerHuman: "alice", ExternalAgentRole: "secretary",
		RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1", IssuedAt: 1700000000,
		PrincipalUID: workerUID,
	}
	if got, want := v0.Canonical(), base+"\nreq-1\ntrace-1\njti-1\n1700000000"+suffix; got != want {
		t.Fatalf("v0 canonical order = %q, want %q", got, want)
	}
	v1 := ClaimsV1{
		Audience: "agentteams-service", ActorType: "external", ActorID: "sec-1",
		OnBehalfOf: "alice", TeamID: "team-a", Teams: []string{"team-a", "team-b"},
		OwnerHuman: "alice", ExternalAgentRole: "secretary", ProjectUID: "P",
		RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1", IssuedAt: 1700000000,
		PrincipalUID: workerUID,
	}
	if got, want := v1.Canonical(), v1Base+"\nP\nreq-1\ntrace-1\njti-1\n1700000000"+suffix; got != want {
		t.Fatalf("v1 canonical order = %q, want %q", got, want)
	}
}

// TestVerifiedHeadersPreservePrincipalUID pins the kernel/verifier header
// pipeline: after verification, the canonical identity headers copied to the
// module proxy must include X-Atf-Principal-UID, otherwise the caller's
// identity would silently lose its worker principal downstream.
func TestVerifiedHeadersPreservePrincipalUID(t *testing.T) {
	v, now := newV1Verifier()
	c := ClaimsV1{
		Audience: "agentteams-service", ActorType: "worker", ActorID: "w-1", TeamID: "team-a",
		ProjectUID: "P", RequestID: "req-1", TokenJTI: "jti-fwd", IssuedAt: now.Unix(),
		PrincipalUID: workerUID,
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header = v1Headers("current-secret", c)
	var forwarded http.Header
	h := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := httptest.NewRequest(http.MethodGet, "/downstream", nil).WithContext(r.Context())
		InjectVerifiedHeaders(out)
		forwarded = out.Header
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := forwarded.Get("X-Atf-Principal-UID"); got != workerUID {
		t.Fatalf("forwarded X-Atf-Principal-UID = %q, want %q", got, workerUID)
	}
	if got := forwarded.Get("X-Atf-Actor"); got != "w-1" {
		t.Fatalf("forwarded X-Atf-Actor = %q, want w-1", got)
	}
	// The allowlist itself must name the header; withVerifiedHeaders would
	// otherwise drop it even if it were present on the request.
	found := false
	for _, k := range canonicalIdentityHeaders {
		if k == "X-Atf-Principal-UID" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("canonicalIdentityHeaders does not include X-Atf-Principal-UID")
	}
}

// TestClaimsVerifierV0WorkerPrincipal covers the legacy (no audience) path
// through ClaimsVerifier, which is the path the drift probe exercised.
func TestClaimsVerifierV0WorkerPrincipal(t *testing.T) {
	v, now := newV1Verifier()
	c := Claims{
		ActorType: "worker", ActorID: "w-1", TeamID: "team-a",
		RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-v0", IssuedAt: now.Unix(),
		PrincipalUID: workerUID,
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header = signedHeaders("current-secret", c)
	if err := v.Verify(r); err != nil {
		t.Fatalf("v0 worker principal through ClaimsVerifier: %v", err)
	}
	// Without the principal header the signed bytes no longer match.
	strip := signedHeaders("current-secret", c)
	strip.Del("X-Atf-Principal-UID")
	rs := httptest.NewRequest(http.MethodGet, "/", nil)
	rs.Header = strip
	if err := v.Verify(rs); err == nil {
		t.Fatal("v0 worker principal accepted without its header")
	}
}
