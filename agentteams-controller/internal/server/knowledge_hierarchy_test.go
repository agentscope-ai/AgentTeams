package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// hierarchyStubNodesReader records every project-node call (and the caller
// claims it carried) and serves per-project canned responses.
type hierarchyStubNodesReader struct {
	mu        sync.Mutex
	responses map[string]string
	errs      map[string]error
	calls     []string
	claims    []taskforge.Claims
}

func (s *hierarchyStubNodesReader) ListProjectNodes(ctx context.Context, projectUID string) ([]byte, error) {
	s.mu.Lock()
	s.calls = append(s.calls, projectUID)
	if claims, ok := taskforge.ClaimsFromContext(ctx); ok {
		s.claims = append(s.claims, claims)
	}
	s.mu.Unlock()
	if err := s.errs[projectUID]; err != nil {
		return nil, err
	}
	if body, ok := s.responses[projectUID]; ok {
		return []byte(body), nil
	}
	return []byte(`{"project_id":"` + projectUID + `","nodes":[]}`), nil
}

func hierarchyFixtureObjects() ([]runtime.Object, *ossfake.Memory) {
	store := ossfake.NewMemory()
	putProject(store, "teams/alpha/shared/projects/p1/meta.json", map[string]any{
		"project_id": "p1", "title": "Alpha Project", "name": "Alpha Project",
		"team_id": "alpha", "status": "active", "plan_type": "dag", "mode": "team",
	})
	putProject(store, "teams/beta/shared/projects/p2/meta.json", map[string]any{
		"project_id": "p2", "title": "Beta Project", "team_id": "beta", "status": "active",
	})
	putProject(store, "teams/gamma/shared/projects/p3/meta.json", map[string]any{
		"project_id": "p3", "title": "Gamma Project", "team_id": "gamma", "status": "active",
	})

	objs := []runtime.Object{
		&v1beta1.Human{
			ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"},
			Spec:       v1beta1.HumanSpec{DisplayName: "Alice", PermissionLevel: 2, AccessibleTeams: []string{"alpha-team"}},
		},
		&v1beta1.Human{
			ObjectMeta: metav1.ObjectMeta{Name: "bob", Namespace: "default"},
			Spec:       v1beta1.HumanSpec{DisplayName: "Bob", PermissionLevel: 2, AccessibleTeams: []string{"beta-team"}},
		},
		&v1beta1.Human{
			ObjectMeta: metav1.ObjectMeta{Name: "carol", Namespace: "default"},
			Spec:       v1beta1.HumanSpec{DisplayName: "Carol", PermissionLevel: 2},
		},
		&v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{Name: "alpha-team", Namespace: "default"},
			Spec: v1beta1.TeamSpec{
				TeamName: "alpha",
				WorkerMembers: []v1beta1.TeamWorkerRef{
					{Name: "alpha-lead", Role: "team_leader"},
					{Name: "w1", Role: "worker"},
					{Name: "ghost", Role: "worker"},
				},
			},
		},
		&v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{Name: "beta-team", Namespace: "default"},
			Spec: v1beta1.TeamSpec{
				TeamName:      "beta",
				WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "beta-w1", Role: "worker"}},
			},
		},
		&v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{Name: "gamma-team", Namespace: "default"},
			Spec: v1beta1.TeamSpec{
				TeamName:      "gamma",
				Admin:         &v1beta1.TeamAdminSpec{Name: "bob"},
				WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "gamma-w1", Role: "worker"}},
			},
		},
		&v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{Name: "empty-team", Namespace: "default"},
			Spec:       v1beta1.TeamSpec{TeamName: "empty"},
		},
		&v1beta1.Worker{
			ObjectMeta: metav1.ObjectMeta{Name: "alpha-lead", Namespace: "default"},
			Spec:       v1beta1.WorkerSpec{WorkerName: "Alpha Lead"},
		},
		&v1beta1.Worker{
			ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default"},
			Spec:       v1beta1.WorkerSpec{WorkerName: "W1"},
		},
		&v1beta1.Worker{
			ObjectMeta: metav1.ObjectMeta{Name: "beta-w1", Namespace: "default"},
			Spec:       v1beta1.WorkerSpec{WorkerName: "Beta W1"},
		},
		&v1beta1.Worker{
			ObjectMeta: metav1.ObjectMeta{Name: "gamma-w1", Namespace: "default"},
			Spec:       v1beta1.WorkerSpec{WorkerName: "Gamma W1"},
		},
	}
	return objs, store
}

