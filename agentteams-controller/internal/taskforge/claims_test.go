package taskforge

import (
	"strings"
	"testing"
	"time"
)

func TestClaimsGolden(t *testing.T) {
	c := Claims{ActorType: ActorWorker, ActorID: "w-1", TeamID: "sysdev", RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1", IssuedAt: 1700000000}
	want := "v1\nworker\nw-1\n\nsysdev\nreq-1\ntrace-1\njti-1\n1700000000"
	if got := c.Canonical(); got != want {
		t.Fatalf("canonical = %q, want %q", got, want)
	}
	const secret = "0123456789abcdef"
	if got := Sign(secret, c); got != "ad393637eab80894b8b093b9f3871c80538c97ba401819378dfc81ad3c380323" {
		t.Fatalf("signature = %s", got)
	}
	if err := Verify(secret, c, Sign(secret, c), time.Unix(1700000000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := Verify(secret, c, Sign(secret, c), time.Unix(1700000061, 0)); err != ErrClaimsExpired {
		t.Fatalf("expired = %v", err)
	}
	c.ActorID = "w-2"
	if err := Verify(secret, c, Sign(secret, Claims{ActorType: ActorWorker, ActorID: "w-1", TeamID: "sysdev", RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1", IssuedAt: 1700000000}), time.Unix(1700000000, 0)); err != ErrInvalidSignature {
		t.Fatalf("tampered = %v", err)
	}
	if err := (Claims{ActorType: ActorWorker, ActorID: "a\nb"}).Validate(); err == nil {
		t.Fatal("newline in claims accepted")
	}
}

func TestClaimsV1Canonical(t *testing.T) {
	c := Claims{Audience: "agentteams-service", ActorType: ActorWorker, ActorID: "w-1", ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1", IssuedAt: 1700000000}
	want := "v1\nagentteams-service\nworker\nw-1\n\n\n01ARZ3NDEKTSV4RRFFQ69G5FAV\nreq-1\ntrace-1\njti-1\n1700000000"
	if got := c.Canonical(); got != want {
		t.Fatalf("canonical = %q, want %q", got, want)
	}
	const secret = "0123456789abcdef"
	if err := Verify(secret, c, Sign(secret, c), time.Unix(1700000000, 0)); err != nil {
		t.Fatal(err)
	}
	bad := c
	bad.Audience = "other-module"
	if err := Verify(secret, bad, Sign(secret, c), time.Unix(1700000000, 0)); err != ErrInvalidSignature {
		t.Fatalf("audience tamper = %v", err)
	}
	if !c.IsV1() || (Claims{}).IsV1() {
		t.Fatal("IsV1 misclassified")
	}
}

// TestClaimsHumanCanonical pins the v2 privileged-human line: when Human is
// set the canonical gains the "v2" version tag and a trailing "true" line,
// and the signature changes accordingly. Human=false must stay byte-identical
// to the legacy v1 line (mixed-version rollout compatibility).
func TestClaimsHumanCanonical(t *testing.T) {
	base := Claims{Audience: "agentteams-service", ActorType: ActorSystem, ActorID: "stg-admin", ProjectUID: "P", RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1", IssuedAt: 1700000000}
	if got := base.Canonical(); strings.Contains(got, "v2\n") {
		t.Fatalf("legacy canonical must not gain v2: %q", got)
	}
	h := base
	h.Human = true
	want := "v2\nagentteams-service\nsystem\nstg-admin\n\n\nP\nreq-1\ntrace-1\njti-1\n1700000000\ntrue"
	if got := h.Canonical(); got != want {
		t.Fatalf("v2 canonical = %q, want %q", got, want)
	}
	const secret = "0123456789abcdef"
	if Sign(secret, base) == Sign(secret, h) {
		t.Fatal("human flag must change the signature")
	}
	if err := Verify(secret, h, Sign(secret, h), time.Unix(1700000000, 0)); err != nil {
		t.Fatalf("v2 verify = %v", err)
	}
	// v0 variant without audience.
	v0 := Claims{ActorType: ActorSystem, ActorID: "stg-admin", TeamID: "stg-t1", RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1", IssuedAt: 1700000000}
	v0h := v0
	v0h.Human = true
	wantV0 := "v2\nsystem\nstg-admin\n\nstg-t1\nreq-1\ntrace-1\njti-1\n1700000000\ntrue"
	if got := v0h.Canonical(); got != wantV0 {
		t.Fatalf("v0 human canonical = %q, want %q", got, wantV0)
	}
	if err := Verify(secret, v0h, Sign(secret, v0h), time.Unix(1700000000, 0)); err != nil {
		t.Fatalf("v0 human verify = %v", err)
	}
}
