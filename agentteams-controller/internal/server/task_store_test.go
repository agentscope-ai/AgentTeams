package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newTaskTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add v1beta1 scheme: %v", err)
	}
	return scheme
}

// mcLikeOSS mimics the real MinIOClient.ListObjects semantics (mc ls returns
// direct child names, e.g. "p1/" for a task directory) on top of the
// in-memory fake, which itself returns full object keys.
type mcLikeOSS struct {
	*ossfake.Memory
	listCalls      int
	failList       bool
	failGet        bool
	failListPrefix string // when set, only prefixes under it fail the detailed list
}

func (m *mcLikeOSS) ListObjects(_ context.Context, prefix string) ([]string, error) {
	m.listCalls++
	if m.failList {
		return nil, errors.New("oss list failed")
	}
	infos, err := m.ListObjectsDetailed(context.Background(), prefix)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(infos))
	for _, info := range infos {
		out = append(out, info.Name)
	}
	return out, nil
}

// ListObjectsDetailed groups the fake's flat keys into direct-child directory
// names (the mc ls directory view) and stamps each with the fake's global
// write clock.
func (m *mcLikeOSS) ListObjectsDetailed(_ context.Context, prefix string) ([]oss.ObjectInfo, error) {
	if m.failList {
		return nil, errors.New("oss list failed")
	}
	if m.failListPrefix != "" && strings.HasPrefix(prefix, m.failListPrefix) {
		return nil, errors.New("oss list failed (prefix-conditional)")
	}
	keys, err := m.Memory.ListObjects(context.Background(), prefix)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]oss.ObjectInfo, 0)
	for _, k := range keys {
		rest := strings.TrimPrefix(k, prefix)
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) != 2 {
			// Direct child FILE at this level — real `mc ls <prefix>` lists
			// files and directories alike (the catalog skips non-dir
			// entries; the skill-download walk reads them).
			if rest != "" && !seen[rest] {
				seen[rest] = true
				out = append(out, oss.ObjectInfo{Name: rest, UpdatedAt: m.Memory.LastWriteTime().UTC().Format(time.RFC3339)})
			}
			continue
		}
		dir := parts[0] + "/"
		if !seen[dir] {
			seen[dir] = true
			out = append(out, oss.ObjectInfo{Name: dir, UpdatedAt: m.Memory.LastWriteTime().UTC().Format(time.RFC3339)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *mcLikeOSS) GetObject(ctx context.Context, key string) ([]byte, error) {
	if m.failGet {
		return nil, errors.New("oss get failed")
	}
	return m.Memory.GetObject(ctx, key)
}

// newTaskTestHandler builds a TaskHandler with an in-memory OSS store and
// a fake K8s client containing the given Teams.
func newTaskTestHandler(t *testing.T, store *ossfake.Memory, teams ...*v1beta1.Team) *TaskHandler {
	t.Helper()
	objs := make([]runtime.Object, 0, len(teams))
	for _, tm := range teams {
		objs = append(objs, tm)
	}
	k8s := fake.NewClientBuilder().WithScheme(newTaskTestScheme(t)).WithRuntimeObjects(objs...).Build()
	var o oss.StorageClient = &mcLikeOSS{Memory: store}
	return NewTaskHandler(k8s, "default", o)
}

func withCaller(req *http.Request, c *authpkg.CallerIdentity) *http.Request {
	if c == nil {
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), authpkg.CallerKeyForTest(), c))
}

func putTaskRecord(store *ossfake.Memory, key string, meta map[string]any) {
	data, _ := json.Marshal(meta)
	_ = store.PutObject(context.Background(), key, data)
}
func team(name string) *v1beta1.Team {
	return &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.TeamSpec{TeamName: name},
	}
}

type countingClient struct {
	client.Client
	listCalls int
}

func (c *countingClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.listCalls++
	return c.Client.List(ctx, list, opts...)
}

type staticWhoami struct {
	validToken string
	userID     string
}

type alwaysAdminAuth struct{}

func workerCR(name, storageName string) *v1beta1.Worker {
	return &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{WorkerName: storageName},
	}
}

func teamWithWorkers(name string, members ...v1beta1.TeamWorkerRef) *v1beta1.Team {
	return &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.TeamSpec{TeamName: name, WorkerMembers: members},
	}
}

func putTask(store *ossfake.Memory, key string, meta map[string]any) {
	data, _ := json.Marshal(meta)
	_ = store.PutObject(context.Background(), key, data)
}

func (s *staticWhoami) Whoami(_ context.Context, token string) (string, error) {
	if token != s.validToken {
		return "", errors.New("invalid matrix token")
	}
	return s.userID, nil
}

func (a *alwaysAdminAuth) Authenticate(_ context.Context, _ string) (*authpkg.CallerIdentity, error) {
	return &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}, nil
}

type taskTransition struct {
	Ts     string `json:"ts"`
	From   string `json:"from"`
	To     string `json:"to"`
	Action string `json:"action"`
	Actor  string `json:"actor,omitempty"`
	Note   string `json:"note,omitempty"`
	// Seq is the writer-persisted per-task sequence number: unique per
	// task, stable across the 50-entry cap truncation. Zero for pre-seq
	// legacy entries (they order by ts + position only).
	Seq int64 `json:"seq,omitempty"`
}

type roleAuthenticator struct{ identity *authpkg.CallerIdentity }

func (a *roleAuthenticator) Authenticate(_ context.Context, _ string) (*authpkg.CallerIdentity, error) {
	return a.identity, nil
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
