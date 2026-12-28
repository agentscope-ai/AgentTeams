package server

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

const staleRemePatch = `- id: other-plugin
  config:
    maxTitleBytes: 60
- id: reme-memory
  config:
    authToken: tok-old
    endpoint: http://r182-fm-service:18080/internal/v1/reme/dsh-dev
    autoMemoryEnabled: false
`

// fakeRemePatchExec fakes the container exec surface used by the DSH patch
// layer: a read returns content, and a base64 write replaces it.
type fakeRemePatchExec struct {
	mu      sync.Mutex
	content string
	writes  []string
	execErr error
}

func (f *fakeRemePatchExec) Exec(_ context.Context, _ string, command []string, _ time.Duration) (string, string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.execErr != nil {
		return "", "exec failed", 1, f.execErr
	}
	joined := strings.Join(command, " ")
	if strings.Contains(joined, "base64 -d") {
		raw, err := base64.StdEncoding.DecodeString(command[len(command)-1])
		if err != nil {
			return "", "bad payload", 1, err
		}
		f.content = string(raw)
		f.writes = append(f.writes, f.content)
		return "", "", 0, nil
	}
	if strings.Contains(joined, "cat ") {
		return f.content, "", 0, nil
	}
	return "", "unexpected exec", 1, fmt.Errorf("unexpected exec: %s", joined)
}

func (f *fakeRemePatchExec) contentCopy() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.content
}

func (f *fakeRemePatchExec) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.writes)
}

func patchEntryConfig(t *testing.T, entries []map[string]any, id string) map[string]any {
	t.Helper()
	for _, e := range entries {
		if e["id"] == id {
			cfg, _ := e["config"].(map[string]any)
			return cfg
		}
	}
	t.Fatalf("entry %q missing from %v", id, entries)
	return nil
}

// A worker recreated outside the Create/Update API paths keeps the endpoint
// baked into its durable profile-patch object. The startup refresher must
// converge both layers onto the controller's live ReMe service URL and leave
// operator-set plugin config (and other entries) alone.
func TestReMeWiringRefresherConvergesStaleWorker(t *testing.T) {
	svc := &replayService{agent: &ReMeAgentView{
		AgentID: "dsh-dev", Endpoint: "/internal/v1/reme/dsh-dev",
		AuthToken: "tok-live", Status: "reclaimed", Version: 2,
	}}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)

	store := ossfake.NewMemory()
	if err := store.PutObject(context.Background(),
		"agents/dsh-dev/runtime/dsh/profile-patch.yml", []byte(staleRemePatch)); err != nil {
		t.Fatalf("seed OSS: %v", err)
	}
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "dsh-dev", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "qwen3.5-plus", Runtime: "deepseek-harness"},
	}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(worker).Build()
	execer := &fakeRemePatchExec{content: staleRemePatch}
	refresher := &ReMeWiringRefresher{
		Reader: k8s, Namespace: "default", Replayer: newReplayer(svc, store, false),
		Exec: func(context.Context, string) (dshPluginExecer, error) { return execer, nil },
	}

	repaired, err := refresher.RefreshOnce(context.Background())
	if err != nil {
		t.Fatalf("RefreshOnce: %v", err)
	}
	if repaired != 1 {
		t.Fatalf("repaired = %d, want 1", repaired)
	}
	wantEndpoint := base.URL + "/internal/v1/reme/dsh-dev"

	// Durable object: controller-owned fields refreshed, everything else kept.
	entries := readPatchEntries(t, store, "dsh-dev")
	cfg := patchEntryConfig(t, entries, "reme-memory")
	if cfg["endpoint"] != wantEndpoint || cfg["authToken"] != "tok-live" {
		t.Errorf("durable reme-memory config = %v", cfg)
	}
	if cfg["autoMemoryEnabled"] != false {
		t.Errorf("operator setting autoMemoryEnabled lost: %v", cfg["autoMemoryEnabled"])
	}
	if other := patchEntryConfig(t, entries, "other-plugin"); other["maxTitleBytes"] != 60 {
		t.Errorf("unrelated entry changed: %v", other)
	}

	// Running container patch: next per-turn DSH process reads this file.
	containerEntries := []map[string]any{}
	if err := yaml.Unmarshal([]byte(execer.contentCopy()), &containerEntries); err != nil {
		t.Fatalf("container patch yaml: %v", err)
	}
	containerCfg := patchEntryConfig(t, containerEntries, "reme-memory")
	if containerCfg["endpoint"] != wantEndpoint || containerCfg["authToken"] != "tok-live" {
		t.Errorf("container reme-memory config = %v", containerCfg)
	}
	if containerCfg["autoMemoryEnabled"] != false {
		t.Errorf("operator setting lost in container: %v", containerCfg["autoMemoryEnabled"])
	}
	if execer.writeCount() != 1 {
		t.Errorf("container writes = %d, want 1", execer.writeCount())
	}

	// A refresh must read the row, never provision or wake the agent.
	if posts := svc.postsCopy(); len(posts) != 0 {
		t.Errorf("refresh must not provision/activate, posts = %v", posts)
	}

	// Second pass is a no-op (idempotent, no extra exec writes).
	repaired, err = refresher.RefreshOnce(context.Background())
	if err != nil {
		t.Fatalf("second RefreshOnce: %v", err)
	}
	if repaired != 0 || execer.writeCount() != 1 {
		t.Errorf("second pass repaired=%d writes=%d, want 0/1", repaired, execer.writeCount())
	}
}

