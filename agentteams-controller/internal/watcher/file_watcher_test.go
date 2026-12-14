package watcher

import (
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestTeamFileRequiresAdminOnCreate(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	w := New(t.TempDir(), fake.NewClientBuilder().WithScheme(scheme).Build())
	missing := []byte("spec:\n  workerMembers:\n  - name: lead\n    role: team_leader\n")
	if err := w.upsertTeam(t.Context(), "demo", missing); err == nil || !strings.Contains(err.Error(), "admin.name") {
		t.Fatalf("missing admin: %v", err)
	}
	if err := w.upsertTeam(t.Context(), "demo", append(missing, []byte("  admin:\n    name: alice\n")...)); err != nil {
		t.Fatal(err)
	}
}
