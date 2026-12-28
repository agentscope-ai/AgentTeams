package accessresolver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credprovider"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/resourcereader"
)

const testNS = "agentteams"

func newFakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("register scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func rawJSON(t *testing.T, v any) *apiextensionsv1.JSON {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return &apiextensionsv1.JSON{Raw: b}
}

func TestResolveWorker_DefaultEntries(t *testing.T) {
	worker := &v1beta1.Worker{}
	worker.Name = "alice"
	worker.Namespace = testNS
	c := newFakeClient(t, worker)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	session, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleWorker, Username: "alice", WorkerName: "alice",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if session != "agentteams-worker-alice" {
		t.Fatalf("session = %q", session)
	}
	if len(entries) != 2 {
		t.Fatalf("expected RW workspace and read-only package entries, got %d", len(entries))
	}
	e := entries[0]
	if e.Service != credprovider.ServiceObjectStorage {
		t.Fatalf("service = %q", e.Service)
	}
	if e.Scope.Bucket != "agentteams-test" {
		t.Fatalf("bucket not resolved: %+v", e.Scope)
	}
	for _, want := range []string{"agents/alice/", "agents/alice/*", "shared/", "shared/*"} {
		if !hasPrefix(e.Scope.Prefixes, want) {
			t.Fatalf("expected prefix %q, got %+v", want, e.Scope.Prefixes)
		}
	}
	if !hasAllPerms(e.Permissions, "read", "write", "list", "delete") {
		t.Fatalf("expected RW shared/* permissions, got %+v", e.Permissions)
	}
	packageEntry := entries[1]
	if !hasPrefix(packageEntry.Scope.Prefixes, "agentteams-config/packages/*") {
		t.Fatalf("expected AgentSpec package prefix, got %+v", packageEntry.Scope.Prefixes)
	}
	if !hasAllPerms(packageEntry.Permissions, "read", "list") ||
		hasAllPerms(packageEntry.Permissions, "write") ||
		hasAllPerms(packageEntry.Permissions, "delete") {
		t.Fatalf("AgentSpec package permissions must be read/list only, got %+v", packageEntry.Permissions)
	}
}

func hasPrefix(prefixes []string, want string) bool {
	for _, p := range prefixes {
		if p == want {
			return true
		}
	}
	return false
}

func hasAllPerms(perms []string, want ...string) bool {
	set := make(map[string]struct{}, len(perms))
	for _, p := range perms {
		set[p] = struct{}{}
	}
	for _, w := range want {
		if _, ok := set[w]; !ok {
			return false
		}
	}
	return true
}

func entryForService(entries []credprovider.AccessEntry, service string) *credprovider.AccessEntry {
	for i := range entries {
		if entries[i].Service == service {
			return &entries[i]
		}
	}
	return nil
}

func TestResolveWorker_CustomBucketRef(t *testing.T) {
	worker := &v1beta1.Worker{}
	worker.Name = "bob"
	worker.Namespace = testNS
	worker.Spec.AccessEntries = []v1beta1.AccessEntry{
		{
			Service:     credprovider.ServiceObjectStorage,
			Permissions: []string{"read"},
			Scope: rawJSON(t, map[string]any{
				"bucketRef": "workspace",
				"prefixes":  []string{"custom/${self.name}/*"},
			}),
		},
	}
	c := newFakeClient(t, worker)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleWorker, Username: "bob", WorkerName: "bob",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries", len(entries))
	}
	got := entries[0]
	if got.Scope.Bucket != "agentteams-test" {
		t.Fatalf("bucket = %q", got.Scope.Bucket)
	}
	if got.Scope.Prefixes[0] != "custom/bob/*" {
		t.Fatalf("prefix = %q", got.Scope.Prefixes[0])
	}
}

