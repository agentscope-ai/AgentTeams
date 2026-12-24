package taskforge

import (
	"strings"
	"testing"
)

func TestClaimsExternalAgentRoleCanonicalAndValidate(t *testing.T) {
	c := Claims{
		ActorType: ActorExternal, ActorID: "sec-1", OnBehalfOf: "alice",
		OwnerHuman: "alice", ExternalAgentRole: "secretary",
		RequestID: "r", TraceID: "t", TokenJTI: "j", IssuedAt: 1,
	}
	if !strings.Contains(c.Canonical(), "\nea-role:secretary") {
		t.Fatalf("canonical missing ea-role: %q", c.Canonical())
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	// The role line is only appended when present: claims without it stay
	// byte-identical to the pre-R3 canonical.
	plain := c
	plain.OwnerHuman = ""
	plain.ExternalAgentRole = ""
	if strings.Contains(plain.Canonical(), "ea-role") {
		t.Fatalf("empty role added a canonical line: %q", plain.Canonical())
	}
	// Newline injection is rejected by Validate (role is signed input).
	bad := c
	bad.ExternalAgentRole = "secretary\nX-Evil: 1"
	if err := bad.Validate(); err == nil {
		t.Fatal("newline in ExternalAgentRole must fail Validate")
	}
}
