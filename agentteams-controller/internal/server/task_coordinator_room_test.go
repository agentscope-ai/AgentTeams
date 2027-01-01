package server

import (
	"context"
	"errors"
	"slices"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type coordinatorRoomMatrix struct {
	*leaderIntakeMatrix
	power                          float64
	reject                         bool
	lowThreshold                   bool
	writes                         int
	unsafe                         bool
	markers                        map[string]map[string]any
	failMark, failKick, loseInvite bool
}

func (m *coordinatorRoomMatrix) GetRoomState(ctx context.Context, room, kind, key, token string) (map[string]any, error) {
	if kind == taskManagedHuman {
		return m.markers[key], nil
	}
	if kind != "m.room.power_levels" {
		return m.leaderIntakeMatrix.GetRoomState(ctx, room, kind, key, token)
	}
	if m.lowThreshold {
		return map[string]any{"events": map[string]any{"m.room.message": float64(-1)}}, nil
	}
	return map[string]any{"invite": float64(100), "users": map[string]any{"@bob:test": m.power, "@lead:test": float64(100)}}, nil
}

func (m *coordinatorRoomMatrix) SetRoomState(ctx context.Context, room, kind, key string, content map[string]any, token string) error {
	if kind == taskManagedHuman {
		if m.failMark {
			return errors.New("marker unavailable")
		}
		if m.markers == nil {
			m.markers = map[string]map[string]any{}
		}
		m.markers[key] = content
		return nil
	}
	if kind != "m.room.power_levels" {
		return m.leaderIntakeMatrix.SetRoomState(ctx, room, kind, key, content, token)
	}
	m.writes++
	users := coordinationMap(content, "users")
	if m.reject || users["@lead:test"] != float64(100) || content["invite"] != float64(100) || users["@bob:test"] != -1 {
		return errors.New("power update rejected")
	}
	m.power = -1
	return nil
}

func (m *coordinatorRoomMatrix) InviteToRoomWithToken(ctx context.Context, room, id, token string) error {
	if id == "@bob:test" && m.power >= 0 {
		m.unsafe = true
	}
	if m.markers[managedHumanKey(id)]["userId"] != id {
		return errors.New("invite before marker")
	}
	err := m.leaderIntakeMatrix.InviteToRoomWithToken(ctx, room, id, token)
	if m.loseInvite {
		return errors.New("lost invite response")
	}
	return err
}

func TestCoordinatorRoomReadOnly(t *testing.T) {
	for _, mode := range []string{"continuous", "restored", "legacy", "alias"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			h := leaderIntakeInRoom(t, "!team:test")
			c := h.coordination
			mx := &coordinatorRoomMatrix{leaderIntakeMatrix: c.deps.MatrixClient.(*leaderIntakeMatrix)}
			c.deps.MatrixClient = mx
			var team v1.Team
			if err := h.client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "alpha"}, &team); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"bob", "other"} {
				person := coordinatorHuman(name)
				if err := h.client.Create(ctx, &person); err != nil {
					t.Fatal(err)
				}
			}
			grant := func(role string) {
				team.Spec.HumanMembers = []v1.TeamMemberSpec{{Name: "bob", Role: role}, {Name: "other", Role: "member"}}
				if err := h.client.Update(ctx, &team); err != nil {
					t.Fatal(err)
				}
			}
			grant("coordinator")
			if !c.coordinatorSource(ctx, &team, "!team:test", "@bob:test") {
				t.Fatal("missing initial grant")
			}
			if mode != "continuous" {
				grant("member")
			}
			main := map[string]any{"task_kind": "main", "task_id": "main", "team_id": "alpha", "assigned_to": "@lead:test", "requester": "@bob:test", "source_room_id": "!team:test", "task_origin": map[string]any{"authorization": "team_coordinator", "requester": "@bob:test", "room_id": "!team:test", "event_id": "$original", "leader_name": "lead-cr", "dispatch_agent": "lead-cr"}}
			plan := taskPlan{ActorName: "lead-cr"}
			room, err := c.ensureTaskPlanRoom(ctx, main, plan)
			if err != nil {
				t.Fatal(err)
			}
			main["room_id"] = room
			invited := func(id string) bool {
				for _, r := range mx.rooms {
					if slices.Contains(r.Invite, id) {
						return true
					}
				}
				return false
			}
			if len(mx.rooms) != 1 || invited("@bob:test") != (mode == "continuous") || invited("@other:test") {
				t.Fatal("incorrect initial membership")
			}
			for _, r := range mx.rooms {
				if !r.LockInvites || r.ReadOnlyUser != "@bob:test" {
					t.Fatal("missing read-only override at creation")
				}
			}
			mx.power = -1
			reconcile := func() error {
				if mode == "alias" {
					_, err := c.ensureTaskPlanRoom(ctx, main, plan)
					return err
				}
				c.syncCoordinatorRoom(ctx, main)
				return nil
			}
			if mode != "continuous" {
				grant("coordinator")
			}
			if mode == "legacy" || mode == "alias" {
				mx.power = 0
				mx.lowThreshold = true
				_ = reconcile()
				if mx.writes != 0 || invited("@bob:test") {
					t.Fatal("unsafe message threshold did not block invitation")
				}
				mx.lowThreshold = false
				mx.reject = true
				_ = reconcile()
				if mx.writes != 1 || invited("@bob:test") {
					t.Fatal("failed repair did not block invitation")
				}
				mx.reject = false
			}
			if err := reconcile(); err != nil {
				t.Fatal(err)
			}
			a, err := c.mainAudience(ctx, main)
			if err != nil || !a.allows("@bob:test", "bob") || a.allows("@other:test", "other") || !invited("@bob:test") || invited("@other:test") || mx.unsafe || mx.power >= 0 {
				t.Fatalf("unsafe membership or message power: %+v %v", a, err)
			}
			if (mode == "continuous" || mode == "restored") && mx.writes != 0 {
				t.Fatal("redundant power update")
			}
		})
	}
}