func TestResolveWorker_UnknownService(t *testing.T) {
	worker := &v1beta1.Worker{}
	worker.Name = "eve"
	worker.Namespace = testNS
	worker.Spec.AccessEntries = []v1beta1.AccessEntry{
		{Service: "nonsense", Scope: rawJSON(t, map[string]any{})},
	}
	c := newFakeClient(t, worker)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, _, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleWorker, Username: "eve", WorkerName: "eve",
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported service") {
		t.Fatalf("expected unsupported-service error, got: %v", err)
	}
}

func TestResolveWorker_ObjectStorageMissingPrefixes(t *testing.T) {
	worker := &v1beta1.Worker{}
	worker.Name = "dave"
	worker.Namespace = testNS
	worker.Spec.AccessEntries = []v1beta1.AccessEntry{
		{
			Service: credprovider.ServiceObjectStorage,
			Scope:   rawJSON(t, map[string]any{"bucket": "other"}),
		},
	}
	c := newFakeClient(t, worker)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, _, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleWorker, Username: "dave", WorkerName: "dave",
	})
	if err == nil || !strings.Contains(err.Error(), "prefixes is empty") {
		t.Fatalf("expected prefixes-empty error, got: %v", err)
	}
}

func TestResolveManager_Defaults(t *testing.T) {
	mgr := &v1beta1.Manager{}
	mgr.Name = "manager"
	mgr.Namespace = testNS
	c := newFakeClient(t, mgr)

	r := New(c, testNS, "agentteams-test", "gw-1", auth.DefaultResourcePrefix)
	session, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleManager, Username: "manager",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if session != "agentteams-manager-manager" {
		t.Fatalf("session = %q", session)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 default entry, got %d", len(entries))
	}
	prefixes := entries[0].Scope.Prefixes
	wantManager := false
	for _, p := range prefixes {
		if p == "manager/*" {
			wantManager = true
		}
	}
	if !wantManager {
		t.Fatalf("manager default entries missing 'manager/*': %+v", prefixes)
	}
}

func TestResolve_AIGatewayHappyPath(t *testing.T) {
	worker := &v1beta1.Worker{}
	worker.Name = "gw-bot"
	worker.Namespace = testNS
	worker.Spec.AccessEntries = []v1beta1.AccessEntry{
		{
			Service:     credprovider.ServiceAIGateway,
			Permissions: []string{"read", "write"},
			Scope: rawJSON(t, map[string]any{
				"gatewayRef": "default",
				"resources":  []string{"consumers/*", "routes/*"},
			}),
		},
	}
	c := newFakeClient(t, worker)

	r := New(c, testNS, "agentteams-test", "gw-abc123", auth.DefaultResourcePrefix)
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleWorker, Username: "gw-bot", WorkerName: "gw-bot",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("got %d entries", len(entries))
	}
	if entryForService(entries, credprovider.ServiceObjectStorage) == nil {
		t.Fatalf("missing default object-storage entry in %+v", entries)
	}
	got := entryForService(entries, credprovider.ServiceAIGateway)
	if got == nil {
		t.Fatalf("missing ai-gateway entry in %+v", entries)
	}
	if got.Service != credprovider.ServiceAIGateway {
		t.Fatalf("service = %q", got.Service)
	}
	if got.Scope.GatewayID != "gw-abc123" {
		t.Fatalf("gatewayId = %q", got.Scope.GatewayID)
	}
	if len(got.Scope.Resources) != 2 {
		t.Fatalf("resources = %+v", got.Scope.Resources)
	}
}

