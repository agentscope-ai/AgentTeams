package auth

import (
	"context"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func roleScopeWorkerTeam(name string, humans bool, roster ...string) *v1beta1.Team {
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.TeamSpec{TeamName: name},
	}
	if humans {
		team.Spec.HumanMembers = []v1beta1.TeamMemberSpec{{Name: "owner", Role: "coordinator"}}
	}
	for _, member := range roster {
		team.Spec.ExternalAgentMembers = append(team.Spec.ExternalAgentMembers, v1beta1.TeamExternalAgentRef{
			Name: member, Role: v1beta1.ExternalAgentRoleWorker,
		})
	}
	return team
}

func TestExternalAgentAuthenticatorWorkerRequiresRosterAndHumanTeam(t *testing.T) {
	owner := externalAuthHuman("alice", 2, "team-a")
	workerAgent := func() *v1beta1.ExternalAgent {
		agent := externalAuthAgent("worker-a", "", nil)
		agent.Spec.Role = v1beta1.ExternalAgentRoleWorker
		agent.Spec.Team = "team-a"
		agent.Spec.OwnerHuman = ""
		return agent
	}
	cases := []struct {
		name   string
		team   *v1beta1.Team
		substr string
	}{
		{"worker not in roster", roleScopeWorkerTeam("team-a", true), "not in team \"team-a\" externalAgentMembers roster"},
		{"worker team without humans", roleScopeWorkerTeam("team-a", false, "worker-a"), "has no human members"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := workerAgent()
			a, _ := newExternalAuthTest(t, owner, agent, tc.team)
			if _, err := a.Authenticate(context.Background(), extTestBindingToken); err == nil || !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("err = %v, want containing %q", err, tc.substr)
			}
		})
	}
	t.Run("worker team without spec.team", func(t *testing.T) {
		agent := workerAgent()
		agent.Spec.Team = ""
		a, _ := newExternalAuthTest(t, owner, agent, roleScopeWorkerTeam("team-a", true, "worker-a"))
		if _, err := a.Authenticate(context.Background(), extTestBindingToken); err == nil || !strings.Contains(err.Error(), "no team binding") {
			t.Fatalf("err = %v, want no team binding", err)
		}
	})
	t.Run("worker valid roster gets team scope", func(t *testing.T) {
		agent := workerAgent()
		a, _ := newExternalAuthTest(t, owner, agent, roleScopeWorkerTeam("team-a", true, "worker-a"))
		id, err := a.Authenticate(context.Background(), extTestBindingToken)
		if err != nil {
			t.Fatalf("authenticate: %v", err)
		}
		if len(id.Teams) != 1 || id.Teams[0] != "team-a" || id.OwnerHuman != "" {
			t.Fatalf("worker identity = %+v", id)
		}
	})
}

func TestExternalAgentAuthenticatorAssistantUsesOwnerTeamScope(t *testing.T) {
	owner := externalAuthHuman("alice", 2, "team-a", "team-b")
	agent := externalAuthAgent("assistant", "alice", []string{"team-b"})
	// A Team listing the assistant without the owner's membership does not
	// change the owner-derived scope.
	unrelated := roleScopeWorkerTeam("team-c", true, "assistant")
	a, _ := newExternalAuthTest(t, owner, agent, unrelated)
	id, err := a.Authenticate(context.Background(), extTestBindingToken)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if len(id.Teams) != 1 || id.Teams[0] != "team-b" || id.OwnerHuman != "alice" || id.OnBehalfOf != "alice" {
		t.Fatalf("assistant identity = %+v", id)
	}
}
