package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const extTestBindingToken = "bt-0123456789abcdef"

func extTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newExternalAuthTest(t *testing.T, objs ...client.Object) (*ExternalAgentTokenAuthenticator, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return NewExternalAgentTokenAuthenticator(k8s, "default"), k8s
}

func externalAuthHuman(name string, level int, teams ...string) *v1beta1.Human {
	return &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.HumanSpec{Username: name, PermissionLevel: level, AccessibleTeams: teams},
	}
}

func externalAuthAgent(name, owner string, delegated []string) *v1beta1.ExternalAgent {
	return &v1beta1.ExternalAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1beta1.ExternalAgentSpec{
			Name:           name,
			Type:           v1beta1.ExternalAgentTypeExternal,
			Team:           "team-a",
			Role:           v1beta1.ExternalAgentRoleAssistant,
			OwnerHuman:     owner,
			DelegatedTeams: delegated,
			MatrixHandle:   name,
		},
		Status: v1beta1.ExternalAgentStatus{
			Status:           v1beta1.ExternalAgentStatusBound,
			MatrixUserID:     "@" + name + ":matrix.local",
			BindingTokenHash: extTokenHash(extTestBindingToken),
			BindingExpiresAt: "2099-01-01T00:00:00Z",
		},
	}
}

func TestExternalAgentAuthenticatorOwnerDelegatedScope(t *testing.T) {
	owner := externalAuthHuman("alice", 2, "team-a", "team-b")
	agent := externalAuthAgent("assistant", "alice", []string{"team-b"})
	a, _ := newExternalAuthTest(t, owner, agent)

	id, err := a.Authenticate(context.Background(), extTestBindingToken)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if id.Role != RoleExternalAgent {
		t.Fatalf("role = %q, want %q", id.Role, RoleExternalAgent)
	}
	if id.Username != "assistant" || id.MatrixUserID != "@assistant:matrix.local" {
		t.Fatalf("identity = %+v", id)
	}
	if id.OwnerHuman != "alice" || id.OnBehalfOf != "alice" {
		t.Fatalf("owner/on_behalf_of = %q/%q, want alice", id.OwnerHuman, id.OnBehalfOf)
	}
	if id.HumanPermissionLevel != 0 {
		t.Fatalf("HumanPermissionLevel = %d, delegated agent must not carry human level", id.HumanPermissionLevel)
	}
	if len(id.Teams) != 1 || id.Teams[0] != "team-b" {
		t.Fatalf("teams = %v, want delegated subset [team-b]", id.Teams)
	}
}

func TestExternalAgentAuthenticatorScopeNeverExceedsOwner(t *testing.T) {
	owner := externalAuthHuman("alice", 2, "team-a")
	agent := externalAuthAgent("assistant", "alice", []string{"team-a", "team-b"})
	a, _ := newExternalAuthTest(t, owner, agent)
	id, err := a.Authenticate(context.Background(), extTestBindingToken)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if len(id.Teams) != 1 || id.Teams[0] != "team-a" {
		t.Fatalf("teams = %v, want owner intersection [team-a]", id.Teams)
	}
}

func TestExternalAgentAuthenticatorEmptyDelegationInheritsOwnerScope(t *testing.T) {
	owner := externalAuthHuman("alice", 2, "team-b", "team-a")
	agent := externalAuthAgent("assistant", "alice", nil)
	a, _ := newExternalAuthTest(t, owner, agent)
	id, err := a.Authenticate(context.Background(), extTestBindingToken)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	sort.Strings(id.Teams)
	if len(id.Teams) != 2 || id.Teams[0] != "team-a" || id.Teams[1] != "team-b" {
		t.Fatalf("teams = %v, want owner teams [team-a team-b]", id.Teams)
	}
}

func TestExternalAgentAuthenticatorL1OwnerGetsAllTeams(t *testing.T) {
	owner := externalAuthHuman("root", 1)
	agent := externalAuthAgent("assistant", "root", nil)
	tm := func(name string) *v1beta1.Team {
		return &v1beta1.Team{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
	}
	a, _ := newExternalAuthTest(t, owner, agent, tm("team-a"), tm("team-b"), tm("team-c"))
	id, err := a.Authenticate(context.Background(), extTestBindingToken)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if len(id.Teams) != 3 || id.Teams[0] != "team-a" || id.Teams[2] != "team-c" {
		t.Fatalf("teams = %v, want all teams", id.Teams)
	}
}

func TestExternalAgentAuthenticatorRejectsInvalidBinding(t *testing.T) {
	validOwner := externalAuthHuman("alice", 2, "team-a")
	validAgent := externalAuthAgent("assistant", "alice", nil)
	cases := []struct {
		name   string
		token  string
		objs   []client.Object
		substr string
	}{
		{
			name:   "non binding token",
			token:  "matrix-access-token",
			objs:   []client.Object{validOwner, validAgent},
			substr: "not an external-agent binding token",
		},
		{
			name:   "unknown token",
			token:  "bt-unknown",
			objs:   []client.Object{validOwner, validAgent},
			substr: "invalid",
		},
		{
			name:  "unbound",
			token: extTestBindingToken,
			objs: []client.Object{validOwner, func() *v1beta1.ExternalAgent {
				a := externalAuthAgent("assistant", "alice", nil)
				a.Status.Status = v1beta1.ExternalAgentStatusUnbound
				return a
			}()},
			substr: "not bound",
		},
		{
			name:  "revoked",
			token: extTestBindingToken,
			objs: []client.Object{validOwner, func() *v1beta1.ExternalAgent {
				a := externalAuthAgent("assistant", "alice", nil)
				a.Status.Status = v1beta1.ExternalAgentStatusRevoked
				return a
			}()},
			substr: "not bound",
		},
		{
			name:  "expired",
			token: extTestBindingToken,
			objs: []client.Object{validOwner, func() *v1beta1.ExternalAgent {
				a := externalAuthAgent("assistant", "alice", nil)
				a.Status.BindingExpiresAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
				return a
			}()},
			substr: "expired",
		},
		{
			name:  "missing owner human",
			token: extTestBindingToken,
			objs: []client.Object{func() *v1beta1.ExternalAgent {
				a := externalAuthAgent("assistant", "ghost", nil)
				return a
			}()},
			substr: "owner human",
		},
		{
			name:  "worker scoped owner",
			token: extTestBindingToken,
			objs: []client.Object{
				externalAuthHuman("worker-owner", 3),
				externalAuthAgent("assistant", "worker-owner", nil),
			},
			substr: "unsupported permissionLevel 3",
		},
		{
			name:  "no owner binding",
			token: extTestBindingToken,
			objs: []client.Object{
				validOwner,
				externalAuthAgent("assistant", "", nil),
			},
			substr: "no ownerHuman binding",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newExternalAuthTest(t, tc.objs...)
			_, err := a.Authenticate(context.Background(), tc.token)
			if err == nil || !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("err = %v, want containing %q", err, tc.substr)
			}
		})
	}
}

