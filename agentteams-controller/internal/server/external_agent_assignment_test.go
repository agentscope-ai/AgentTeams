package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func externalAssignmentOwner(teams ...string) *v1beta1.Human {
	return &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{Username: "alice", PermissionLevel: 2, AccessibleTeams: teams},
	}
}

func externalAssignmentAgent(role string) *v1beta1.ExternalAgent {
	return &v1beta1.ExternalAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "assistant", Namespace: "default"},
		Spec: v1beta1.ExternalAgentSpec{
			Name: "assistant", Type: v1beta1.ExternalAgentTypeExternal, OwnerHuman: "alice", Role: role,
		},
		Status: v1beta1.ExternalAgentStatus{
			Status: v1beta1.ExternalAgentStatusBound, MatrixUserID: "@assistant:test",
			BindingTokenHash: "deadbeef", BindingExpiresAt: "2099-01-01T00:00:00Z",
		},
	}
}

func externalAssignmentClient(t *testing.T, objects ...runtime.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithRuntimeObjects(objects...).Build()
}

func TestExternalAgentAssignableByOwnerAndOwnerTeamLeaderOnly(t *testing.T) {
	owner := externalAssignmentOwner("alpha")
	agent := externalAssignmentAgent(v1beta1.ExternalAgentRoleAssistant)
	k := externalAssignmentClient(t, owner, agent)

	cases := []struct {
		name   string
		caller *authpkg.CallerIdentity
		team   string
		want   bool
	}{
		{"owner H direct assignment", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha"}}, "", true},
		{"owner H on owner team", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha"}}, "alpha", true},
		{"leader of owner team", &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-a", Team: "alpha"}, "alpha", true},
		{"leader of other team denied", &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-b", Team: "beta"}, "beta", false},
		{"other human denied", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "bob", Teams: []string{"alpha"}}, "alpha", false},
		{"other admin denied", &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "root"}, "alpha", false},
		{"external agent cannot assign", &authpkg.CallerIdentity{Role: authpkg.RoleExternalAgent, Username: "assistant", Teams: []string{"alpha"}}, "alpha", false},
		{"owner on non-owner team", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha"}}, "beta", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), tc.caller, tc.team, agent)
			if got != tc.want {
				t.Fatalf("assignable = %v, want %v", got, tc.want)
			}
		})
	}
	revoked := agent.DeepCopy()
	revoked.Status.Status = v1beta1.ExternalAgentStatusRevoked
	revoked.Status.BindingTokenHash = ""
	if externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), cases[0].caller, "alpha", revoked) {
		t.Fatal("revoked external agent must not be assignable")
	}
	// DelegatedTeams narrows the owner's team scope.
	ownerBoth := externalAssignmentOwner("alpha", "beta")
	delegated := agent.DeepCopy()
	delegated.Spec.DelegatedTeams = []string{"beta"}
	k2 := externalAssignmentClient(t, ownerBoth, delegated)
	if externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k2, "default"), &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-a", Team: "alpha"}, "alpha", delegated) {
		t.Fatal("delegatedTeams must exclude the alpha leader")
	}
	if !externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k2, "default"), &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-b", Team: "beta"}, "beta", delegated) {
		t.Fatal("delegated team leader should be allowed")
	}
	// The assistant (secretary) stays assignable by the owner-team leader.
	assistant := externalAssignmentAgent(v1beta1.ExternalAgentRoleAssistant)
	k3 := externalAssignmentClient(t, owner, assistant)
	if !externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k3, "default"), cases[2].caller, "alpha", assistant) {
		t.Fatal("assistant must be assignable by the owner-team leader")
	}
	// A worker is team-owned: only the Leader of its own Team may assign it.
	workerTeam := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			TeamName:             "alpha",
			HumanMembers:         []v1beta1.TeamMemberSpec{{Name: "alice", Role: "coordinator"}},
			ExternalAgentMembers: []v1beta1.TeamExternalAgentRef{{Name: "assistant"}},
		},
	}
	worker := externalAssignmentAgent(v1beta1.ExternalAgentRoleWorker)
	worker.Spec.Team = "alpha"
	worker.Spec.OwnerHuman = ""
	k4 := externalAssignmentClient(t, owner, workerTeam, worker)
	if externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k4, "default"), cases[0].caller, "alpha", worker) {
		t.Fatal("the owner must not assign another team's external worker")
	}
	if !externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k4, "default"), cases[2].caller, "alpha", worker) {
		t.Fatal("the worker's own team leader must be able to assign it")
	}
}

