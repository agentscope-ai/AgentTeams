package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Coordination delivers control events; the project/task documents remain the
// only business state machine. Callers never supply an Agent network address.
type CoordinationHandler struct {
	deps              ServerDeps
	wake              chan struct{}
	http              *http.Client
	workerURL         func(string, map[string]string) string
	managerURL        func(string) string
	projectEvent      func(context.Context, coordinationEvent, string, string, string, string, string) (string, error)
	projectArtifact   func(context.Context, coordinationEvent, taskFinalArtifact, string, string) (string, error)
	taskNotifications *ProjectHandler
	assistant         *AssistantHandler
	outboxDefer       outboxDeferral
}

type coordinationEvent struct {
	Protocol          string              `json:"protocol,omitempty"`
	Artifacts         []taskFinalArtifact `json:"artifacts,omitempty"`
	Tasks             []mainTaskRequest   `json:"tasks,omitempty"`
	Kind              string              `json:"kind"`
	Actor             string              `json:"actor"`
	Recipient         string              `json:"recipient"`
	MainTaskID        string              `json:"main_task_id,omitempty"`
	ProjectID         string              `json:"project_id,omitempty"`
	TaskID            string              `json:"task_id,omitempty"`
	DeliveryID        string              `json:"delivery_id,omitempty"`
	SubmissionID      string              `json:"submission_id,omitempty"`
	OriginEventID     string              `json:"origin_event_id,omitempty"`
	RoomID            string              `json:"room_id,omitempty"`
	Text              string              `json:"text"`
	Handoff           string              `json:"handoff,omitempty"`
	SourceRoute       map[string]any      `json:"source_route,omitempty"`
	RequesterRoute    map[string]any      `json:"requester_route,omitempty"`
	ID                string              `json:"id"`
	Team              string              `json:"team"`
	StorageTeam       string              `json:"storage_team"`
	ActorName         string              `json:"actor_name"`
	ActorRole         string              `json:"actor_role"`
	RecipientName     string              `json:"recipient_name"`
	RecipientKind     string              `json:"recipient_kind"`
	TargetURL         string              `json:"-"`
	RecipientRuntime  string              `json:"-"`
	External          bool                `json:"external,omitempty"`
	EligibleAssignees []string            `json:"eligible_assignees,omitempty"`
	FinalReport       string              `json:"final_report,omitempty"`
	PlanType          string              `json:"-"`
	DispatchMode      string              `json:"-"`

	// Only the current resolution can authorize a wake. Never persist a CR.
	recipientWorker *v1beta1.Worker

	// ProjectTasks/ProjectRoomID carry a controller-built project snapshot
	// for explicit-project closure (H-7 B). They are never parsed from the
	// wire; resolve() uses them instead of re-reading a project meta document
	// that task/v1 projects do not maintain.
	ProjectTasks  []any  `json:"project_tasks,omitempty"`
	ProjectRoomID string `json:"project_room_id,omitempty"`
}

var coordinationSafeID = service.CoordinationSafeID
var errCoordinationRejected = errors.New("coordination event does not match current task ownership or execution identity")

// errCoordinationTaskAbsent marks a task document the object store cannot
// serve. Unlike a transient read failure, retrying the delivery cannot
// resolve it: the queue archives such deliveries as ignored.
var errCoordinationTaskAbsent = errors.New("coordination: referenced task does not exist")

func coordinationStorageTeamSafe(team string) bool {
	return service.StorageTeamSafe(team)
}