func newHierarchyFixture(t *testing.T) (client.Client, *ossfake.Memory) {
	t.Helper()
	objs, store := hierarchyFixtureObjects()
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(objs...).Build()
	return k8s, store
}

func newHierarchyHandler(t *testing.T, k8s client.Client, store *ossfake.Memory, reader ProjectNodesReader) *KnowledgeHierarchyHandler {
	t.Helper()
	var storage oss.StorageClient = &mcLikeOSS{Memory: store}
	h := NewKnowledgeHierarchyHandler(k8s, "default", NewProjectHandler(k8s, "default", storage))
	if reader != nil {
		h.SetProjectNodesReader(reader, "agentteams-service")
	}
	return h
}

func hierarchyRequest(t *testing.T, h *KnowledgeHierarchyHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/knowledge/hierarchy", nil)
	req = withCaller(req, caller)
	h.GetHierarchy(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	return rec
}

func decodeHierarchyResponse(t *testing.T, rec *httptest.ResponseRecorder) KnowledgeHierarchyResponse {
	t.Helper()
	var resp KnowledgeHierarchyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode hierarchy response: %v\nbody: %s", err, rec.Body.String())
	}
	return resp
}

func hierarchyNodeByID(nodes []*KnowledgeHierarchyNode, id string) *KnowledgeHierarchyNode {
	for _, node := range nodes {
		if node.ID == id {
			return node
		}
	}
	return nil
}

func hierarchyChildIDs(node *KnowledgeHierarchyNode) []string {
	out := make([]string, 0, len(node.Children))
	for _, child := range node.Children {
		out = append(out, child.ID)
	}
	return out
}

func hierarchyIDSet(nodes []*KnowledgeHierarchyNode) map[string]bool {
	out := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		out[node.ID] = true
	}
	return out
}

func hierarchyScope(node *KnowledgeHierarchyNode) string {
	if node == nil || node.ScopeID == nil {
		return ""
	}
	return *node.ScopeID
}