func TestResolve_AIRegistryDefaultResources(t *testing.T) {
	worker := &v1beta1.Worker{}
	worker.Name = "nacos-w"
	worker.Namespace = testNS
	worker.Spec.AccessEntries = []v1beta1.AccessEntry{
		{
			Service:     credprovider.ServiceAIRegistry,
			Permissions: []string{"read", "write"},
			Scope:       rawJSON(t, map[string]any{"namespaceId": "gw-abc123"}),
		},
	}
	c := newFakeClient(t, worker)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleWorker, Username: "nacos-w", WorkerName: "nacos-w",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("got %d entries", len(entries))
	}
	if entryForService(entries, credprovider.ServiceObjectStorage) == nil {
		t.Fatalf("missing default object-storage entry in %+v", entries)
	}
	got := entryForService(entries, credprovider.ServiceAIRegistry)
	if got == nil {
		t.Fatalf("missing ai-registry entry in %+v", entries)
	}
	if got.Service != credprovider.ServiceAIRegistry {
		t.Fatalf("service = %q", got.Service)
	}
	if got.Scope.NamespaceID != "gw-abc123" {
		t.Fatalf("namespaceId = %q", got.Scope.NamespaceID)
	}
	if len(got.Scope.Resources) != 2 || got.Scope.Resources[0] != "agentSpec/*" || got.Scope.Resources[1] != "skill/*" {
		t.Fatalf("resources = %+v", got.Scope.Resources)
	}
}

func TestResolve_AIRegistryCustomResources(t *testing.T) {
	worker := &v1beta1.Worker{}
	worker.Name = "nacos-w2"
	worker.Namespace = testNS
	worker.Spec.AccessEntries = []v1beta1.AccessEntry{
		{
			Service: credprovider.ServiceAIRegistry,
			Scope: rawJSON(t, map[string]any{
				"namespaceId": "ns1",
				"resources":   []string{"agentspec/*", "mcp/*"},
			}),
		},
	}
	c := newFakeClient(t, worker)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleWorker, Username: "nacos-w2", WorkerName: "nacos-w2",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got := entryForService(entries, credprovider.ServiceAIRegistry)
	if got == nil {
		t.Fatalf("missing ai-registry entry in %+v", entries)
	}
	if got.Scope.NamespaceID != "ns1" {
		t.Fatalf("namespaceId = %q", got.Scope.NamespaceID)
	}
	if len(got.Scope.Resources) != 2 || got.Scope.Resources[0] != "agentspec/*" {
		t.Fatalf("resources = %+v", got.Scope.Resources)
	}
}

func TestResolve_DefaultObjectStorageUsesRuntimeWorkerName(t *testing.T) {
	worker := &v1beta1.Worker{}
	worker.Name = "worker-cr-name"
	worker.Namespace = testNS
	worker.Spec.WorkerName = "worker-runtime-name"
	// No accessEntries -> resolver applies default object-storage scope.
	worker.Spec.AccessEntries = nil
	c := newFakeClient(t, worker)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleWorker, Username: "worker-cr-name", WorkerName: "worker-runtime-name",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entries) == 0 {
		t.Fatalf("expected at least one entry, got %d", len(entries))
	}
	var got *credprovider.AccessEntry
	for i := range entries {
		if entries[i].Service == credprovider.ServiceObjectStorage {
			got = &entries[i]
			break
		}
	}
	if got == nil {
		t.Fatalf("missing object-storage entry in %+v", entries)
	}
	want := "agents/worker-runtime-name/*"
	found := false
	for _, p := range got.Scope.Prefixes {
		if p == want {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("runtime workerName prefix not found, want %q in %+v", want, got.Scope.Prefixes)
	}
}

func TestResolve_AIGatewayNoDefault(t *testing.T) {
	worker := &v1beta1.Worker{}
	worker.Name = "gw-bot2"
	worker.Namespace = testNS
	worker.Spec.AccessEntries = []v1beta1.AccessEntry{
		{
			Service: credprovider.ServiceAIGateway,
			Scope:   rawJSON(t, map[string]any{"gatewayRef": "default"}),
		},
	}
	c := newFakeClient(t, worker)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, _, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleWorker, Username: "gw-bot2", WorkerName: "gw-bot2",
	})
	if err == nil || !strings.Contains(err.Error(), "no AI Gateway configured") {
		t.Fatalf("expected no-AI-Gateway error, got: %v", err)
	}
}