func NewCoordinationHandler(deps ServerDeps) *CoordinationHandler {
	h := &CoordinationHandler{deps: deps, wake: make(chan struct{}, 1), http: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	h.workerURL = func(name string, env map[string]string) string {
		return fmt.Sprintf("http://%s%s:%s", deps.ContainerPrefix, name, service.EffectiveWorkerConsolePort(env))
	}
	h.managerURL = func(name string) string {
		return fmt.Sprintf("http://%s:18799", authpkg.ResourcePrefix(deps.ResourcePrefix).ManagerPodName(name))
	}
	h.projectEvent = h.project
	h.projectArtifact = h.projectTaskArtifact
	return h
}

// resolveProjectRef resolves a project reference (uid, legacy key, or alias)
// to the canonical project_uid through the service project read when one is
// wired. It returns ref unchanged when the reader is unavailable or the ref
// is unknown, so legacy object-store documents keep their key addressing. A
// reference that matches more than one addressable project returns
// ErrProjectRefAmbiguous so admission answers 409 instead of guessing.
func (h *CoordinationHandler) resolveProjectRef(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || h.taskNotifications == nil {
		return ref, nil
	}
	uid, err := h.taskNotifications.resolveProjectUID(ctx, ref)
	if err != nil {
		return "", err
	}
	if uid != "" {
		return uid, nil
	}
	return ref, nil
}

func (h *CoordinationHandler) read(ctx context.Context, key string) (map[string]any, error) {
	b, err := h.deps.OSS.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	var x map[string]any
	err = json.Unmarshal(b, &x)
	return x, err
}

// readTaskDocument reads a task protocol document from the key form
// teams/{storageTeam}/shared/tasks/{id}/meta.json. When task state is
// service-authoritative (TaskStateBackend configured), the backend row is
// read first; a missing row falls back to the classic object-store read so
// pre-cutover file-only tasks remain resolvable. A document that does not
// exist anywhere is wrapped with errCoordinationTaskAbsent while keeping
// os.ErrNotExist in the chain for callers that branch on optional documents.
func (h *CoordinationHandler) readTaskDocument(ctx context.Context, storageTeam, taskID string) (map[string]any, error) {
	key := path.Join("teams", storageTeam, "shared/tasks", taskID, "meta.json")
	if h.deps.TaskStateBackend != nil {
		data, _, err := h.deps.TaskStateBackend.ReadTask(ctx, key)
		switch {
		case err == nil:
			var doc map[string]any
			if jerr := json.Unmarshal(data, &doc); jerr != nil {
				return nil, fmt.Errorf("coordination: task document %s is not a JSON object: %w", taskID, jerr)
			}
			return doc, nil
		case !errors.Is(err, os.ErrNotExist):
			return nil, err
		}
	}
	doc, err := h.read(ctx, key)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s: %w", errCoordinationTaskAbsent, taskID, err)
	}
	return doc, err
}

// readPlanDocument resolves the project/plan document for an event: an explicit
// project-closure snapshot is controller-built (task authority is the service),
// the main-task form reads the task document, and the project form stays on the
// classic object store.
func (h *CoordinationHandler) readPlanDocument(ctx context.Context, e coordinationEvent) (map[string]any, error) {
	if e.ProjectTasks != nil && e.MainTaskID == "" {
		return map[string]any{
			"project_id":            e.ProjectID,
			"team_id":               e.Team,
			"room_id":               e.ProjectRoomID,
			"status":                "active",
			"tasks":                 e.ProjectTasks,
			"requester_reply_route": e.RequesterRoute,
		}, nil
	}
	if e.MainTaskID != "" {
		return h.readTaskDocument(ctx, e.StorageTeam, e.MainTaskID)
	}
	return h.read(ctx, coordinationPlanPath(e, "meta.json"))
}
func coordinationString(x map[string]any, key string) string { v, _ := x[key].(string); return v }
func coordinationMap(x map[string]any, key string) map[string]any {
	v, _ := x[key].(map[string]any)
	return v
}

func matchesTaskWorker(w *v1beta1.Worker, name string) bool {
	return name == w.Name || name == w.Spec.EffectiveWorkerName(w.Name) || (w.Status.MatrixUserID != "" && name == w.Status.MatrixUserID)
}