func TestKnowledgeHierarchyL1Tree(t *testing.T) {
	k8s, store := newHierarchyFixture(t)
	reader := &hierarchyStubNodesReader{responses: map[string]string{
		"p1": `{"project_id":"p1","nodes":[
			{"node_id":"n1","project_uid":"p1","parent_node_id":"","node_kind":"phase","name":"Phase 1","path":"n1"},
			{"node_id":"n2","project_uid":"p1","parent_node_id":"n1","node_kind":"module","name":"Module A","path":"n1/n2"}]}`,
	}}
	h := newHierarchyHandler(t, k8s, store, reader)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "root"}
	resp := decodeHierarchyResponse(t, hierarchyRequest(t, h, caller))

	if !resp.ProjectNodesAvailable {
		t.Fatal("projectNodesAvailable = false, want true")
	}
	if got := hierarchyIDSet(resp.Humans); len(got) != 3 || !got["alice"] || !got["bob"] || !got["carol"] {
		t.Fatalf("human ids = %v", got)
	}
	if got := hierarchyIDSet(resp.Teams); len(got) != 4 ||
		!got["alpha-team"] || !got["beta-team"] || !got["gamma-team"] || !got["empty-team"] {
		t.Fatalf("team ids = %v", got)
	}
	if got := hierarchyIDSet(resp.Projects); len(got) != 3 || !got["p1"] || !got["p2"] || !got["p3"] {
		t.Fatalf("project ids = %v", got)
	}

	// Human -> team membership: accessibleTeams plus teams whose admin /
	// humanMembers names the human (bob is gamma's admin).
	alice := hierarchyNodeByID(resp.Humans, "alice")
	bob := hierarchyNodeByID(resp.Humans, "bob")
	carol := hierarchyNodeByID(resp.Humans, "carol")
	if alice == nil || bob == nil || carol == nil {
		t.Fatal("expected alice, bob and carol human nodes")
	}
	if hierarchyScope(alice) != "human:alice" || alice.Aggregatable || alice.DataPlane != "pc" || alice.Label != "Alice" {
		t.Fatalf("alice node = %+v", alice)
	}
	if got := strings.Join(alice.AccessibleTeams, ","); got != "alpha-team" {
		t.Fatalf("alice accessibleTeams = %q", got)
	}
	if got := strings.Join(hierarchyChildIDs(alice), ","); got != "alpha-team" {
		t.Fatalf("alice children = %q", got)
	}
	if got := strings.Join(bob.AccessibleTeams, ","); got != "beta-team,gamma-team" {
		t.Fatalf("bob accessibleTeams = %q", got)
	}
	if got := strings.Join(hierarchyChildIDs(bob), ","); got != "beta-team,gamma-team" {
		t.Fatalf("bob children = %q", got)
	}
	if len(carol.Children) != 0 {
		t.Fatalf("carol children = %v, want none", hierarchyChildIDs(carol))
	}

	// Team -> projects + agents; dangling worker members are skipped.
	alpha := hierarchyNodeByID(resp.Teams, "alpha-team")
	if alpha == nil {
		t.Fatal("expected alpha-team node")
	}
	if hierarchyScope(alpha) != "team:alpha-team" || alpha.Label != "alpha" || !alpha.Aggregatable || alpha.DataPlane != "pc" {
		t.Fatalf("alpha node = %+v", alpha)
	}
	if got := strings.Join(hierarchyChildIDs(alpha), ","); got != "p1,alpha-lead,w1" {
		t.Fatalf("alpha children = %q", got)
	}
	empty := hierarchyNodeByID(resp.Teams, "empty-team")
	if empty == nil || empty.Children == nil || len(empty.Children) != 0 {
		t.Fatalf("empty team children = %#v, want non-nil empty array", empty)
	}

	// Project -> display nodes + team agents.
	p1 := hierarchyNodeByID(resp.Projects, "p1")
	if p1 == nil {
		t.Fatal("expected p1 project node")
	}
	if hierarchyScope(p1) != "project:p1" || p1.Label != "Alpha Project" || !p1.Aggregatable || p1.DataPlane != "pc" {
		t.Fatalf("p1 node = %+v", p1)
	}
	if p1.TeamID != "alpha" {
		t.Fatalf("p1 teamId = %q, want alpha", p1.TeamID)
	}
	if got := strings.Join(hierarchyChildIDs(p1), ","); got != "n1,alpha-lead,w1" {
		t.Fatalf("p1 children = %q", got)
	}
	n1 := hierarchyNodeByID(p1.Children, "n1")
	if n1 == nil {
		t.Fatalf("project node children = %v", hierarchyChildIDs(p1))
	}
	n2 := hierarchyNodeByID(n1.Children, "n2")
	if n2 == nil {
		t.Fatalf("n1 children = %v, want n2", hierarchyChildIDs(n1))
	}
	if n1.Kind != "project_node" || n1.NodeType != "phase" || n1.ScopeID != nil || n1.DataPlane != "pc" || n1.Aggregatable {
		t.Fatalf("n1 node = %+v", n1)
	}
	if n2.NodeType != "module" || strings.Join(hierarchyChildIDs(n1), ",") != "n2" {
		t.Fatalf("n2 = %+v, n1 children = %v", n2, hierarchyChildIDs(n1))
	}

	// Agent node fields.
	agent := hierarchyNodeByID(alpha.Children, "w1")
	if agent == nil {
		t.Fatal("expected w1 agent node")
	}
	if agent.Kind != "agent" || hierarchyScope(agent) != "agent:w1" || agent.DataPlane != "reme" ||
		!agent.Aggregatable || agent.Role != "worker" || agent.Label != "W1" {
		t.Fatalf("w1 node = %+v", agent)
	}
	lead := hierarchyNodeByID(alpha.Children, "alpha-lead")
	if lead == nil || lead.Role != "team_leader" {
		t.Fatalf("alpha-lead node = %+v", lead)
	}
	if hierarchyNodeByID(alpha.Children, "ghost") != nil {
		t.Fatal("dangling workerMember must not become an agent node")
	}
}

