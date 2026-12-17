package task

import (
	"net/http"
	"testing"
	"time"
)

func TestClaimsOwnerHumanIsSignedAndParsed(t *testing.T) {
	const secret = "claims-secret"
	issued := int64(1700000000)
	h := http.Header{}
	h.Set("X-Atf-Actor-Type", "external")
	h.Set("X-Atf-Actor", "assistant")
	h.Set("X-Atf-On-Behalf-Of", "owner")
	h.Set("X-Atf-Team", "team-a")
	h.Set("X-Atf-Teams", "team-a,team-b")
	h.Set("X-Atf-Owner-Human", "owner")
	h.Set("X-Atf-Project", "proj-a")
	h.Set("X-Request-Id", "req-1")
	h.Set("X-Trace-Id", "trace-1")
	h.Set("X-Atf-Token-Jti", "jti-1")
	h.Set("X-Atf-Issued-At", "1700000000")
	claims := Claims{
		ActorType: "external", ActorID: "assistant", OnBehalfOf: "owner",
		TeamID: "team-a", Teams: []string{"team-a", "team-b"}, OwnerHuman: "owner",
		RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1", IssuedAt: issued,
	}
	h.Set("X-Atf-Signature", Sign(secret, claims))
	got, err := ClaimsFromHeader(secret, time.Unix(issued, 0), h)
	if err != nil {
		t.Fatalf("verify owner claims: %v", err)
	}
	if got.OwnerHuman != "owner" || got.ActorID != "assistant" || len(got.Teams) != 2 {
		t.Fatalf("parsed claims = %+v", got)
	}
	// The owner header is covered by the signature and cannot be tampered.
	h.Set("X-Atf-Owner-Human", "someone-else")
	if _, err := ClaimsFromHeader(secret, time.Unix(issued, 0), h); err == nil {
		t.Fatal("tampered owner header must fail signature verification")
	}
	// Claims without the owner field keep the previous canonical signature.
	base := Claims{ActorType: "external", ActorID: "assistant", IssuedAt: issued}
	if base.Canonical() != "v1\nexternal\nassistant\n\n\n\n\n\n1700000000" {
		t.Fatalf("owner-less canonical changed: %q", base.Canonical())
	}
}

func TestClaimsV1OwnerHumanIsSignedAndVerified(t *testing.T) {
	const secret = "claims-secret"
	now := time.Unix(1700000000, 0)
	header := http.Header{}
	header.Set("X-Atf-Audience", "taskforge")
	header.Set("X-Atf-Actor-Type", "external")
	header.Set("X-Atf-Actor", "assistant")
	header.Set("X-Atf-On-Behalf-Of", "owner")
	header.Set("X-Atf-Team", "team-a")
	header.Set("X-Atf-Teams", "team-a")
	header.Set("X-Atf-Owner-Human", "owner")
	header.Set("X-Atf-Project", "proj-a")
	header.Set("X-Request-Id", "req-1")
	header.Set("X-Trace-Id", "trace-1")
	header.Set("X-Atf-Token-Jti", "jti-1")
	header.Set("X-Atf-Issued-At", "1700000000")
	claims := ClaimsV1{
		Audience: "taskforge", ActorType: "external", ActorID: "assistant", OnBehalfOf: "owner",
		TeamID: "team-a", Teams: []string{"team-a"}, OwnerHuman: "owner", ProjectUID: "proj-a",
		RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1", IssuedAt: now.Unix(),
	}
	header.Set("X-Atf-Signature", SignV1(secret, claims))
	req, _ := http.NewRequest(http.MethodGet, "/internal/v1/projects/proj-a", nil)
	req.Header = header
	verifier := &ClaimsVerifier{Audience: "taskforge", Secret: secret, Now: func() time.Time { return now }, Replay: NewReplayCache()}
	if err := verifier.Verify(req); err != nil {
		t.Fatalf("verify v1 owner claims: %v", err)
	}
	req.Header.Set("X-Atf-Owner-Human", "someone-else")
	if err := verifier.Verify(req); err == nil {
		t.Fatal("tampered v1 owner header must fail verification")
	}
}
