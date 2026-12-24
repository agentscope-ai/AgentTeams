package taskforge

import (
	"testing"
	"time"
)

func TestClaimsOwnerHumanIsSigned(t *testing.T) {
	secret := "controller-secret"
	now := time.Unix(1700000000, 0)
	base := Claims{
		ActorType: ActorExternal, ActorID: "assistant", OnBehalfOf: "owner",
		TeamID: "team-a", Teams: []string{"team-a"}, IssuedAt: now.Unix(),
	}
	withOwner := base
	withOwner.OwnerHuman = "owner"
	if base.Canonical() == withOwner.Canonical() {
		t.Fatal("owner identity must be part of the signed canonical")
	}
	if base.Canonical() != "v1\nexternal\nassistant\nowner\nteam-a\n\n\n\n1700000000\nteam-a" {
		t.Fatalf("owner-less canonical changed: %q", base.Canonical())
	}
	sig := Sign(secret, withOwner)
	if err := Verify(secret, withOwner, sig, now); err != nil {
		t.Fatalf("verify owner claims: %v", err)
	}
	tampered := withOwner
	tampered.OwnerHuman = "someone-else"
	if err := Verify(secret, tampered, sig, now); err == nil {
		t.Fatal("owner identity must be verified as part of the signature")
	}
	invalid := withOwner
	invalid.OwnerHuman = "owner\nadmin"
	if err := invalid.Validate(); err == nil {
		t.Fatal("owner identity with a newline must be rejected")
	}
}
