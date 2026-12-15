package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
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
	workerNames := map[string]string{}
	externalNames := map[string]string{}
	workers := []map[string]any{}
	externalMembers := []map[string]any{}
	agentReader := externalAgentReader(h.deps)
	leaderCaller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: leader.Name, Team: team.Name}
	for _, node := range plan.Request.Nodes {
		worker, workerErr := h.worker(ctx, node.AssignedTo)
		if workerErr != nil {
			// Non-Worker assignee: only an ExternalAgent owned by a member of
			// this Team (delegated scope applied) is a valid execution
			// assignee. Team CR membership is not required; invite the agent
			// to the task room so it can receive/execute the assignment.
			agent, agentErr := externalAgentByRef(ctx, agentReader, h.deps.Namespace, node.AssignedTo)
			if agentErr != nil || agent == nil {
				return "", workerErr
			}
			if !externalAgentAssignableBy(ctx, agentReader, h.deps.Namespace, leaderCaller, team.Name, agent) {
				return "", fmt.Errorf("task room external member is outside the owner team scope")
			}
			if !strings.HasPrefix(agent.Status.MatrixUserID, "@") {
				return "", fmt.Errorf("task room external member unavailable")
			}
			if !inviteSet[agent.Status.MatrixUserID] {
				inviteSet[agent.Status.MatrixUserID] = true
				externalNames[agent.Status.MatrixUserID] = agent.Name
				externalMembers = append(externalMembers, map[string]any{"userId": agent.Status.MatrixUserID, "agentName": agent.Name, "ownerHuman": agent.Spec.OwnerHuman})
			}
			continue
		}
		if _, err := h.memberTeam(ctx, worker.Name, "worker", team.Name); err != nil {
			return "", err
		}
		if !strings.HasPrefix(worker.Status.MatrixUserID, "@") {
			return "", fmt.Errorf("task room member unavailable")
		}
		if !inviteSet[worker.Status.MatrixUserID] {
			inviteSet[worker.Status.MatrixUserID] = true
			workerNames[worker.Status.MatrixUserID] = worker.Name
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
	humanMeta := []map[string]any{}
	for _, human := range humans.Items {
		if !human.DeletionTimestamp.IsZero() || !taskRoomHumanAllowed(team, &human) || (!teamAdminHuman(team, &human) && !joinedTeam[human.Status.MatrixUserID]) || !strings.HasPrefix(human.Status.MatrixUserID, "@") {
			continue
		}
		inviteSet[human.Status.MatrixUserID] = true
		humanMeta = append(humanMeta, map[string]any{"userId": human.Status.MatrixUserID, "name": human.Name})
	}
	meta := map[string]any{"schemaVersion": 1, "roomKind": "task_room", "lifecycle": "ephemeral", "createdBy": "teamharness",
		"taskId": main["task_id"], "planId": plan.ID, "teamName": team.Spec.EffectiveTeamName(team.Name),
		"leaderWorker":  map[string]any{"userId": leader.Status.MatrixUserID, "workerName": leader.Spec.EffectiveWorkerName(leader.Name)},
		"workerMembers": workers, "humanMembers": humanMeta}
	if len(externalMembers) > 0 {
		meta["externalMembers"] = externalMembers
	}
	powers := map[string]int{leader.Status.MatrixUserID: 100}
	admin, adminName := "", ""
	explicitAdmin := team.Spec.Admin != nil && (team.Spec.Admin.Name != "" || team.Spec.Admin.MatrixUserID != "")
	if explicitAdmin {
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
		meta["teamAdmin"] = map[string]any{"userId": admin, "name": adminName}
	}
	delete(inviteSet, leader.Status.MatrixUserID)
	invite := []string{}
	for id := range inviteSet {
		invite = append(invite, id)
	}
	sort.Strings(invite)
	identity := sha256.Sum256([]byte(h.deps.Namespace + "\x00" + team.Name + "\x00" + coordinationString(main, "task_id")))
	room, err := h.deps.MatrixClient.CreateRoom(ctx, matrix.CreateRoomRequest{Name: "TASK：" + coordinationString(main, "task_id"), Topic: "Task " + coordinationString(main, "task_id"), CreatorToken: token,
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
		if err := h.deps.MatrixClient.SetRoomState(ctx, room.RoomID, "room.meta", "", meta, token); err != nil {
			return "", err
		}
	}
	members, err := h.deps.MatrixClient.ListRoomMembersWithToken(ctx, room.RoomID, token)
	if err != nil {
		return "", err
	}
	membership := map[string]string{}
	for _, member := range members {
		membership[member.UserID] = member.Membership
	}
	for _, id := range invite {
		if membership[id] == "join" || membership[id] == "invite" {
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
	// Planned workers must be able to read the first assignment in this room.
	// Use each registered worker's existing identity to accept its invitation.
	pendingWorkers := map[string]bool{}
	for _, id := range invite {
		name := workerNames[id]
		if name == "" || membership[id] == "join" {
			continue
		}
		workerToken, err := h.deps.Provisioner.AgentMatrixToken(ctx, "worker", name)
		if err != nil || h.deps.Provisioner.JoinRoomAs(ctx, room.RoomID, workerToken) != nil {
			return "", fmt.Errorf("task room worker membership pending")
		}
		pendingWorkers[id] = true
	}
	if len(pendingWorkers) > 0 {
		members, err := h.deps.MatrixClient.ListRoomMembersWithToken(ctx, room.RoomID, token)
		if err != nil {
			return "", err
		}
		for _, member := range members {
			membership[member.UserID] = member.Membership
			if member.Membership == "join" {
				delete(pendingWorkers, member.UserID)
			}
		}
		if len(pendingWorkers) > 0 {
			return "", fmt.Errorf("task room worker membership pending")
		}
	}
	// External agents join with their own Matrix credentials; the controller
	// never holds their access token. The room is not usable for assignment
	// delivery until each invited external member has accepted (fail closed,
	// retried by the task notification reconciliation).
	for id, name := range externalNames {
		if membership[id] == "join" {
			continue
		}
		if membership[id] == "ban" {
			return "", fmt.Errorf("task room external member %q is banned", name)
		}
		return "", fmt.Errorf("task room external member membership pending")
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
		if state == "invite" {
			invited[id] = true
		}
	}
	_, failed, err := h.acceptTaskRoomHumanInvites(ctx, team, room.RoomID, invited, joinedTeam)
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
	leaderToken, err := h.deps.Provisioner.AgentMatrixToken(ctx, "worker", plan.ActorName)
	if err != nil || leaderToken == "" {
		return fmt.Errorf("task room creator unavailable")
	}
	membership := func(id string) (string, error) {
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
	worker, workerErr := h.worker(ctx, name)
	if workerErr != nil {
		// External worker-capable assignee: verify the owner/team authority
		// still holds, then converge an invite. The agent accepts the invite
		// with its own Matrix token; until it has joined, assignment delivery
		// stays pending (no silent delivery to a non-member).
		agentReader := externalAgentReader(h.deps)
		agent, agentErr := externalAgentByRef(ctx, agentReader, h.deps.Namespace, name)
		if agentErr != nil || agent == nil {
			return workerErr
		}
		team, terr := h.memberTeam(ctx, plan.ActorName, "team_leader", coordinationString(main, "team_id"))
		if terr != nil {
			return terr
		}
		leaderCaller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: plan.ActorName, Team: team.Name}
		if !externalAgentAssignableBy(ctx, agentReader, h.deps.Namespace, leaderCaller, team.Name, agent) {
			return fmt.Errorf("task room external member is outside the owner team scope")
		}
		id := agent.Status.MatrixUserID
		if !strings.HasPrefix(id, "@") {
			return fmt.Errorf("task room member unavailable")
		}
		state, err := membership(id)
		if err != nil {
			return err
		}
		if state == "join" {
			return nil
		}
		if state == "ban" {
			return fmt.Errorf("task room member is banned")
		}
		if state != "invite" {
			if err := h.deps.MatrixClient.InviteToRoomWithToken(ctx, plan.RoomID, id, leaderToken); err != nil {
				return err
			}
		}
		return fmt.Errorf("task room external member membership pending")
	}
	if _, err := h.memberTeam(ctx, worker.Name, "worker", coordinationString(main, "team_id")); err != nil {
		return err
	}
	id := worker.Status.MatrixUserID
	if !strings.HasPrefix(id, "@") {
		return fmt.Errorf("task room member unavailable")
	}
	state, err := membership(id)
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
	if state, err := membership(id); err != nil || state != "join" {
		return fmt.Errorf("task room worker membership pending")
	}
	return nil
}