func TestControllerDefaults(t *testing.T) {
	entries := ControllerDefaults("b1", "")
	if len(entries) != 1 || entries[0].Service != credprovider.ServiceObjectStorage {
		t.Fatalf("expected single object-storage entry, got %+v", entries)
	}

	entries = ControllerDefaults("b1", "gw-1")
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries with gateway, got %d", len(entries))
	}
	if entries[1].Service != credprovider.ServiceAIGateway || entries[1].Scope.GatewayID != "gw-1" {
		t.Fatalf("unexpected second entry: %+v", entries[1])
	}
}

// TestResolve_CustomPrefix verifies the STS session name carries the tenant
// prefix so cloud RAM auditing / policy matching can distinguish multiple
// AgentTeams controllers running in the same cluster.
func TestResolve_CustomPrefix(t *testing.T) {
	worker := &v1beta1.Worker{}
	worker.Name = "alice"
	worker.Namespace = testNS
	c := newFakeClient(t, worker)

	r := New(c, testNS, "bucket", "", auth.ResourcePrefix("teamB-"))
	session, _, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleWorker, Username: "alice", WorkerName: "alice",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if session != "teamB-worker-alice" {
		t.Fatalf("session = %q, want teamB-worker-alice", session)
	}

	mgr := &v1beta1.Manager{}
	mgr.Name = "staging"
	mgr.Namespace = testNS
	c = newFakeClient(t, mgr)
	r = New(c, testNS, "bucket", "gw-1", auth.ResourcePrefix("teamB-"))
	session, _, err = r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleManager, Username: "staging",
	})
	if err != nil {
		t.Fatalf("resolve manager: %v", err)
	}
	if session != "teamB-manager-staging" {
		t.Fatalf("manager session = %q, want teamB-manager-staging", session)
	}
}

func TestResolveForCaller_RejectedRoles(t *testing.T) {
	r := New(newFakeClient(t), testNS, "b", "", auth.DefaultResourcePrefix)
	_, _, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{Role: auth.RoleAdmin})
	if err == nil {
		t.Fatalf("expected error for admin role")
	}
}

func newAlphaTeam() *v1beta1.Team {
	team := &v1beta1.Team{}
	team.Name = "alpha"
	team.Namespace = testNS
	team.Spec.WorkerMembers = []v1beta1.TeamWorkerRef{
		{Name: "lead", Role: "team_leader"},
		{Name: "w1", Role: "worker"},
	}
	return team
}

// TestResolveTeamMember_TeamReferenceReadsWorkerCRAccessEntries covers Gap 3:
// in the Team-reference model the Team CR carries spec.workerMembers (a list of
// refs) without inline AccessEntries. The resolver must Get the standalone
// Worker CR and use ITS spec.accessEntries instead of falling back to
// DefaultEntriesForTeamMember.
func TestResolveTeamMember_TeamReferenceReadsWorkerCRAccessEntries(t *testing.T) {
	team := &v1beta1.Team{}
	team.Name = "alpha"
	team.Namespace = testNS
	team.Spec.WorkerMembers = []v1beta1.TeamWorkerRef{
		{Name: "w1", Role: "worker"},
	}

	worker := &v1beta1.Worker{}
	worker.Name = "w1"
	worker.Namespace = testNS
	worker.Spec.AccessEntries = []v1beta1.AccessEntry{
		{
			Service:     credprovider.ServiceObjectStorage,
			Permissions: []string{"read"},
			Scope: rawJSON(t, map[string]any{
				"bucketRef": "workspace",
				"prefixes":  []string{"custom/${self.team}/*", "agents/${self.name}/data/*"},
			}),
		},
	}

	c := newFakeClient(t, team, worker)
	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role:       auth.RoleWorker,
		Username:   "w1",
		WorkerName: "w1",
		Team:       "alpha",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1 (Worker CR custom entries must be picked up, defaults must not leak), entries=%+v", len(entries), entries)
	}
	got := entries[0].Scope.Prefixes
	if !hasPrefix(got, "custom/alpha/*") {
		t.Fatalf("${self.team} not expanded: %+v", got)
	}
	if !hasPrefix(got, "agents/w1/data/*") {
		t.Fatalf("${self.name} not expanded from Worker CR entries: %+v", got)
	}
	if len(entries[0].Permissions) != 1 || entries[0].Permissions[0] != "read" {
		t.Fatalf("permissions must come from Worker CR, got %+v", entries[0].Permissions)
	}
}

