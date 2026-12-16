package auth

import (
	"context"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakeclient "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestParseSAUsername_Admin(t *testing.T) {
	id, err := DefaultResourcePrefix.ParseSAUsername("system:serviceaccount:agentteams:agentteams-admin")
	if err != nil {
		t.Fatal(err)
	}
	if id.Role != RoleAdmin || id.Username != "admin" {
		t.Errorf("expected admin, got %+v", id)
	}
	if id.ServiceAccountNamespace != "agentteams" || id.ServiceAccountName != "agentteams-admin" {
		t.Errorf("unexpected service account identity: %+v", id)
	}
}

func TestParseSAUsername_Manager(t *testing.T) {
	id, err := DefaultResourcePrefix.ParseSAUsername("system:serviceaccount:agentteams:agentteams-manager")
	if err != nil {
		t.Fatal(err)
	}
	if id.Role != RoleManager || id.Username != "manager" {
		t.Errorf("expected manager, got %+v", id)
	}
}

func TestParseSAUsername_Worker(t *testing.T) {
	id, err := DefaultResourcePrefix.ParseSAUsername("system:serviceaccount:agentteams:agentteams-worker-alice")
	if err != nil {
		t.Fatal(err)
	}
	if id.Role != RoleWorker || id.Username != "alice" || id.WorkerName != "alice" {
		t.Errorf("expected worker alice, got %+v", id)
	}
	if id.ServiceAccountNamespace != "agentteams" || id.ServiceAccountName != "agentteams-worker-alice" {
		t.Errorf("unexpected service account identity: %+v", id)
	}
}

func TestParseSAUsername_WorkerHyphenatedName(t *testing.T) {
	id, err := DefaultResourcePrefix.ParseSAUsername("system:serviceaccount:default:agentteams-worker-alpha-dev")
	if err != nil {
		t.Fatal(err)
	}
	if id.Username != "alpha-dev" {
		t.Errorf("expected alpha-dev, got %q", id.Username)
	}
}

func TestParseSAUsername_InvalidFormat(t *testing.T) {
	for _, input := range []string{
		"",
		"admin",
		"system:serviceaccount:agentteams",
		"system:serviceaccount:agentteams:unknown-sa",
	} {
		if _, err := DefaultResourcePrefix.ParseSAUsername(input); err == nil {
			t.Errorf("expected error for %q", input)
		}
	}
}

// TestParseSAUsername_CustomPrefix covers the multi-tenant case where a second
// AgentTeams instance runs with AGENTTEAMS_RESOURCE_PREFIX=teamB-. SA names coined by
// the other prefix must be unrecognized, and names coined by the local prefix
// must round-trip cleanly.
func TestParseSAUsername_CustomPrefix(t *testing.T) {
	p := ResourcePrefix("teamB-")

	id, err := p.ParseSAUsername("system:serviceaccount:agentteams:teamB-worker-alice")
	if err != nil {
		t.Fatalf("expected teamB-worker-alice to parse: %v", err)
	}
	if id.Role != RoleWorker || id.Username != "alice" {
		t.Errorf("expected worker alice, got %+v", id)
	}
	if id.ServiceAccountNamespace != "agentteams" || id.ServiceAccountName != "teamB-worker-alice" {
		t.Errorf("unexpected service account identity: %+v", id)
	}

	if _, err := p.ParseSAUsername("system:serviceaccount:agentteams:agentteams-worker-alice"); err == nil {
		t.Errorf("default-prefixed SA must not match the teamB prefix")
	}

	id, err = p.ParseSAUsername("system:serviceaccount:agentteams:teamB-manager")
	if err != nil {
		t.Fatalf("expected teamB-manager to parse: %v", err)
	}
	if id.Role != RoleManager || id.Username != "manager" {
		t.Errorf("expected manager, got %+v", id)
	}
	if id.ServiceAccountNamespace != "agentteams" || id.ServiceAccountName != "teamB-manager" {
		t.Errorf("unexpected service account identity: %+v", id)
	}
}