func TestKnowledgeHierarchyL2FiltersAndClaims(t *testing.T) {
	k8s, store := newHierarchyFixture(t)
	reader := &hierarchyStubNodesReader{responses: map[string]string{
		"p1": `{"project_id":"p1","nodes":[{"node_id":"n1","parent_node_id":"","node_kind":"subproject","name":"Sub"}]}`,
	}}
	h := newHierarchyHandler(t, k8s, store, reader)
	caller := &authpkg.CallerIdentity{
		Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha-team"}, HumanPermissionLevel: 2,
	}
	resp := decodeHierarchyResponse(t, hierarchyRequest(t, h, caller))

	if len(resp.Humans) != 1 || resp.Humans[0].ID != "alice" {
		t.Fatalf("humans = %v, want only alice", hierarchyIDSet(resp.Humans))
	}
	if len(resp.Teams) != 1 || resp.Teams[0].ID != "alpha-team" {
		t.Fatalf("teams = %v, want only alpha-team", hierarchyIDSet(resp.Teams))
	}
	if len(resp.Projects) != 1 || resp.Projects[0].ID != "p1" {
		t.Fatalf("projects = %v, want only p1", hierarchyIDSet(resp.Projects))
	}
	if got := strings.Join(hierarchyChildIDs(resp.Humans[0]), ","); got != "alpha-team" {
		t.Fatalf("alice children = %q", got)
	}
	if got := strings.Join(hierarchyChildIDs(resp.Teams[0]), ","); got != "p1,alpha-lead,w1" {
		t.Fatalf("alpha children = %q", got)
	}
	if hierarchyNodeByID(resp.Teams[0].Children, "beta-w1") != nil ||
		hierarchyNodeByID(resp.Teams[0].Children, "gamma-w1") != nil {
		t.Fatal("other-team agent leaked into alice's tree")
	}

	// The service project-node read must carry the caller-scoped claims (the
	// service ACL is the boundary for project nodes).
	reader.mu.Lock()
	calls := append([]string(nil), reader.calls...)
	claims := append([]taskforge.Claims(nil), reader.claims...)
	reader.mu.Unlock()
	if len(calls) != 1 || calls[0] != "p1" {
		t.Fatalf("project node calls = %v, want [p1]", calls)
	}
	if len(claims) != 1 {
		t.Fatalf("captured claims = %v, want one", claims)
	}
	got := claims[0]
	if got.ActorType != taskforge.ActorHuman || got.ActorID != "alice" || got.TeamID != "alpha-team" ||
		got.Human || got.Audience != "agentteams-service" {
		t.Fatalf("project node claims = %+v", got)
	}

	// A second accessible team is carried as the comma-separated multi-team
	// claim the service evaluates across memberships.
	reader2 := &hierarchyStubNodesReader{}
	h2 := newHierarchyHandler(t, k8s, store, reader2)
	bob := &authpkg.CallerIdentity{
		Role: authpkg.RoleHuman, Username: "bob", Teams: []string{"beta-team", "gamma-team"}, HumanPermissionLevel: 2,
	}
	resp = decodeHierarchyResponse(t, hierarchyRequest(t, h2, bob))
	if got := hierarchyIDSet(resp.Teams); len(got) != 2 || !got["beta-team"] || !got["gamma-team"] {
		t.Fatalf("bob teams = %v, want beta-team+gamma-team", got)
	}
	if got := hierarchyIDSet(resp.Projects); len(got) != 2 || !got["p2"] || !got["p3"] {
		t.Fatalf("bob projects = %v, want p2+p3", got)
	}
	reader2.mu.Lock()
	bobClaims := append([]taskforge.Claims(nil), reader2.claims...)
	reader2.mu.Unlock()
	if len(bobClaims) == 0 || bobClaims[0].TeamID != "beta-team,gamma-team" {
		t.Fatalf("bob project node claims = %+v", bobClaims)
	}
}