func TestCREnricherSkipsExternalAgentIdentity(t *testing.T) {
	worker := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "assistant", Namespace: "default"}}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
		Spec: v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{
			{Name: "assistant", Role: "team_leader"},
		}},
	}
	a, k8s := newExternalAuthTest(t, worker, team)
	id, err := a.Authenticate(context.Background(), extTestBindingToken)
	if err == nil {
		t.Fatalf("expected missing owner failure, got identity %+v", id)
	}
	// Authenticate a valid identity and enrich it; the Worker CR with the
	// same name must not turn it into a team-leader.
	owner := externalAuthHuman("alice", 2, "team-a")
	agent := externalAuthAgent("assistant", "alice", nil)
	if err := k8s.Create(context.Background(), owner); err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if err := k8s.Create(context.Background(), agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	identity, err := a.Authenticate(context.Background(), extTestBindingToken)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	enricher := NewCREnricher(k8s, "default")
	if err := enricher.EnrichIdentity(context.Background(), identity); err != nil {
		t.Fatalf("enrich: %v", err)
	}
	if identity.Role != RoleExternalAgent || identity.Team != "" || identity.WorkerName != "assistant" {
		t.Fatalf("enriched external identity = %+v, must stay external-agent", identity)
	}
}

func TestExternalAgentBothVoiceSlotsAreWorkerCapable(t *testing.T) {
	for _, role := range []string{v1beta1.ExternalAgentRoleWorker, v1beta1.ExternalAgentRoleAssistant} {
		t.Run(role, func(t *testing.T) {
			owner := externalAuthHuman("alice", 2, "team-a")
			agent := externalAuthAgent("assistant", "alice", nil)
			agent.Spec.Role = role
			objs := []client.Object{owner, agent}
			if role == v1beta1.ExternalAgentRoleWorker {
				objs = append(objs, &v1beta1.Team{
					ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
					Spec: v1beta1.TeamSpec{
						TeamName:     "team-a",
						HumanMembers: []v1beta1.TeamMemberSpec{{Name: "alice", Role: "coordinator"}},
						ExternalAgentMembers: []v1beta1.TeamExternalAgentRef{
							{Name: "assistant", Role: v1beta1.ExternalAgentRoleWorker},
						},
					},
				})
			}
			a, _ := newExternalAuthTest(t, objs...)
			id, err := a.Authenticate(context.Background(), extTestBindingToken)
			if err != nil {
				t.Fatalf("authenticate: %v", err)
			}
			if id.Role != RoleExternalAgent || id.ExternalAgentRole != role {
				t.Fatalf("identity role = %q/%q, want external-agent/%s", id.Role, id.ExternalAgentRole, role)
			}
			if !id.IsWorkerCapable() {
				t.Fatalf("role %q must be worker-capable", role)
			}
			if id.HumanPermissionLevel != 0 {
				t.Fatalf("external identity must not carry human authority")
			}
			if role == v1beta1.ExternalAgentRoleWorker {
				if len(id.Teams) != 1 || id.Teams[0] != "team-a" {
					t.Fatalf("worker teams = %v, want authoritative team [team-a]", id.Teams)
				}
				if id.OwnerHuman != "" || id.OnBehalfOf != "team-a" {
					t.Fatalf("worker owner/on_behalf_of = %q/%q, want empty/team-a", id.OwnerHuman, id.OnBehalfOf)
				}
			}
		})
	}
	// Legacy CR without a role keeps the worker interpretation.
	owner := externalAuthHuman("alice", 2, "team-a")
	agent := externalAuthAgent("assistant", "alice", nil)
	agent.Spec.Role = ""
	legacyTeam := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			TeamName: "team-a",
			Admin:    &v1beta1.TeamAdminSpec{Name: "alice"},
			ExternalAgentMembers: []v1beta1.TeamExternalAgentRef{
				{Name: "assistant", Role: v1beta1.ExternalAgentRoleWorker},
			},
		},
	}
	a, _ := newExternalAuthTest(t, owner, agent, legacyTeam)
	id, err := a.Authenticate(context.Background(), extTestBindingToken)
	if err != nil || id.ExternalAgentRole != v1beta1.ExternalAgentRoleWorker || !id.IsWorkerCapable() {
		t.Fatalf("default role identity = %+v err=%v", id, err)
	}
	if len(id.Teams) != 1 || id.Teams[0] != "team-a" {
		t.Fatalf("legacy worker teams = %v, want [team-a]", id.Teams)
	}
}