func TestExternalAgentRosterVisibleOnlyInOwnerTeams(t *testing.T) {
	owner := externalAssignmentOwner("alpha")
	agent := externalAssignmentAgent(v1beta1.ExternalAgentRoleAssistant)
	k := externalAssignmentClient(t, owner, agent)
	alpha, err := externalAgentsForTeam(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), "alpha")
	if err != nil || len(alpha) != 1 || alpha[0].Name != "assistant" {
		t.Fatalf("alpha roster = %+v err=%v, want assistant", alpha, err)
	}
	beta, err := externalAgentsForTeam(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), "beta")
	if err != nil || len(beta) != 0 {
		t.Fatalf("beta roster = %+v err=%v, want empty", beta, err)
	}
}

func TestTaskPlanAcceptsOwnerTeamExternalAgentWithoutTeamMembership(t *testing.T) {
	h, _, caller, mx := taskPlanFixture(t)
	owner := externalAssignmentOwner("alpha")
	agent := externalAssignmentAgent(v1beta1.ExternalAgentRoleAssistant)
	if err := h.client.Create(context.Background(), owner); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Create(context.Background(), agent); err != nil {
		t.Fatal(err)
	}
	mx.joined = map[string]bool{"@assistant:test": true}
	input := taskPlanRequest{Nodes: []taskPlanNode{
		{ID: "A", Title: "External work", AssignedTo: "assistant", Spec: "Produce A", DependsOn: []string{}},
	}}
	w := callPlan(h, caller, input)
	if w.Code != http.StatusOK {
		t.Fatalf("plan with external assignee: %d %s", w.Code, w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	body, err := h.coordination.read(context.Background(), "teams/alpha/shared/tasks/"+id+"/meta.json")
	if err != nil || body["assigned_to"] != "assistant" || body["assignee_type"] != "external" {
		t.Fatalf("external execution record = %v err=%v", body, err)
	}
	invited := false
	for _, room := range mx.rooms {
		for _, user := range room.Invite {
			if user == "@assistant:test" {
				invited = true
			}
		}
	}
	if !invited {
		t.Fatal("external agent was not invited to the task room")
	}
}

func TestTaskPlanRejectsExternalAgentOutsideOwnerTeam(t *testing.T) {
	h, _, caller, mx := taskPlanFixture(t)
	owner := externalAssignmentOwner("beta")
	agent := externalAssignmentAgent(v1beta1.ExternalAgentRoleAssistant)
	if err := h.client.Create(context.Background(), owner); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Create(context.Background(), agent); err != nil {
		t.Fatal(err)
	}
	mx.joined = map[string]bool{"@assistant:test": true}
	input := taskPlanRequest{Nodes: []taskPlanNode{
		{ID: "A", Title: "External work", AssignedTo: "assistant", Spec: "Produce A", DependsOn: []string{}},
	}}
	w := callPlan(h, caller, input)
	if w.Code != http.StatusForbidden {
		t.Fatalf("leader of non-owner team must be denied: %d %s", w.Code, w.Body.String())
	}
}

func TestExternalAgentMetaAssignmentAuthority(t *testing.T) {
	owner := externalAssignmentOwner("alpha")
	agent := externalAssignmentAgent(v1beta1.ExternalAgentRoleAssistant)
	h := NewProjectHandler(fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithRuntimeObjects(owner, agent).Build(), "default", ossfake.NewMemory())
	check := func(caller *authpkg.CallerIdentity, teamName string) bool {
		body, _ := json.Marshal(map[string]any{"assigned_to": "assistant"})
		var next map[string]json.RawMessage
		_ = json.Unmarshal(body, &next)
		req := httptest.NewRequest(http.MethodPut, "/api/v1/tasks/t1/meta", nil)
		req = withCaller(req, caller)
		w := httptest.NewRecorder()
		return h.validateExternalAgentAssignmentCommit(w, req, teamName, map[string]json.RawMessage{}, next)
	}
	if !check(&authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice"}, "alpha") {
		t.Fatal("owner must be allowed to assign its secretary")
	}
	if !check(&authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-a", Team: "alpha"}, "alpha") {
		t.Fatal("leader of owner team must be allowed")
	}
	if check(&authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-b", Team: "beta"}, "beta") {
		t.Fatal("leader of another team must be denied")
	}
	if check(&authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "bob", Teams: []string{"alpha"}}, "alpha") {
		t.Fatal("another human must be denied")
	}
	if check(&authpkg.CallerIdentity{Role: authpkg.RoleExternalAgent, Username: "assistant", Teams: []string{"alpha"}}, "alpha") {
		t.Fatal("external agent must not assign/reassign")
	}
}

func TestExternalAgentUnbindFlagsInFlightTaskAndRemovesTaskRoom(t *testing.T) {
	owner := externalAssignmentOwner("team1")
	agent := externalAssignmentAgent(v1beta1.ExternalAgentRoleAssistant)
	agent.Status.RoomIDs = []string{"!team1:test"}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team1", Namespace: "default"},
		Status:     v1beta1.TeamStatus{TeamRoomID: "!team1:test"},
	}
	k := externalAssignmentClient(t, owner, agent, team)
	store := ossfake.NewMemory()
	task, _ := json.Marshal(map[string]any{
		"task_id": "t1", "task_kind": "execution", "team_id": "team1",
		"assigned_to": "assistant", "assignee_type": "external",
		"status": "in_progress", "room_id": "!task:test",
	})
	if err := store.PutObject(context.Background(), "teams/team1/shared/tasks/t1/meta.json", task); err != nil {
		t.Fatal(err)
	}
	mx := &fakeExternalMatrix{}
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer home.Close()
	h := NewExternalAgentHandler(k, "default", mx, home.URL, false, "admin", nil)
	h.now = func() time.Time { return extTestNow }
	h.taskState = newFileTaskStateBackend(&mcLikeOSS{Memory: store})

	rec := extUnbind(t, h, "assistant")
	if rec.Code != http.StatusOK {
		t.Fatalf("unbind status=%d body=%s", rec.Code, rec.Body.String())
	}
	out := extDecode(t, rec)
	if out["flaggedTasks"] != float64(1) {
		t.Fatalf("flaggedTasks = %v, want 1 (%s)", out["flaggedTasks"], rec.Body.String())
	}
	kicks := map[string]bool{}
	for _, kick := range mx.kicks() {
		kicks[kick] = true
	}
	if !kicks["!team1:test|@assistant:test"] || !kicks["!task:test|@assistant:test"] {
		t.Fatalf("unbind kicks = %v, want team and task room removal", mx.kicks())
	}
	data, err := store.GetObject(context.Background(), "teams/team1/shared/tasks/t1/meta.json")
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if json.Unmarshal(data, &stored) != nil {
		t.Fatalf("stored task = %s", data)
	}
	marker, ok := stored["assignee_invalidated"].(map[string]any)
	if !ok || marker["agent"] != "assistant" || marker["reason"] != "unbound" {
		t.Fatalf("in-flight task was not flagged: %v", stored)
	}
}