func (h *CoordinationHandler) worker(ctx context.Context, name string) (*v1beta1.Worker, error) {
	var list v1beta1.WorkerList
	reader := depsServiceFirstReader(h.deps)
	if err := reader.List(ctx, &list, client.InNamespace(h.deps.Namespace)); err != nil {
		return nil, err
	}
	var found *v1beta1.Worker
	name = strings.TrimPrefix(name, "user:")
	for i := range list.Items {
		w := &list.Items[i]
		if matchesTaskWorker(w, name) {
			if found != nil {
				return nil, errCoordinationRejected
			}
			found = w
		}
	}
	if found == nil {
		return nil, errCoordinationRejected
	}
	return found, nil
}
func (h *CoordinationHandler) manager(ctx context.Context, name string) (*v1beta1.Manager, error) {
	var list v1beta1.ManagerList
	if err := depsServiceFirstReader(h.deps).List(ctx, &list, client.InNamespace(h.deps.Namespace)); err != nil {
		return nil, err
	}
	var found *v1beta1.Manager
	for i := range list.Items {
		m := &list.Items[i]
		if name == m.Name || (m.Status.MatrixUserID != "" && name == m.Status.MatrixUserID) || (name == "manager" && m.Name == "default") {
			if found != nil {
				return nil, errCoordinationRejected
			}
			found = m
		}
	}
	if found == nil {
		return nil, errCoordinationRejected
	}
	return found, nil
}
func (h *CoordinationHandler) memberTeam(ctx context.Context, worker, role, scope string) (*v1beta1.Team, error) {
	var teams v1beta1.TeamList
	if err := depsServiceFirstReader(h.deps).List(ctx, &teams, client.InNamespace(h.deps.Namespace)); err != nil {
		return nil, err
	}
	var found *v1beta1.Team
	for i := range teams.Items {
		tm := &teams.Items[i]
		if scope != "" && scope != tm.Name && scope != tm.Spec.EffectiveTeamName(tm.Name) {
			continue
		}
		for _, member := range tm.Spec.WorkerMembers {
			if member.Name == worker && (role == "" || member.Role == role) {
				if found != nil {
					return nil, errCoordinationRejected
				}
				found = tm
			}
		}
	}
	if found == nil {
		return nil, errCoordinationRejected
	}
	return found, nil
}

// leaderRequesterAllowed reports whether a human who is not the Team Admin
// may start a Leader handoff: L1 humans and humans whose accessibleTeams
// covers this Team (plus the Team's admin/humanMembers) are admitted, using
// the same rule as the Team Leader's scoped GET /humans. The source event is
// still fetched with the Leader's own Matrix token and must be authored by
// this exact requester, so model-supplied arguments cannot impersonate one.
func (h *CoordinationHandler) leaderRequesterAllowed(ctx context.Context, team *v1beta1.Team, matrixUserID string) bool {
	if team == nil || matrixUserID == "" {
		return false
	}
	var humans v1beta1.HumanList
	if err := depsServiceFirstReader(h.deps).List(ctx, &humans, client.InNamespace(h.deps.Namespace)); err != nil {
		return false
	}
	for i := range humans.Items {
		human := &humans.Items[i]
		if !human.DeletionTimestamp.IsZero() || human.Status.MatrixUserID != matrixUserID {
			continue
		}
		return leaderHumanListAllowed(team, human)
	}
	return false
}

func (h *CoordinationHandler) targetWorker(e *coordinationEvent, w *v1beta1.Worker) error {
	if !coordinationRuntimeSupported(w.Spec.Runtime) || w.Status.MatrixUserID == "" {
		return fmt.Errorf("coordination runtime adapter unavailable")
	}
	e.RecipientRuntime = w.Spec.Runtime
	e.Recipient = w.Status.MatrixUserID
	e.RecipientName = w.Name
	e.RecipientKind = "worker"
	e.recipientWorker = w
	e.TargetURL = h.workerURL(w.Spec.EffectiveWorkerName(w.Name), w.Spec.Env)
	return nil
}

// externalAgent resolves a registered ExternalAgent by CR name / MXID. The
// controller delivers to it over Matrix only: there is no managed container
// or native HTTP endpoint.
func (h *CoordinationHandler) externalAgent(ctx context.Context, ref string) (*v1beta1.ExternalAgent, error) {
	agent, err := externalAgentByRef(ctx, externalAgentReader(h.deps), ref)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		return nil, errCoordinationRejected
	}
	return agent, nil
}

func (h *CoordinationHandler) targetExternalAgent(e *coordinationEvent, agent *v1beta1.ExternalAgent) error {
	if agent == nil || !externalAgentBound(agent, time.Now()) || !strings.HasPrefix(agent.Status.MatrixUserID, "@") {
		return fmt.Errorf("external agent coordination identity unavailable")
	}
	e.RecipientRuntime = "external"
	e.Recipient = agent.Status.MatrixUserID
	e.RecipientName = agent.Name
	e.RecipientKind = "external"
	e.TargetURL = ""
	return nil
}