func TestSAName(t *testing.T) {
	p := DefaultResourcePrefix
	tests := []struct {
		role, name, expected string
	}{
		{RoleAdmin, "admin", "agentteams-admin"},
		{RoleManager, "manager", "agentteams-manager"},
		{RoleManager, "staging", "agentteams-manager"}, // Manager SA is shared per tenant
		{RoleWorker, "alice", "agentteams-worker-alice"},
		{RoleTeamLeader, "alpha-lead", "agentteams-worker-alpha-lead"},
	}
	for _, tc := range tests {
		got := p.SAName(tc.role, tc.name)
		if got != tc.expected {
			t.Errorf("SAName(%q, %q) = %q, want %q", tc.role, tc.name, got, tc.expected)
		}
	}
}

func TestSAName_CustomPrefix(t *testing.T) {
	p := ResourcePrefix("teamB-")
	if got := p.SAName(RoleWorker, "alice"); got != "teamB-worker-alice" {
		t.Errorf("worker SA = %q, want teamB-worker-alice", got)
	}
	if got := p.SAName(RoleManager, "any"); got != "teamB-manager" {
		t.Errorf("manager SA = %q, want teamB-manager", got)
	}
	if got := p.SAName(RoleAdmin, ""); got != "teamB-admin" {
		t.Errorf("admin SA = %q, want teamB-admin", got)
	}
}

func TestResourcePrefix_Labels(t *testing.T) {
	p := DefaultResourcePrefix
	if p.WorkerAppLabel() != "agentteams-worker" {
		t.Errorf("WorkerAppLabel = %q", p.WorkerAppLabel())
	}
	if p.ManagerAppLabel() != "agentteams-manager" {
		t.Errorf("ManagerAppLabel = %q", p.ManagerAppLabel())
	}

	p2 := ResourcePrefix("acme-")
	if p2.WorkerAppLabel() != "acme-worker" {
		t.Errorf("WorkerAppLabel = %q", p2.WorkerAppLabel())
	}
}

func TestResourcePrefix_ManagerPodName(t *testing.T) {
	p := DefaultResourcePrefix
	if got := p.ManagerPodName("default"); got != "agentteams-manager" {
		t.Errorf("ManagerPodName(default) = %q, want agentteams-manager", got)
	}
	if got := p.ManagerPodName("staging"); got != "agentteams-manager-staging" {
		t.Errorf("ManagerPodName(staging) = %q, want agentteams-manager-staging", got)
	}
}

func TestResourcePrefix_EmptyFallsBackToDefault(t *testing.T) {
	var p ResourcePrefix
	if p.WorkerNamePrefix() != "agentteams-worker-" {
		t.Errorf("empty prefix should fall back to default, got %q", p.WorkerNamePrefix())
	}
}

