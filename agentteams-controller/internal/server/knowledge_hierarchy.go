package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// GET /api/v1/knowledge/hierarchy (read-only).
//
// The endpoint serves the relationship tree used by the knowledge-base
// navigation:
//
//	human -> teams -> projects -> project nodes (display only) + agents
//	team  -> projects + project nodes                + agents
//	project -> project nodes (display only)          + agents
//
// Scope ids are derived from the resource identities, not from the KB
// catalog:
//
//	human:<Human CR name> | team:<Team CR name>
//	project:<project id>  | agent:<Worker CR name>
//
// Project nodes are service-owned display rows (work.project_nodes); they
// have no KB scope, so scopeId is null. The endpoint never probes the KB
// scope list and never emits indexed_at — the BFF/UI merges this tree with
// GET /api/v1/knowledge/scopes to determine which listed scopes exist and
// are indexed.
//
// Aggregation policy (encoded per node as "aggregatable" and documented for
// the UI): human nodes are NOT aggregatable — the human layer must never
// merge several humans' scopes. Team, project and agent nodes (and their
// subtrees) are aggregatable; the aggregate input is the KB scope of the
// selected node plus the KB scopes of its descendants, filtered by the
// scopes catalog and data plane. Project nodes are display-only and carry
// no scope, so they contribute nothing to the aggregate.
type KnowledgeHierarchyHandler struct {
	client    client.Client
	namespace string
	projects  *ProjectHandler
	nodes     ProjectNodesReader
	audience  string
}

// ProjectNodesReader reads the service-owned project node tree for one
// project. Implementations must carry the request's TaskForge claims so the
// service project ACL applies (the same gate as GET /api/v1/projects/{id}/nodes).
type ProjectNodesReader interface {
	ListProjectNodes(ctx context.Context, projectUID string) ([]byte, error)
}

// KnowledgeHierarchyNode is one node of the relationship forest. Children is
// always an array (never null) so the response shape is stable for empty
// teams and projects.
type KnowledgeHierarchyNode struct {
	ID           string                    `json:"id"`
	Kind         string                    `json:"kind"`
	Label        string                    `json:"label"`
	ScopeID      *string                   `json:"scopeId"`
	DataPlane    string                    `json:"dataPlane"`
	Aggregatable bool                      `json:"aggregatable"`
	Children     []*KnowledgeHierarchyNode `json:"children"`

	// AccessibleTeams lists the visible team ids of a human node (the same
	// teams that appear as its children).
	AccessibleTeams []string `json:"accessibleTeams,omitempty"`
	// TeamID is the owning team id of a project node (when the project meta
	// names/aliases one of the visible teams).
	TeamID string `json:"teamId,omitempty"`
	// NodeType is the service project-node kind (subproject, phase, ...).
	// It is only set for kind="project_node".
	NodeType string `json:"nodeType,omitempty"`
	// Role is the Team worker-member role ("team_leader" or "worker") for
	// agent nodes.
	Role string `json:"role,omitempty"`
}

// KnowledgeHierarchyResponse is the single JSON document for the navigation
// entry points. Humans, Teams and Projects each contain the full subtree for
// their root kind, so the caller can start from any of them without extra
// requests.
type KnowledgeHierarchyResponse struct {
	Humans                []*KnowledgeHierarchyNode `json:"humans"`
	Teams                 []*KnowledgeHierarchyNode `json:"teams"`
	Projects              []*KnowledgeHierarchyNode `json:"projects"`
	ProjectNodesAvailable bool                      `json:"projectNodesAvailable"`
	Warnings              []string                  `json:"warnings,omitempty"`
}

const (
	hierarchyKindHuman       = "human"
	hierarchyKindTeam        = "team"
	hierarchyKindProject     = "project"
	hierarchyKindProjectNode = "project_node"
	hierarchyKindAgent       = "agent"

	hierarchyDataPlanePC   = "pc"
	hierarchyDataPlaneReMe = "reme"
)

// NewKnowledgeHierarchyHandler builds the read-only hierarchy handler.
func NewKnowledgeHierarchyHandler(c client.Client, namespace string, projects *ProjectHandler) *KnowledgeHierarchyHandler {
	return &KnowledgeHierarchyHandler{client: c, namespace: namespace, projects: projects}
}

