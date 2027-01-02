package service

import (
	"context"
	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"testing"
)

func TestTeamAssistantReusesRoomAcrossLeaderReplacement(t *testing.T) {
	m := newFakeTeamMatrix()
	m.tokenUsers["alice-token"] = "@alice:localhost"
	m.seedOwnedRoom("!assistant:localhost", "@alice:localhost")
	m.members["!assistant:localhost"] = []matrix.RoomMember{{UserID: "@alice:localhost", Membership: "join"}}
	m.powerStates = map[string]map[string]interface{}{"!assistant:localhost": {"users": map[string]interface{}{"@alice:localhost": 100.0}}}
	m.tokenUsers["first-token"] = "@first:localhost"
	m.tokenUsers["replacement-token"] = "@replacement:localhost"
	p := NewProvisioner(ProvisionerConfig{Matrix: m, AdminUser: "admin", Creds: fakeCredentialStore{
		"first": {MatrixToken: "first-token"}, "replacement": {MatrixToken: "replacement-token"},
	}})
	for _, leader := range []string{"first", "replacement"} {
		result, err := p.ProvisionTeamRooms(context.Background(), TeamRoomRequest{
			TeamName: "research", LeaderName: leader, LeaderDMRoomID: "!assistant:localhost",
			AdminSpec:           &v1.TeamAdminSpec{Name: "alice", MatrixUserID: "@alice:localhost"},
			TeamAdminActorToken: "alice-token", TeamAdminActorName: "alice",
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.LeaderDMRoomID != "!assistant:localhost" {
			t.Fatal("assistant room changed during handoff")
		}
	}
	for _, request := range m.createRooms {
		if request.IsDirect {
			t.Fatal("handoff created another private room")
		}
	}
	if len(m.roomNames) != 2 || m.roomNames[1].name != "research助手" {
		t.Fatal("room was not named after its Team")
	}
}

func TestTeamAssistantRejoinsBeforeRenamingBoundRoom(t *testing.T) {
	const room, admin, leader = "!assistant:localhost", "@alice:localhost", "@lead:localhost"
	m := newFakeTeamMatrix()
	m.requireInvite = true
	m.tokenUsers["admin-token"], m.tokenUsers["leader-token"] = admin, leader
	m.seedOwnedRoom("!team:localhost", admin)
	m.seedOwnedRoom(room, leader)
	m.powerStates = map[string]map[string]interface{}{room: {"users": map[string]interface{}{leader: 100.0, admin: 100.0}}}
	p := NewProvisioner(ProvisionerConfig{Matrix: m, AdminUser: "admin", Creds: fakeCredentialStore{"lead": {MatrixToken: "leader-token"}}})
	result, err := p.ProvisionTeamRooms(t.Context(), TeamRoomRequest{
		TeamName: "research", LeaderName: "lead", LeaderDMRoomID: room,
		LeaderDMRecipient: TeamAssistantRecipient(admin, "uid"), AdminUID: "uid",
		AdminSpec: &v1.TeamAdminSpec{Name: "alice", MatrixUserID: admin}, TeamAdminActorToken: "admin-token", TeamAdminActorName: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.LeaderDMRoomID != room || len(m.roomNames) != 1 || m.roomNames[0].token != "admin-token" || !m.hasMembership(room, admin) {
		t.Fatalf("bound room not restored: %+v names=%+v", result, m.roomNames)
	}
}

func TestTeamAssistantFallbackReinvitesLeaderUnlessBanned(t *testing.T) {
	const room, leader = "!assistant:localhost", "@lead:localhost"
	for _, banned := range []bool{false, true} {
		m := newFakeTeamMatrix()
		m.requireInvite = true
		m.tokenUsers["leader-token"] = leader
		m.seedOwnedRoom(room, m.adminUser)
		m.powerStates = map[string]map[string]interface{}{room: {"users": map[string]interface{}{m.adminUser: 100.0, leader: 100.0}}}
		if banned {
			m.members[room] = append(m.members[room], matrix.RoomMember{UserID: leader, Membership: "ban"})
		}
		p := NewProvisioner(ProvisionerConfig{Matrix: m, AdminUser: "admin", Creds: fakeCredentialStore{"lead": {MatrixToken: "leader-token"}}})
		result, err := p.ProvisionTeamRooms(t.Context(), TeamRoomRequest{TeamName: "research", LeaderName: "lead", LeaderDMRoomID: room})
		if banned {
			if err == nil || m.hasMembership(room, leader) || len(m.joins) != 1 {
				t.Fatal("banned Leader must stay out")
			}
			continue
		}
		if err != nil || result.LeaderDMRoomID != room || len(m.joins) != 2 || !m.hasMembership(room, leader) {
			t.Fatalf("fallback Leader failed to rejoin: %+v %v joins=%+v", result, err, m.joins)
		}
	}
}

func TestTeamAssistantChangesPrivateRoomWhenAdminChanges(t *testing.T) {
	m := newFakeTeamMatrix()
	m.tokenUsers["bob-token"] = "@bob:localhost"
	m.tokenUsers["leader-token"] = "@leader:localhost"
	p := NewProvisioner(ProvisionerConfig{Matrix: m, AdminUser: "admin", Creds: fakeCredentialStore{"leader": {MatrixToken: "leader-token"}}})
	result, err := p.ProvisionTeamRooms(context.Background(), TeamRoomRequest{
		TeamName: "research", LeaderName: "leader", LeaderDMRoomID: "!alice-private:localhost",
		LeaderDMRecipient: TeamAssistantRecipient("@alice:localhost", "alice-uid"), AdminUID: "bob-uid",
		AdminSpec: &v1.TeamAdminSpec{Name: "bob", MatrixUserID: "@bob:localhost"}, TeamAdminActorToken: "bob-token", TeamAdminActorName: "bob",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.LeaderDMRoomID == "!alice-private:localhost" {
		t.Fatal("new Admin inherited previous user's private history")
	}
	for _, invite := range m.tokenInvites {
		if invite.roomID == "!alice-private:localhost" && invite.userID == "@bob:localhost" {
			t.Fatal("new Admin invited into previous private conversation")
		}
	}
}