func TestTaskPlanWaitsForExternalAgentToJoinTaskRoom(t *testing.T) {
	h, _, caller, mx := taskPlanFixture(t)
	owner := externalAssignmentOwner("alpha")
	agent := externalAssignmentAgent(v1beta1.ExternalAgentRoleAssistant)
	if err := h.client.Create(context.Background(), owner); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Create(context.Background(), agent); err != nil {
		t.Fatal(err)
	}
	input := taskPlanRequest{Nodes: []taskPlanNode{
		{ID: "A", Title: "External work", AssignedTo: "assistant", Spec: "Produce A", DependsOn: []string{}},
	}}
	first := callPlan(h, caller, input)
	var result struct {
		Progress string `json:"progress"`
	}
	if first.Code != http.StatusOK || json.Unmarshal(first.Body.Bytes(), &result) != nil || result.Progress != "pending" {
		t.Fatalf("external room membership did not gate dispatch: %d %s", first.Code, first.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	entries, _, err := h.coordination.deps.OSS.ListObjectsRecursive(context.Background(), coordinationPending, "", 100)
	if err != nil || len(entries) != 0 {
		t.Fatalf("assignment queued before external agent joined: events=%v err=%v", entries, err)
	}
	mx.joined = map[string]bool{"@assistant:test": true}
	retry := callPlan(h, caller, input)
	if retry.Code != http.StatusOK || json.Unmarshal(retry.Body.Bytes(), &result) != nil || result.Progress != "ready" {
		t.Fatalf("external agent join did not resume dispatch: %d %s", retry.Code, retry.Body.String())
	}
	body, _ := h.coordination.read(context.Background(), "teams/alpha/shared/tasks/"+id+"/meta.json")
	if body["status"] != "assigned" {
		t.Fatalf("child not assigned after external agent joined: %v", body)
	}
}