// SetProjectNodesReader installs the optional project-node reader. Nil keeps
// the endpoint usable without project nodes (projectNodesAvailable=false).
// claimsAudience is used to build the caller-scoped TaskForge claims.
func (h *KnowledgeHierarchyHandler) SetProjectNodesReader(r ProjectNodesReader, claimsAudience string) *KnowledgeHierarchyHandler {
	h.nodes = r
	h.audience = claimsAudience
	return h
}

func hierarchyScopeID(id string) *string { return &id }

func hierarchyNode(id, kind, label, scopeID, dataPlane string, aggregatable bool) *KnowledgeHierarchyNode {
	var scope *string
	if scopeID != "" {
		scope = hierarchyScopeID(scopeID)
	}
	return &KnowledgeHierarchyNode{
		ID:           id,
		Kind:         kind,
		Label:        label,
		ScopeID:      scope,
		DataPlane:    dataPlane,
		Aggregatable: aggregatable,
		Children:     make([]*KnowledgeHierarchyNode, 0),
	}
}

func hierarchyLabel(preferred ...string) string {
	for _, value := range preferred {
		if v := strings.TrimSpace(value); v != "" {
			return v
		}
	}
	return ""
}

// GetHierarchy answers GET /api/v1/knowledge/hierarchy.
//
// Visibility follows the existing controller helper semantics:
//   - L1 (admin/manager, and the unauthenticated legacy/test path): every
//     human, team, project, worker and project node;
//   - L2 human: only the caller's own human node, the teams in caller.Teams
//     (accessibleTeams plus teams that list the human), their projects and
//     their team-member agents;
//   - team leader: only their own team and that team's projects/agents;
//   - worker: only their own team and that team's projects/agents;
//   - L3 (worker-scoped) human: own human node only (no team/project roots;
//     direct accessibleWorkers are not represented in this v1 tree).
//
// Non-visible resources are omitted (never replaced with placeholders).
// Empty teams/projects/humans still return empty children arrays.
func (h *KnowledgeHierarchyHandler) GetHierarchy(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	caller := authpkg.CallerFromContext(ctx)

	humans, err := h.visibleHumans(ctx, caller)
	if err != nil {
		writeK8sError(w, "knowledge hierarchy: list humans", err)
		return
	}

	var teamList v1beta1.TeamList
	if err := h.client.List(ctx, &teamList, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "knowledge hierarchy: list teams", err)
		return
	}
	visibleTeams := filterHierarchyTeams(caller, teamList.Items)

	var workerList v1beta1.WorkerList
	if err := h.client.List(ctx, &workerList, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "knowledge hierarchy: list workers", err)
		return
	}
	workersByName := make(map[string]*v1beta1.Worker, len(workerList.Items))
	for i := range workerList.Items {
		workersByName[workerList.Items[i].Name] = &workerList.Items[i]
	}

	// Team -> project mapping uses the same access boundary as the project
	// list (the caller's accessible storage prefixes), without a second Team
	// List: projectPrefixesForTeams reuses the list already read above.
	prefixes, crToEffective := projectPrefixesForTeams(teamList.Items)
	accessible := hierarchyAccessiblePrefixes(caller, crToEffective)
	scan, err := h.projects.scanProjectSummaries(ctx, prefixes, accessible, "", false, crToEffective)
	if err != nil {
		writeProjectStorageError(w, err, http.StatusInternalServerError, "knowledge hierarchy: list projects: "+err.Error())
		return
	}
	if scan.storeDown {
		writeStorageUnavailable(w)
		return
	}
	projects := scan.projects
	sort.Slice(projects, func(i, j int) bool {
		if projects[i].ProjectID != projects[j].ProjectID {
			return projects[i].ProjectID < projects[j].ProjectID
		}
		return projects[i].TeamID < projects[j].TeamID
	})

	// Visible teams keyed by both the CR name and the effective storage name
	// (project meta may record either).
	teamByRef := make(map[string]*v1beta1.Team, len(visibleTeams)*2)
	for _, team := range visibleTeams {
		teamByRef[team.Name] = team
	}
	for _, team := range visibleTeams {
		if effective := team.Spec.EffectiveTeamName(team.Name); effective != "" && effective != team.Name {
			if _, exists := teamByRef[effective]; !exists {
				teamByRef[effective] = team
			}
		}
	}

	// Agent nodes are shared by the team, project and human subtrees.
	agentsByTeam := make(map[string][]*KnowledgeHierarchyNode, len(visibleTeams))
	for _, team := range visibleTeams {
		agentsByTeam[team.Name] = hierarchyTeamAgents(team, workersByName)
	}

	// Fetch project nodes in one bounded-concurrency pass (one service call
	// per distinct project id; the list-level fan-out is unavoidable because
	// the service endpoint is per-project). Failures degrade to an empty node
	// list plus a single warning; they never fail the whole tree.
	projectNodeChildren, failedNodeFetches := h.fetchProjectNodes(r, caller, projects)
	warnings := make([]string, 0, 1)
	if failedNodeFetches > 0 {
		warnings = append(warnings, fmt.Sprintf("project nodes unavailable for %d project(s)", failedNodeFetches))
	}

	// Build project subtrees once and reuse the pointers in every root view.
	projectNodesByID := make(map[string]*KnowledgeHierarchyNode, len(projects))
	projectNodesByTeam := make(map[string][]*KnowledgeHierarchyNode, len(visibleTeams))
	for _, project := range projects {
		node := hierarchyNode(project.ProjectID, hierarchyKindProject, hierarchyLabel(project.Title, project.ProjectID),
			"project:"+project.ProjectID, hierarchyDataPlanePC, true)
		node.TeamID = project.TeamID
		for _, child := range projectNodeChildren[project.ProjectID] {
			node.Children = append(node.Children, child)
		}
		if team := teamByRef[project.TeamID]; team != nil {
			node.Children = append(node.Children, agentsByTeam[team.Name]...)
			projectNodesByTeam[team.Name] = append(projectNodesByTeam[team.Name], node)
		}
		projectNodesByID[project.TeamID+"\x00"+project.ProjectID] = node
	}

	teamNodes := make(map[string]*KnowledgeHierarchyNode, len(visibleTeams))
	for _, team := range visibleTeams {
		label := hierarchyLabel(team.Spec.EffectiveTeamName(team.Name), team.Name)
		node := hierarchyNode(team.Name, hierarchyKindTeam, label, "team:"+team.Name, hierarchyDataPlanePC, true)
		for _, project := range projectNodesByTeam[team.Name] {
			node.Children = append(node.Children, project)
		}
		node.Children = append(node.Children, agentsByTeam[team.Name]...)
		teamNodes[team.Name] = node
	}

	// Human subtree: only the teams visible to the caller (for L1 all teams)
	// that the human relates to via accessibleTeams, admin, or humanMembers.
	humanNodes := make([]*KnowledgeHierarchyNode, 0, len(humans))
	for i := range humans {
		human := &humans[i]
		teamIDs := hierarchyHumanTeams(human, visibleTeams)
		node := hierarchyNode(human.Name, hierarchyKindHuman, hierarchyLabel(human.Spec.DisplayName, human.Spec.Username, human.Name),
			"human:"+human.Name, hierarchyDataPlanePC, false)
		node.AccessibleTeams = teamIDs
		for _, teamID := range teamIDs {
			if teamNode := teamNodes[teamID]; teamNode != nil {
				node.Children = append(node.Children, teamNode)
			}
		}
		humanNodes = append(humanNodes, node)
	}
	sort.Slice(humanNodes, func(i, j int) bool { return humanNodes[i].ID < humanNodes[j].ID })

	teamRoots := make([]*KnowledgeHierarchyNode, 0, len(visibleTeams))
	for _, team := range visibleTeams {
		if node := teamNodes[team.Name]; node != nil {
			teamRoots = append(teamRoots, node)
		}
	}
	sort.Slice(teamRoots, func(i, j int) bool { return teamRoots[i].ID < teamRoots[j].ID })

	projectRoots := make([]*KnowledgeHierarchyNode, 0, len(projects))
	for _, project := range projects {
		if node := projectNodesByID[project.TeamID+"\x00"+project.ProjectID]; node != nil {
			projectRoots = append(projectRoots, node)
		}
	}

	httputil.WriteJSON(w, http.StatusOK, KnowledgeHierarchyResponse{
		Humans:                humanNodes,
		Teams:                 teamRoots,
		Projects:              projectRoots,
		ProjectNodesAvailable: h.nodes != nil,
		Warnings:              warnings,
	})
}

