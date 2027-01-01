package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"path"
	"reflect"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func coordinatorTask(main map[string]any) bool {
	return coordinationMap(main, "task_origin")["authorization"] == "team_coordinator"
}

// Use the original CR, never the runtime roster expanded from accessibleTeams.
func explicitCoordinator(team *v1.Team, human *v1.Human) bool {
	found := false
	for _, m := range team.Spec.HumanMembers {
		if m.Name != human.Name {
			continue
		}
		if found || m.Role != "coordinator" || (m.MatrixUserID != "" && m.MatrixUserID != human.Status.MatrixUserID) {
			return false
		}
		found = true
	}
	return found
}

type taskAudience struct {
	owner, admin string
	names        map[string]string
}

// Older rooms created while the requester was ineligible may lack the
// override. Repair them before inviting the requester, including alias reuse.
func (h *CoordinationHandler) ensureCoordinatorReadOnly(ctx context.Context, room, token string, a taskAudience) error {
	if a.owner == "" {
		return nil
	}
	const event = "m.room.power_levels"
	mx := h.deps.MatrixClient
	levels, err := mx.GetRoomState(ctx, room, event, "", token)
	if err != nil {
		return err
	}
	if levels == nil {
		return errors.New("task room power levels unavailable")
	}
	users, ok := levels["users"].(map[string]any)
	if !ok {
		if _, exists := levels["users"]; exists {
			return errors.New("invalid task room user power levels")
		}
		users = map[string]any{}
		levels["users"] = users
	}
	// Matrix JSON numbers decode as float64. Refuse an unexpected policy
	// that would allow ordinary messages even at power -1.
	required, exists := coordinationMap(levels, "events")["m.room.message"]
	if !exists {
		required, exists = levels["events_default"]
	}
	if exists {
		if n, ok := required.(float64); !ok || n < 0 {
			return errors.New("unsafe task room message power level")
		}
	}
	if n, ok := users[a.owner].(float64); ok && n <= -1 {
		return nil
	}
	users[a.owner] = -1
	return mx.SetRoomState(ctx, room, event, "", levels, token)
}

func (a taskAudience) recipients() []string {
	var ids []string
	if a.owner != "" {
		ids = append(ids, a.owner)
	}
	if a.admin != "" && a.admin != a.owner {
		ids = append(ids, a.admin)
	}
	return ids
}

func (a taskAudience) allows(id, name string) bool {
	return name != "" && a.names[id] == name && (id == a.owner || id == a.admin)
}

func currentAudience(team *v1.Team, humans []v1.Human, requester string) taskAudience {
	a := taskAudience{names: make(map[string]string)}
	count := map[string]int{}
	for i := range humans {
		count[humans[i].Status.MatrixUserID]++
	}
	for i := range humans {
		h := &humans[i]
		id := h.Status.MatrixUserID
		if !strings.HasPrefix(id, "@") || count[id] != 1 || h.Name == "" || !h.DeletionTimestamp.IsZero() ||
			(h.Spec.PermissionLevel != 1 && h.Spec.PermissionLevel != 2) {
			continue
		}
		a.names[id] = h.Name
		if id == requester && explicitCoordinator(team, h) {
			a.owner = id
		}
		if teamAdminHuman(team, h) {
			a.admin = id
		}
	}
	return a
}

func (h *CoordinationHandler) taskAudience(ctx context.Context, team *v1.Team, requester string) (taskAudience, error) {
	reader := NewAssistantHandler(h.deps).reader()
	var raw v1.Team
	if err := reader.Get(ctx, client.ObjectKeyFromObject(team), &raw); err != nil {
		return taskAudience{}, err
	}
	if !reflect.DeepEqual(raw.Spec.WorkerMembers, team.Spec.WorkerMembers) || raw.Status.TeamRoomID != team.Status.TeamRoomID || !raw.DeletionTimestamp.IsZero() || raw.UID != team.UID || raw.Spec.EffectiveTeamName(raw.Name) != team.Spec.EffectiveTeamName(team.Name) {
		return taskAudience{}, errCoordinationRejected
	}
	var humans v1.HumanList
	if err := reader.List(ctx, &humans, client.InNamespace(h.deps.Namespace)); err != nil {
		return taskAudience{}, err
	}
	return currentAudience(&raw, humans.Items, requester), nil
}

