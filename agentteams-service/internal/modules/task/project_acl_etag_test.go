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

func TestACLETagDeterministicAndOrderIndependent(t *testing.T) {
	a := aclFixture()
	b := aclFixture()
	b.Members = []ACLMember{{PrincipalUID: "bob", Role: "viewer"}, {PrincipalUID: "alice", Role: "admin"}}
	b.Teams = []ACLTeam{{TeamUID: "team-b", AccessMode: "ro", WorkspaceScope: "shared"}, {TeamUID: "team-a", AccessMode: "rw"}}
	if a.ACLETag() != b.ACLETag() {
		t.Fatalf("ACLETag must not depend on list order: %s != %s", a.ACLETag(), b.ACLETag())
	}
	if tag := a.ACLETag(); len(tag) != 2+64 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		t.Fatalf("ACLETag must be a quoted sha256 hex string: %s", tag)
	}
}

func TestACLETagChangesWithContent(t *testing.T) {
	base := aclFixture()
	other := aclFixture()
	other.Members[0].Role = "owner"
	if base.ACLETag() == other.ACLETag() {
		t.Fatal("ACLETag must change when a member role changes")
	}
	other = aclFixture()
	other.OwnerTeamID = "team-other"
	if base.ACLETag() == other.ACLETag() {
		t.Fatal("ACLETag must change when the owner team changes")
	}
	other = aclFixture()
	other.Teams = append(other.Teams, ACLTeam{TeamUID: "team-c", AccessMode: "rw"})
	if base.ACLETag() == other.ACLETag() {
		t.Fatal("ACLETag must change when a team is added")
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
	if !aclETagMatches(tag[1:len(tag)-1], tag) {
		t.Fatal("unquoted ETag must be accepted for lenient clients")
	}
	if aclETagMatches(`"deadbeef"`, tag) {
		t.Fatal("stale ETag must not match")
	}
	if aclETagMatches("", tag) {
		t.Fatal("empty If-Match must not match")
	}
}
