package task

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestValidateExternalAgentRoleClaims(t *testing.T) {
	cases := []struct {
		role, owner string
		ok          bool
	}{
		{"", "", true}, // pre-R3 claims
		{"worker", "", true},
		{"worker", "alice", false}, // worker never carries an owner grant
		{"secretary", "alice", true},
		{"secretary", "", false}, // secretary must carry its owner
		{"consultant", "alice", false},
		{"observer", "", false},
	}
	for _, tc := range cases {
		err := validateExternalAgentRoleClaims(tc.role, tc.owner)
		if (err == nil) != tc.ok {
			t.Errorf("validate(%q, %q) err = %v, want ok=%v", tc.role, tc.owner, err, tc.ok)
		}
	}
}

func TestClaimsCanonicalExternalAgentRole(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	headers := http.Header{}
	headers.Set("X-Atf-Actor-Type", "external")
	headers.Set("X-Atf-Actor", "sec-1")
	headers.Set("X-Atf-On-Behalf-Of", "alice")
	headers.Set("X-Atf-Owner-Human", "alice")
	headers.Set("X-Atf-External-Agent-Role", "secretary")
	headers.Set("X-Request-Id", "r")
	headers.Set("X-Trace-Id", "t")
	headers.Set("X-Atf-Issued-At", strconv.FormatInt(now.Unix(), 10))

	c := Claims{
		ActorType: "external", ActorID: "sec-1", OnBehalfOf: "alice",
		OwnerHuman: "alice", ExternalAgentRole: "secretary",
		RequestID: "r", TraceID: "t", IssuedAt: now.Unix(),
	}
	if !strings.Contains(c.Canonical(), "\nea-role:secretary") {
		t.Fatalf("canonical missing ea-role: %q", c.Canonical())
	}
	headers.Set("X-Atf-Signature", Sign("secret", c))
	got, err := ClaimsFromHeader("secret", now, headers)
	if err != nil {
		t.Fatalf("ClaimsFromHeader: %v", err)
	}
	if got.ExternalAgentRole != "secretary" || got.OwnerHuman != "alice" {
		t.Fatalf("parsed role/owner = %q/%q", got.ExternalAgentRole, got.OwnerHuman)
	}
	// A secretary claim without its owner is rejected server-side even with a
	// valid signature over the inconsistent shape.
	bad := c
	bad.OwnerHuman = ""
	headers.Del("X-Atf-Owner-Human")
	headers.Set("X-Atf-Signature", Sign("secret", bad))
	if _, err := ClaimsFromHeader("secret", now, headers); err == nil {
		t.Fatal("secretary claim without ownerHuman must be rejected")
	}

	// v1 claims carry the same canonical line.
	v1 := ClaimsV1{
		Audience: "agentteams-service", ActorType: "external", ActorID: "sec-1",
		OwnerHuman: "alice", ExternalAgentRole: "secretary", IssuedAt: now.Unix(),
	}
	if !strings.Contains(v1.Canonical(), "\nea-role:secretary") {
		t.Fatalf("v1 canonical missing ea-role: %q", v1.Canonical())
	}
}