// TestResolveTeamMember_TeamReferenceLeaderRoleHonored covers Gap 3 leader
// branch: when team.spec.workerMembers[].role=="team_leader", the
// resolved templateCtx.kind must be "TeamLeader" so ${self.kind}
// expansion matches the leader's runtime identity.
func TestResolveTeamMember_TeamReferenceLeaderRoleHonored(t *testing.T) {
	team := &v1beta1.Team{}
	team.Name = "alpha"
	team.Namespace = testNS
	team.Spec.WorkerMembers = []v1beta1.TeamWorkerRef{
		{Name: "lead", Role: "team_leader"},
	}

	worker := &v1beta1.Worker{}
	worker.Name = "lead"
	worker.Namespace = testNS
	worker.Spec.AccessEntries = []v1beta1.AccessEntry{
		{
			Service:     credprovider.ServiceObjectStorage,
			Permissions: []string{"read"},
			Scope: rawJSON(t, map[string]any{
				"bucketRef": "workspace",
				"prefixes":  []string{"kind/${self.kind}/*"},
			}),
		},
	}

	c := newFakeClient(t, team, worker)
	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role:       auth.RoleTeamLeader,
		Username:   "lead",
		WorkerName: "lead",
		Team:       "alpha",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !hasPrefix(entries[0].Scope.Prefixes, "kind/TeamLeader/*") {
		t.Fatalf("${self.kind} should expand to TeamLeader, got %+v", entries[0].Scope.Prefixes)
	}
}

func TestResolveTeamLeader_DefaultEntries(t *testing.T) {
	team := newAlphaTeam()
	c := newFakeClient(t, team)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	session, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role:     auth.RoleTeamLeader,
		Username: "lead",
		Team:     "alpha",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if session != "agentteams-worker-lead" {
		t.Fatalf("session = %q, want agentteams-worker-lead", session)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 default entries, got %d", len(entries))
	}
	e := entries[0]
	if e.Scope.Bucket != "agentteams-test" {
		t.Fatalf("bucket = %q", e.Scope.Bucket)
	}
	for _, want := range []string{"agents/lead/", "agents/lead/*", "shared/", "shared/*", "teams/alpha/shared/tasks/*", "teams/alpha/shared/events/*", "teams/alpha/memory-digest/lead/*"} {
		if !hasPrefix(e.Scope.Prefixes, want) {
			t.Fatalf("missing prefix %q in %+v", want, e.Scope.Prefixes)
		}
	}
	if hasPrefix(e.Scope.Prefixes, "teams/alpha/*") {
		t.Fatalf("blanket teams/alpha/* must not be writable: %+v", e.Scope.Prefixes)
	}
	if !hasAllPerms(e.Permissions, "read", "write", "list", "delete") {
		t.Fatalf("expected RW permissions, got %+v", e.Permissions)
	}
	if !hasPrefix(entries[1].Scope.Prefixes, "teams/alpha/skills/*") || !hasPrefix(entries[1].Scope.Prefixes, "teams/alpha/shared/projects/*") {
		t.Fatalf("team read-only entry missing narrowed prefixes: %+v", entries[1].Scope.Prefixes)
	}
}