func TestAuthenticate_UsesLocalTokenReview(t *testing.T) {
	localClient := fakeclient.NewSimpleClientset()
	localClient.Fake.PrependReactor("create", "tokenreviews", func(action ktesting.Action) (bool, runtime.Object, error) {
		review := action.(ktesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		review.Status = authenticationv1.TokenReviewStatus{
			Authenticated: true,
			User: authenticationv1.UserInfo{
				Username: "system:serviceaccount:agentteams:agentteams-worker-alice",
			},
		}
		return true, review, nil
	})

	auth := NewTokenReviewAuthenticator(localClient, DefaultAudience, DefaultResourcePrefix)

	id, err := auth.Authenticate(context.Background(), "local-token")
	if err != nil {
		t.Fatalf("Authenticate local: %v", err)
	}
	if id.Role != RoleWorker || id.Username != "alice" {
		t.Fatalf("expected worker alice, got %+v", id)
	}
	if id.ServiceAccountNamespace != "agentteams" || id.ServiceAccountName != "agentteams-worker-alice" {
		t.Fatalf("unexpected identity metadata: %+v", id)
	}
}

// TestWorkerReadable_L3Leg guards the L3 read leg: an explicitly assigned
// worker is readable whether it is a team member or standalone, while
// unassigned workers stay hidden — including workers of teams the L3 human
// does not control (WorkerReadable must not widen team scope).
func TestWorkerReadable_L3Leg(t *testing.T) {
	l3 := &CallerIdentity{
		Role:              RoleHuman,
		Username:          "viewer",
		AccessibleWorkers: []string{"alpha-dev", "solo"},
	}
	if !l3.WorkerReadable("alpha-team", "alpha-dev") {
		t.Fatal("assigned team worker: WorkerReadable = false, want true")
	}
	if !l3.WorkerReadable("", "solo") {
		t.Fatal("assigned standalone worker: WorkerReadable = false, want true")
	}
	if l3.WorkerReadable("alpha-team", "alpha-lead") {
		t.Fatal("unassigned worker in an uncontrolled team: WorkerReadable = true, want false")
	}
	if l3.WorkerReadable("", "other-solo") {
		t.Fatal("unassigned standalone worker: WorkerReadable = true, want false")
	}
}

// TestWorkerReadable_NonL3Unchanged guards the no-op contract: SA callers
// and L2 humans carry no AccessibleWorkers, so WorkerReadable must reduce
// to TeamMatches exactly — no behavior drift for existing roles.
func TestWorkerReadable_NonL3Unchanged(t *testing.T) {
	l2 := &CallerIdentity{Role: RoleHuman, Username: "scoped-user", Teams: []string{"alpha-team"}}
	if !l2.WorkerReadable("alpha-team", "alpha-dev") {
		t.Fatal("L2 own-team worker: WorkerReadable = false, want true (TeamMatches)")
	}
	if l2.WorkerReadable("beta-team", "beta-dev") {
		t.Fatal("L2 cross-team worker: WorkerReadable = true, want false")
	}
	if l2.WorkerReadable("", "solo") {
		t.Fatal("L2 standalone worker: WorkerReadable = true, want false")
	}

	leader := &CallerIdentity{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team", WorkerName: "alpha-lead"}
	if !leader.WorkerReadable("alpha-team", "alpha-dev") {
		t.Fatal("leader own-team worker: WorkerReadable = false, want true (TeamMatches)")
	}
	if leader.WorkerReadable("beta-team", "beta-dev") {
		t.Fatal("leader cross-team worker: WorkerReadable = true, want false")
	}
}

func TestTokenReviewCacheMinute(t *testing.T) {
	client := fakeclient.NewSimpleClientset()
	client.PrependReactor("create", "tokenreviews", func(action ktesting.Action) (bool, runtime.Object, error) {
		review := action.(ktesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		review.Status.Authenticated = true
		review.Status.User.Username = "system:serviceaccount:agentteams:agentteams-worker-alice"
		return true, review, nil
	})
	auth := NewTokenReviewAuthenticator(client, DefaultAudience, DefaultResourcePrefix)
	if auth.cacheTTL != time.Minute {
		t.Errorf("token cache TTL = %v, want one minute", auth.cacheTTL)
	}
	for _, token := range []string{"one", "one", "two"} {
		if _, err := auth.Authenticate(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	}
	if len(client.Actions()) != 2 {
		t.Fatal("expected one TokenReview per distinct token")
	}
	auth.InvalidateCache()
	if _, err := auth.Authenticate(t.Context(), "one"); err != nil || len(client.Actions()) != 3 {
		t.Fatalf("expected another TokenReview after invalidation, err=%v", err)
	}
}

func TestCompositeReusesVerifiedMatrixTokenOnly(t *testing.T) {
	client := fakeclient.NewSimpleClientset()
	client.PrependReactor("create", "tokenreviews", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, &authenticationv1.TokenReview{}, nil
	})
	sa := NewTokenReviewAuthenticator(client, DefaultAudience, DefaultResourcePrefix)
	human := newHuman("alice", "alice", 2, "market-team")
	matrix, who := newMatrixAuthTest(t, human)
	who.userID = "@alice:matrix.local"
	auth := NewCompositeAuthenticator(sa, matrix)
	if _, err := auth.Authenticate(t.Context(), "matrix"); err != nil {
		t.Fatal(err)
	}
	if err := matrix.k8s.Delete(t.Context(), human); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(t.Context(), "matrix"); err == nil {
		t.Error("deleted human retained access")
	}
	if got := len(client.Actions()); got != 1 {
		t.Errorf("verified Matrix token caused %d TokenReviews, want 1", got)
	}
	for range 2 {
		if _, err := auth.Authenticate(t.Context(), "unknown"); err == nil {
			t.Fatal("unexpected success")
		}
	}
	if got := len(client.Actions()); got != 3 {
		t.Errorf("failed authentication must be retried, got %d reviews", got)
	}
}