// visibleHumans returns the humans the caller may see. L1 lists all; an L2
// human gets only their own Human CR; every other role gets none.
func (h *KnowledgeHierarchyHandler) visibleHumans(ctx context.Context, caller *authpkg.CallerIdentity) ([]v1beta1.Human, error) {
	if caller == nil || caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleManager {
		var list v1beta1.HumanList
		if err := h.client.List(ctx, &list, client.InNamespace(h.namespace)); err != nil {
			return nil, err
		}
		return list.Items, nil
	}
	if caller.Role != authpkg.RoleHuman || caller.Username == "" {
		return nil, nil
	}
	var human v1beta1.Human
	if err := h.client.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: caller.Username}, &human); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return []v1beta1.Human{human}, nil
}

// filterHierarchyTeams applies the caller's team visibility. L1 and the
// legacy/test nil caller see all teams; scoped callers see only teams
// TeamMatches accepts (L2: caller.Teams; leader/worker: caller.Team).
func filterHierarchyTeams(caller *authpkg.CallerIdentity, teams []v1beta1.Team) []*v1beta1.Team {
	out := make([]*v1beta1.Team, 0, len(teams))
	for i := range teams {
		team := &teams[i]
		if caller != nil && caller.Role != authpkg.RoleAdmin && caller.Role != authpkg.RoleManager {
			switch caller.Role {
			case authpkg.RoleHuman, authpkg.RoleTeamLeader, authpkg.RoleWorker:
				if !caller.TeamMatches(team.Name) {
					continue
				}
			default:
				continue
			}
		}
		out = append(out, team)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// hierarchyAccessiblePrefixes mirrors callerAccessiblePrefixes for the
// hierarchy: L1 is unscoped, L2 uses caller.Teams, leaders and workers use
// their single team, and every other identity gets an empty (fail-closed)
// set.
func hierarchyAccessiblePrefixes(caller *authpkg.CallerIdentity, crToEffective map[string]string) map[string]bool {
	if caller == nil || caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleManager {
		return nil
	}
	switch caller.Role {
	case authpkg.RoleHuman:
		if len(caller.Teams) == 0 {
			return map[string]bool{}
		}
		return accessibleTeamPrefixes(caller.Teams, crToEffective)
	case authpkg.RoleTeamLeader, authpkg.RoleWorker:
		if caller.Team == "" {
			return map[string]bool{}
		}
		return accessibleTeamPrefixes([]string{caller.Team}, crToEffective)
	default:
		return map[string]bool{}
	}
}

// hierarchyTeamAgents renders the existing Worker CRs referenced by one Team.
// Dangling workerMember references are skipped: a missing Worker is not an
// agent and must not get a fabricated scope id.
func hierarchyTeamAgents(team *v1beta1.Team, workersByName map[string]*v1beta1.Worker) []*KnowledgeHierarchyNode {
	out := make([]*KnowledgeHierarchyNode, 0, len(team.Spec.WorkerMembers))
	seen := make(map[string]bool, len(team.Spec.WorkerMembers))
	for _, ref := range team.Spec.WorkerMembers {
		if seen[ref.Name] {
			continue
		}
		seen[ref.Name] = true
		worker := workersByName[ref.Name]
		if worker == nil {
			continue
		}
		role := ref.Role
		if role == "" {
			role = "worker"
		}
		node := hierarchyNode(worker.Name, hierarchyKindAgent, hierarchyLabel(worker.Spec.EffectiveWorkerName(worker.Name), worker.Name),
			"agent:"+worker.Name, hierarchyDataPlaneReMe, true)
		node.Role = role
		out = append(out, node)
	}
	sort.Slice(out, func(i, j int) bool {
		// The team leader comes first, then workers by id.
		if (out[i].Role == "team_leader") != (out[j].Role == "team_leader") {
			return out[i].Role == "team_leader"
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// hierarchyHumanTeams returns the visible team ids related to the human:
// Human.spec.accessibleTeams plus teams whose spec.admin/humanMembers names
// the human (the same union the Matrix authenticator uses to build L2
// caller.Teams).
func hierarchyHumanTeams(human *v1beta1.Human, visibleTeams []*v1beta1.Team) []string {
	accessible := make(map[string]bool, len(human.Spec.AccessibleTeams))
	for _, name := range human.Spec.AccessibleTeams {
		if name = strings.TrimSpace(name); name != "" {
			accessible[name] = true
		}
	}
	out := make([]string, 0)
	for _, team := range visibleTeams {
		member := accessible[team.Name] || accessible[team.Spec.EffectiveTeamName(team.Name)]
		if !member && team.Spec.Admin != nil {
			admin := team.Spec.Admin
			member = admin.Name == human.Name ||
				(admin.MatrixUserID != "" && admin.MatrixUserID == human.Status.MatrixUserID)
		}
		if !member {
			for _, memberSpec := range team.Spec.HumanMembers {
				if memberSpec.Name == human.Name ||
					(memberSpec.MatrixUserID != "" && memberSpec.MatrixUserID == human.Status.MatrixUserID) {
					member = true
					break
				}
			}
		}
		if member {
			out = append(out, team.Name)
		}
	}
	sort.Strings(out)
	return out
}

// serviceProjectNode is the subset of work.project_nodes carried into the
// navigation tree. It is display-only: no KB scope and no aggregation.
type serviceProjectNode struct {
	NodeID       string `json:"node_id"`
	ParentNodeID string `json:"parent_node_id"`
	NodeKind     string `json:"node_kind"`
	Name         string `json:"name"`
}

type serviceProjectNodesResponse struct {
	Nodes []serviceProjectNode `json:"nodes"`
}

// buildProjectNodeTree nests the flat service node list by parent_node_id,
// preserving the service's path order (children follow their parent's
// position in the list).
func buildProjectNodeTree(nodes []serviceProjectNode) []*KnowledgeHierarchyNode {
	byID := make(map[string]*KnowledgeHierarchyNode, len(nodes))
	for _, raw := range nodes {
		node := hierarchyNode(raw.NodeID, hierarchyKindProjectNode, hierarchyLabel(raw.Name, raw.NodeID), "", hierarchyDataPlanePC, false)
		node.NodeType = raw.NodeKind
		byID[raw.NodeID] = node
	}
	roots := make([]*KnowledgeHierarchyNode, 0)
	for _, raw := range nodes {
		node := byID[raw.NodeID]
		if node == nil {
			continue
		}
		if parent := byID[raw.ParentNodeID]; raw.ParentNodeID != "" && parent != nil && parent != node {
			parent.Children = append(parent.Children, node)
			continue
		}
		roots = append(roots, node)
	}
	return roots
}

// fetchProjectNodes reads the service project-node trees for the visible
// projects. It makes at most one call per distinct project id, bounded to 8
// concurrent requests. Any failure degrades only that project's display
// children (and increments the warning count); the tree itself is still
// usable. When no reader is configured it returns empty maps and 0 failures.
func (h *KnowledgeHierarchyHandler) fetchProjectNodes(r *http.Request, caller *authpkg.CallerIdentity, projects []projectSummary) (map[string][]*KnowledgeHierarchyNode, int) {
	out := make(map[string][]*KnowledgeHierarchyNode)
	if h.nodes == nil || len(projects) == 0 {
		return out, 0
	}
	ids := make([]string, 0, len(projects))
	seen := make(map[string]bool, len(projects))
	for _, project := range projects {
		if project.ProjectID == "" || seen[project.ProjectID] {
			continue
		}
		seen[project.ProjectID] = true
		ids = append(ids, project.ProjectID)
	}
	if len(ids) == 0 {
		return out, 0
	}
	sort.Strings(ids)

	ctx := r.Context()
	if caller != nil {
		ctx = taskforge.WithClaims(ctx, taskForgeClaims(caller, r, h.audience))
	}
	type result struct {
		nodes []serviceProjectNode
		err   error
	}
	results := make([]result, len(ids))
	const nodeConcurrency = 8
	sem := make(chan struct{}, nodeConcurrency)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, id string) {
			defer wg.Done()
			defer func() { <-sem }()
			raw, err := h.nodes.ListProjectNodes(ctx, id)
			if err != nil {
				results[i] = result{err: err}
				return
			}
			var doc serviceProjectNodesResponse
			if err := json.Unmarshal(raw, &doc); err != nil {
				results[i] = result{err: err}
				return
			}
			results[i] = result{nodes: doc.Nodes}
		}(i, id)
	}
	wg.Wait()

	failed := 0
	for i, id := range ids {
		if results[i].err != nil {
			failed++
			continue
		}
		out[id] = buildProjectNodeTree(results[i].nodes)
	}
	return out, failed
}
