package task

import (
	"errors"
	"testing"
)

func TestEvaluateProjectACLMatrix(t *testing.T) {
	acl := &ProjectACL{
		OwnerType: "human", OwnerID: "h-owner", OwnerTeamID: "team-owner",
		Members: map[string]string{
			"h-owner": "owner", "h-admin": "admin", "h-rev": "reviewer",
			"h-contrib": "contributor", "h-reader": "reader",
			"h-legacy-member": "member", "h-legacy-viewer": "viewer",
			"h-direct-reader": "reader", "h-direct-writer": "contributor",
		},
		Teams: map[string]string{
			"team-owner": "rw", "team-rw": "rw", "team-ro": "ro",
			"team-owner-ro": "ro",
		},
	}
	cases := []struct {
		name string
		c    Caller
		want Access
	}{
		{"system/admin bypass", Caller{ActorType: "system", ActorID: "svc"}, AccessAdmin},
		{"owner member", Caller{ActorType: "human", ActorID: "h-owner"}, AccessAdmin},
		{"admin member", Caller{ActorType: "human", ActorID: "h-admin"}, AccessAdmin},
		{"reviewer is write", Caller{ActorType: "human", ActorID: "h-rev"}, AccessWrite},
		{"contributor is write", Caller{ActorType: "human", ActorID: "h-contrib"}, AccessWrite},
		{"reader is read", Caller{ActorType: "human", ActorID: "h-reader"}, AccessRead},
		{"legacy member maps to contributor", Caller{ActorType: "human", ActorID: "h-legacy-member"}, AccessWrite},
		{"legacy viewer maps to reader", Caller{ActorType: "human", ActorID: "h-legacy-viewer"}, AccessRead},
		{"team rw is contributor (not admin)", Caller{ActorType: "worker", ActorID: "w-rw", TeamUID: "team-rw"}, AccessWrite},
		{"team ro is reader", Caller{ActorType: "worker", ActorID: "w-ro", TeamUID: "team-ro"}, AccessRead},
		{"owner team rw is contributor", Caller{ActorType: "worker", ActorID: "w-owner", TeamUID: "team-owner"}, AccessWrite},
		{"owner team ro is reader", Caller{ActorType: "worker", ActorID: "w-owner-ro", TeamUID: "team-owner-ro"}, AccessRead},
		{"direct reader lowers team rw", Caller{ActorType: "human", ActorID: "h-direct-reader", TeamUID: "team-rw"}, AccessRead},
		{"direct contributor raises team ro", Caller{ActorType: "human", ActorID: "h-direct-writer", TeamUID: "team-ro"}, AccessWrite},
		{"on_behalf owner is audit-only", Caller{ActorType: "manager", ActorID: "mgr", OnBehalfOfID: "h-owner"}, AccessNone},
		{"manager without a grant is none", Caller{ActorType: "manager", ActorID: "mgr"}, AccessNone},
		{"team leader uses team grant", Caller{ActorType: "team-leader", ActorID: "lead", TeamUID: "team-rw"}, AccessWrite},
		{"worker uses team grant", Caller{ActorType: "worker", ActorID: "w", TeamUID: "team-ro"}, AccessRead},
		{"external agent on_behalf is audit-only", Caller{ActorType: "external-agent", ActorID: "ext", OnBehalfOfID: "h-owner"}, AccessNone},
		{"external agent direct reader row", Caller{ActorType: "external-agent", ActorID: "h-reader"}, AccessRead},
		{"owner_id alone is not a grant", Caller{ActorType: "human", ActorID: "h-owner-2"}, AccessNone},
		{"foreign team", Caller{ActorType: "worker", ActorID: "w-x", TeamUID: "team-x"}, AccessNone},
		{"stranger", Caller{ActorType: "human", ActorID: "stranger"}, AccessNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Evaluate(acl, tc.c); got != tc.want {
				t.Fatalf("Evaluate = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEvaluateOwnerIDWithoutMemberRowIsNotAdmin(t *testing.T) {
	// projects.owner_id is display/legacy metadata; only project_members
	// grants access (nonmember -> none).
	acl := &ProjectACL{OwnerType: "human", OwnerID: "h-owner", OwnerTeamID: "team-owner", Members: map[string]string{}, Teams: map[string]string{}}
	if got := Evaluate(acl, Caller{ActorType: "human", ActorID: "h-owner"}); got != AccessNone {
		t.Fatalf("owner_id shortcut returned %v, want none", got)
	}
	if got := Evaluate(acl, Caller{ActorType: "worker", ActorID: "w", TeamUID: "team-owner"}); got != AccessNone {
		t.Fatalf("implicit owner-team returned %v, want none", got)
	}
}

func TestEffectiveRoleAndAccessErrorSemantics(t *testing.T) {
	acl := &ProjectACL{Members: map[string]string{"h-rev": "reviewer", "h-read": "reader"}, Teams: map[string]string{"team-rw": "rw", "team-ro": "ro"}}
	if got := EffectiveRole(acl, Caller{ActorType: "human", ActorID: "h-rev"}); got != "reviewer" {
		t.Fatalf("role = %q, want reviewer", got)
	}
	if got := EffectiveRole(acl, Caller{ActorType: "worker", ActorID: "w", TeamUID: "team-rw"}); got != "contributor" {
		t.Fatalf("team role = %q, want contributor", got)
	}
	e := &ACLEvaluator{}
	reader := Caller{ActorType: "human", ActorID: "h-read"}
	if err := e.authorizeACL(acl, reader, false); err != nil {
		t.Fatalf("reader read: %v", err)
	}
	if err := e.authorizeACL(acl, reader, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("reader write err = %v, want ErrForbidden", err)
	}
	if err := e.authorizeACL(acl, Caller{ActorType: "human", ActorID: "nobody"}, false); !errors.Is(err, ErrACLHidden) {
		t.Fatalf("nonmember read err = %v, want hidden ErrACLHidden", err)
	}
	if err := e.authorizeACL(acl, Caller{ActorType: "human", ActorID: "nobody"}, true); !errors.Is(err, ErrACLHidden) {
		t.Fatalf("nonmember write err = %v, want hidden ErrACLHidden", err)
	}
	if err := e.authorizeACL(acl, Caller{ActorType: "system", ActorID: "svc"}, true); err != nil {
		t.Fatalf("system bypass: %v", err)
	}
}

func TestAuthorizeTaskNonMemberHides(t *testing.T) {
	// authorizeACL is shared by task/project checks: a denied read hides.
	acl := &ProjectACL{Members: map[string]string{"h-read": "reader"}, Teams: map[string]string{}}
	err := (&ACLEvaluator{}).authorizeACL(acl, Caller{ActorType: "human", ActorID: "h-not"}, false)
	if !errors.Is(err, ErrACLHidden) {
		t.Fatalf("err = %v", err)
	}
}

func TestExternalWorkerTeamGrantAndCap(t *testing.T) {
	acl := &ProjectACL{
		Members: map[string]string{
			"ext-admin-row": "admin", "ext-reader-row": "reader",
		},
		Teams: map[string]string{"team-rw": "rw", "team-ro": "ro"},
	}
	cases := []struct {
		name string
		c    Caller
		want Access
	}{
		{"external team rw is write", Caller{ActorType: "external", ActorID: "assistant", Teams: []string{"team-rw"}}, AccessWrite},
		{"external team ro is read", Caller{ActorType: "external", ActorID: "assistant", Teams: []string{"team-ro"}}, AccessRead},
		{"external other team hidden", Caller{ActorType: "external", ActorID: "assistant", Teams: []string{"team-x"}}, AccessNone},
		{"external direct admin row capped to write", Caller{ActorType: "external", ActorID: "ext-admin-row"}, AccessWrite},
		{"external direct reader row overrides team rw", Caller{ActorType: "external", ActorID: "ext-reader-row", Teams: []string{"team-rw"}}, AccessRead},
		{"external on_behalf only is not a grant", Caller{ActorType: "external", ActorID: "assistant", OnBehalfOfID: "h-owner"}, AccessNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Evaluate(acl, tc.c); got != tc.want {
				t.Fatalf("Evaluate = %v, want %v", got, tc.want)
			}
		})
	}
	if got := EffectiveRole(acl, Caller{ActorType: "external", ActorID: "ext-admin-row"}); got != "contributor" {
		t.Fatalf("external effective role = %q, want contributor (never admin)", got)
	}
	if got := EffectiveRole(acl, Caller{ActorType: "external", ActorID: "assistant", Teams: []string{"team-rw"}}); got != "contributor" {
		t.Fatalf("external team effective role = %q, want contributor", got)
	}
}