func (m *coordinatorRoomMatrix) KickFromRoomWithToken(_ context.Context, _, id, _, _ string) error {
	if m.failKick {
		return errors.New("kick unavailable")
	}
	for key, room := range m.rooms {
		room.Invite = slices.DeleteFunc(room.Invite, func(user string) bool { return user == id })
		m.rooms[key] = room
	}
	delete(m.joined, id)
	return nil
}

func TestCoordinatorRoomAdminRotation(t *testing.T) {
	for _, mode := range []string{"same-joined", "same-pending", "changed-joined", "changed-pending", "retry"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			h := leaderIntakeInRoom(t, "!team:test")
			c := h.coordination
			mx := &coordinatorRoomMatrix{leaderIntakeMatrix: c.deps.MatrixClient.(*leaderIntakeMatrix), power: -1}
			c.deps.MatrixClient = mx
			var team v1.Team
			if err := h.client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "alpha"}, &team); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"bob", "a", "b", "c"} {
				person := coordinatorHuman(name)
				if err := h.client.Create(ctx, &person); err != nil {
					t.Fatal(err)
				}
			}
			team.Spec.HumanMembers = []v1.TeamMemberSpec{{Name: "bob", Role: "coordinator"}}
			admin := func(name string) {
				team.Spec.Admin = &v1.TeamAdminSpec{Name: name, MatrixUserID: "@" + name + ":test"}
				if err := h.client.Update(ctx, &team); err != nil {
					t.Fatal(err)
				}
			}
			admin("a")
			main := map[string]any{"task_kind": "main", "task_id": "main", "team_id": "alpha", "assigned_to": "@lead:test", "requester": "@bob:test", "source_room_id": "!team:test", "task_origin": map[string]any{"authorization": "team_coordinator", "requester": "@bob:test", "room_id": "!team:test", "event_id": "$original", "leader_name": "lead-cr", "dispatch_agent": "lead-cr"}}
			plan := taskPlan{ActorName: "lead-cr", ID: "plan1"}
			room, err := c.ensureTaskPlanRoom(ctx, main, plan)
			if err != nil {
				t.Fatal(err)
			}
			main["room_id"] = room
			for key, r := range mx.rooms {
				r.Invite = append(r.Invite, "@worker:test")
				mx.rooms[key] = r
			}
			inRoom := func(id string) bool {
				for _, r := range mx.rooms {
					if slices.Contains(r.Invite, id) {
						return true
					}
				}
				return false
			}
			admin("b")
			if mode == "changed-joined" || mode == "changed-pending" {
				plan.ID = "plan2"
			}
			if mode == "retry" {
				mx.failMark = true
				if _, err := c.ensureTaskPlanRoom(ctx, main, plan); err == nil || inRoom("@b:test") {
					t.Fatal("invited before durable marker")
				}
				mx.failMark = false
				mx.loseInvite = true
			}
			_, err = c.ensureTaskPlanRoom(ctx, main, plan)
			if (err != nil) != mx.loseInvite || inRoom("@a:test") || !inRoom("@b:test") {
				t.Fatalf("first rotation: %v", err)
			}
			mx.loseInvite = false
			if mode == "same-pending" || mode == "changed-pending" {
				delete(mx.joined, "@b:test")
			} else if mode != "retry" && !mx.joined["@b:test"] {
				t.Fatal("expected joined B")
			}
			admin("c")
			if mode == "retry" {
				// Simulate a concurrent stale metadata write after B's invite.
				for _, r := range mx.rooms {
					meta := r.InitialState[0].Content
					delete(meta, "teamAdmin")
					delete(meta, "humanMembers")
				}
				mx.failKick = true
				c.syncCoordinatorRoom(ctx, main)
				if !inRoom("@b:test") || inRoom("@c:test") {
					t.Fatal("advanced despite failed kick")
				}
				mx.failKick = false
			}
			c.syncCoordinatorRoom(ctx, main)
			if inRoom("@a:test") || inRoom("@b:test") || !inRoom("@c:test") || !inRoom("@bob:test") || !inRoom("@worker:test") {
				t.Fatal("incorrect audience after rotation")
			}
		})
	}
}
