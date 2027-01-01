package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Room identity lives in the existing Matrix alias mechanism. An interrupted
// create before Task persistence resolves the same room and checks its owner.
func (h *CoordinationHandler) ensureTaskPlanRoom(ctx context.Context, main map[string]any, plan taskPlan) (string, error) {
	if h.deps.MatrixClient == nil || h.deps.Provisioner == nil {
		return "", fmt.Errorf("task room service unavailable")
	}
	leader, err := h.worker(ctx, plan.ActorName)
	if err != nil {
		return "", err
	}
	team, err := h.memberTeam(ctx, leader.Name, "team_leader", coordinationString(main, "team_id"))
	if err != nil {
		return "", err
	}
	token, err := h.deps.Provisioner.AgentMatrixToken(ctx, "worker", leader.Name)
	if err != nil || token == "" {
		return "", fmt.Errorf("task room creator unavailable")
	}
	inviteSet := map[string]bool{}
	workerIDs := map[string]bool{}
	workers := []map[string]any{}
	for _, node := range plan.Request.Nodes {
		worker, err := h.worker(ctx, node.AssignedTo)
		if err != nil {
			return "", err
		}
		if _, err := h.memberTeam(ctx, worker.Name, "worker", team.Name); err != nil {
			return "", err
		}
		if !strings.HasPrefix(worker.Status.MatrixUserID, "@") {
			return "", fmt.Errorf("task room member unavailable")
		}
		if !inviteSet[worker.Status.MatrixUserID] {
			inviteSet[worker.Status.MatrixUserID] = true
			workerIDs[worker.Status.MatrixUserID] = true
			workers = append(workers, map[string]any{"userId": worker.Status.MatrixUserID, "workerName": worker.Spec.EffectiveWorkerName(worker.Name)})
		}
	}
	var humans v1beta1.HumanList
	var reader client.Reader = h.deps.Client
	if h.deps.APIReader != nil {
		reader = h.deps.APIReader
	}
	if reader.List(ctx, &humans, client.InNamespace(h.deps.Namespace)) != nil {
		return "", fmt.Errorf("task room Humans unavailable")
	}
	joinedTeam, err := h.joinedTeamHumans(ctx, team, token)
	if err != nil {
		return "", err
	}
	requester := taskRoomRequester(main)
	var audience *taskAudience
	var readOnlyUser string
	if coordinatorTask(main) {
		a, err := h.mainAudience(ctx, main)
		if err != nil {
			return "", err
		}
		audience = &a
		// Reserve the restriction even when the requester cannot be invited yet.
		readOnlyUser = requester
	}
	humanMeta := []map[string]any{}
	for _, human := range humans.Items {
		if !h.roomHumanAllowed(team, &human, joinedTeam, requester, audience) {
			continue
		}
		inviteSet[human.Status.MatrixUserID] = true
		humanMeta = append(humanMeta, map[string]any{"userId": human.Status.MatrixUserID, "name": human.Name})
	}
	meta := map[string]any{"schemaVersion": 1, "roomKind": "task_room", "lifecycle": "ephemeral", "createdBy": "teamharness",
		"taskId": main["task_id"], "planId": plan.ID, "teamName": team.Spec.EffectiveTeamName(team.Name),
		"leaderWorker":  map[string]any{"userId": leader.Status.MatrixUserID, "workerName": leader.Spec.EffectiveWorkerName(leader.Name)},
		"workerMembers": workers, "humanMembers": humanMeta}
	powers := map[string]int{leader.Status.MatrixUserID: 100}
	admin, adminName := "", ""
	explicitAdmin := team.Spec.Admin != nil && (team.Spec.Admin.Name != "" || team.Spec.Admin.MatrixUserID != "")
	if audience != nil {
		admin = audience.admin
		adminName = audience.names[admin]
		explicitAdmin = true
	} else if explicitAdmin {
		adminName, admin = team.Spec.Admin.Name, team.Spec.Admin.MatrixUserID
		if admin == "" {
			admin = h.deps.Provisioner.MatrixUserID(adminName)
		}
	} else if h.deps.MatrixConfig.AdminUser != "" {
		adminName = h.deps.MatrixConfig.AdminUser
		admin = h.deps.Provisioner.MatrixUserID(adminName)
	}
	if admin != "" {
		inviteSet[admin], powers[admin] = true, 100
		if audience != nil {
			// Only the Leader can manage membership after an admin change.
			delete(powers, admin)
		}
		meta["teamAdmin"] = map[string]any{"userId": admin, "name": adminName}
	}
	delete(inviteSet, leader.Status.MatrixUserID)
	invite := []string{}
	for id := range inviteSet {
		invite = append(invite, id)
	}
	sort.Strings(invite)
	identity := sha256.Sum256([]byte(h.deps.Namespace + "\x00" + team.Name + "\x00" + coordinationString(main, "task_id")))
	room, err := h.deps.MatrixClient.CreateRoom(ctx, matrix.CreateRoomRequest{Name: "TASK：" + coordinationString(main, "task_id"), Topic: "Task " + coordinationString(main, "task_id"), CreatorToken: token, LockInvites: audience != nil, ReadOnlyUser: readOnlyUser,
		Invite: invite, PowerLevels: powers, RoomAliasName: "at-task-" + hex.EncodeToString(identity[:16]), InitialState: []matrix.StateEvent{{Type: "room.meta", Content: meta}}})
	if err != nil || room == nil || !strings.HasPrefix(room.RoomID, "!") {
		return "", fmt.Errorf("task room creation unavailable")
	}
	actual, err := h.deps.MatrixClient.GetRoomState(ctx, room.RoomID, "room.meta", "", token)
	if err != nil || actual["taskId"] != main["task_id"] || actual["teamName"] != team.Spec.EffectiveTeamName(team.Name) || coordinationString(coordinationMap(actual, "leaderWorker"), "userId") != leader.Status.MatrixUserID {
		return "", fmt.Errorf("task room ownership does not match the saved plan")
	}
	if bound := coordinationString(main, "room_id"); bound != "" && bound != room.RoomID {
		return "", fmt.Errorf("task room identity changed")
	}
	// The room is owned by the immutable Task, before it has a plan. Bind the
	// saved plan and its members in place; never create a second planning room.
	if actual["planId"] != plan.ID {
		if !strings.HasPrefix(coordinationString(main, "room_id"), "!") || plan.ID == "" {
			return "", fmt.Errorf("task room plan changed")
		}
		// Preserve cleanup targets until the common reconciliation below.
		if audience != nil {
			meta["humanMembers"] = actual["humanMembers"]
			meta["teamAdmin"] = actual["teamAdmin"]
			actual = meta
		}
		if err := h.deps.MatrixClient.SetRoomState(ctx, room.RoomID, "room.meta", "", meta, token); err != nil {
			return "", err
		}
	}
	if audience != nil {
		if !room.Created {
			if err := h.reconcileCoordinatorRoom(ctx, main, room.RoomID, token, actual, *audience); err != nil {
				return "", err
			}
		}
		// Shared rooms never bypass managed invitation tracking below.
		invite = nil
	}
	members, err := h.deps.MatrixClient.ListRoomMembersWithToken(ctx, room.RoomID, token)
	if err != nil {
		return "", err
	}
	membership := map[string]string{}
	for _, member := range members {
		membership[member.UserID] = member.Membership
	}
	// Worker invitations and joins are checked individually by
	// ensureTaskPlanWorkerInRoom before each assignment enters the outbox.
	for _, id := range invite {
		if workerIDs[id] || membership[id] == "join" || membership[id] == "invite" {
			continue
		}
		if membership[id] == "ban" {
			return "", fmt.Errorf("task room member is banned")
		}
		if err := h.deps.MatrixClient.InviteToRoomWithToken(ctx, room.RoomID, id, token); err != nil {
			return "", err
		}
		membership[id] = "invite"
	}
	if !explicitAdmin && admin != "" && membership[admin] != "join" {
		password, err := h.deps.MatrixConfig.CurrentAdminPassword(ctx)
		if err != nil {
			return "", fmt.Errorf("task room administrator credential unavailable: %w", err)
		}
		adminToken, err := h.deps.Provisioner.LoginAsHuman(ctx, adminName, password)
		if err != nil || adminToken == "" || h.deps.Provisioner.JoinRoomAs(ctx, room.RoomID, adminToken) != nil {
			return "", fmt.Errorf("task room administrator membership pending")
		}
		membership[admin] = "join"
	}
	invited := map[string]bool{}
	for id, state := range membership {
		if state == "invite" && !workerIDs[id] {
			invited[id] = true
		}
	}
	_, failed, err := h.acceptTaskRoomHumanInvites(ctx, team, room.RoomID, invited, joinedTeam, requester, audience)
	if err != nil || len(failed) > 0 {
		return "", fmt.Errorf("task room Human membership pending")
	}
	return room.RoomID, nil
}

