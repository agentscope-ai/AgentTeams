package task

import "testing"

func aclFixture() *ProjectACLDetail {
	return &ProjectACLDetail{
		ProjectUID: "proj-1", OwnerType: "team", OwnerID: "owner-1", OwnerTeamID: "team-owner",
		ACLVersion: 3,
		Members:    []ACLMember{{PrincipalUID: "alice", Role: "admin"}, {PrincipalUID: "bob", Role: "viewer"}},
		Teams:      []ACLTeam{{TeamUID: "team-a", AccessMode: "rw"}, {TeamUID: "team-b", AccessMode: "ro", WorkspaceScope: "shared"}},
	}
}

func TestACLETagUsesVersion(t *testing.T) {
	a := aclFixture()
	if got, want := a.ACLETag(), "acl-3"; got != want {
		t.Fatalf("ACLETag = %q, want %q", got, want)
	}
	next := aclFixture()
	next.ACLVersion = 4
	if a.ACLETag() == next.ACLETag() {
		t.Fatal("ACLETag must change when acl_version changes")
	}
}

func TestACLRequestMatchesNoopSemantics(t *testing.T) {
	before := aclFixture()
	same := ACLUpdate{
		Members: []ACLMember{{PrincipalUID: "bob", Role: "viewer"}, {PrincipalUID: "alice", Role: "admin"}},
		Teams:   []ACLTeam{{TeamUID: "team-b", AccessMode: "ro", WorkspaceScope: "shared"}, {TeamUID: "team-a", AccessMode: "rw"}},
	}
	if !aclRequestMatches(before, same) {
		t.Fatal("an equal ACL written in another order must be a no-op")
	}
	sameOwner := "team-owner"
	if !aclRequestMatches(before, ACLUpdate{Members: before.Members, Teams: before.Teams, OwnerTeamID: &sameOwner}) {
		t.Fatal("setting the same owner team must be a no-op")
	}
	changed := ACLUpdate{Members: []ACLMember{{PrincipalUID: "carol", Role: "member"}}, Teams: before.Teams}
	if aclRequestMatches(before, changed) {
		t.Fatal("a different member list must not be a no-op")
	}
	empty := ACLUpdate{Members: []ACLMember{}, Teams: []ACLTeam{}}
	if aclRequestMatches(before, empty) {
		t.Fatal("clearing the ACL must not be a no-op")
	}
}

func TestACLETagMatches(t *testing.T) {
	tag := aclFixture().ACLETag()
	if !aclETagMatches(tag, tag) {
		t.Fatal("same ETag must match")
	}
	if !aclETagMatches("*", tag) {
		t.Fatal("If-Match * must match an existing ACL")
	}
	if !aclETagMatches(`"`+tag+`"`, tag) {
		t.Fatal("quoted ETag must be accepted for lenient clients")
	}
	if aclETagMatches(`"deadbeef"`, tag) {
		t.Fatal("stale ETag must not match")
	}
	if aclETagMatches("", tag) {
		t.Fatal("empty If-Match must not match")
	}
}
