package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func TestFilePolicy(t *testing.T) {
	for _, tc := range []struct {
		value    string
		code     int
		contains string
	}{
		{"", 200, "268435456"}, {"1GiB", 200, "1073741824"}, {"invalid", 503, "AGENTTEAMS_FILE_MAX_SIZE"},
	} {
		t.Setenv("AGENTTEAMS_FILE_MAX_SIZE", tc.value)
		w := httptest.NewRecorder()
		filePolicyHandler(ossfake.NewMemory())(w, httptest.NewRequest("GET", "/api/v1/files/policy", nil))
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.contains) || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
}

// Stream large generated content without allocating or persisting a test blob.
type zeroStream struct{}

func (zeroStream) Read(p []byte) (int, error) { clear(p); return len(p), nil }

type streamStore struct {
	*ossfake.Memory
	key  string
	size int64
}

func (s *streamStore) PutStreamIfNoneMatchStrict(_ context.Context, key string, src io.Reader, size int64) error {
	h := sha256.New()
	n, err := io.Copy(h, src)
	if err != nil || n != size || !strings.HasSuffix(key, hex.EncodeToString(h.Sum(nil))) {
		return io.ErrUnexpectedEOF
	}
	s.key, s.size = key, size
	return nil
}
func (s *streamStore) StatMeta(ctx context.Context, key string) (oss.ObjectMeta, error) {
	if key == s.key {
		return oss.ObjectMeta{Size: s.size, ETag: "version"}, nil
	}
	return s.Memory.StatMeta(ctx, key)
}
func (s *streamStore) OpenRange(ctx context.Context, key string, start, length int64, etag string) (io.ReadCloser, error) {
	if key == s.key && start == 0 && length < 0 && (etag == "" || etag == "version") {
		return io.NopCloser(io.LimitReader(zeroStream{}, s.size)), nil
	}
	return s.Memory.OpenRange(ctx, key, start, length, etag)
}

type countResponse struct {
	*httptest.ResponseRecorder
	n int64
}

func (w *countResponse) Write(p []byte) (int, error) { w.n += int64(len(p)); return len(p), nil }

func TestTaskFilePolicyRoundTrip(t *testing.T) {
	size := int64(1 << 20)
	if os.Getenv("AT_TEST_LARGE_ARTIFACT") == "1" {
		size = 1 << 30
	}
	store := &streamStore{Memory: ossfake.NewMemory()}
	putTask(store.Memory, taskMetaKey, taskMeta(map[string]any{"assigned_to": "dev", "execution": map[string]any{"generation": 1, "instance_id": "instance-1", "process_id": "process-1", "state": "active"}}))
	h := newTaskTestHandler(t, store.Memory, team("alpha-team"))
	h.oss = store
	h.recovery = NewTaskRecoveryHandler(h, ServerDeps{})
	h.recovery.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "instance-1", "qwenpaw", nil
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "alpha-team"}
	upload := func(n int64) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/files?name=large.bin&kind=output", io.LimitReader(zeroStream{}, n))
		r.SetPathValue("id", "t1")
		r.Header.Set("X-AgentTeams-Process-ID", "process-1")
		w := httptest.NewRecorder()
		h.PublishTaskFile(w, withCaller(r, caller))
		return w
	}
	t.Setenv("AGENTTEAMS_FILE_MAX_SIZE", "5")
	if w := upload(6); w.Code != 413 || store.key != "" {
		t.Fatalf("overflow %d %s", w.Code, w.Body)
	}
	t.Setenv("AGENTTEAMS_FILE_MAX_SIZE", "1GiB")
	w := upload(size)
	var artifact publishedTaskFile
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &artifact) != nil || artifact.Size != size || store.size != size {
		t.Fatalf("publish %d %s", w.Code, w.Body)
	}
	t.Setenv("AGENTTEAMS_FILE_MAX_SIZE", "5")
	if err := h.verifyTaskFileContent(t.Context(), taskMetaKey, artifact); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/v1/tasks/t1/files?artifactId="+artifact.ArtifactID+"&version="+artifact.Version, nil)
	r.SetPathValue("id", "t1")
	out := &countResponse{ResponseRecorder: httptest.NewRecorder()}
	h.GetTaskFiles(out, withCaller(r, caller))
	if out.Code != 200 || out.n != size || out.Header().Get("X-Content-SHA256") != artifact.SHA256 {
		t.Fatalf("download %d bytes %d", out.Code, out.n)
	}
	t.Logf("uploaded, verified and downloaded %d bytes", out.n)
}

func TestFilePolicyLiveOverride(t *testing.T) {
	t.Setenv("AGENTTEAMS_FILE_MAX_SIZE", "128MiB")
	store := ossfake.NewMemory()
	update := func(role, body string, code int) taskFilePolicy {
		t.Helper()
		r := httptest.NewRequest("PUT", "/api/v1/files/policy", strings.NewReader(body))
		w := httptest.NewRecorder()
		filePolicyHandler(store)(w, withCaller(r, &authpkg.CallerIdentity{Role: role}))
		if w.Code != code {
			t.Fatalf("got %d want %d: %s", w.Code, code, w.Body)
		}
		var got taskFilePolicy
		if code == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			actual, err := filePolicy(t.Context(), store)
			if err != nil || actual != got {
				t.Fatalf("read back %+v %v", actual, err)
			}
		}
		return got
	}
	const set = `{"maxBytes":5368709120,"revision":"default"}`
	update(authpkg.RoleWorker, set, 403)
	update(authpkg.RoleManager, set, 403)
	for _, b := range []string{`{}`, `{"maxBytes":0}`, `{"maxBytes":5368709121}`, `{"maxBytes":1,"reset":true}`, `{"reset":true}{}`} {
		update(authpkg.RoleAdmin, b, 400)
	}
	p := update(authpkg.RoleAdmin, set, 200)
	if p.MaxBytes != 5<<30 || !p.Overridden {
		t.Fatal(p)
	}
	update(authpkg.RoleAdmin, set, 409)
	r := httptest.NewRequest("GET", "/api/v1/files/policy", nil)
	w := httptest.NewRecorder()
	filePolicyHandler(store)(w, withCaller(r, &authpkg.CallerIdentity{Role: authpkg.RoleWorker}))
	if strings.TrimSpace(w.Body.String()) != `{"maxBytes":5368709120}` {
		t.Fatal(w.Body)
	}
	p = update(authpkg.RoleAdmin, `{"reset":true,"revision":"`+p.Revision+`"}`, 200)
	if p.MaxBytes != 128<<20 || p.Overridden {
		t.Fatal(p)
	}
}