func TestKnowledgeHierarchyL2OtherTeamHidden(t *testing.T) {
	k8s, store := newHierarchyFixture(t)
	reader := &hierarchyStubNodesReader{}
	h := newHierarchyHandler(t, k8s, store, reader)

	// alice only has alpha-team: beta projects, beta/gamma agents and the
	// other humans must not appear anywhere.
	alice := &authpkg.CallerIdentity{
		Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha-team"}, HumanPermissionLevel: 2,
	}
	resp := decodeHierarchyResponse(t, hierarchyRequest(t, h, alice))
	text, _ := json.Marshal(resp)
	for _, secret := range []string{`"beta-team"`, `"gamma-team"`, `"p2"`, `"p3"`, `"beta-w1"`, `"gamma-w1"`, `"bob"`, `"carol"`} {
		if strings.Contains(string(text), secret) {
			t.Fatalf("out-of-scope value %s leaked in %s", secret, text)
		}
	}

	// carol has no accessible teams: own human only, no projects/teams and no
	// service project-node call.
	reader.mu.Lock()
	callsBefore := len(reader.calls)
	reader.mu.Unlock()
	carol := &authpkg.CallerIdentity{
		Role: authpkg.RoleHuman, Username: "carol", HumanPermissionLevel: 2,
	}
	resp = decodeHierarchyResponse(t, hierarchyRequest(t, h, carol))
	if len(resp.Humans) != 1 || resp.Humans[0].ID != "carol" || len(resp.Teams) != 0 || len(resp.Projects) != 0 {
		t.Fatalf("carol response = humans:%v teams:%v projects:%v",
			hierarchyIDSet(resp.Humans), hierarchyIDSet(resp.Teams), hierarchyIDSet(resp.Projects))
	}
	reader.mu.Lock()
	callsAfter := len(reader.calls)
	reader.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatalf("project node calls for team-less carol = %d, want 0", callsAfter-callsBefore)
	}
}

func TestKnowledgeHierarchyTeamLeaderAndWorker(t *testing.T) {
	k8s, store := newHierarchyFixture(t)
	reader := &hierarchyStubNodesReader{}
	h := newHierarchyHandler(t, k8s, store, reader)

	cases := []struct {
		name   string
		caller *authpkg.CallerIdentity
	}{
		{name: "team leader", caller: &authpkg.CallerIdentity{
			Role: authpkg.RoleTeamLeader, Username: "alpha-lead", WorkerName: "alpha-lead", Team: "alpha-team",
		}},
		{name: "worker", caller: &authpkg.CallerIdentity{
			Role: authpkg.RoleWorker, Username: "w1", WorkerName: "w1", Team: "alpha-team",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := decodeHierarchyResponse(t, hierarchyRequest(t, h, tc.caller))
			if len(resp.Humans) != 0 {
				t.Fatalf("humans = %v, want none", hierarchyIDSet(resp.Humans))
			}
			if len(resp.Teams) != 1 || resp.Teams[0].ID != "alpha-team" {
				t.Fatalf("teams = %v, want only alpha-team", hierarchyIDSet(resp.Teams))
			}
			if len(resp.Projects) != 1 || resp.Projects[0].ID != "p1" {
				t.Fatalf("projects = %v, want only p1", hierarchyIDSet(resp.Projects))
			}
			if got := strings.Join(hierarchyChildIDs(resp.Teams[0]), ","); got != "p1,alpha-lead,w1" {
				t.Fatalf("alpha children = %q", got)
			}
		})
	}
}