func (h *CoordinationHandler) resolve(ctx context.Context, e coordinationEvent, caller *authpkg.CallerIdentity) (coordinationEvent, error) {
	if e.Kind == "assistant_digest" {
		return h.resolveAssistant(ctx, e, caller)
	}
	e.Protocol = ""   // Rebuild protocol authority from registered tasks, never caller input.
	e.Artifacts = nil // Final file authority is rebuilt from the completed Task snapshot.
	reject := func() (coordinationEvent, error) { return e, errCoordinationRejected }
	if caller == nil || (caller.Role != authpkg.RoleManager && caller.Role != authpkg.RoleTeamLeader && caller.Role != authpkg.RoleWorker) {
		return reject()
	}
	e.ActorName = caller.Username
	e.ActorRole = caller.Role
	var fence string
	if e.Kind == "handoff" {
		if len(e.Tasks) > 0 {
			e.Protocol = "task/v1"
		}
		if (caller.Role != authpkg.RoleManager && caller.Role != authpkg.RoleTeamLeader) || e.OriginEventID == "" || !strings.HasPrefix(coordinationString(e.SourceRoute, "target_session"), "!") || !strings.HasPrefix(coordinationString(e.SourceRoute, "target_user"), "@") {
			return reject()
		}
		if caller.Role == authpkg.RoleManager {
			actor, err := h.manager(ctx, caller.Username)
			if err != nil {
				return e, err
			}
			e.Actor, e.ActorName = actor.Status.MatrixUserID, actor.Name
		}
		recipient, err := h.worker(ctx, e.Recipient)
		if err != nil {
			return e, err
		}
		tm, err := h.memberTeam(ctx, recipient.Name, "team_leader", "")
		if err != nil {
			return e, err
		}
		e.Team = tm.Name
		e.StorageTeam = tm.Spec.EffectiveTeamName(tm.Name)
		if caller.Role == authpkg.RoleTeamLeader {
			route, err := NewAssistantHandler(h.deps).routeFor(ctx, caller, tm.Name)
			room, user := coordinationString(e.SourceRoute, "target_session"), coordinationString(e.SourceRoute, "target_user")
			// A Leader may start a handoff from any conversation it can read
			// with the same requester (e.g. a legacy DM room beside the
			// assistant room); the authoritative source event is fetched
			// from `room` below with the Leader token, so identity and
			// requester still gate the handoff.
			if err != nil || caller.Team != tm.Name || route.name != recipient.Name || len(e.Tasks) > 1 {
				return reject()
			}
			// The Team Admin remains the route owner, but any L1 or
			// team-scoped human may be the requester (same scope as the
			// Leader's human_ids / scoped /humans); task_origin and the
			// source-event lookup keep the actual requester authoritative.
			if route.user != user && !h.leaderRequesterAllowed(ctx, tm, user) {
				return reject()
			}
			taskRoom, err := h.isTaskRoom(ctx, recipient.Name, room)
			if err != nil {
				return e, err
			}
			if taskRoom {
				return reject()
			}
			e.Actor, e.ActorName = recipient.Status.MatrixUserID, recipient.Name
			original, status := h.taskSourceRequestFor(ctx, "worker", recipient.Name, room, e.OriginEventID, user)
			if status != 0 {
				return reject()
			}
			if e.RoomID != room {
				if len(e.Tasks) != 1 {
					return reject()
				}
				request := e.Tasks[0]
				main, err := h.readTaskDocument(ctx, e.StorageTeam, request.TaskID)
				origin := coordinationMap(main, "task_origin")
				if err != nil || main["task_kind"] != "main" || main["room_id"] != e.RoomID || main["title"] != request.Title || main["spec"] != request.Spec || main["assigned_to"] != recipient.Status.MatrixUserID || origin["event_id"] != e.OriginEventID || origin["room_id"] != room || origin["requester"] != user || origin["dispatch_agent"] != recipient.Name {
					return reject()
				}
			}
			if len(e.Tasks) == 1 {
				if e.Tasks[0].TaskID != sourceMainTaskID(e.ActorName, e.StorageTeam, recipient.Name, e.OriginEventID) {
					return reject()
				}
				if !strings.Contains(e.Tasks[0].Spec, original) {
					return reject()
				}
			}
		}
		if !coordinationStorageTeamSafe(e.StorageTeam) {
			return reject()
		}
		e.EligibleAssignees = nil
		for _, member := range tm.Spec.WorkerMembers {
			w, err := h.worker(ctx, member.Name)
			if errors.Is(err, errCoordinationRejected) {
				continue
			}
			if err != nil {
				return e, err
			}
			if coordinationRuntimeSupported(w.Spec.Runtime) && w.Status.MatrixUserID != "" {
				e.EligibleAssignees = append(e.EligibleAssignees, w.Name)
			}
		}
		// External agents owned by members of this Team are assignable
		// roster entries even without Team CR membership. Other teams do
		// not see them here.
		if agents, aerr := externalAgentsForTeam(ctx, externalAgentReader(h.deps), tm.Name); aerr == nil {
			for i := range agents {
				agent := &agents[i]
				if !externalAgentBound(agent, time.Now()) || !strings.HasPrefix(agent.Status.MatrixUserID, "@") {
					continue
				}
				e.EligibleAssignees = append(e.EligibleAssignees, agent.Name)
			}
		}
		sort.Strings(e.EligibleAssignees)
		if e.RoomID == "" {
			e.RoomID = coordinationString(e.SourceRoute, "target_session")
		}
		if !strings.HasPrefix(e.RoomID, "!") {
			return reject()
		}
		if err = h.targetWorker(&e, recipient); err != nil {
			return e, err
		}
		fence = e.OriginEventID + "\x00" + e.Recipient
	} else {
		if caller.Role == authpkg.RoleManager || (e.ProjectID == "" && e.MainTaskID == "") || (e.ProjectID != "" && !coordinationSafeID.MatchString(e.ProjectID)) || (e.MainTaskID != "" && !coordinationSafeID.MatchString(e.MainTaskID)) || (e.TaskID != "" && !coordinationSafeID.MatchString(e.TaskID)) {
			return reject()
		}
		actor, err := h.worker(ctx, caller.Username)
		if err != nil {
			return e, err
		}
		e.ActorName = actor.Name
		e.Actor = actor.Status.MatrixUserID
		requiredRole := ""
		if caller.Role == authpkg.RoleTeamLeader {
			requiredRole = "team_leader"
		}
		tm, err := h.memberTeam(ctx, actor.Name, requiredRole, caller.Team)
		if err != nil {
			return e, err
		}
		if caller.Team == "" {
			return reject()
		}
		e.Team = tm.Name
		e.StorageTeam = tm.Spec.EffectiveTeamName(tm.Name)
		if !coordinationStorageTeamSafe(e.StorageTeam) {
			return reject()
		}
		project, err := h.readPlanDocument(ctx, e)
		if err != nil {
			return e, err
		}
		// The protocol document carries project_id; on the R1 backend that is
		// the row's canonical project_uid, while the event may still address
		// the project by its legacy key. Resolve before comparing so key!=uid
		// projects are not rejected as a namespace mismatch.
		ref := e.ProjectID
		identityMatches := projectDocMatchesRef(project, ref)
		if !identityMatches && projectDocIsServiceView(project) {
			identityMatches = true
		}
		if !identityMatches && ref != "" {
			resolved, rerr := h.resolveProjectRef(ctx, ref)
			if rerr != nil {
				return e, rerr
			}
			if resolved != ref {
				ref = resolved
				identityMatches = projectDocMatchesRef(project, ref) || projectDocIsServiceView(project)
			}
		}
		if e.MainTaskID != "" {
			identityMatches = coordinationString(project, "task_id") == e.MainTaskID && coordinationString(project, "task_kind") == "main"
			if e.ProjectID != "" && !projectDocMatchesRef(project, ref) && !projectDocIsServiceView(project) {
				return reject()
			}
			// The R1 read-back fills project_id with the canonical project_uid;
			// prefer it (then project_uid) so downstream closure compares one
			// namespace.
			if canonical := coordinationString(project, "project_id"); canonical != "" {
				e.ProjectID = canonical
			} else if canonical := coordinationString(project, "project_uid"); canonical != "" {
				e.ProjectID = canonical
			}
		}
		if !identityMatches || (coordinationString(project, "team_id") != tm.Name && coordinationString(project, "team_id") != e.StorageTeam) {
			return reject()
		}
		if e.MainTaskID != "" && project["task_plan"] != nil {
			e.Protocol = "task/v1"
		}
		e.RoomID = coordinationString(project, "room_id")
		e.PlanType = coordinationString(project, "plan_type")
		e.DispatchMode = coordinationString(project, "dispatch_mode")
		e.RequesterRoute = coordinationMap(project, "requester_reply_route")
		var task map[string]any
		if e.TaskID != "" {
			task, err = h.readTaskDocument(ctx, e.StorageTeam, e.TaskID)
			if err != nil {
				return e, err
			}
			if coordinationString(task, "task_id") != e.TaskID || coordinationString(task, "project_id") != e.ProjectID || coordinationString(task, "main_task_id") != e.MainTaskID {
				return reject()
			}
			if e.MainTaskID != "" {
				nodes, _ := project["tasks"].([]any)
				member := false
				for _, item := range nodes {
					n, _ := item.(map[string]any)
					if coordinationString(n, "task_id") == e.TaskID {
						member = true
						break
					}
				}
				if !member {
					return reject()
				}
			}
		}
		switch e.Kind {
		case "task_persist":
			watch := coordinationMap(project, "persist")
			owner := coordinationString(project, "assigned_to")
			if caller.Role != authpkg.RoleTeamLeader || !persistRunnable(project) || e.MainTaskID == "" || e.TaskID != "" || e.DeliveryID == "" || watch["delivery"] != e.DeliveryID || !matchesTaskWorker(actor, owner) {
				return reject()
			}
			if err = h.targetWorker(&e, actor); err != nil {
				return e, err
			}
			e.Handoff = ""
			e.Text = "Persist check for main Task " + e.MainTaskID + "."
			fence = e.MainTaskID + "\x00" + e.DeliveryID
		case "task_assigned":
			e.Handoff = ""
			var notices map[string]taskNotificationIntent
			data, _ := json.Marshal(task["task_notifications"])
			_ = json.Unmarshal(data, &notices)
			intent := notices["assigned"]
			if e.Protocol == "task/v1" {
				e.Handoff = intent.Event.Handoff
			}
			if e.DeliveryID == "" || coordinationString(task, "notifyTxn") != e.DeliveryID {
				return reject()
			}
			if caller.Role != authpkg.RoleTeamLeader {
				if caller.Role != authpkg.RoleWorker || e.Protocol != "task/v1" || coordinationString(task, "task_plan_id") == "" || intent.ActorRole != caller.Role || intent.ActorName != actor.Name || intent.Event.DeliveryID != e.DeliveryID || intent.Event.TaskID != e.TaskID {
					return reject()
				}
			}
			status := coordinationString(task, "status")
			if status == "" {
				return reject()
			}
			assignedRef := coordinationString(task, "assigned_to")
			recipient, workerErr := h.worker(ctx, assignedRef)
			if workerErr != nil {
				agent, agentErr := h.externalAgent(ctx, assignedRef)
				if agentErr != nil {
					return e, workerErr
				}
				// Fail closed if the assigning Leader/team no longer has
				// authority over this external agent or the owner lost the
				// team. Assignment delivery is the point where eligibility is
				// re-checked, not just at plan time.
				leaderCaller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: caller.Username, Team: tm.Name}
				if !externalAgentAssignableBy(ctx, externalAgentReader(h.deps), leaderCaller, tm.Name, agent) {
					return e, errCoordinationRejected
				}
				if err = h.targetExternalAgent(&e, agent); err != nil {
					return e, err
				}
				fence = e.TaskID + "\x00" + e.DeliveryID
				break
			}
			if _, err = h.memberTeam(ctx, recipient.Name, "", tm.Name); err != nil {
				return e, err
			}
			if err = h.targetWorker(&e, recipient); err != nil {
				return e, err
			}
			fence = e.TaskID + "\x00" + e.DeliveryID
		case "task_submitted":
			assignee := coordinationString(task, "assigned_to")
			if (assignee != actor.Name && assignee != actor.Spec.EffectiveWorkerName(actor.Name) && assignee != actor.Status.MatrixUserID) || e.SubmissionID == "" || coordinationString(task, "submission_id") != e.SubmissionID {
				return reject()
			}
			var recipient *v1beta1.Worker
			for _, m := range tm.Spec.WorkerMembers {
				if m.Role == "team_leader" {
					if recipient != nil {
						return reject()
					}
					recipient, err = h.worker(ctx, m.Name)
					if err != nil {
						return e, err
					}
				}
			}
			if recipient == nil {
				return reject()
			}
			if err = h.targetWorker(&e, recipient); err != nil {
				return e, err
			}
			fence = e.TaskID + "\x00" + e.SubmissionID
			if e.Protocol == "task/v1" {
				notice := coordinationMap(coordinationMap(task, "task_notifications"), "submitted")
				round := coordinationString(coordinationMap(notice, "event"), "delivery_id")
				if e.DeliveryID != round {
					return reject()
				}
				if round != "" {
					fence += "\x00" + round
				}
			}

		case "project_ready", "main_task_ready":
			e.Handoff = ""
			var notices map[string]taskNotificationIntent
			data, _ := json.Marshal(project["task_notifications"])
			_ = json.Unmarshal(data, &notices)
			intent := notices["ready"]
			if e.Protocol == "task/v1" {
				e.Handoff = intent.Event.Handoff
			}
			round := coordinationString(project, "task_rework_id")
			if e.Kind == "main_task_ready" && e.Protocol == "task/v1" && e.DeliveryID != round {
				return reject()
			}
			if !coordinationReady(project) || (e.Kind == "main_task_ready") != (e.MainTaskID != "") {
				return reject()
			}
			recipient := actor
			if caller.Role != authpkg.RoleTeamLeader {
				if caller.Role != authpkg.RoleWorker || e.Protocol != "task/v1" || intent.ActorRole != caller.Role || intent.ActorName != actor.Name || intent.Event.Kind != e.Kind || intent.Event.MainTaskID != e.MainTaskID {
					return reject()
				}
				recipient, err = h.worker(ctx, coordinationString(coordinationMap(project, "task_plan"), "actor_name"))
				if err != nil {
					return e, err
				}
				leaderTeam, err := h.memberTeam(ctx, recipient.Name, "team_leader", tm.Name)
				if err != nil || leaderTeam.Name != tm.Name {
					return reject()
				}
			}
			if err = h.targetWorker(&e, recipient); err != nil {
				return e, err
			}
			context := []map[string]any{}
			nodes, _ := project["tasks"].([]any)
			parents := map[string]bool{}
			for _, item := range nodes {
				n, _ := item.(map[string]any)
				parents[coordinationString(n, "parent_task_id")] = true
			}
			for _, item := range nodes {
				node, _ := item.(map[string]any)
				id := coordinationString(node, "task_id")
				if !coordinationSafeID.MatchString(id) {
					return reject()
				}
				result, readErr := h.readTaskDocument(ctx, e.StorageTeam, id)
				if readErr != nil {
					if parents[id] && errors.Is(readErr, os.ErrNotExist) {
						continue // Coordinating parents have no execution record.
					}
					return e, readErr
				}
				context = append(context, map[string]any{"task_id": id, "title": node["title"], "assigned_to": node["assigned_to"], "status": node["status"], "spec": coordinationClip(coordinationString(node, "spec"), 2048), "summary": coordinationClip(coordinationString(result, "summary"), 1024), "deliverables": result["deliverables"]})
			}
			details, _ := json.Marshal(map[string]any{"main_task_id": e.MainTaskID, "project_id": e.ProjectID, "title": project["title"], "accepted_results": context})
			e.Text = string(details)
			fence = coordinationScopeID(e)
			if e.Kind == "main_task_ready" && e.Protocol == "task/v1" && round != "" {
				fence += "\x00" + round
			}
		case "project_completed", "main_task_completed":
			e.OriginEventID = coordinationString(coordinationMap(project, "task_origin"), "event_id")
			if caller.Role != authpkg.RoleTeamLeader || coordinationString(project, "status") != "completed" || (e.Kind == "main_task_completed") != (e.MainTaskID != "") {
				return reject()
			}
			reportKey := coordinationPlanPath(e, "result.md")
			var reportDigest string
			if saved, exists := project["task_completion"]; exists {
				data, _ := json.Marshal(saved)
				var completion taskCompletion
				if json.Unmarshal(data, &completion) != nil || !validArtifactDigest(completion.ReportSHA256) {
					return reject()
				}
				if e.Kind == "main_task_completed" && coordinationString(project, "task_correction_id") != "" && e.DeliveryID != completion.ID {
					return reject()
				}
				e.Artifacts = completion.Artifacts
				reportDigest = completion.ReportSHA256
				reportKey = coordinationPlanPath(e, "artifacts/"+reportDigest)
			}
			report, readErr := h.deps.OSS.GetObject(ctx, reportKey)
			if reportDigest != "" {
				sum := sha256.Sum256(report)
				if readErr != nil || hex.EncodeToString(sum[:]) != reportDigest {
					return e, errors.New("saved final report unavailable or changed")
				}
			}
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				return e, readErr
			}
			e.FinalReport = strings.TrimSpace(string(report))

			route := coordinationMap(project, "reply_route")
			target := coordinationString(route, "target_user")
			origin := coordinationMap(project, "task_origin")
			if e.Kind == "main_task_completed" && target == actor.Status.MatrixUserID &&
				coordinationString(origin, "dispatch_agent") == actor.Name && coordinationString(origin, "dispatch_agent_role") == authpkg.RoleTeamLeader {
				if err = h.targetWorker(&e, actor); err != nil {
					return e, err
				}
				fence = coordinationScopeID(e)
				break // Return the frozen report directly using this Leader's dispatch identity.
			}
			var managers v1beta1.ManagerList
			if err = depsServiceFirstReader(h.deps).List(ctx, &managers, client.InNamespace(h.deps.Namespace)); err != nil {
				return e, err
			}
			var recipient *v1beta1.Manager
			for i := range managers.Items {
				m := &managers.Items[i]
				if m.Status.MatrixUserID != "" && target == m.Status.MatrixUserID {
					if recipient != nil {
						return reject()
					}
					recipient = m
				}
			}
			if recipient == nil {
				e.External = true
				return e, nil
			}
			if !coordinationRuntimeSupported(recipient.Spec.Runtime) || !strings.HasPrefix(coordinationString(e.RequesterRoute, "target_session"), "!") {
				return reject()
			}
			e.RecipientRuntime = recipient.Spec.Runtime
			e.Recipient = recipient.Status.MatrixUserID
			e.RecipientKind = "manager"
			e.RecipientName = recipient.Name
			e.TargetURL = h.managerURL(recipient.Name)
			fence = coordinationScopeID(e)
		default:
			return reject()
		}
	}
	if e.Actor == "" {
		return reject()
	}
	if e.MainTaskID != "" {
		fence = e.StorageTeam + "\x00" + fence
	}
	if e.Kind == "main_task_completed" && e.DeliveryID != "" {
		fence += "\x00" + e.DeliveryID
	}
	digest := sha256.Sum256([]byte(e.Kind + "\x00" + e.Actor + "\x00" + fence))
	e.ID = hex.EncodeToString(digest[:16])
	return e, nil
}

