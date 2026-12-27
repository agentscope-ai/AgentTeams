package service

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeProjectReader struct {
	objects map[string][]byte // full key -> meta.json bytes
	listErr error
}

func (f *fakeProjectReader) ListObjects(_ context.Context, prefix string) ([]string, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var children []string
	seen := map[string]bool{}
	for key := range f.objects {
		if len(key) > len(prefix) && key[:len(prefix)] == prefix {
			rest := key[len(prefix):]
			if i := indexByte(rest, '/'); i > 0 && !seen[rest[:i+1]] {
				seen[rest[:i+1]] = true
				children = append(children, rest[:i+1])
			}
		}
	}
	return children, nil
}

func (f *fakeProjectReader) GetObject(_ context.Context, key string) ([]byte, error) {
	if data, ok := f.objects[key]; ok {
		return data, nil
	}
	return nil, errors.New("not found: " + key)
}

func indexByte(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}

func putMeta(t *testing.T, r *fakeProjectReader, key string, meta map[string]any) {
	t.Helper()
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	r.objects[key] = data
}

func TestProjectUIDsForWorker_EnumeratesMembership(t *testing.T) {
	reader := &fakeProjectReader{objects: map[string][]byte{}}
	// Own team's project (new location).
	putMeta(t, reader, "projects/uid-team/meta.json", map[string]any{
		"project_id": "uid-team", "project_uid": "uid-team", "team_id": "alpha-team", "tasks": []any{},
	})
	// Legacy project whose task is assigned to this worker.
	putMeta(t, reader, "teams/alpha-team/shared/projects/uid-assigned/meta.json", map[string]any{
		"project_id": "uid-assigned", "team_id": "alpha-team",
		"tasks": []any{map[string]any{"task_id": "t1", "assigned_to": "leader"}},
	})
	// Another team's project: no membership, no assignment.
	putMeta(t, reader, "projects/uid-other/meta.json", map[string]any{
		"project_id": "uid-other", "project_uid": "uid-other", "team_id": "beta-team", "tasks": []any{},
	})
	// Global project assigned to this worker (teamless).
	putMeta(t, reader, "shared/projects/uid-global/meta.json", map[string]any{
		"project_id": "uid-global",
		"tasks":      []any{map[string]any{"task_id": "t9", "assigned_to": "leader"}},
	})
	// Invalid uid in own team must be dropped, not widen the grant.
	putMeta(t, reader, "projects/bad-uid/meta.json", map[string]any{
		"project_id": "x", "project_uid": "../escape", "team_id": "alpha-team", "tasks": []any{},
	})

	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha-team", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			TeamName:      "alpha-team",
			WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "leader", Role: "team_leader"}},
		},
	}
	p := NewProvisioner(ProvisionerConfig{
		ProjectReader: reader,
		WorkerReader:  fake.NewClientBuilder().WithScheme(scheme).WithObjects(team).Build(),
		Namespace:     "default",
	})
	got, err := p.projectUIDsForWorker(context.Background(), "leader", "alpha-team")
	if err != nil {
		t.Fatalf("projectUIDsForWorker: %v", err)
	}
	want := []string{"uid-assigned", "uid-global", "uid-team"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("uids=%v, want %v", got, want)
	}
}

func TestProjectUIDsForWorker_ScanErrorFailsClosed(t *testing.T) {
	p := NewProvisioner(ProvisionerConfig{ProjectReader: &fakeProjectReader{listErr: errors.New("store down")}})
	if _, err := p.projectUIDsForWorker(context.Background(), "leader", "alpha-team"); err == nil {
		t.Fatal("scan error must propagate so the policy refresh aborts")
	}
}

func TestProjectUIDsForWorker_NilReaderNoGrant(t *testing.T) {
	p := NewProvisioner(ProvisionerConfig{})
	got, err := p.projectUIDsForWorker(context.Background(), "leader", "alpha-team")
	if err != nil || got != nil {
		t.Fatalf("nil reader: got=%v err=%v, want nil/nil (fail-closed)", got, err)
	}
}

// RefreshWorkerCredentials must pass the enumerated uids into
// PolicyRequest.ProjectUIDs.
func TestRefreshWorkerCredentialsEnumeratesProjectUIDs(t *testing.T) {
	admin := &fakeStorageAdmin{}
	reader := &fakeProjectReader{objects: map[string][]byte{}}
	putMeta(t, reader, "projects/uid-1/meta.json", map[string]any{
		"project_id": "uid-1", "project_uid": "uid-1", "team_id": "alpha", "tasks": []any{},
	})
	putMeta(t, reader, "projects/uid-2/meta.json", map[string]any{
		"project_id": "uid-2", "project_uid": "uid-2", "team_id": "beta", "tasks": []any{},
	})
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	worker := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "alpha-worker-lead", Namespace: "default"}}
	worker.Spec.WorkerName = "leader"
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"},
		Spec: v1beta1.TeamSpec{TeamName: "alpha", WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "leader", Role: "team_leader"}}},
	}
	creds := fakeCredentialStore{"alpha-worker-lead": {MatrixToken: "leader-token", MinIOPassword: "minio-secret", GatewayKey: "gateway-key"}}
	p := NewProvisioner(ProvisionerConfig{
		Matrix:         newFakeTeamMatrix(),
		Creds:          creds,
		OSSAdmin:       admin,
		ProjectReader:  reader,
		WorkerReader:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker, team).Build(),
		Namespace:      "default",
		ManagerEnabled: false,
	})
	if _, err := p.RefreshWorkerCredentials(context.Background(), "alpha-worker-lead", "leader", "alpha"); err != nil {
		t.Fatalf("RefreshWorkerCredentials: %v", err)
	}
	if len(admin.policies) != 1 {
		t.Fatalf("EnsurePolicy calls=%d, want 1", len(admin.policies))
	}
	if got := admin.policies[0].ProjectUIDs; !reflect.DeepEqual(got, []string{"uid-1"}) {
		t.Fatalf("ProjectUIDs=%v, want [uid-1] (own team only)", got)
	}
}