func TestKnowledgeHierarchyEmptyResponse(t *testing.T) {
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).Build()
	store := ossfake.NewMemory()
	h := newHierarchyHandler(t, k8s, store, nil)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "root"}
	rec := hierarchyRequest(t, h, caller)
	resp := decodeHierarchyResponse(t, rec)
	if resp.ProjectNodesAvailable {
		t.Fatal("projectNodesAvailable = true without a reader")
	}
	if resp.Humans == nil || len(resp.Humans) != 0 {
		t.Fatalf("humans = %#v, want non-nil empty slice", resp.Humans)
	}
	if resp.Teams == nil || len(resp.Teams) != 0 {
		t.Fatalf("teams = %#v, want non-nil empty slice", resp.Teams)
	}
	if resp.Projects == nil || len(resp.Projects) != 0 {
		t.Fatalf("projects = %#v, want non-nil empty slice", resp.Projects)
	}
	// The wire shape must use arrays, not nulls.
	body := rec.Body.String()
	for _, want := range []string{`"humans":[]`, `"teams":[]`, `"projects":[]`} {
		if !strings.Contains(body, want) {
			t.Fatalf("body %s missing %s", body, want)
		}
	}
}

func TestKnowledgeHierarchyProjectNodesFailureAndUnavailable(t *testing.T) {
	k8s, store := newHierarchyFixture(t)
	reader := &hierarchyStubNodesReader{
		responses: map[string]string{
			"p1": `{"project_id":"p1","nodes":[{"node_id":"n1","node_kind":"phase","name":"Phase 1"}]}`,
		},
		errs: map[string]error{"p3": errors.New("service unavailable")},
	}
	h := newHierarchyHandler(t, k8s, store, reader)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "root"}
	resp := decodeHierarchyResponse(t, hierarchyRequest(t, h, caller))
	if !resp.ProjectNodesAvailable {
		t.Fatal("projectNodesAvailable = false with a reader")
	}
	if len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "1 project") {
		t.Fatalf("warnings = %v, want one failed-project warning", resp.Warnings)
	}
	// The failed project stays visible and keeps its team agents; only the
	// service-owned display nodes degrade.
	p3 := hierarchyNodeByID(resp.Projects, "p3")
	if p3 == nil {
		t.Fatal("p3 disappeared after a project-node read failure")
	}
	if got := strings.Join(hierarchyChildIDs(p3), ","); got != "gamma-w1" {
		t.Fatalf("p3 children = %q, want only gamma-w1", got)
	}
	// Successful projects keep their nodes.
	p1 := hierarchyNodeByID(resp.Projects, "p1")
	if p1 == nil || hierarchyNodeByID(p1.Children, "n1") == nil {
		t.Fatalf("p1 nodes missing: %+v", p1)
	}

	// Without a reader, project nodes are honestly unavailable and the tree
	// still contains projects/agents.
	h2 := newHierarchyHandler(t, k8s, store, nil)
	resp = decodeHierarchyResponse(t, hierarchyRequest(t, h2, caller))
	if resp.ProjectNodesAvailable {
		t.Fatal("projectNodesAvailable = true without a reader")
	}
	if len(resp.Warnings) != 0 {
		t.Fatalf("warnings = %v, want none", resp.Warnings)
	}
	p1 = hierarchyNodeByID(resp.Projects, "p1")
	if got := strings.Join(hierarchyChildIDs(p1), ","); got != "alpha-lead,w1" {
		t.Fatalf("p1 children without nodes = %q", got)
	}
}

