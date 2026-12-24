package task

import "testing"

func TestEvaluateExternalAssistantInheritsOwnerProjectAccess(t *testing.T) {
	acl := &ProjectACL{
		Members: map[string]string{
			"h-owner-reviewer":   "reviewer",
			"h-owner-reader":     "reader",
			"h-owner-admin":      "admin",
			"h-owner-contrib":    "contributor",
			"ext-self-reader":    "reader",
			"ext-self-admin":     "admin",
			"worker-self-reader": "reader",
		},
		Teams: map[string]string{
			"team-rw": "rw", "team-ro": "ro",
			"owner-team-rw": "rw", "owner-team-ro": "ro",
		},
	}
	assistant := func(owner string, teams ...string) Caller {
		return Caller{ActorType: "external", ActorID: "assistant", OwnerHumanID: owner, Teams: teams}
	}
	cases := []struct {
		name string
		c    Caller
		want Access
	}{
		{"owner reviewer maps to write (never reviewer)", assistant("h-owner-reviewer"), AccessWrite},
		{"owner reader inherits read", assistant("h-owner-reader"), AccessRead},
		{"owner admin is capped at write", assistant("h-owner-admin"), AccessWrite},
		{"owner contributor inherits write", assistant("h-owner-contrib"), AccessWrite},
		{"owner with no grant inherits none", assistant("owner-with-nothing"), AccessNone},
		{"owner team rw grant gives write", assistant("h-owner-teamonly", "owner-team-rw"), AccessWrite},
		{"owner team ro grant gives read", assistant("h-owner-teamonly", "owner-team-ro"), AccessRead},
		{"on_behalf_of alone still grants nothing", Caller{ActorType: "external", ActorID: "assistant", OnBehalfOfID: "h-owner-admin"}, AccessNone},
		{"worker carries no signed owner and gets no inheritance", Caller{ActorType: "external", ActorID: "worker", Teams: []string{"team-rw"}}, AccessWrite},
		{"worker with no grants and no owner gets none", Caller{ActorType: "external", ActorID: "worker"}, AccessNone},
		{"external own team write is not lowered by owner reader", assistant("h-owner-reader", "team-rw"), AccessWrite},
		{"external own direct reader is raised by owner write", Caller{ActorType: "external", ActorID: "ext-self-reader", OwnerHumanID: "h-owner-contrib"}, AccessWrite},
		{"external own direct admin is capped at write", Caller{ActorType: "external", ActorID: "ext-self-admin", OwnerHumanID: "h-owner-none"}, AccessWrite},
		{"worker direct reader stays read", Caller{ActorType: "external", ActorID: "worker-self-reader", Teams: []string{"team-rw"}}, AccessRead},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Evaluate(acl, tc.c); got != tc.want {
				t.Fatalf("Evaluate = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEffectiveRoleExternalAssistantOwnerInheritance(t *testing.T) {
	acl := &ProjectACL{
		Members: map[string]string{
			"h-owner-admin":    "admin",
			"h-owner-reviewer": "reviewer",
			"h-owner-reader":   "reader",
		},
		Teams: map[string]string{"team-rw": "rw"},
	}
	cases := []struct {
		name string
		c    Caller
		want string
	}{
		{"owner admin maps to contributor", Caller{ActorType: "external", ActorID: "assistant", OwnerHumanID: "h-owner-admin"}, "contributor"},
		{"owner reviewer maps to contributor", Caller{ActorType: "external", ActorID: "assistant", OwnerHumanID: "h-owner-reviewer"}, "contributor"},
		{"owner reader maps to reader", Caller{ActorType: "external", ActorID: "assistant", OwnerHumanID: "h-owner-reader"}, "reader"},
		{"owner none maps to none", Caller{ActorType: "external", ActorID: "assistant", OwnerHumanID: "nobody"}, "none"},
		{"worker team rw maps to contributor", Caller{ActorType: "external", ActorID: "worker", Teams: []string{"team-rw"}}, "contributor"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectiveRole(acl, tc.c); got != tc.want {
				t.Fatalf("EffectiveRole = %q, want %q", got, tc.want)
			}
		})
	}
}