func TestResolveTeamLeader_DefaultEntriesUseRuntimeWorkerName(t *testing.T) {
	team := newAlphaTeam()
	leader := &v1beta1.Worker{}
	leader.Name = "lead"
	leader.Namespace = testNS
	leader.Spec.WorkerName = "runtime-lead"
	c := newFakeClient(t, team, leader)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	session, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role:       auth.RoleTeamLeader,
		Username:   "lead",
		WorkerName: "runtime-lead",
		Team:       "alpha",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if session != "agentteams-worker-lead" {
		t.Fatalf("session = %q, want agentteams-worker-lead", session)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 default entries, got %d", len(entries))
	}
	got := entries[0].Scope.Prefixes
	if !hasPrefix(got, "agents/runtime-lead/") {
		t.Fatalf("runtime workerName directory prefix not found in %+v", got)
	}
	if !hasPrefix(got, "agents/runtime-lead/*") {
		t.Fatalf("runtime workerName prefix not found in %+v", got)
	}
	if hasPrefix(got, "agents/lead/*") {
		t.Fatalf("CR leader name leaked into OSS prefixes: %+v", got)
	}
}

func TestResolveTeamLeader_DefaultEntriesUseRuntimeTeamName(t *testing.T) {
	team := newAlphaTeam()
	team.Name = "magic-cn-plt4rw3f909-team001"
	team.Spec.TeamName = "team001"
	c := newFakeClient(t, team)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role:     auth.RoleTeamLeader,
		Username: "lead",
		Team:     "magic-cn-plt4rw3f909-team001",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got := entries[0].Scope.Prefixes
	if !hasPrefix(got, "teams/team001/shared/tasks/*") {
		t.Fatalf("runtime teamName subprefix not found in %+v", got)
	}
	if hasPrefix(got, "teams/team001/*") {
		t.Fatalf("blanket runtime teamName prefix must not be granted: %+v", got)
	}
	if hasPrefix(got, "teams/magic-cn-plt4rw3f909-team001/*") {
		t.Fatalf("CR team name leaked into OSS prefixes: %+v", got)
	}
}

func TestResolveTeamWorker_DefaultEntries(t *testing.T) {
	team := newAlphaTeam()
	c := newFakeClient(t, team)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	session, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role:       auth.RoleWorker,
		Username:   "w1",
		WorkerName: "w1",
		Team:       "alpha",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if session != "agentteams-worker-w1" {
		t.Fatalf("session = %q", session)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 default entries, got %d", len(entries))
	}
	e := entries[0]
	for _, want := range []string{"agents/w1/", "agents/w1/*", "shared/", "shared/*", "teams/alpha/shared/tasks/*", "teams/alpha/shared/events/*", "teams/alpha/memory-digest/w1/*"} {
		if !hasPrefix(e.Scope.Prefixes, want) {
			t.Fatalf("missing prefix %q in %+v", want, e.Scope.Prefixes)
		}
	}
	if hasPrefix(e.Scope.Prefixes, "teams/alpha/*") {
		t.Fatalf("blanket teams/alpha/* must not be writable: %+v", e.Scope.Prefixes)
	}
	if hasPrefix(e.Scope.Prefixes, "agents/lead/*") {
		t.Fatalf("team worker must not see leader's prefix: %+v", e.Scope.Prefixes)
	}
	if !hasAllPerms(e.Permissions, "read", "write", "list", "delete") {
		t.Fatalf("expected RW permissions, got %+v", e.Permissions)
	}
}

func TestResolveTeamWorker_DefaultEntriesUseRuntimeWorkerName(t *testing.T) {
	team := newAlphaTeam()
	worker := &v1beta1.Worker{}
	worker.Name = "w1"
	worker.Namespace = testNS
	worker.Spec.WorkerName = "runtime-w1"
	c := newFakeClient(t, team, worker)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	session, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role:       auth.RoleWorker,
		Username:   "w1",
		WorkerName: "runtime-w1",
		Team:       "alpha",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if session != "agentteams-worker-w1" {
		t.Fatalf("session = %q, want agentteams-worker-w1", session)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 default entries, got %d", len(entries))
	}
	got := entries[0].Scope.Prefixes
	if !hasPrefix(got, "agents/runtime-w1/*") {
		t.Fatalf("runtime workerName prefix not found in %+v", got)
	}
	if hasPrefix(got, "agents/w1/*") {
		t.Fatalf("CR worker name leaked into OSS prefixes: %+v", got)
	}
}