// Only deepseek-harness workers carry the DSH profile patch; other runtimes
// must not be touched by the sweep.
func TestReMeWiringRefresherSkipsOtherRuntimes(t *testing.T) {
	svc := &replayService{agent: &ReMeAgentView{
		AgentID: "qp-dev", Endpoint: "/internal/v1/reme/qp-dev",
		AuthToken: "tok-qp", Status: "running", Version: 1,
	}}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)
	store := ossfake.NewMemory()
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "qp-dev", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "qwen3.5-plus", Runtime: "qwenpaw"},
	}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(worker).Build()
	execer := &fakeRemePatchExec{content: staleRemePatch}
	refresher := &ReMeWiringRefresher{
		Reader: k8s, Namespace: "default", Replayer: newReplayer(svc, store, false),
		Exec: func(context.Context, string) (dshPluginExecer, error) { return execer, nil },
	}
	repaired, err := refresher.RefreshOnce(context.Background())
	if err != nil {
		t.Fatalf("RefreshOnce: %v", err)
	}
	if repaired != 0 || execer.writeCount() != 0 || len(svc.postsCopy()) != 0 {
		t.Errorf("non-DSH worker touched: repaired=%d writes=%d posts=%v", repaired, execer.writeCount(), svc.postsCopy())
	}
	if _, err := store.GetObject(context.Background(), "agents/qp-dev/runtime/dsh/profile-patch.yml"); err == nil {
		t.Errorf("non-DSH worker object must not be created")
	}
}

// A DSH worker with no service-side ReMe row is left alone (no provisioning);
// a row that exists but is reclaimed is refreshed without being woken.
func TestReMeWiringRefresherSkipsUnknownAgent(t *testing.T) {
	svc := &replayService{} // GET returns 404
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)
	store := ossfake.NewMemory()
	if err := store.PutObject(context.Background(),
		"agents/dsh-dev/runtime/dsh/profile-patch.yml", []byte(staleRemePatch)); err != nil {
		t.Fatalf("seed OSS: %v", err)
	}
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "dsh-dev", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "qwen3.5-plus", Runtime: "deepseek-harness"},
	}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(worker).Build()
	execer := &fakeRemePatchExec{content: staleRemePatch}
	refresher := &ReMeWiringRefresher{
		Reader: k8s, Namespace: "default", Replayer: newReplayer(svc, store, false),
		Exec: func(context.Context, string) (dshPluginExecer, error) { return execer, nil },
	}
	repaired, err := refresher.RefreshOnce(context.Background())
	if err != nil {
		t.Fatalf("RefreshOnce: %v", err)
	}
	if repaired != 0 || execer.writeCount() != 0 || len(svc.postsCopy()) != 0 {
		t.Errorf("unknown agent touched: repaired=%d writes=%d posts=%v", repaired, execer.writeCount(), svc.postsCopy())
	}
}

// Container exec can fail for a stopped worker or a non-exec backend. The
// durable object is still refreshed, so the next start hydrates the live
// wiring, and the failure is reported for logging.
func TestReMeWiringRefresherSurvivesExecFailure(t *testing.T) {
	svc := &replayService{agent: &ReMeAgentView{
		AgentID: "dsh-dev", Endpoint: "/internal/v1/reme/dsh-dev",
		AuthToken: "tok-live", Status: "running", Version: 1,
	}}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)
	store := ossfake.NewMemory()
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "dsh-dev", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "qwen3.5-plus", Runtime: "deepseek-harness"},
	}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(worker).Build()
	execer := &fakeRemePatchExec{execErr: fmt.Errorf("container not running")}
	refresher := &ReMeWiringRefresher{
		Reader: k8s, Namespace: "default", Replayer: newReplayer(svc, store, false),
		Exec: func(context.Context, string) (dshPluginExecer, error) { return execer, nil },
	}
	repaired, err := refresher.RefreshOnce(context.Background())
	if repaired != 1 {
		t.Fatalf("repaired = %d, want 1 (durable object refreshed)", repaired)
	}
	if err == nil {
		t.Fatalf("container exec failure must be reported")
	}
	entries := readPatchEntries(t, store, "dsh-dev")
	cfg := patchEntryConfig(t, entries, "reme-memory")
	if cfg["endpoint"] != base.URL+"/internal/v1/reme/dsh-dev" || cfg["authToken"] != "tok-live" {
		t.Errorf("durable config = %v", cfg)
	}
}