func coordinationReady(project map[string]any) bool {
	active := "active"
	if coordinationString(project, "task_kind") == "main" {
		active = "in_progress"
	}
	status := coordinationString(project, "status")
	if (status != active && !(active == "in_progress" && status == "submitted")) || coordinationString(project, "plan_type") == "loop" {
		return false
	}
	nodes, _ := project["tasks"].([]any)
	parents := map[string]bool{}
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		if id := coordinationString(node, "parent_task_id"); id != "" {
			parents[id] = true
		}
	}
	leaves := 0
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		if status := coordinationString(node, "status"); status == "cancelled" || status == "blocked" || status == "revision" {
			return false
		}
		if parents[coordinationString(node, "task_id")] {
			continue
		}
		leaves++
		if coordinationString(node, "status") != "completed" {
			return false
		}
	}
	return leaves > 0
}
func coordinationClip(text string, limit int) string {
	r := []rune(text)
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return text
}

// Each managed Harness consumes authenticated Task notifications over Matrix.
func coordinationRuntimeSupported(runtime string) bool {
	switch runtime {
	case "qwenpaw", "openclaw", "hermes", "deepseek-harness", "openhuman", "codex", "opencode", "qoder", "claudecode", "antigravity", "codex-chatgpt", "qwenpaw-chatgpt", "deepseek-harness-chatgpt", "pi":
		return true
	default:
		return false
	}
}