func TestKnowledgeHierarchySameProjectIDAcrossTeams(t *testing.T) {
	store := ossfake.NewMemory()
	putProject(store, "teams/alpha/shared/projects/dup/meta.json", map[string]any{
		"project_id": "dup", "title": "Alpha Dup", "team_id": "alpha",
	})
	putProject(store, "teams/beta/shared/projects/dup/meta.json", map[string]any{
		"project_id": "dup", "title": "Beta Dup", "team_id": "beta",
	})
	objs := []runtime.Object{
		&v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{Name: "alpha-team", Namespace: "default"},
			Spec:       v1beta1.TeamSpec{TeamName: "alpha"},
		},
		&v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{Name: "beta-team", Namespace: "default"},
			Spec:       v1beta1.TeamSpec{TeamName: "beta"},
		},
	}
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(objs...).Build()
	h := newHierarchyHandler(t, k8s, store, nil)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "root"}
	resp := decodeHierarchyResponse(t, hierarchyRequest(t, h, caller))
	if len(resp.Projects) != 2 {
		t.Fatalf("projects = %+v, want two rows for same project id in different teams", resp.Projects)
	}
	labels := map[string]string{}
	teams := map[string]string{}
	for _, p := range resp.Projects {
		if p.ID != "dup" {
			t.Fatalf("project id = %q, want dup", p.ID)
		}
		if hierarchyScope(p) != "project:dup" {
			t.Fatalf("scope = %q, want project:dup", hierarchyScope(p))
		}
		labels[p.Label] = p.TeamID
		teams[p.TeamID] = strings.Join(hierarchyChildIDs(p), ",")
	}
	if labels["Alpha Dup"] != "alpha" || labels["Beta Dup"] != "beta" {
		t.Fatalf("project labels/team ids = %v", labels)
	}
	alpha := hierarchyNodeByID(resp.Teams, "alpha-team")
	beta := hierarchyNodeByID(resp.Teams, "beta-team")
	if alpha == nil || beta == nil {
		t.Fatal("expected alpha-team and beta-team nodes")
	}
	if got := strings.Join(hierarchyChildIDs(alpha), ","); got != "dup" {
		t.Fatalf("alpha children = %q", got)
	}
	if got := strings.Join(hierarchyChildIDs(beta), ","); got != "dup" {
		t.Fatalf("beta children = %q", got)
	}
}

// hierarchyStaticAuthenticator is a fixed-token Authenticator for route tests.
type hierarchyStaticAuthenticator struct {
	token  string
	caller *authpkg.CallerIdentity
}

func (a hierarchyStaticAuthenticator) Authenticate(_ context.Context, token string) (*authpkg.CallerIdentity, error) {
	if token != a.token {
		return nil, errors.New("invalid token")
	}
	return a.caller, nil
}

func TestKnowledgeHierarchyRouteRegistersAndAuthorizes(t *testing.T) {
	k8s, store := newHierarchyFixture(t)
	caller := &authpkg.CallerIdentity{
		Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha-team"}, HumanPermissionLevel: 2,
	}
	mw := authpkg.NewMiddleware(
		hierarchyStaticAuthenticator{token: "test-token", caller: caller},
		nil, authpkg.NewAuthorizer(), k8s, "default",
	)
	var storage oss.StorageClient = &mcLikeOSS{Memory: store}
	srv := NewHTTPServer(":0", ServerDeps{
		Client: k8s, Namespace: "default", OSS: storage, AuthMw: mw,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/knowledge/hierarchy", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp KnowledgeHierarchyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v body=%s", err, rec.Body.String())
	}
	if len(resp.Humans) != 1 || resp.Humans[0].ID != "alice" {
		t.Fatalf("route humans = %v, want only alice", hierarchyIDSet(resp.Humans))
	}
	if got := hierarchyIDSet(resp.Teams); len(got) != 1 || !got["alpha-team"] {
		t.Fatalf("route teams = %v", got)
	}

	// Missing credentials are rejected by the shared middleware before the
	// handler runs.
	unauth := httptest.NewRequest(http.MethodGet, "/api/v1/knowledge/hierarchy", nil)
	rec = httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, unauth)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}
}