func TestResolveTeamMember_CustomEntries(t *testing.T) {
	team := newAlphaTeam()
	worker := &v1beta1.Worker{}
	worker.Name = "w1"
	worker.Namespace = testNS
	worker.Spec.AccessEntries = []v1beta1.AccessEntry{
		{
			Service:     credprovider.ServiceObjectStorage,
			Permissions: []string{"read"},
			Scope: rawJSON(t, map[string]any{
				"bucketRef": "workspace",
				"prefixes":  []string{"custom/${self.team}/*", "agents/${self.name}/data/*"},
			}),
		},
	}
	c := newFakeClient(t, team, worker)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role:       auth.RoleWorker,
		Username:   "w1",
		WorkerName: "w1",
		Team:       "alpha",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1 (defaults must not leak when custom entries are set)", len(entries))
	}
	got := entries[0].Scope.Prefixes
	if !hasPrefix(got, "custom/alpha/*") {
		t.Fatalf("${self.team} not expanded: %+v", got)
	}
	if !hasPrefix(got, "agents/w1/data/*") {
		t.Fatalf("${self.name} not expanded: %+v", got)
	}
	if len(entries[0].Permissions) != 1 || entries[0].Permissions[0] != "read" {
		t.Fatalf("permissions must come from CR, got %+v", entries[0].Permissions)
	}
}

func TestResolveTeamMember_TeamCRMissing(t *testing.T) {
	c := newFakeClient(t)

	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role:       auth.RoleWorker,
		Username:   "ghost-worker",
		WorkerName: "ghost-worker",
		Team:       "ghost",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 default entries, got %d", len(entries))
	}
	got := entries[0].Scope.Prefixes
	for _, want := range []string{"agents/ghost-worker/*", "shared/*", "teams/ghost/shared/tasks/*", "teams/ghost/memory-digest/ghost-worker/*"} {
		if !hasPrefix(got, want) {
			t.Fatalf("missing prefix %q in %+v", want, got)
		}
	}
	if hasPrefix(got, "teams/ghost/*") {
		t.Fatalf("blanket teams/ghost/* must not be writable: %+v", got)
	}
}

func TestResolveManager_ServiceReader(t *testing.T) {
	// Manager document served by the service internal face carries a
	// custom object-storage entry; the CR client has no Manager object,
	// so only the service read can resolve it.
	doc := map[string]any{
		"apiVersion": "agentteams.io/v1beta1",
		"kind":       "Manager",
		"metadata":   map[string]any{"name": "manager", "namespace": testNS},
		"spec": map[string]any{
			"model": "test-model",
			"accessEntries": []any{
				map[string]any{
					"service":     "object-storage",
					"permissions": []string{"read"},
					"scope":       map[string]any{"bucket": "svc-bucket", "prefixes": []string{"svc/${self.name}/"}},
				},
			},
		},
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/resources/managers/manager" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}))
	defer srv.Close()

	c := newFakeClient(t) // empty: CR fallback would see no Manager
	r := New(c, testNS, "agentteams-test", "", auth.DefaultResourcePrefix)
	r.WithServiceReader(resourcereader.New(srv.URL, "tok"))
	_, entries, err := r.ResolveForCaller(context.Background(), &auth.CallerIdentity{
		Role: auth.RoleManager, Username: "manager",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected the service-served custom entry only, got %d: %+v", len(entries), entries)
	}
	if entries[0].Scope.Bucket != "svc-bucket" || len(entries[0].Scope.Prefixes) != 1 || entries[0].Scope.Prefixes[0] != "svc/manager/" {
		t.Fatalf("service entry not resolved: %+v", entries[0])
	}
}