func (h *CoordinationHandler) coordinatorSource(ctx context.Context, team *v1.Team, room, user string) bool {
	if room == "" || room != team.Status.TeamRoomID {
		return false
	}
	a, err := h.taskAudience(ctx, team, user)
	return err == nil && user != "" && a.owner == user
}

func (h *CoordinationHandler) mainAudience(ctx context.Context, main map[string]any) (taskAudience, error) {
	requester := taskRoomRequester(main)
	origin := coordinationMap(main, "task_origin")
	teamID := coordinationString(main, "team_id")
	leader := coordinationString(origin, "leader_name")
	if requester == "" || leader == "" || teamID == "" || origin["dispatch_agent"] != leader {
		return taskAudience{}, errCoordinationRejected
	}
	team, err := h.memberTeam(ctx, leader, "team_leader", teamID)
	if err != nil || team.Spec.EffectiveTeamName(team.Name) != teamID {
		return taskAudience{}, errCoordinationRejected
	}
	return h.taskAudience(ctx, team, requester)
}

func taskHumanCaller(caller *authpkg.CallerIdentity) bool {
	return caller != nil && (caller.Role == authpkg.RoleHuman || (caller.Role == authpkg.RoleAdmin && caller.MatrixUserID != ""))
}

func (h *TaskHandler) humanTaskAccess(ctx context.Context, caller *authpkg.CallerIdentity, main map[string]any, write bool) bool {
	if !coordinatorTask(main) {
		// A coordinator must not inherit team-wide access to other requests.
		if caller.Role == authpkg.RoleAdmin || h.coordination == nil || main["task_kind"] != "main" {
			return true
		}
		origin := coordinationMap(main, "task_origin")
		leader := coordinationString(origin, "leader_name")
		if leader == "" {
			return true
		}
		team, err := h.coordination.memberTeam(ctx, leader, "team_leader", coordinationString(main, "team_id"))
		if err != nil {
			return false
		}
		a, err := h.coordination.taskAudience(ctx, team, caller.MatrixUserID)
		if err != nil {
			return false
		}
		if a.owner != "" && a.owner != a.admin {
			return !write && taskRoomRequester(main) == a.owner && a.names[a.owner] == caller.Username
		}
		return true
	}
	if h.coordination == nil {
		return false
	}
	a, err := h.coordination.mainAudience(ctx, main)
	return err == nil && a.allows(caller.MatrixUserID, caller.Username) && (!write || caller.MatrixUserID == a.admin)
}

func (h *TaskHandler) humanRecordAccess(ctx context.Context, caller *authpkg.CallerIdentity, key, team string, write bool) bool {
	body, err := h.oss.GetObject(ctx, key)
	var task map[string]any
	if err != nil || json.Unmarshal(body, &task) != nil {
		return false
	}
	main := task
	if task["task_kind"] == "execution" {
		id := coordinationString(task, "main_task_id")
		if !isSafeTaskID(id) || h.coordination == nil {
			return false
		}
		main, err = h.coordination.read(ctx, path.Join(path.Dir(path.Dir(key)), id, "meta.json"))
		if err != nil || main["task_id"] != id || main["team_id"] != team || main["task_kind"] != "main" {
			return false
		}
		if coordinatorTask(main) && (!taskReviewMembership(main, task) || task["room_id"] != main["room_id"] || task["team_id"] != team) {
			return false
		}
	}
	return (!coordinatorTask(main) || main["team_id"] == team) && h.humanTaskAccess(ctx, caller, main, write)
}