// Recheck membership before assigning work. The Worker can be new to the
// plan or may have left the existing room while waiting for an assignment.
func (h *CoordinationHandler) ensureTaskPlanWorkerInRoom(ctx context.Context, main map[string]any, plan taskPlan, name string) error {
	if h.deps.MatrixClient == nil || h.deps.Provisioner == nil || !strings.HasPrefix(plan.RoomID, "!") || plan.RoomID != main["room_id"] {
		return fmt.Errorf("task room unavailable")
	}
	worker, err := h.worker(ctx, name)
	if err != nil {
		return err
	}
	if _, err := h.memberTeam(ctx, worker.Name, "worker", coordinationString(main, "team_id")); err != nil {
		return err
	}
	id := worker.Status.MatrixUserID
	if !strings.HasPrefix(id, "@") {
		return fmt.Errorf("task room member unavailable")
	}
	leaderToken, err := h.deps.Provisioner.AgentMatrixToken(ctx, "worker", plan.ActorName)
	if err != nil || leaderToken == "" {
		return fmt.Errorf("task room creator unavailable")
	}
	membership := func() (string, error) {
		members, err := h.deps.MatrixClient.ListRoomMembersWithToken(ctx, plan.RoomID, leaderToken)
		if err != nil {
			return "", err
		}
		for _, member := range members {
			if member.UserID == id {
				return member.Membership, nil
			}
		}
		return "", nil
	}
	state, err := membership()
	if err != nil || state == "join" {
		return err
	}
	if state == "ban" {
		return fmt.Errorf("task room member is banned")
	}
	if state != "invite" {
		if err := h.deps.MatrixClient.InviteToRoomWithToken(ctx, plan.RoomID, id, leaderToken); err != nil {
			return err
		}
	}
	workerToken, err := h.deps.Provisioner.AgentMatrixToken(ctx, "worker", worker.Name)
	if err != nil || workerToken == "" || h.deps.Provisioner.JoinRoomAs(ctx, plan.RoomID, workerToken) != nil {
		return fmt.Errorf("task room worker membership pending")
	}
	if state, err := membership(); err != nil || state != "join" {
		return fmt.Errorf("task room worker membership pending")
	}
	return nil
}
