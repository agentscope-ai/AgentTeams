package server

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"

	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// roleAuthenticator is a fake Authenticator returning a fixed identity.
// The full-HTTP-chain tests need worker identities the way alwaysAdminAuth
// (project_handler_test.go) provides admin.
type roleAuthenticator struct{ identity *authpkg.CallerIdentity }

func (a *roleAuthenticator) Authenticate(_ context.Context, _ string) (*authpkg.CallerIdentity, error) {
	return a.identity, nil
}

func taskMeta(extra map[string]any) map[string]any {
	meta := map[string]any{
		"task_id":    "t1",
		"project_id": "p1",
		"status":     "in_progress",
		"room_id":    "!room:example.org",
	}
	for key, value := range extra {
		meta[key] = value
	}
	return meta
}

func taskMetaBody(meta map[string]any) string {
	raw, err := json.Marshal(meta)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func taskMetaETag(t *testing.T, store *ossfake.Memory, key string) string {
	t.Helper()
	read, err := store.StatMeta(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return read.ETag
}

func teamWithRoster(name string) *v1beta1.Team {
	tm := team(name)
	tm.Spec.HumanMembers = []v1beta1.TeamMemberSpec{
		{Name: "luo", MatrixUserID: "@luo:example.test"},
		{Name: "zhang", MatrixUserID: "@zhang:example.test"},
	}
	tm.Spec.Admin = &v1beta1.TeamAdminSpec{Name: "ops-admin", MatrixUserID: "@ops-admin:example.test"}
	return tm
}

func metaCommitKey(teamID, projectID string) string {
	if teamID == "" {
		return "shared/projects/" + projectID + "/meta.json"
	}
	return "teams/" + teamID + "/shared/projects/" + projectID + "/meta.json"
}

// newProjectTestHandlerWithOSS builds a handler with a custom StorageClient
// (e.g. a wrapper that injects concurrent writes).
func newProjectTestHandlerWithOSS(t *testing.T, o oss.StorageClient) *ProjectHandler {
	t.Helper()
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).Build()
	return NewProjectHandler(k8s, "default", o)
}

func newSnapshotTestHandler(t *testing.T, store *ossfake.Memory, objs ...k8sruntime.Object) *ProjectHandler {
	t.Helper()
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(objs...).Build()
	var o oss.StorageClient = &bareLikeOSS{Memory: store}
	return NewProjectHandler(k8s, "default", o)
}

// freshnessScriptedOSS wraps mcLikeOSS to (a) override the StatMeta mtime
// per key, (b) count GetObject calls per key, and (c) push a newer object
// into the underlying store at a scripted StatMeta call — simulating a
// filesync mirror advance landing between the two stats of a
// strong-consistency read so the re-read observes the new version.
type freshnessScriptedOSS struct {
	*mcLikeOSS
	statOverrides map[string]time.Time
	getCounts     map[string]int
	advanceKey    string
	advanceData   []byte
	advanceAt     int // 1-based: fire on this Nth StatMeta call for advanceKey
	// races + advanceDataRace model a mirror advance landing between the
	// re-read GetObject and its verifying stat: after every non-first
	// successful GetObject of advanceKey, put advanceDataRace (or
	// advanceData when unset) into the store.
	races           bool
	advanceDataRace []byte
	// failReGet fails the second and subsequent GetObject calls — the
	// bounded re-read — to model a re-read storage failure.
	failReGet bool
}

func (f *freshnessScriptedOSS) GetObject(ctx context.Context, key string) ([]byte, error) {
	f.getCounts[key]++
	if f.failReGet && f.getCounts[key] > 1 {
		return nil, errors.New("oss re-read failed (scripted)")
	}
	data, err := f.mcLikeOSS.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	if f.races && key == f.advanceKey && f.getCounts[key] > 1 {
		race := f.advanceDataRace
		if len(race) == 0 {
			race = f.advanceData
		}
		if err := f.Memory.PutObject(ctx, f.advanceKey, race); err != nil {
			return nil, err
		}
	}
	return data, nil
}

func (f *freshnessScriptedOSS) StatMeta(ctx context.Context, key string) (oss.ObjectMeta, error) {
	if key == f.advanceKey && f.advanceAt > 0 {
		f.advanceAt--
		if f.advanceAt == 0 {
			if err := f.Memory.PutObject(ctx, f.advanceKey, f.advanceData); err != nil {
				return oss.ObjectMeta{}, err
			}
		}
	}
	if tm, ok := f.statOverrides[key]; ok {
		base, err := f.Memory.StatMeta(ctx, key)
		if err != nil {
			return oss.ObjectMeta{}, err
		}
		base.ModTime = tm
		return base, nil
	}
	return f.Memory.StatMeta(ctx, key)
}

// bareLikeOSS mimics mc ls returning bare child names for BOTH files and
// directories (mcLikeOSS only surfaces directories, which history gc needs
// files for).
type bareLikeOSS struct {
	*ossfake.Memory
}

func (m *bareLikeOSS) ListObjects(_ context.Context, prefix string) ([]string, error) {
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

func (m *bareLikeOSS) ListObjectsDetailed(_ context.Context, prefix string) ([]oss.ObjectInfo, error) {
	keys, err := m.Memory.ListObjects(context.Background(), prefix)
	if err != nil {
		return nil, err
	}
	// mc ls semantics: direct children only — directory children keep the
	// trailing slash ("p1/"), file children stay bare ("t1.json").
	seen := map[string]bool{}
	out := make([]oss.ObjectInfo, 0)
	for _, k := range keys {
		rest := strings.TrimPrefix(k, prefix)
		if rest == "" {
			continue
		}
		parts := strings.SplitN(rest, "/", 2)
		child := parts[0]
		if len(parts) > 1 && parts[1] != "" {
			child = parts[0] + "/"
		}
		if !seen[child] {
			seen[child] = true
			out = append(out, oss.ObjectInfo{Name: child, UpdatedAt: m.Memory.LastWriteTime().UTC().Format(time.RFC3339)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