// Task ETags do not change on Team or Human edits. Revisit bound rooms even
// after delivery settles. A failed Matrix operation is retried on the next scan.
func (h *CoordinationHandler) syncCoordinatorRoom(ctx context.Context, main map[string]any) {
	room := coordinationString(main, "room_id")
	mx := h.deps.MatrixClient
	if !strings.HasPrefix(room, "!") || mx == nil || h.deps.Provisioner == nil || !coordinatorTask(main) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	a, err := h.mainAudience(ctx, main)
	if err != nil {
		return
	}
	leader := coordinationString(coordinationMap(main, "task_origin"), "leader_name")
	token, err := h.deps.Provisioner.AgentMatrixToken(ctx, "worker", leader)
	if err != nil || token == "" {
		return
	}
	meta, err := mx.GetRoomState(ctx, room, "room.meta", "", token)
	if err != nil || meta["roomKind"] != "task_room" || meta["taskId"] != main["task_id"] ||
		meta["teamName"] != main["team_id"] || coordinationMap(meta, "leaderWorker")["userId"] != main["assigned_to"] {
		return
	}
	_ = h.reconcileCoordinatorRoom(ctx, main, room, token, meta, a)
}

// Each managed human has a separate, idempotent state key. A delayed invite
// can succeed after a concurrent scan has replaced room.meta or after a lost
// response. Never clear the marker: it identifies a cleanup target, not a grant.
const taskManagedHuman = "cloud.agentteams.task.managed_human"

func managedHumanKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

// Both alias reuse and periodic scans must persist the same audience before
// issuing invitations. The initial create already carries room.meta atomically.
func (h *CoordinationHandler) reconcileCoordinatorRoom(ctx context.Context, main map[string]any, room, token string, meta map[string]any, a taskAudience) error {
	mx := h.deps.MatrixClient
	members, err := mx.ListRoomMembersWithToken(ctx, room, token)
	if err != nil {
		return err
	}
	var previous []map[string]string
	var workers []struct {
		UserID string `json:"userId"`
	}
	for key, target := range map[string]any{"humanMembers": &previous, "workerMembers": &workers} {
		raw, err := json.Marshal(meta[key])
		if err != nil || json.Unmarshal(raw, target) != nil {
			return errors.New("invalid task room membership metadata")
		}
	}
	protected := map[string]bool{coordinationString(main, "assigned_to"): true}
	for _, worker := range workers {
		protected[worker.UserID] = true
	}
	managed := map[string]bool{taskRoomRequester(main): true, coordinationString(coordinationMap(meta, "teamAdmin"), "userId"): true}
	for _, old := range previous {
		managed[old["userId"]] = true
	}
	present := map[string]bool{}
	for _, member := range members {
		id := member.UserID
		if member.Membership != "join" && member.Membership != "invite" {
			continue
		}
		present[id] = true
		if protected[id] || id == a.owner || id == a.admin {
			continue
		}
		if !managed[id] {
			marker, err := mx.GetRoomState(ctx, room, taskManagedHuman, managedHumanKey(id), token)
			if err != nil {
				return err
			}
			if marker["userId"] != id || marker["taskId"] != main["task_id"] {
				continue
			}
		}
		if err := mx.KickFromRoomWithToken(ctx, room, id, "task access revoked", token); err != nil {
			return err
		}
	}
	if err := h.ensureCoordinatorReadOnly(ctx, room, token, a); err != nil {
		return err
	}
	next := []map[string]string{}
	for _, id := range a.recipients() {
		next = append(next, map[string]string{"userId": id, "name": a.names[id]})
	}
	if !reflect.DeepEqual(previous, next) || coordinationString(coordinationMap(meta, "teamAdmin"), "userId") != a.admin {
		updated := maps.Clone(meta)
		updated["humanMembers"] = next
		delete(updated, "teamAdmin")
		if a.admin != "" {
			updated["teamAdmin"] = map[string]any{"name": a.names[a.admin], "userId": a.admin}
		}
		if err := mx.SetRoomState(ctx, room, "room.meta", "", updated, token); err != nil {
			return err
		}
	}
	for _, id := range a.recipients() {
		if present[id] {
			continue
		}
		marker := map[string]any{"taskId": main["task_id"], "userId": id}
		if err := mx.SetRoomState(ctx, room, taskManagedHuman, managedHumanKey(id), marker, token); err != nil {
			return err
		}
		if err := mx.InviteToRoomWithToken(ctx, room, id, token); err != nil {
			return err
		}
	}
	return nil
}
