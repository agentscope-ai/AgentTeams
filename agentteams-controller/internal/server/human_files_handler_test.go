package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// --- Test rig --------------------------------------------------------------

// newHumanFilesRig builds the handler against a fake k8s client (humans
// alice, bob, and carol — carol's storage username is "carol-x"), an
// in-memory OSS store, and a live audit client on the same store.
func newHumanFilesRig(t *testing.T) (*humanFilesHandler, *ossfake.Memory, client.Client) {
	t.Helper()
	scheme := newServerTestScheme(t)
	alice := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Alice"},
	}
	bob := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "bob", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Bob"},
	}
	carol := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "carol", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Carol", Username: "carol-x"},
	}
	k8s := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(alice, bob, carol).
		Build()
	store := ossfake.NewMemory()
	hfh := NewHumanFilesHandler(k8s, "default", store, audit.NewClient(store))
	return hfh, store, k8s
}

func hfCaller(role, username string) *authpkg.CallerIdentity {
	return &authpkg.CallerIdentity{Role: role, Username: username}
}

func hfSelf() *authpkg.CallerIdentity    { return hfCaller(authpkg.RoleHuman, "alice") }
func hfBob() *authpkg.CallerIdentity     { return hfCaller(authpkg.RoleHuman, "bob") }
func hfAdmin() *authpkg.CallerIdentity   { return hfCaller(authpkg.RoleAdmin, "admin") }
func hfManager() *authpkg.CallerIdentity { return hfCaller(authpkg.RoleManager, "manager") }
func hfLeader() *authpkg.CallerIdentity  { return hfCaller(authpkg.RoleTeamLeader, "leader-1") }
func hfWorker() *authpkg.CallerIdentity  { return hfCaller(authpkg.RoleWorker, "worker-1") }

// hfReq builds a request with the human-files path values and an injected
// caller identity. path may be "" (the files root).
func hfReq(t *testing.T, method, name, path string, caller *authpkg.CallerIdentity, body io.Reader) *http.Request {
	t.Helper()
	target := "/api/v1/humans/" + name + "/files"
	if path != "" {
		// Percent-encode each segment: a raw space (space-bearing file
		// names) is not a legal request-target and makes
		// httptest.NewRequest panic on Go 1.25. A real client sends this
		// same encoded form over the wire, and the handler still sees the
		// raw name — PathValue is set from path below.
		segs := strings.Split(path, "/")
		for i, s := range segs {
			segs[i] = url.PathEscape(s)
		}
		target += "/" + strings.Join(segs, "/")
	}
	req := httptest.NewRequest(method, target, body)
	req.SetPathValue("name", name)
	req.SetPathValue("path", path)
	if caller != nil {
		req = req.WithContext(context.WithValue(req.Context(), authpkg.CallerKeyForTest(), caller))
	}
	return req
}

// hfTrashReq builds a request against the trash subroutes; id is set as the
// "id" path value.
func hfTrashReq(t *testing.T, method, name, id string, caller *authpkg.CallerIdentity, query string) *http.Request {
	t.Helper()
	req := hfReq(t, method, name, "", caller, nil)
	req.SetPathValue("id", id)
	if query != "" {
		req.URL.RawQuery = query
	}
	return req
}

func hfPutFile(t *testing.T, hfh *humanFilesHandler, name, path string, caller *authpkg.CallerIdentity, content string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	hfh.putFile(rec, hfReq(t, http.MethodPut, name, path, caller, strings.NewReader(content)))
	return rec
}

// decodeAuditLine parses one JSONL line into a generic map.
func decodeAuditLine(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("audit line parse: %v: %s", err, line)
	}
	return m
}

func detailField(t *testing.T, line string, key string) any {
	t.Helper()
	m := decodeAuditLine(t, line)
	var d map[string]any
	if err := json.Unmarshal([]byte(m["detail"].(string)), &d); err != nil {
		t.Fatalf("detail parse: %v", err)
	}
	v, ok := d[key]
	if !ok {
		t.Fatalf("detail missing %q: %s", key, m["detail"])
	}
	return v
}

// --- Path validation --------------------------------------------------------

func TestValidateHumanFilePath(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{"root", "", "", true},
		{"plain file", "a.txt", "a.txt", true},
		{"nested", "docs/notes.md", "docs/notes.md", true},
		{"dir form strips trailing slash", "docs/", "docs", true},
		{"dotfile allowed", ".env.local", ".env.local", true},
		{"nfc precomposed", "café.md", "café.md", true},
		{"nfd normalized to nfc", "cafe\u0301.md", "café.md", true},
		{"absolute rejected", "/etc/passwd", "", false},
		{"dotdot rejected", "a/../b", "", false},
		{"dot segment rejected", "a/./b", "", false},
		{"empty segment rejected", "a//b", "", false},
		{"backslash rejected", "a\\b", "", false},
		{"control char rejected", "a\x00b", "", false},
		{"path too long", strings.Repeat("x", 1025), "", false},
		{"segment too long", "a/" + strings.Repeat("x", 256), "", false},
		{"reserved .trash rejected", ".trash/a.txt", "", false},
		{"reserved .trash exact", ".trash", "", false},
		{"reserved .sync rejected", ".sync/state.json", "", false},
		{"reserved .control rejected", ".control/quota.json", "", false},
		{"reserved .uploads rejected", ".uploads/sess/a.bin", "", false},
		{"reserved .uploads exact", ".uploads", "", false},
		{"windows reserved CON", "CON", "", false},
		{"windows reserved with ext", "con.txt", "", false},
		{"windows reserved COM1 case-insensitive", "COM1", "", false},
		{"windows reserved LPT9 ext", "LPT9.log", "", false},
		{"not reserved with suffix", "myCON.txt", "myCON.txt", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateHumanFilePath(tc.in)
			if tc.ok {
				if err != nil {
					t.Fatalf("validateHumanFilePath(%q) unexpected error: %v", tc.in, err)
				}
				if got != tc.want {
					t.Fatalf("got %q, want %q", got, tc.want)
				}
			} else {
				if err == nil {
					t.Fatalf("validateHumanFilePath(%q) expected error, got %q", tc.in, got)
				}
			}
		})
	}
}

// --- List shape -------------------------------------------------------------

func TestHumanFiles_ListShape(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()

	// Seed the area: a root file, a directory with a file, a nested
	// directory, and a subdirectory whose only content is the .keep marker.
	for _, put := range []struct{ path, content string }{
		{"a.txt", "hello"},
		{"docs/b.txt", "world!"},
		{"docs/nested/c.txt", "x"},
		{"sub/x.txt", "y"},
	} {
		rec := hfPutFile(t, hfh, "alice", put.path, hfAdmin(), put.content)
		if rec.Code != http.StatusOK {
			t.Fatalf("seed %s: %d %s", put.path, rec.Code, rec.Body.String())
		}
	}
	if err := store.PutObject(ctx, "humans/alice/files/sub/.keep", []byte("")); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list root: %d %s", rec.Code, rec.Body.String())
	}
	var root humanFileListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &root); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if root.Path != "files/" {
		t.Fatalf("path = %q, want files/", root.Path)
	}
	if len(root.Entries) != 3 {
		t.Fatalf("root entries = %+v, want a.txt + docs + sub", root.Entries)
	}
	wantRoot := map[string]struct {
		typ  string
		size int64
	}{
		"a.txt": {"file", 5},
		"docs":  {"directory", 0},
		"sub":   {"directory", 0},
	}
	for i, e := range root.Entries {
		if i > 0 && root.Entries[i-1].Name >= e.Name {
			t.Fatalf("entries not sorted: %+v", root.Entries)
		}
		w, ok := wantRoot[e.Name]
		if !ok {
			t.Fatalf("unexpected entry %q (marker leaked?): %+v", e.Name, root.Entries)
		}
		if e.Type != w.typ {
			t.Fatalf("entry %q type = %q, want %q", e.Name, e.Type, w.typ)
		}
		if e.Size != w.size {
			t.Fatalf("entry %q size = %d, want %d", e.Name, e.Size, w.size)
		}
		if e.UpdatedAt == "" {
			t.Fatalf("entry %q missing updatedAt", e.Name)
		}
	}

	// One level down: b.txt file + nested directory.
	rec = httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "docs/", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list docs: %d %s", rec.Code, rec.Body.String())
	}
	var docs humanFileListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &docs); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if docs.Path != "files/docs/" {
		t.Fatalf("path = %q, want files/docs/", docs.Path)
	}
	if len(docs.Entries) != 2 || docs.Entries[0].Name != "b.txt" || docs.Entries[0].Type != "file" || docs.Entries[0].Size != 6 ||
		docs.Entries[1].Name != "nested" || docs.Entries[1].Type != "directory" {
		t.Fatalf("docs entries = %+v", docs.Entries)
	}

	// An empty directory lists as an empty array (not null).
	rec = httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "empty/", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list empty: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"entries":[]`) {
		t.Fatalf("empty dir body = %s, want \"entries\":[]", rec.Body.String())
	}
}

// --- Access: self, admin, manager, and the 404 wall --------------------------

func TestHumanFiles_SelfAccess(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	rec := hfPutFile(t, hfh, "alice", "notes.txt", hfSelf(), "hello self")
	if rec.Code != http.StatusOK {
		t.Fatalf("self put: %d %s", rec.Code, rec.Body.String())
	}
	var putResp struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
		ETag string `json:"etag"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &putResp); err != nil {
		t.Fatalf("decode put: %v", err)
	}
	if putResp.Path != "files/notes.txt" || putResp.Size != 10 || putResp.ETag == "" {
		t.Fatalf("put response = %+v", putResp)
	}

	rec = httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "notes.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("self get: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "hello self" {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if rec.Header().Get("ETag") == "" {
		t.Fatal("missing ETag header on file read")
	}

	// A human whose Matrix username matches the CR's EffectiveUsername is
	// self; the metadata name alone is not enough.
	rec = hfPutFile(t, hfh, "carol", "a.txt", hfCaller(authpkg.RoleHuman, "carol-x"), "x")
	if rec.Code != http.StatusOK {
		t.Fatalf("carol-x self put: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "carol", "a.txt", hfCaller(authpkg.RoleHuman, "carol-x"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("carol-x self get: %d %s", rec.Code, rec.Body.String())
	}
}

func TestHumanFiles_ForeignCallersGet404(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)
	// Give alice a file first so a leak would be detectable.
	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), "secret"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d", rec.Code)
	}

	deny := []struct {
		name   string
		caller *authpkg.CallerIdentity
	}{
		{"another human", hfBob()},
		{"human with username mismatch", hfCaller(authpkg.RoleHuman, "carol")},
		{"team leader", hfLeader()},
		{"worker", hfWorker()},
		{"unauthenticated (no identity in context)", nil},
	}
	for _, tc := range deny {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "a.txt", tc.caller, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET: got %d, want 404: %s", rec.Code, rec.Body.String())
			}
			rec = httptest.NewRecorder()
			hfh.putFile(rec, hfReq(t, http.MethodPut, "alice", "a.txt", tc.caller, strings.NewReader("x")))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("PUT: got %d, want 404", rec.Code)
			}
			rec = httptest.NewRecorder()
			hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "a.txt", tc.caller, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("DELETE: got %d, want 404", rec.Code)
			}
			rec = httptest.NewRecorder()
			hfh.listTrash(rec, hfReq(t, http.MethodGet, "alice", "", tc.caller, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("trash list: got %d, want 404", rec.Code)
			}
		})
	}

	// Existence probing: bob's response must be identical to the response
	// for a non-existent human.
	r1 := httptest.NewRecorder()
	hfh.getFile(r1, hfReq(t, http.MethodGet, "alice", "a.txt", hfBob(), nil))
	r2 := httptest.NewRecorder()
	hfh.getFile(r2, hfReq(t, http.MethodGet, "ghost", "a.txt", hfBob(), nil))
	if r1.Code != r2.Code || r1.Body.String() != r2.Body.String() {
		t.Fatalf("probe leak: existing=%d %q vs missing=%d %q",
			r1.Code, r1.Body.String(), r2.Code, r2.Body.String())
	}

	// An admin asking for a non-existent human also gets 404.
	rec := httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "ghost", "", hfAdmin(), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("admin + ghost: got %d, want 404", rec.Code)
	}
}

func TestHumanFiles_AdminAndManagerAccess(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)
	for _, caller := range []*authpkg.CallerIdentity{hfAdmin(), hfManager()} {
		who := caller.Username
		t.Run(who, func(t *testing.T) {
			rec := hfPutFile(t, hfh, "alice", "by-"+who+".txt", caller, "from "+who)
			if rec.Code != http.StatusOK {
				t.Fatalf("put: %d %s", rec.Code, rec.Body.String())
			}
			rec = httptest.NewRecorder()
			hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "by-"+who+".txt", caller, nil))
			if rec.Code != http.StatusOK || rec.Body.String() != "from "+who {
				t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
			}
			rec = httptest.NewRecorder()
			hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "", caller, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
			}
			// Soft delete + restore are within manager/admin write access.
			rec = httptest.NewRecorder()
			hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "by-"+who+".txt", caller, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// --- Trash lifecycle ----------------------------------------------------------

func TestHumanFiles_TrashLifecycle(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()

	// Soft delete: file moves to .trash/<id>/.
	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), "hello"); rec.Code != http.StatusOK {
		t.Fatalf("put: %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "a.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	var delResp struct {
		TrashID string `json:"trashId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("decode delete: %v", err)
	}
	id1 := delResp.TrashID
	if !trashIDRegex.MatchString(id1) {
		t.Fatalf("trash id %q does not match the id format", id1)
	}
	// Original is gone (tombstoned); trash content + metadata are present.
	assertSoftDeleted(t, hfh, store, "alice", "a.txt")
	content, err := store.GetObject(ctx, "humans/alice/.trash/"+id1+"/content")
	if err != nil || string(content) != "hello" {
		t.Fatalf("trash content missing or wrong: %v %q", err, content)
	}
	metaData, err := store.GetObject(ctx, "humans/alice/.trash/"+id1+"/meta.json")
	if err != nil {
		t.Fatal("trash meta.json missing")
	}
	var meta trashMeta
	if err := json.Unmarshal(metaData, &meta); err != nil {
		t.Fatalf("meta parse: %v", err)
	}
	if meta.Path != "files/a.txt" || meta.Size != 5 || meta.Caller != "alice" || meta.Role != "human" || meta.DeletedAt == "" {
		t.Fatalf("meta = %+v", meta)
	}

	// Trash listing shows the entry with its metadata.
	rec = httptest.NewRecorder()
	hfh.listTrash(rec, hfReq(t, http.MethodGet, "alice", "", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list trash: %d %s", rec.Code, rec.Body.String())
	}
	var trashResp struct {
		Entries []trashEntry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &trashResp); err != nil {
		t.Fatalf("decode trash: %v", err)
	}
	if len(trashResp.Entries) != 1 {
		t.Fatalf("trash entries = %+v, want 1", trashResp.Entries)
	}
	e := trashResp.Entries[0]
	if e.ID != id1 || e.Path != "files/a.txt" || e.Size != 5 || e.Caller != "alice" || e.Role != "human" || e.DeletedAt == "" {
		t.Fatalf("trash entry = %+v", e)
	}

	// Restore puts the file back and removes the trash entry.
	rec = httptest.NewRecorder()
	hfh.restoreTrash(rec, hfTrashReq(t, http.MethodPost, "alice", id1, hfSelf(), ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "a.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Fatalf("restored file: %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	hfh.listTrash(rec, hfReq(t, http.MethodGet, "alice", "", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list after restore: %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &trashResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(trashResp.Entries) != 0 {
		t.Fatalf("trash should be empty after restore: %+v", trashResp.Entries)
	}

	// Restore conflict: the target exists again.
	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), "new"); rec.Code != http.StatusOK {
		t.Fatalf("re-put: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "a.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("re-delete: %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatal(err)
	}
	id2 := delResp.TrashID
	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), "conflict"); rec.Code != http.StatusOK {
		t.Fatalf("conflict put: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	hfh.restoreTrash(rec, hfTrashReq(t, http.MethodPost, "alice", id2, hfSelf(), ""))
	if rec.Code != http.StatusConflict {
		t.Fatalf("restore over existing: got %d, want 409: %s", rec.Code, rec.Body.String())
	}
	var conflict humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &conflict); err != nil {
		t.Fatal(err)
	}
	if conflict.Code != "path_conflict" {
		t.Fatalf("conflict code = %q, want path_conflict", conflict.Code)
	}
	// A non-admin cannot force the overwrite.
	rec = httptest.NewRecorder()
	hfh.restoreTrash(rec, hfTrashReq(t, http.MethodPost, "alice", id2, hfManager(), "overwrite=1"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("manager overwrite: got %d, want 403", rec.Code)
	}
	// The admin can.
	rec = httptest.NewRecorder()
	hfh.restoreTrash(rec, hfTrashReq(t, http.MethodPost, "alice", id2, hfAdmin(), "overwrite=1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin overwrite restore: %d %s", rec.Code, rec.Body.String())
	}
	data, err := store.GetObject(ctx, "humans/alice/files/a.txt")
	if err != nil || string(data) != "new" {
		t.Fatalf("overwritten file = %q (err %v), want trashed content %q", data, err, "new")
	}

	// Admin purge removes an entry for good.
	if rec := hfPutFile(t, hfh, "alice", "b.txt", hfSelf(), "bye"); rec.Code != http.StatusOK {
		t.Fatalf("put b: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "b.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete b: %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatal(err)
	}
	id3 := delResp.TrashID
	rec = httptest.NewRecorder()
	hfh.purgeTrash(rec, hfTrashReq(t, http.MethodDelete, "alice", id3, hfAdmin(), ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("purge: %d %s", rec.Code, rec.Body.String())
	}
	var purged struct {
		ID string `json:"purged"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &purged); err != nil {
		t.Fatal(err)
	}
	if purged.ID != id3 {
		t.Fatalf("purged = %q, want %q", purged.ID, id3)
	}
	if err := store.Stat(ctx, "humans/alice/.trash/"+id3+"/content"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("purged entry still present (err=%v)", err)
	}
	rec = httptest.NewRecorder()
	hfh.listTrash(rec, hfReq(t, http.MethodGet, "alice", "", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list after purge: %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &trashResp); err != nil {
		t.Fatal(err)
	}
	if len(trashResp.Entries) != 0 {
		t.Fatalf("trash should be empty after purge: %+v", trashResp.Entries)
	}
}

func TestHumanFiles_PurgeIsAdminOnly(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)
	if rec := hfPutFile(t, hfh, "alice", "c.txt", hfSelf(), "x"); rec.Code != http.StatusOK {
		t.Fatalf("put: %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "c.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	var delResp struct {
		TrashID string `json:"trashId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatal(err)
	}
	id := delResp.TrashID

	for _, tc := range []struct {
		name   string
		caller *authpkg.CallerIdentity
		want   int
	}{
		{"self", hfSelf(), http.StatusForbidden},
		{"manager", hfManager(), http.StatusForbidden},
		{"another human", hfBob(), http.StatusNotFound},
		{"team leader", hfLeader(), http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			hfh.purgeTrash(rec, hfTrashReq(t, http.MethodDelete, "alice", id, tc.caller, ""))
			if rec.Code != tc.want {
				t.Fatalf("purge: got %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
	// The entry survives the denied attempts.
	rec = httptest.NewRecorder()
	hfh.listTrash(rec, hfReq(t, http.MethodGet, "alice", "", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list trash: %d", rec.Code)
	}
	var trashResp struct {
		Entries []trashEntry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &trashResp); err != nil {
		t.Fatal(err)
	}
	if len(trashResp.Entries) != 1 || trashResp.Entries[0].ID != id {
		t.Fatalf("entry should survive denied purges: %+v", trashResp.Entries)
	}
}

// --- ETag concurrency ---------------------------------------------------------

func TestHumanFiles_IfMatchConflict(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	rec := hfPutFile(t, hfh, "alice", "shared.txt", hfSelf(), "v1")
	if rec.Code != http.StatusOK {
		t.Fatalf("put v1: %d", rec.Code)
	}
	var putResp struct {
		ETag string `json:"etag"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &putResp); err != nil {
		t.Fatal(err)
	}
	etagV1 := putResp.ETag
	// A concurrent writer bumps the ETag.
	rec = hfPutFile(t, hfh, "alice", "shared.txt", hfAdmin(), "v2")
	if rec.Code != http.StatusOK {
		t.Fatalf("put v2: %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &putResp); err != nil {
		t.Fatal(err)
	}
	etagV2 := putResp.ETag
	if etagV1 == etagV2 {
		t.Fatal("etag did not change between distinct contents")
	}

	putWithMatch := func(caller *authpkg.CallerIdentity, content, match string) *httptest.ResponseRecorder {
		req := hfReq(t, http.MethodPut, "alice", "shared.txt", caller, strings.NewReader(content))
		req.Header.Set("If-Match", match)
		r := httptest.NewRecorder()
		hfh.putFile(r, req)
		return r
	}

	// Stale ETag -> 412 with the stable code.
	rec = putWithMatch(hfSelf(), "v3", etagV1)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: got %d, want 412: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "etag_mismatch" {
		t.Fatalf("code = %q, want etag_mismatch", coded.Code)
	}

	// Current ETag -> success.
	rec = putWithMatch(hfSelf(), "v3", etagV2)
	if rec.Code != http.StatusOK {
		t.Fatalf("fresh If-Match: got %d, want 200: %s", rec.Code, rec.Body.String())
	}

	// If-Match against a file that does not exist yet -> 412.
	rec = putWithMatch(hfSelf(), "fresh", "anything")
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("If-Match on absent file: got %d, want 412: %s", rec.Code, rec.Body.String())
	}
}

// A soft delete replaces the live object with a zero-byte tombstone whose
// MD5 ETag equals an empty file's. A PUT carrying the pre-deletion
// If-Match must not pass the ETag comparison against the tombstone and
// revive the logically deleted file: it fails exactly like a missing
// file. An explicit recreation without If-Match still succeeds.
func TestHumanFiles_TombstoneIfMatchRejected(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	putWithMatch := func(path, content, match string) *httptest.ResponseRecorder {
		req := hfReq(t, http.MethodPut, "alice", path, hfSelf(), strings.NewReader(content))
		req.Header.Set("If-Match", match)
		rec := httptest.NewRecorder()
		hfh.putFile(rec, req)
		return rec
	}
	softDelete := func(path string) {
		rec := httptest.NewRecorder()
		hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", path, hfSelf(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("delete %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	getCode := func(path string) int {
		rec := httptest.NewRecorder()
		hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", path, hfSelf(), nil))
		return rec.Code
	}

	// An empty file: its MD5 ETag is identical to the zero-byte tombstone's.
	rec := hfPutFile(t, hfh, "alice", "empty.txt", hfSelf(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("put empty: %d %s", rec.Code, rec.Body.String())
	}
	var putResp struct {
		ETag string `json:"etag"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &putResp); err != nil {
		t.Fatal(err)
	}
	etagEmpty := putResp.ETag
	softDelete("empty.txt")
	if code := getCode("empty.txt"); code != http.StatusNotFound {
		t.Fatalf("GET deleted empty file: got %d, want 404", code)
	}
	// The pre-deletion If-Match must not write through the tombstone.
	rec = putWithMatch("empty.txt", "revived", etagEmpty)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("If-Match on a deleted empty file: got %d, want 412: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "etag_mismatch" {
		t.Fatalf("code = %q, want etag_mismatch", coded.Code)
	}
	if code := getCode("empty.txt"); code != http.StatusNotFound {
		t.Fatalf("tombstone was written through: GET = %d, want 404", code)
	}

	// A non-empty file fails the same way.
	rec = hfPutFile(t, hfh, "alice", "data.txt", hfSelf(), "payload")
	if rec.Code != http.StatusOK {
		t.Fatalf("put data: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &putResp); err != nil {
		t.Fatal(err)
	}
	softDelete("data.txt")
	if code := getCode("data.txt"); code != http.StatusNotFound {
		t.Fatalf("GET deleted data file: got %d, want 404", code)
	}
	if rec := putWithMatch("data.txt", "revived", putResp.ETag); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("If-Match on a deleted non-empty file: got %d, want 412: %s", rec.Code, rec.Body.String())
	}

	// Explicit recreation without If-Match still succeeds: a tombstone is
	// an absent target, not a write conflict.
	if rec := hfPutFile(t, hfh, "alice", "data.txt", hfSelf(), "reborn"); rec.Code != http.StatusOK {
		t.Fatalf("unconditional recreate: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if code := getCode("data.txt"); code != http.StatusOK {
		t.Fatalf("GET recreated file: got %d, want 200", code)
	}

	// Control: If-Match on a path that never existed -> 412 (unchanged).
	if rec := putWithMatch("fresh.txt", "x", "whatever"); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("If-Match on absent path: got %d, want 412: %s", rec.Code, rec.Body.String())
	}
}

// --- Size limit -----------------------------------------------------------------

func TestHumanFiles_SizeLimit(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)
	hfh.maxFileBytes = 10

	rec := hfPutFile(t, hfh, "alice", "big.txt", hfSelf(), "0123456789A") // 11 bytes
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-limit put: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "size_exceeded" {
		t.Fatalf("code = %q, want size_exceeded", coded.Code)
	}
	// Exactly at the limit is allowed.
	rec = hfPutFile(t, hfh, "alice", "exact.txt", hfSelf(), "0123456789")
	if rec.Code != http.StatusOK {
		t.Fatalf("at-limit put: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// --- Audit trail -----------------------------------------------------------------

func TestHumanFiles_AuditEvents(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)

	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), "hello"); rec.Code != http.StatusOK {
		t.Fatalf("put: %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "a.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	var delResp struct {
		TrashID string `json:"trashId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatal(err)
	}
	id := delResp.TrashID
	rec = httptest.NewRecorder()
	hfh.restoreTrash(rec, hfTrashReq(t, http.MethodPost, "alice", id, hfSelf(), ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("restore: %d", rec.Code)
	}
	// Purge needs one more delete.
	rec = httptest.NewRecorder()
	hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "a.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("re-delete: %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatal(err)
	}
	id2 := delResp.TrashID
	rec = httptest.NewRecorder()
	hfh.purgeTrash(rec, hfTrashReq(t, http.MethodDelete, "alice", id2, hfAdmin(), ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("purge: %d", rec.Code)
	}

	lines := readAuditLines(t, store)
	// write + delete + restore + delete + purge = 5 lines.
	if len(lines) != 5 {
		t.Fatalf("want 5 audit lines, got %d: %s", len(lines), strings.Join(lines, " | "))
	}

	check := func(i int, who, role, action string) map[string]any {
		t.Helper()
		m := decodeAuditLine(t, lines[i])
		if m["who"] != who || m["role"] != role || m["target"] != "alice" || m["action"] != action {
			t.Fatalf("line %d = who=%v role=%v target=%v action=%v; want who=%s role=%s target=alice action=%s",
				i+1, m["who"], m["role"], m["target"], m["action"], who, role, action)
		}
		if m["when"] == nil || m["when"] == "" {
			t.Fatalf("line %d missing when: %s", i+1, lines[i])
		}
		return m
	}

	check(0, "alice", "human", "human_file_write")
	if v := detailField(t, lines[0], "path"); v != "files/a.txt" {
		t.Fatalf("write detail path = %v", v)
	}
	if v := detailField(t, lines[0], "size"); v != float64(5) {
		t.Fatalf("write detail size = %v, want 5", v)
	}
	if v := detailField(t, lines[0], "etag"); v == "" || v == nil {
		t.Fatalf("write detail missing etag: %s", lines[0])
	}

	check(1, "alice", "human", "human_file_delete")
	if v := detailField(t, lines[1], "path"); v != "files/a.txt" {
		t.Fatalf("delete detail path = %v", v)
	}
	if v := detailField(t, lines[1], "trashId"); v != id {
		t.Fatalf("delete detail trashId = %v, want %s", v, id)
	}

	check(2, "alice", "human", "human_trash_restore")
	if v := detailField(t, lines[2], "trashId"); v != id {
		t.Fatalf("restore detail trashId = %v, want %s", v, id)
	}
	if v := detailField(t, lines[2], "overwrite"); v != false {
		t.Fatalf("restore detail overwrite = %v, want false", v)
	}

	// Line 3 is the second delete; line 4 is the admin purge.
	check(4, "admin", "admin", "human_trash_purge")
	if v := detailField(t, lines[4], "trashId"); v != id2 {
		t.Fatalf("purge detail trashId = %v, want %s", v, id2)
	}
	if v := detailField(t, lines[4], "path"); v != "files/a.txt" {
		t.Fatalf("purge detail path = %v", v)
	}
}

// --- Quota --------------------------------------------------------------------

// hfGetQuota runs GET quota and returns the recorder.
func hfGetQuota(t *testing.T, hfh *humanFilesHandler, name string, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	hfh.getQuota(rec, hfReq(t, http.MethodGet, name, "", caller, nil))
	return rec
}

func hfPutQuota(t *testing.T, hfh *humanFilesHandler, name string, caller *authpkg.CallerIdentity, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	hfh.putQuota(rec, hfReq(t, http.MethodPut, name, "", caller, strings.NewReader(body)))
	return rec
}

func TestHumanFiles_QuotaUnsetIsUnlimited(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	// No quota configured: a write of any size is allowed.
	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), "0123456789"); rec.Code != http.StatusOK {
		t.Fatalf("put: %d %s", rec.Code, rec.Body.String())
	}
	rec := hfGetQuota(t, hfh, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	// quotaBytes must be present as null (not omitted) to signal unlimited.
	if !strings.Contains(rec.Body.String(), `"usedBytes":10`) || !strings.Contains(rec.Body.String(), `"quotaBytes":null`) {
		t.Fatalf("quota body = %s, want usedBytes:10 and quotaBytes:null", rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 10 || q.QuotaBytes != nil {
		t.Fatalf("quota = %+v, want usedBytes 10 / quota nil", q)
	}
}

func TestHumanFiles_QuotaEnforcement(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	getUsed := func() int64 {
		t.Helper()
		rec := hfGetQuota(t, hfh, "alice", hfSelf())
		if rec.Code != http.StatusOK {
			t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
		}
		var q humanQuotaResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
			t.Fatal(err)
		}
		return q.UsedBytes
	}

	// Seed 10 bytes, then the admin sets a 20-byte quota through the API.
	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), "0123456789"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}
	rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":20}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}
	rec = hfGetQuota(t, hfh, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 10 || q.QuotaBytes == nil || *q.QuotaBytes != 20 {
		t.Fatalf("quota = %+v, want usedBytes 10 / quota 20", q)
	}

	// 10 + 15 > 20 -> 413 quota_exceeded and the file must not be written.
	rec = hfPutFile(t, hfh, "alice", "b.txt", hfSelf(), strings.Repeat("x", 15))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-quota put: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "quota_exceeded" {
		t.Fatalf("code = %q, want quota_exceeded", coded.Code)
	}
	if got := getUsed(); got != 10 {
		t.Fatalf("usedBytes after rejected write = %d, want 10", got)
	}

	// 10 + 10 == 20 (exactly at the quota) -> 200; then any further byte -> 413.
	if rec := hfPutFile(t, hfh, "alice", "b.txt", hfSelf(), strings.Repeat("x", 10)); rec.Code != http.StatusOK {
		t.Fatalf("at-quota put: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := getUsed(); got != 20 {
		t.Fatalf("usedBytes at quota = %d, want 20", got)
	}
	rec = hfPutFile(t, hfh, "alice", "c.txt", hfSelf(), "y")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("one byte over quota: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "quota_exceeded" {
		t.Fatalf("code = %q, want quota_exceeded", coded.Code)
	}
}

// TestHumanFiles_QuotaSpaceBearingNamesAreCounted is the round-4 P1-A
// end-to-end regression in the maintainer's own repro shape: a file whose
// name contains spaces, plus a file inside a directory whose name contains
// spaces, must count their real bytes against the quota. With the old
// space-splitting listing parser the key "meeting notes.txt" was truncated
// to "notes.txt", its stat answered NotExist, and the bytes silently
// dropped out of the usage total — a 6-byte file read as 0 and the quota
// never engaged.
func TestHumanFiles_QuotaSpaceBearingNamesAreCounted(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	// Quota 10, set before the uploads.
	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	// 6 bytes under a space-bearing file name.
	if rec := hfPutFile(t, hfh, "alice", "meeting notes.txt", hfSelf(), "012345"); rec.Code != http.StatusOK {
		t.Fatalf("put space-name file: %d %s", rec.Code, rec.Body.String())
	}
	// The listing carries the full name, and the quota counts the real bytes.
	rec := httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list root: %d %s", rec.Code, rec.Body.String())
	}
	var root humanFileListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &root); err != nil {
		t.Fatal(err)
	}
	if len(root.Entries) != 1 || root.Entries[0].Name != "meeting notes.txt" ||
		root.Entries[0].Type != "file" || root.Entries[0].Size != 6 {
		t.Fatalf("root entries = %+v, want one file named \"meeting notes.txt\" at 6 bytes", root.Entries)
	}
	q := hfGetQuota(t, hfh, "alice", hfSelf())
	if q.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", q.Code, q.Body.String())
	}
	var quota humanQuotaResponse
	if err := json.Unmarshal(q.Body.Bytes(), &quota); err != nil {
		t.Fatal(err)
	}
	if quota.UsedBytes != 6 || quota.QuotaBytes == nil || *quota.QuotaBytes != 10 {
		t.Fatalf("quota = %+v, want usedBytes 6 / quota 10", quota)
	}

	// 3 more bytes inside a space-bearing directory: 9 of 10 used.
	if rec := hfPutFile(t, hfh, "alice", "my dir/inner.txt", hfSelf(), "abc"); rec.Code != http.StatusOK {
		t.Fatalf("put in space-name dir: %d %s", rec.Code, rec.Body.String())
	}
	// The 3 bytes count immediately: the flat listing key "my dir/inner.txt"
	// is the stored key itself (prefix + name, counted once), not a
	// double-prefixed ghost that a stat would miss.
	q = hfGetQuota(t, hfh, "alice", hfSelf())
	if q.Code != http.StatusOK {
		t.Fatalf("get quota after dir put: %d %s", q.Code, q.Body.String())
	}
	if err := json.Unmarshal(q.Body.Bytes(), &quota); err != nil {
		t.Fatal(err)
	}
	if quota.UsedBytes != 9 {
		t.Fatalf("usedBytes after dir put = %d, want 9 (the 3 bytes of \"my dir/inner.txt\" must be counted)", quota.UsedBytes)
	}
	// 9 + 10 > 10 -> 413; the old parser saw 0 bytes used and would have
	// accepted this write.
	rec = hfPutFile(t, hfh, "alice", "my dir/inner2.txt", hfSelf(), "0123456789")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-quota put: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "quota_exceeded" {
		t.Fatalf("code = %q, want quota_exceeded", coded.Code)
	}
	// The directory lists the kept file under its full name and nothing else;
	// usage is exactly the real 9 bytes.
	rec = httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "my dir/", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list dir: %d %s", rec.Code, rec.Body.String())
	}
	var dir humanFileListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &dir); err != nil {
		t.Fatal(err)
	}
	if len(dir.Entries) != 1 || dir.Entries[0].Name != "inner.txt" ||
		dir.Entries[0].Type != "file" || dir.Entries[0].Size != 3 {
		t.Fatalf("dir entries = %+v, want only inner.txt at 3 bytes", dir.Entries)
	}
	{
		// Block scope so the unmarshal reads this fresh response: a q := in
		// the if-init alone ends its scope at the if body, and the assertion
		// below would silently read the stale step-4 recorder (usedBytes 6).
		if q := hfGetQuota(t, hfh, "alice", hfSelf()); q.Code != http.StatusOK {
			t.Fatalf("get quota after 413: %d %s", q.Code, q.Body.String())
		}
		if err := json.Unmarshal(q.Body.Bytes(), &quota); err != nil {
			t.Fatal(err)
		}
		if quota.UsedBytes != 9 {
			t.Fatalf("usedBytes after rejected write = %d, want 9", quota.UsedBytes)
		}
	}
}

// TestHumanFiles_QuotaSpaceBearingNestedDirectories is the round-5 follow-up
// to the space-bearing quota regression: a file nested two space-bearing
// directories deep ("a b/c d/x.txt") must count its real bytes. The flat
// listing key "a b/c d/x.txt" (Memory) and the one-level mc shape
// (a b/ -> c d/ -> x.txt) must both resolve to the same stored object.
func TestHumanFiles_QuotaSpaceBearingNestedDirectories(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	// 4 bytes two space-bearing directories deep.
	if rec := hfPutFile(t, hfh, "alice", "a b/c d/x.txt", hfSelf(), "abcd"); rec.Code != http.StatusOK {
		t.Fatalf("put nested space-name file: %d %s", rec.Code, rec.Body.String())
	}
	q := hfGetQuota(t, hfh, "alice", hfSelf())
	if q.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", q.Code, q.Body.String())
	}
	var quota humanQuotaResponse
	if err := json.Unmarshal(q.Body.Bytes(), &quota); err != nil {
		t.Fatal(err)
	}
	if quota.UsedBytes != 4 {
		t.Fatalf("usedBytes = %d, want 4 (\"a b/c d/x.txt\" must be counted)", quota.UsedBytes)
	}
	// 4 + 7 > 10 -> 413, and usage stays at the real 4 after the rejection.
	rec := hfPutFile(t, hfh, "alice", "a b/c d/y.txt", hfSelf(), "0123456")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-quota put: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "quota_exceeded" {
		t.Fatalf("code = %q, want quota_exceeded", coded.Code)
	}
	q2 := hfGetQuota(t, hfh, "alice", hfSelf())
	if q2.Code != http.StatusOK {
		t.Fatalf("get quota after 413: %d %s", q2.Code, q2.Body.String())
	}
	if err := json.Unmarshal(q2.Body.Bytes(), &quota); err != nil {
		t.Fatal(err)
	}
	if quota.UsedBytes != 4 {
		t.Fatalf("usedBytes after rejected write = %d, want 4", quota.UsedBytes)
	}
}

// TestHumanFiles_QuotaReplacementCharge pins the #1426 fix: a PUT that
// replaces an existing object charges only the delta (newSize-oldSize),
// not the full new size, because used already counts the old object.
func TestHumanFiles_QuotaReplacementCharge(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	getUsed := func() int64 {
		t.Helper()
		rec := hfGetQuota(t, hfh, "alice", hfSelf())
		if rec.Code != http.StatusOK {
			t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
		}
		var q humanQuotaResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
			t.Fatal(err)
		}
		return q.UsedBytes
	}
	codedCode := func(rec *httptest.ResponseRecorder) string {
		t.Helper()
		var coded humanFileCodedError
		if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
			t.Fatal(err)
		}
		return coded.Code
	}
	getBody := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", path, hfSelf(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("get %s: %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	// Pin the quota at 10 bytes before anything is written.
	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}

	// New files keep the original semantics: empty area + an 11-byte
	// file over the 10-byte quota -> 413, nothing written.
	rec := hfPutFile(t, hfh, "alice", "g.txt", hfSelf(), strings.Repeat("n", 11))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("new over-quota file: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	if code := codedCode(rec); code != "quota_exceeded" {
		t.Fatalf("code = %q, want quota_exceeded", code)
	}
	if got := getUsed(); got != 0 {
		t.Fatalf("used after rejected new file = %d, want 0", got)
	}

	// Maintainer repro: fill the quota exactly (10B -> 200), then
	// overwrite with a 1-byte file. The old check charged 10+1 and
	// rejected the shrink; the replacement delta is 1-10, so it is 200.
	rec = hfPutFile(t, hfh, "alice", "f.txt", hfSelf(), strings.Repeat("a", 10))
	if rec.Code != http.StatusOK {
		t.Fatalf("seed 10B: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	rec = hfPutFile(t, hfh, "alice", "f.txt", hfSelf(), "b")
	if rec.Code != http.StatusOK {
		t.Fatalf("shrink overwrite at quota: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := getUsed(); got != 1 {
		t.Fatalf("used after shrink = %d, want 1", got)
	}

	// Same-size overwrite at the quota: 10B -> 10B is a zero delta -> 200.
	if rec := hfPutFile(t, hfh, "alice", "f.txt", hfSelf(), strings.Repeat("c", 10)); rec.Code != http.StatusOK {
		t.Fatalf("grow back to 10B: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	rec = hfPutFile(t, hfh, "alice", "f.txt", hfSelf(), strings.Repeat("d", 10))
	if rec.Code != http.StatusOK {
		t.Fatalf("same-size overwrite at quota: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := getUsed(); got != 10 {
		t.Fatalf("used after same-size overwrite = %d, want 10", got)
	}

	// Growth past the quota: 10B -> 11B with used at the quota -> 413,
	// and the rejection touches neither used nor the file.
	rec = hfPutFile(t, hfh, "alice", "f.txt", hfSelf(), strings.Repeat("e", 11))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("grow over quota: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	if code := codedCode(rec); code != "quota_exceeded" {
		t.Fatalf("code = %q, want quota_exceeded", code)
	}
	if got := getUsed(); got != 10 {
		t.Fatalf("used after rejected grow = %d, want 10", got)
	}
	if body := getBody("f.txt"); body != strings.Repeat("d", 10) {
		t.Fatalf("rejected grow changed the file: %q", body)
	}

	// Growth that lands exactly on the quota: 6B -> 10B -> 200.
	if rec := hfPutFile(t, hfh, "alice", "f.txt", hfSelf(), strings.Repeat("f", 6)); rec.Code != http.StatusOK {
		t.Fatalf("shrink to 6B: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	rec = hfPutFile(t, hfh, "alice", "f.txt", hfSelf(), strings.Repeat("g", 10))
	if rec.Code != http.StatusOK {
		t.Fatalf("grow to exactly quota: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := getUsed(); got != 10 {
		t.Fatalf("used at quota = %d, want 10", got)
	}
	var etagAtQuota struct {
		ETag string `json:"etag"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &etagAtQuota); err != nil {
		t.Fatal(err)
	}

	// If-Match conflict: an external writer replaces the file (same
	// size, so used stays 10); the stale-ETag overwrite then fails with
	// 412 and leaves used and the file untouched.
	external := strings.Repeat("x", 10)
	if rec := hfPutFile(t, hfh, "alice", "f.txt", hfAdmin(), external); rec.Code != http.StatusOK {
		t.Fatalf("external put: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	req := hfReq(t, http.MethodPut, "alice", "f.txt", hfSelf(), strings.NewReader("h"))
	req.Header.Set("If-Match", etagAtQuota.ETag)
	rec = httptest.NewRecorder()
	hfh.putFile(rec, req)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: got %d, want 412: %s", rec.Code, rec.Body.String())
	}
	if code := codedCode(rec); code != "etag_mismatch" {
		t.Fatalf("code = %q, want etag_mismatch", code)
	}
	if got := getUsed(); got != 10 {
		t.Fatalf("used after 412 = %d, want 10", got)
	}
	if body := getBody("f.txt"); body != external {
		t.Fatalf("rejected If-Match write changed the file: %q", body)
	}
}

func TestHumanFiles_QuotaRestoreDoesNotGrowUsage(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	// Soft-delete a file, then pin the quota exactly at the current usage.
	// The trash bytes are already counted, so restoring them is net-neutral
	// and must not be rejected at exactly the quota.
	if rec := hfPutFile(t, hfh, "alice", "f.txt", hfSelf(), "0123456789"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}
	rec := httptest.NewRecorder()
	hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "f.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	var delResp struct {
		TrashID string `json:"trashId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatal(err)
	}

	rec = hfGetQuota(t, hfh, "alice", hfSelf())
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes == 0 {
		t.Fatal("trash usage must count toward the quota")
	}
	rec = hfPutQuota(t, hfh, "alice", hfAdmin(), fmt.Sprintf(`{"quotaBytes":%d}`, q.UsedBytes))
	if rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	hfh.restoreTrash(rec, hfTrashReq(t, http.MethodPost, "alice", delResp.TrashID, hfSelf(), ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("restore at exact quota: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	rec = hfGetQuota(t, hfh, "alice", hfSelf())
	var after humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if after.UsedBytes > q.UsedBytes {
		t.Fatalf("restore grew usage: before=%d after=%d", q.UsedBytes, after.UsedBytes)
	}
	rec = httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "f.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "0123456789" {
		t.Fatalf("restored file: %d %q", rec.Code, rec.Body.String())
	}
	list := httptest.NewRecorder()
	hfh.listTrash(list, hfTrashReq(t, http.MethodGet, "alice", "", hfSelf(), ""))
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), delResp.TrashID) {
		t.Fatalf("trash entry survived restore: %d %s", list.Code, list.Body.String())
	}
}

func TestHumanFiles_QuotaRestoreWhenAlreadyOver(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	if rec := hfPutFile(t, hfh, "alice", "f.txt", hfSelf(), "0123456789"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}
	rec := httptest.NewRecorder()
	hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "f.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	var delResp struct {
		TrashID string `json:"trashId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatal(err)
	}
	rec = hfGetQuota(t, hfh, "alice", hfSelf())
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	// A quota lowered below the current usage must not block a net-neutral
	// restore; only a further write would be rejected.
	rec = hfPutQuota(t, hfh, "alice", hfAdmin(), fmt.Sprintf(`{"quotaBytes":%d}`, q.UsedBytes-1))
	if rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	hfh.restoreTrash(rec, hfTrashReq(t, http.MethodPost, "alice", delResp.TrashID, hfSelf(), ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("restore while already over quota: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	rec = hfGetQuota(t, hfh, "alice", hfSelf())
	var after humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if after.UsedBytes > q.UsedBytes {
		t.Fatalf("restore grew usage: before=%d after=%d", q.UsedBytes, after.UsedBytes)
	}
}

func TestHumanFiles_QuotaAuthorization(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	// Setting the quota is admin-only: authorized non-admin callers get
	// 403, non-access callers get the same 404 as a missing human.
	rec := hfPutQuota(t, hfh, "alice", hfSelf(), `{"quotaBytes":100}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("self put quota: got %d, want 403: %s", rec.Code, rec.Body.String())
	}
	rec = hfPutQuota(t, hfh, "alice", hfManager(), `{"quotaBytes":100}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("manager put quota: got %d, want 403: %s", rec.Code, rec.Body.String())
	}
	rec = hfPutQuota(t, hfh, "alice", hfBob(), `{"quotaBytes":100}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("foreign put quota: got %d, want 404: %s", rec.Code, rec.Body.String())
	}

	// Reading the quota follows the normal access matrix.
	if rec := hfGetQuota(t, hfh, "alice", hfSelf()); rec.Code != http.StatusOK {
		t.Fatalf("self get quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfGetQuota(t, hfh, "alice", hfAdmin()); rec.Code != http.StatusOK {
		t.Fatalf("admin get quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfGetQuota(t, hfh, "alice", hfBob()); rec.Code != http.StatusNotFound {
		t.Fatalf("foreign get quota: got %d, want 404", rec.Code)
	}
	if rec := hfGetQuota(t, hfh, "alice", hfWorker()); rec.Code != http.StatusNotFound {
		t.Fatalf("worker get quota: got %d, want 404", rec.Code)
	}
	if rec := hfGetQuota(t, hfh, "ghost", hfAdmin()); rec.Code != http.StatusNotFound {
		t.Fatalf("ghost get quota: got %d, want 404", rec.Code)
	}
}

func TestHumanFiles_QuotaValidationAndReset(t *testing.T) {
	hfh, _, k8s := newHumanFilesRig(t)

	// Negative quota -> 400; invalid JSON -> 400.
	rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":-5}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("negative quota: got %d, want 400: %s", rec.Code, rec.Body.String())
	}
	rec = hfPutQuota(t, hfh, "alice", hfAdmin(), `{not json`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json: got %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// Set a quota, verify it landed on the CR, then clear it with null.
	rec = hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":20}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}
	var human v1beta1.Human
	if err := k8s.Get(context.Background(), client.ObjectKey{Name: "alice", Namespace: "default"}, &human); err != nil {
		t.Fatal(err)
	}
	if human.Spec.WorkspaceQuotaBytes == nil || *human.Spec.WorkspaceQuotaBytes != 20 {
		t.Fatalf("CR quota = %v, want 20", human.Spec.WorkspaceQuotaBytes)
	}
	rec = hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset quota: %d %s", rec.Code, rec.Body.String())
	}
	if err := k8s.Get(context.Background(), client.ObjectKey{Name: "alice", Namespace: "default"}, &human); err != nil {
		t.Fatal(err)
	}
	if human.Spec.WorkspaceQuotaBytes != nil {
		t.Fatalf("CR quota after reset = %v, want nil", *human.Spec.WorkspaceQuotaBytes)
	}
	if rec := hfGetQuota(t, hfh, "alice", hfSelf()); !strings.Contains(rec.Body.String(), `"quotaBytes":null`) {
		t.Fatalf("quota after reset = %s, want quotaBytes:null", rec.Body.String())
	}
}

func TestHumanFiles_QuotaAuditEvent(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)

	rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":42}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}
	lines := readAuditLines(t, store)
	if len(lines) != 1 {
		t.Fatalf("want 1 audit line, got %d: %s", len(lines), strings.Join(lines, " | "))
	}
	m := decodeAuditLine(t, lines[0])
	if m["who"] != "admin" || m["role"] != "admin" || m["target"] != "alice" || m["action"] != "human_quota_set" {
		t.Fatalf("audit line = who=%v role=%v target=%v action=%v", m["who"], m["role"], m["target"], m["action"])
	}
	if v := detailField(t, lines[0], "quotaBytes"); v != float64(42) {
		t.Fatalf("detail quotaBytes = %v, want 42", v)
	}
}

// A write made while quota is disabled must not leave the ledger at its old
// value when the quota is re-enabled. Without the transition handling, the
// ledger says 6 while live usage is 12+, so a later 4-byte write is admitted.
func TestHumanFiles_QuotaDisabledWriteThenReenable(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)

	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), "aaaaaa"); rec.Code != http.StatusOK {
		t.Fatalf("first write: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":null}`); rec.Code != http.StatusOK {
		t.Fatalf("clear quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), strings.Repeat("b", 12)); rec.Code != http.StatusOK {
		t.Fatalf("unlimited overwrite: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("re-enable quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, hfh, "alice", "b.txt", hfSelf(), "cccc"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("post-reenable write: got %d, want 413: %s", rec.Code, rec.Body.String())
	}

	rec := hfGetQuota(t, hfh, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 12 {
		t.Fatalf("usedBytes=%d, want 12 (the rejected 4-byte write must not land)", q.UsedBytes)
	}
}

// TestHumanFiles_QuotaSamePathReplacementReservations covers two replacements
// of the same object: both observed oldSize=10 before either PUT landed. The
// second reservation must build on the first reservation's target size, not
// subtract the same old 10 bytes again.
func TestHumanFiles_QuotaSamePathReplacementReservations(t *testing.T) {
	h1, store, k8s := newHumanFilesRig(t)
	h2 := NewHumanFilesHandler(k8s, "default", store, audit.NewClient(store))

	if rec := hfPutQuota(t, h1, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, h1, "alice", "first.txt", hfSelf(), strings.Repeat("a", 10)); rec.Code != http.StatusOK {
		t.Fatalf("seed file: %d %s", rec.Code, rec.Body.String())
	}

	req1 := hfReq(t, http.MethodPut, "alice", "first.txt", hfSelf(), nil)
	a1, status, msg := h1.authorizeHumanFile(req1.Context(), "alice", req1.PathValue("path"), true, false)
	if a1 == nil {
		t.Fatalf("authorize h1: %d %s", status, msg)
	}
	token1, status, _, msg := h1.reserveQuota(req1.Context(), a1, "alice", "first.txt", 10, 1)
	if status != 0 || token1 == "" {
		t.Fatalf("first reservation: status=%d token=%q msg=%s", status, token1, msg)
	}

	req2 := hfReq(t, http.MethodPut, "alice", "first.txt", hfSelf(), nil)
	a2, status, msg := h2.authorizeHumanFile(req2.Context(), "alice", req2.PathValue("path"), true, false)
	if a2 == nil {
		t.Fatalf("authorize h2: %d %s", status, msg)
	}
	token2, status, _, msg := h2.reserveQuota(req2.Context(), a2, "alice", "first.txt", 10, 1)
	if status != 0 || token2 == "" {
		t.Fatalf("second reservation: status=%d token=%q msg=%s", status, token2, msg)
	}

	// The second replacement lands first; the first replacement commits after
	// it. The ledger must still count the one-byte object, not zero.
	if err := h2.oss.PutObject(req2.Context(), humanFilesPrefix("alice")+"first.txt", []byte("b")); err != nil {
		t.Fatal(err)
	}
	h2.commitQuota(req2.Context(), "alice", "first.txt", token2)
	if err := h1.oss.PutObject(req1.Context(), humanFilesPrefix("alice")+"first.txt", []byte("c")); err != nil {
		t.Fatal(err)
	}
	h1.commitQuota(req1.Context(), "alice", "first.txt", token1)

	if rec := hfPutFile(t, h1, "alice", "new.txt", hfSelf(), strings.Repeat("d", 10)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("new 10-byte file after same-path replacements: got %d, want 413: %s", rec.Code, rec.Body.String())
	}

	rec := hfGetQuota(t, h1, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 1 {
		t.Fatalf("usedBytes=%d, want 1", q.UsedBytes)
	}
}

// The later commit may carry a different size than the reservation that was
// superseded. Recompute from live usage on commit so the last writer's bytes
// are not undercounted.
func TestHumanFiles_QuotaSamePathReplacementCommitOrder(t *testing.T) {
	h, store, _ := newHumanFilesRig(t)
	if rec := hfPutQuota(t, h, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, h, "alice", "first.txt", hfSelf(), strings.Repeat("a", 10)); rec.Code != http.StatusOK {
		t.Fatalf("seed file: %d %s", rec.Code, rec.Body.String())
	}
	req := hfReq(t, http.MethodPut, "alice", "first.txt", hfSelf(), nil)
	a, status, msg := h.authorizeHumanFile(req.Context(), "alice", req.PathValue("path"), true, false)
	if a == nil {
		t.Fatalf("authorize: %d %s", status, msg)
	}
	token1, status, _, msg := h.reserveQuota(req.Context(), a, "alice", "first.txt", 10, 5)
	if status != 0 {
		t.Fatalf("first reserve: %d %s", status, msg)
	}
	token2, status, _, msg := h.reserveQuota(req.Context(), a, "alice", "first.txt", 10, 1)
	if status != 0 {
		t.Fatalf("second reserve: %d %s", status, msg)
	}

	if err := store.PutObject(req.Context(), humanFilesPrefix("alice")+"first.txt", []byte("b")); err != nil {
		t.Fatal(err)
	}
	h.commitQuota(req.Context(), "alice", "first.txt", token2)
	if err := store.PutObject(req.Context(), humanFilesPrefix("alice")+"first.txt", []byte("ccccc")); err != nil {
		t.Fatal(err)
	}
	h.commitQuota(req.Context(), "alice", "first.txt", token1)

	if rec := hfPutFile(t, h, "alice", "new.txt", hfSelf(), strings.Repeat("d", 6)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("new 6-byte file: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
}

// TestHumanFiles_QuotaSetPreservesInFlightReservation is the quota-set vs
// in-flight-write interleaving: the first handler reserves 6 bytes but has not
// committed its object yet, then a second handler re-sets the same quota. The
// reconciler must not rebuild the ledger from live usage 0 and erase the
// outstanding reservation.
func TestHumanFiles_QuotaSetPreservesInFlightReservation(t *testing.T) {
	h1, store, k8s := newHumanFilesRig(t)
	h2 := NewHumanFilesHandler(k8s, "default", store, audit.NewClient(store))

	if rec := hfPutQuota(t, h1, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	req := hfReq(t, http.MethodPut, "alice", "a.txt", hfSelf(), nil)
	access, status, msg := h1.authorizeHumanFile(req.Context(), "alice", req.PathValue("path"), true, false)
	if access == nil {
		t.Fatalf("authorize: %d %s", status, msg)
	}
	token, status, _, msg := h1.reserveQuota(req.Context(), access, "alice", "a.txt", 0, 6)
	if status != 0 || token == "" {
		t.Fatalf("reserve: status=%d token=%q msg=%s", status, token, msg)
	}

	// Re-setting the same quota must preserve the in-flight reservation.
	if rec := hfPutQuota(t, h2, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("re-set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, h2, "alice", "b.txt", hfSelf(), "bbbbbb"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("second write while first reservation is outstanding: got %d, want 413: %s", rec.Code, rec.Body.String())
	}

	// Simulate the first write aborting; release restores the ledger.
	h1.releaseQuota(req.Context(), "alice", "a.txt", token)
}

// TestHumanFiles_QuotaCrossHandlerAtomic is the cross-controller quota gate:
// two independently constructed handlers share the same OSS store and start
// with the same 10-byte quota. Without a shared atomic reservation both can
// pass the check and write 12 bytes; the ledger CAS must let exactly one
// write through.
func TestHumanFiles_QuotaCrossHandlerAtomic(t *testing.T) {
	h1, store, k8s := newHumanFilesRig(t)
	h2 := NewHumanFilesHandler(k8s, "default", store, audit.NewClient(store))

	if rec := hfPutQuota(t, h1, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}

	req1 := hfReq(t, http.MethodPut, "alice", "a.txt", hfSelf(), strings.NewReader("aaaaaa"))
	req2 := hfReq(t, http.MethodPut, "alice", "b.txt", hfSelf(), strings.NewReader("bbbbbb"))
	start := make(chan struct{})
	codes := make(chan int, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		rec := httptest.NewRecorder()
		h1.putFile(rec, req1)
		codes <- rec.Code
	}()
	go func() {
		defer wg.Done()
		<-start
		rec := httptest.NewRecorder()
		h2.putFile(rec, req2)
		codes <- rec.Code
	}()
	close(start)
	wg.Wait()
	close(codes)

	ok, rejected := 0, 0
	for code := range codes {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusRequestEntityTooLarge:
			rejected++
		default:
			t.Fatalf("unexpected status %d", code)
		}
	}
	if ok != 1 || rejected != 1 {
		t.Fatalf("cross-handler quota result: ok=%d rejected=%d, want 1/1", ok, rejected)
	}

	rec := hfGetQuota(t, h1, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes > 10 {
		t.Fatalf("usedBytes=%d exceeds quota 10", q.UsedBytes)
	}
}

// staleLedgerOSS returns an old ledger body on the first read while the
// actual object has already advanced to a new version. This is the
// GetObject/StatMeta interleaving: the old bytes must not be CASed using the
// newer ETag.
type staleLedgerOSS struct {
	*ossfake.Memory
	key   string
	stale []byte
	used  bool
}

func (s *staleLedgerOSS) GetObject(ctx context.Context, key string) ([]byte, error) {
	if !s.used && key == s.key {
		s.used = true
		return append([]byte(nil), s.stale...), nil
	}
	return s.Memory.GetObject(ctx, key)
}

func TestHumanFiles_QuotaLedgerRejectsStaleSnapshot(t *testing.T) {
	h1, store, k8s := newHumanFilesRig(t)
	if rec := hfPutQuota(t, h1, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, h1, "alice", "a.txt", hfSelf(), "aaaaaa"); rec.Code != http.StatusOK {
		t.Fatalf("seed file: %d %s", rec.Code, rec.Body.String())
	}

	wrapped := &staleLedgerOSS{
		Memory: store,
		key:    humanQuotaLedgerKey("alice"),
		stale:  []byte(`{"usedBytes":0}`),
	}
	h2 := NewHumanFilesHandler(k8s, "default", wrapped, audit.NewClient(wrapped))

	rec := httptest.NewRecorder()
	h2.putFile(rec, hfReq(t, http.MethodPut, "alice", "b.txt", hfSelf(), strings.NewReader("bbbbbb")))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("stale ledger snapshot: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
}

// TestHumanFiles_UsedBytesCountsNestedDirectoriesWithMCLikeListing covers the
// production listing contract: mc ls returns only direct children, so a
// nested file (or a trash id directory) must be walked rather than silently
// skipped. The in-memory fake returns the full subtree and masks this bug.
func TestHumanFiles_UsedBytesCountsNestedDirectoriesWithMCLikeListing(t *testing.T) {
	_, _, k8s := newHumanFilesRig(t)
	base := ossfake.NewMemory()
	store := &mcLikeOSS{Memory: base}
	hfh := NewHumanFilesHandler(k8s, "default", store, audit.NewClient(base))

	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":100}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, hfh, "alice", "docs/notes/a.txt", hfSelf(), "123456"); rec.Code != http.StatusOK {
		t.Fatalf("nested put: %d %s", rec.Code, rec.Body.String())
	}
	rec := hfGetQuota(t, hfh, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 6 {
		t.Fatalf("nested file usedBytes=%d, want 6", q.UsedBytes)
	}

	rec = httptest.NewRecorder()
	hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "docs/notes/a.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete nested file: %d %s", rec.Code, rec.Body.String())
	}
	rec = hfGetQuota(t, hfh, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota after delete: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes <= 6 {
		t.Fatalf("trash usage=%d, want content+metadata above the 6-byte payload", q.UsedBytes)
	}
}

// TestHumanFiles_QuotaLargerOlderOutstandingReplacementStaysAccounted is the
// maintainer's 10/1/1/9 interleaving: with a 10-byte quota and a 1-byte
// first.txt, handler A reserves the 1->10 replacement without writing;
// handler B then reserves 1->1, lands, and commits. The single-slot
// reservation map used to let B's commit delete A's in-flight 10-byte charge,
// so the 9-byte extra.txt write passed the quota check and the final usage
// overshot. The per-path outstanding queue must keep A's reservation charged
// until A's own commit removes it.
func TestHumanFiles_QuotaLargerOlderOutstandingReplacementStaysAccounted(t *testing.T) {
	h1, store, k8s := newHumanFilesRig(t)
	h2 := NewHumanFilesHandler(k8s, "default", store, audit.NewClient(store))
	ctx := context.Background()

	if rec := hfPutQuota(t, h1, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, h1, "alice", "first.txt", hfSelf(), "a"); rec.Code != http.StatusOK {
		t.Fatalf("seed 1B: %d %s", rec.Code, rec.Body.String())
	}

	// Handler A reserves 1 -> 10 and stops before the object write.
	req1 := hfReq(t, http.MethodPut, "alice", "first.txt", hfSelf(), nil)
	a1, status, msg := h1.authorizeHumanFile(req1.Context(), "alice", req1.PathValue("path"), true, false)
	if a1 == nil {
		t.Fatalf("authorize h1: %d %s", status, msg)
	}
	token1, status, _, msg := h1.reserveQuota(req1.Context(), a1, "alice", "first.txt", 1, 10)
	if status != 0 || token1 == "" {
		t.Fatalf("A reservation: status=%d token=%q msg=%s", status, token1, msg)
	}

	// Handler B reserves 1 -> 1, lands, and commits.
	req2 := hfReq(t, http.MethodPut, "alice", "first.txt", hfSelf(), nil)
	a2, status, msg := h2.authorizeHumanFile(req2.Context(), "alice", req2.PathValue("path"), true, false)
	if a2 == nil {
		t.Fatalf("authorize h2: %d %s", status, msg)
	}
	token2, status, _, msg := h2.reserveQuota(req2.Context(), a2, "alice", "first.txt", 1, 1)
	if status != 0 || token2 == "" {
		t.Fatalf("B reservation: status=%d token=%q msg=%s", status, token2, msg)
	}
	if err := store.PutObject(ctx, humanFilesPrefix("alice")+"first.txt", []byte("b")); err != nil {
		t.Fatal(err)
	}
	h2.commitQuota(ctx, "alice", "first.txt", token2)

	// A's in-flight 10-byte replacement must still be charged: 10 + 9 > 10.
	rec := hfPutFile(t, h2, "alice", "extra.txt", hfSelf(), strings.Repeat("e", 9))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("extra 9B while A's 10B replacement is outstanding: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "quota_exceeded" {
		t.Fatalf("code = %q, want quota_exceeded", coded.Code)
	}
	ledger, _, err := h1.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if ledger.UsedBytes != 10 {
		t.Fatalf("ledger usedBytes = %d, want 10 (A's in-flight delta must survive B's commit)", ledger.UsedBytes)
	}

	// Handler A now lands and commits its 10-byte replacement.
	if err := store.PutObject(ctx, humanFilesPrefix("alice")+"first.txt", []byte(strings.Repeat("a", 10))); err != nil {
		t.Fatal(err)
	}
	h1.commitQuota(ctx, "alice", "first.txt", token1)

	// Terminal state: exactly the quota's worth of live bytes, no extra.txt,
	// and the path entry deleted once its last reservation settled.
	// Reuse the outer recorder: `if rec := ...` would shadow it and the
	// following unmarshal would decode the earlier 413 body instead.
	rec = hfGetQuota(t, h1, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 10 {
		t.Fatalf("terminal live usage = %d, want 10", q.UsedBytes)
	}
	rec = httptest.NewRecorder()
	h1.getFile(rec, hfReq(t, http.MethodGet, "alice", "extra.txt", hfSelf(), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("extra.txt GET: got %d, want 404", rec.Code)
	}
	ledger, _, err = h1.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("read terminal ledger: %v", err)
	}
	if ledger.UsedBytes != 10 {
		t.Fatalf("terminal ledger usedBytes = %d, want 10", ledger.UsedBytes)
	}
	if _, ok := ledger.Paths["first.txt"]; ok {
		t.Fatalf("settled path entry survived: %+v", ledger.Paths["first.txt"])
	}

	// Guard against regressing the other direction (rejecting everything):
	// a shrinking overwrite at the quota is still a zero-delta write.
	if rec := hfPutFile(t, h1, "alice", "first.txt", hfSelf(), "abcde"); rec.Code != http.StatusOK {
		t.Fatalf("shrink overwrite at quota: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	rec = hfGetQuota(t, h1, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 5 {
		t.Fatalf("usage after shrink = %d, want 5", q.UsedBytes)
	}
}

// TestHumanFiles_QuotaReverseInterleavedCommitStaysAccounted is the mirror of
// the maintainer repro with the assertion pinned at the moment it matters:
// B (the later, smaller reservation) lands and commits FIRST, and the
// over-quota write must be rejected immediately, while A's larger earlier
// reservation is still outstanding. A's later commit then settles everything
// at the quota.
func TestHumanFiles_QuotaReverseInterleavedCommitStaysAccounted(t *testing.T) {
	h1, store, k8s := newHumanFilesRig(t)
	h2 := NewHumanFilesHandler(k8s, "default", store, audit.NewClient(store))
	ctx := context.Background()

	if rec := hfPutQuota(t, h1, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, h1, "alice", "first.txt", hfSelf(), "a"); rec.Code != http.StatusOK {
		t.Fatalf("seed 1B: %d %s", rec.Code, rec.Body.String())
	}

	req1 := hfReq(t, http.MethodPut, "alice", "first.txt", hfSelf(), nil)
	a1, status, msg := h1.authorizeHumanFile(req1.Context(), "alice", req1.PathValue("path"), true, false)
	if a1 == nil {
		t.Fatalf("authorize h1: %d %s", status, msg)
	}
	token1, status, _, msg := h1.reserveQuota(req1.Context(), a1, "alice", "first.txt", 1, 10)
	if status != 0 || token1 == "" {
		t.Fatalf("A reservation: status=%d token=%q msg=%s", status, token1, msg)
	}

	req2 := hfReq(t, http.MethodPut, "alice", "first.txt", hfSelf(), nil)
	a2, status, msg := h2.authorizeHumanFile(req2.Context(), "alice", req2.PathValue("path"), true, false)
	if a2 == nil {
		t.Fatalf("authorize h2: %d %s", status, msg)
	}
	token2, status, _, msg := h2.reserveQuota(req2.Context(), a2, "alice", "first.txt", 1, 1)
	if status != 0 || token2 == "" {
		t.Fatalf("B reservation: status=%d token=%q msg=%s", status, token2, msg)
	}
	if err := store.PutObject(ctx, humanFilesPrefix("alice")+"first.txt", []byte("b")); err != nil {
		t.Fatal(err)
	}
	h2.commitQuota(ctx, "alice", "first.txt", token2)

	// Immediately after B's commit, A's 10-byte head of the chain is still
	// outstanding: any further byte is over quota.
	if rec := hfPutFile(t, h2, "alice", "extra2.txt", hfSelf(), strings.Repeat("e", 9)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("extra2 9B right after B's commit: got %d, want 413: %s", rec.Code, rec.Body.String())
	}

	if err := store.PutObject(ctx, humanFilesPrefix("alice")+"first.txt", []byte(strings.Repeat("a", 10))); err != nil {
		t.Fatal(err)
	}
	h1.commitQuota(ctx, "alice", "first.txt", token1)

	rec := hfGetQuota(t, h1, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 10 {
		t.Fatalf("terminal live usage = %d, want 10", q.UsedBytes)
	}
	ledger, _, err := h1.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if ledger.UsedBytes != 10 {
		t.Fatalf("terminal ledger usedBytes = %d, want 10", ledger.UsedBytes)
	}
}

// TestHumanFiles_QuotaLostTokenFallback pins the crash-recovery contract: a
// reservation whose commit/release never arrives keeps the ledger consistent
// (I1/I5) — sync recomputes the invariant, a release for an unknown token is
// a no-op, and the ledger stays valid JSON with no negative usage.
func TestHumanFiles_QuotaLostTokenFallback(t *testing.T) {
	h, _, _ := newHumanFilesRig(t)
	ctx := context.Background()

	if rec := hfPutQuota(t, h, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	req := hfReq(t, http.MethodPut, "alice", "a.txt", hfSelf(), nil)
	a, status, msg := h.authorizeHumanFile(req.Context(), "alice", req.PathValue("path"), true, false)
	if a == nil {
		t.Fatalf("authorize: %d %s", status, msg)
	}
	token, status, _, msg := h.reserveQuota(req.Context(), a, "alice", "a.txt", 0, 6)
	if status != 0 || token == "" {
		t.Fatalf("reserve: status=%d token=%q msg=%s", status, token, msg)
	}

	// The object write never happens and the token is lost. Syncing must
	// leave I1 intact: used = liveTotal + (Counted - live(a.txt)).
	if err := h.syncQuotaUsage(ctx, "alice"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	ledger, _, err := h.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	liveTotal, err := h.usedBytes(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := ledger.Paths["a.txt"]
	if !ok {
		t.Fatalf("outstanding entry missing after sync: %+v", ledger.Paths)
	}
	liveA, err := h.liveFileSize(ctx, "alice", "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	want := liveTotal + entry.Counted - liveA
	if ledger.UsedBytes != want {
		t.Fatalf("I1 broken after sync: usedBytes = %d, want liveTotal+(Counted-live) = %d", ledger.UsedBytes, want)
	}
	if ledger.UsedBytes != 6 {
		t.Fatalf("usedBytes = %d, want 6 (6-byte reservation, nothing landed)", ledger.UsedBytes)
	}

	// A release for a path that was never reserved: no panic, no negative
	// usage, and the ledger is still valid JSON.
	h.releaseQuota(ctx, "alice", "ghost.txt", "missing-token")
	ledger, _, err = h.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("ledger no longer valid JSON: %v", err)
	}
	if ledger.UsedBytes < 0 {
		t.Fatalf("usedBytes went negative: %d", ledger.UsedBytes)
	}
	if ledger.UsedBytes != 6 {
		t.Fatalf("unknown-token release changed usage: %d, want 6", ledger.UsedBytes)
	}
}

// TestHumanFiles_QuotaLedgerLegacyFormatMigration covers the one-time,
// lenient, fail-closed upgrade of the legacy path->single-reservation ledger:
// the in-flight reservation survives the migration charged at its reserved
// target size, Reservations is cleared, and I1 holds for the recomputed
// usage — so the migrated reservation still gates writes.
func TestHumanFiles_QuotaLedgerLegacyFormatMigration(t *testing.T) {
	h, store, _ := newHumanFilesRig(t)
	ctx := context.Background()

	// A legacy ledger body: an in-flight 10-byte reservation for first.txt
	// whose object write has not landed.
	legacy := humanQuotaLedger{
		UsedBytes: 10,
		Reservations: map[string]quotaReservation{
			"first.txt": {Token: "legacy-token", BaseOldSize: 0, NewSize: 10},
		},
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(ctx, humanQuotaLedgerKey("alice"), data); err != nil {
		t.Fatal(err)
	}

	// Any ledger read upgrades the format in place.
	ledger, _, err := h.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("read (migration) ledger: %v", err)
	}
	if len(ledger.Reservations) != 0 {
		t.Fatalf("legacy Reservations not cleared: %+v", ledger.Reservations)
	}
	entry, ok := ledger.Paths["first.txt"]
	if !ok {
		t.Fatalf("migrated path entry missing: %+v", ledger.Paths)
	}
	if len(entry.Outstanding) != 1 || entry.Outstanding[0].Token != "legacy-token" || entry.Outstanding[0].NewSize != 10 {
		t.Fatalf("migrated outstanding = %+v, want the legacy reservation", entry.Outstanding)
	}
	// I1: used = liveTotal (0) + (Counted (10) - live (0)).
	if entry.Counted != 10 {
		t.Fatalf("migrated Counted = %d, want 10", entry.Counted)
	}
	if ledger.UsedBytes != 10 {
		t.Fatalf("migrated usedBytes = %d, want 10", ledger.UsedBytes)
	}

	// The migrated in-flight reservation still gates writes: with 10 of the
	// 10-byte quota charged to the outstanding write, one more byte is over.
	if rec := hfPutQuota(t, h, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, h, "alice", "extra.txt", hfSelf(), "x"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("write over migrated in-flight reservation: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
}

// faultyStatOSS returns a non-NotExist error from StatMeta for `remaining`
// calls on one key, then delegates — a transient stat fault injected on an
// in-flight path (the stat-side mirror of the staleLedgerOSS read fault).
type faultyStatOSS struct {
	*ossfake.Memory
	key       string
	remaining int
}

func (f *faultyStatOSS) StatMeta(ctx context.Context, key string) (oss.ObjectMeta, error) {
	if f.remaining > 0 && key == f.key {
		f.remaining--
		return oss.ObjectMeta{}, errors.New("transient stat fault")
	}
	return f.Memory.StatMeta(ctx, key)
}

// TestHumanFiles_QuotaStatFaultDoesNotDropInFlightCharge is the maintainer's
// fourth-round repro: with a 10-byte quota and an in-flight 6-byte
// reservation that has not landed, re-setting the quota triggers
// reconcile -> sync while the stat of the reserved path faults once. The
// old code skipped the path yet still wrote the total, dropping the charge
// to 0 — a following 6-byte write then passed and the final usage overshot
// to 12. Sync must fail closed: the operation errors, the ledger is left
// byte-for-byte untouched, and the preserved charge still gates writes.
func TestHumanFiles_QuotaStatFaultDoesNotDropInFlightCharge(t *testing.T) {
	h1, store, k8s := newHumanFilesRig(t)
	ctx := context.Background()

	if rec := hfPutQuota(t, h1, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	req := hfReq(t, http.MethodPut, "alice", "first.txt", hfSelf(), nil)
	access, status, msg := h1.authorizeHumanFile(req.Context(), "alice", req.PathValue("path"), true, false)
	if access == nil {
		t.Fatalf("authorize: %d %s", status, msg)
	}
	token, status, _, msg := h1.reserveQuota(req.Context(), access, "alice", "first.txt", 0, 6)
	if status != 0 || token == "" {
		t.Fatalf("reserve: status=%d token=%q msg=%s", status, token, msg)
	}
	before, beforeETag, err := h1.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("read ledger before fault: %v", err)
	}

	faulty := &faultyStatOSS{
		Memory:    store,
		key:       humanFilesPrefix("alice") + "first.txt",
		remaining: 1,
	}
	h2 := NewHumanFilesHandler(k8s, "default", faulty, audit.NewClient(faulty))

	// Re-setting the quota reconciles the ledger; the stat fault must fail
	// the whole operation (500) instead of writing a total that dropped the
	// in-flight charge.
	rec := hfPutQuota(t, h2, "alice", hfAdmin(), `{"quotaBytes":10}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("re-set quota under stat fault: got %d, want 500: %s", rec.Code, rec.Body.String())
	}
	faulty.remaining = 0
	after, afterETag, err := h1.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("read ledger after fault: %v", err)
	}
	if afterETag != beforeETag || after.UsedBytes != before.UsedBytes {
		t.Fatalf("faulted sync modified the ledger: etag %q->%q, usedBytes %d->%d",
			beforeETag, afterETag, before.UsedBytes, after.UsedBytes)
	}
	if after.UsedBytes != 6 {
		t.Fatalf("ledger usedBytes = %d, want 6 (in-flight charge must survive the stat fault)", after.UsedBytes)
	}
	entry, ok := after.Paths["first.txt"]
	if !ok || entry.Counted != 6 || len(entry.Outstanding) != 1 {
		t.Fatalf("ledger paths = %+v, want first.txt Counted 6 with the outstanding reservation", after.Paths)
	}

	// The preserved charge still gates writes: 6 in-flight + 6 new > 10.
	if rec := hfPutFile(t, h1, "alice", "second.txt", hfSelf(), "123456"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("6B write against preserved in-flight charge: got %d, want 413: %s", rec.Code, rec.Body.String())
	}

	// The original write lands and commits; usage settles at exactly 6.
	if err := store.PutObject(ctx, humanFilesPrefix("alice")+"first.txt", []byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	h1.commitQuota(ctx, "alice", "first.txt", token)
	ledger, _, err := h1.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("read terminal ledger: %v", err)
	}
	if ledger.UsedBytes != 6 {
		t.Fatalf("terminal usedBytes = %d, want 6", ledger.UsedBytes)
	}
	if _, ok := ledger.Paths["first.txt"]; ok {
		t.Fatalf("settled entry survived commit: %+v", ledger.Paths["first.txt"])
	}
}

// --- Round 5 P1 regressions (maintainer-named) -------------------------------

// concurrentPutOSS serves a stale body on the first read of `key` while
// advancing the underlying object to `injected` in the same call — the
// concurrent writer landing between the handler's GetObject and StatMeta.
type concurrentPutOSS struct {
	*ossfake.Memory
	key      string
	stale    []byte
	injected []byte
	used     bool
}

func (c *concurrentPutOSS) GetObject(ctx context.Context, key string) ([]byte, error) {
	if !c.used && key == c.key {
		c.used = true
		if err := c.Memory.PutObject(ctx, c.key, c.injected); err != nil {
			return nil, err
		}
		return append([]byte(nil), c.stale...), nil
	}
	return c.Memory.GetObject(ctx, key)
}

// OpenRange is the GET path's primitive now: a ranged/full read is opened
// against the snapshot ETag before any byte is served. Inject the competing
// put here, then let the fake enforce the ETag match, so the handler must
// re-stat and serve the new version (rather than mixing A's bytes with B's
// validator). The legacy GetObject override above remains for PUT's
// read-modify-write path.
func (c *concurrentPutOSS) OpenRange(ctx context.Context, key string, start, length int64, matchETag string) (io.ReadCloser, error) {
	if !c.used && key == c.key {
		c.used = true
		if err := c.Memory.PutObject(ctx, c.key, c.injected); err != nil {
			return nil, err
		}
	}
	return c.Memory.OpenRange(ctx, key, start, length, matchETag)
}

// multipartETagOSS reports one key's ETag in multipart form (md5-N), which
// cannot be verified against the body locally and forces the double-read
// consistency fallback in readFileSnapshot.
type multipartETagOSS struct {
	*ossfake.Memory
	key string
}

func (m *multipartETagOSS) StatMeta(ctx context.Context, key string) (oss.ObjectMeta, error) {
	meta, err := m.Memory.StatMeta(ctx, key)
	if err != nil {
		return meta, err
	}
	if key == m.key {
		if data, derr := m.Memory.GetObject(ctx, key); derr == nil {
			meta.ETag = md5Hex(data) + "-3"
		}
	}
	return meta, nil
}

// OpenRange keeps the ranged reads consistent with the overridden StatMeta:
// the wrapper is a RangeReader (via the embedded fake), so the GET path
// opens the fake's key bound to the ETag the stat reports — and the
// provider-side If-Match compares the multipart form, which the bare
// embedded fake cannot emulate (it compares the plain MD5). The slice
// semantics mirror Memory.OpenRange for every other key.
func (m *multipartETagOSS) OpenRange(ctx context.Context, key string, start, length int64, matchETag string) (io.ReadCloser, error) {
	if key != m.key {
		return m.Memory.OpenRange(ctx, key, start, length, matchETag)
	}
	data, err := m.Memory.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	if matchETag != "" && matchETag != md5Hex(data)+"-3" {
		return nil, oss.ErrPreconditionFailed
	}
	size := int64(len(data))
	if start < 0 || start >= size {
		return nil, oss.ErrRangeNotSatisfiable
	}
	end := size
	if length > 0 {
		end = start + length
		if end > size {
			end = size
		}
	}
	return io.NopCloser(bytes.NewReader(data[start:end])), nil
}

// hfTrashIDs returns the valid trash entry ids currently present for a
// human (ids carry a time prefix, so listing order is chronological).
func hfTrashIDs(t *testing.T, store *ossfake.Memory, username string) map[string]struct{} {
	t.Helper()
	infos, err := store.ListObjectsDetailed(context.Background(), humanTrashPrefix(username))
	if err != nil {
		t.Fatalf("list trash: %v", err)
	}
	ids := map[string]struct{}{}
	for _, info := range infos {
		id := strings.SplitN(info.Name, "/", 2)[0]
		if trashIDRegex.MatchString(id) {
			ids[id] = struct{}{}
		}
	}
	return ids
}

// assertSoftDeleted checks the API contract for a deleted path: GET 404, and
// the live object (if any) is a deletion tombstone rather than file content.
func assertSoftDeleted(t *testing.T, h *humanFilesHandler, store oss.StorageClient, username, rel string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.getFile(rec, hfReq(t, http.MethodGet, username, rel, hfSelf(), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET %s after delete: got %d, want 404", rel, rec.Code)
	}
	if meta, err := store.StatMeta(context.Background(), humanFilesPrefix(username)+rel); err == nil && !isHumanFileTombstone(meta) {
		t.Fatalf("%s: live object exists and is not a tombstone: %+v", rel, meta)
	}
}

// TestReviewerFileGETETagMustDescribeReturnedBytes is the maintainer's
// round-5 P1-1 repro: a GET that straddled a concurrent PUT used to serve
// "A's bytes + B's ETag", whose If-Match write then silently clobbered the
// never-seen B. The served ETag must describe exactly the served bytes,
// and that same token must authorize an If-Match write.
func TestReviewerFileGETETagMustDescribeReturnedBytes(t *testing.T) {
	base := ossfake.NewMemory()
	ctx := context.Background()
	key := humanFilesPrefix("alice") + "f.txt"
	if err := base.PutObject(ctx, key, []byte("AAAAA")); err != nil {
		t.Fatal(err)
	}
	wrapped := &concurrentPutOSS{
		Memory:   base,
		key:      key,
		stale:    []byte("AAAAA"),
		injected: []byte("BBBBB"),
	}
	_, _, k8s := newHumanFilesRig(t)
	hfh := NewHumanFilesHandler(k8s, "default", wrapped, audit.NewClient(wrapped))

	rec := httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "f.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.Bytes()
	etag := rec.Result().Header.Get("ETag")
	if etag == "" {
		t.Fatal("GET did not set an ETag header")
	}
	if got := md5Hex(body); !strings.EqualFold(strings.Trim(etag, `"`), got) {
		t.Fatalf("served ETag %q does not describe the served bytes (md5=%q): an If-Match write with this token would clobber a version the client never saw", etag, got)
	}

	// The served token must actually authorize an If-Match write.
	put := hfReq(t, http.MethodPut, "alice", "f.txt", hfSelf(), strings.NewReader("CCCCC"))
	put.Header.Set("If-Match", etag)
	rec2 := httptest.NewRecorder()
	hfh.putFile(rec2, put)
	if rec2.Code != http.StatusOK {
		t.Fatalf("If-Match PUT with the served ETag: got %d, want 200: %s", rec2.Code, rec2.Body.String())
	}
}

// TestReviewerSoftDeleteMustPreserveConcurrentNewVersion is the maintainer's
// round-5 P1-2 repro: a soft delete whose archive straddled a concurrent
// PUT used to trash A and delete B — the newer version vanished from both
// live and trash. Whatever the race resolves to, the newer version must
// survive: either the delete 409s and B stays live, or the 200 archive
// holds B (never A), the trash gains no orphan entry, and B is never gone
// from both places.
func TestReviewerSoftDeleteMustPreserveConcurrentNewVersion(t *testing.T) {
	base := ossfake.NewMemory()
	ctx := context.Background()
	key := humanFilesPrefix("alice") + "f.txt"
	if err := base.PutObject(ctx, key, []byte("AAAAA")); err != nil {
		t.Fatal(err)
	}
	wrapped := &concurrentPutOSS{
		Memory:   base,
		key:      key,
		stale:    []byte("AAAAA"),
		injected: []byte("BBBBB"),
	}
	_, _, k8s := newHumanFilesRig(t)
	hfh := NewHumanFilesHandler(k8s, "default", wrapped, audit.NewClient(wrapped))

	before := hfTrashIDs(t, base, "alice")
	rec := httptest.NewRecorder()
	hfh.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "f.txt", hfSelf(), nil))

	switch rec.Code {
	case http.StatusConflict:
		var ce humanFileCodedError
		if err := json.Unmarshal(rec.Body.Bytes(), &ce); err != nil {
			t.Fatalf("conflict body: %v: %s", err, rec.Body.String())
		}
		if ce.Code != "version_conflict" {
			t.Fatalf("conflict code = %q, want version_conflict", ce.Code)
		}
		data, err := base.GetObject(ctx, key)
		if err != nil || string(data) != "BBBBB" {
			t.Fatalf("409 but the live file is not the new version: %q err=%v, want BBBBB", data, err)
		}
		if after := hfTrashIDs(t, base, "alice"); len(after) != len(before) {
			t.Fatalf("409 left a trash entry behind: before=%v after=%v", before, after)
		}
	case http.StatusOK:
		after := hfTrashIDs(t, base, "alice")
		if len(after) != len(before)+1 {
			t.Fatalf("trash ids after delete = %v, want exactly one new entry (before %v)", after, before)
		}
		var trashID string
		for id := range after {
			if _, existed := before[id]; !existed {
				trashID = id
			}
		}
		content, err := base.GetObject(ctx, humanTrashPrefix("alice")+trashID+"/content")
		if err != nil || string(content) != "BBBBB" {
			t.Fatalf("archived content = %q err=%v, want the new version BBBBB (never AAAAA)", content, err)
		}
		if _, err := base.GetObject(ctx, humanTrashPrefix("alice")+trashID+"/meta.json"); err != nil {
			t.Fatalf("trash entry %s has no meta.json", trashID)
		}
		assertSoftDeleted(t, hfh, base, "alice", "f.txt")
	default:
		t.Fatalf("delete: got %d, want 409 (version_conflict) or 200: %s", rec.Code, rec.Body.String())
	}

	// Red line (both branches): the new version must be in live or in the
	// trash — it may never be gone from both.
	kept := false
	if live, err := base.GetObject(ctx, key); err == nil && string(live) == "BBBBB" {
		kept = true
	} else {
		for id := range hfTrashIDs(t, base, "alice") {
			if c, err := base.GetObject(ctx, humanTrashPrefix("alice")+id+"/content"); err == nil && string(c) == "BBBBB" {
				kept = true
				break
			}
		}
	}
	if !kept {
		t.Fatal("red line: the new version BBBBB is gone from both live and trash")
	}
	// No orphan trash entries: every id carries both content and meta.json.
	for id := range hfTrashIDs(t, base, "alice") {
		if _, err := base.GetObject(ctx, humanTrashPrefix("alice")+id+"/content"); err != nil {
			t.Fatalf("orphan trash entry %s: missing content", id)
		}
		if _, err := base.GetObject(ctx, humanTrashPrefix("alice")+id+"/meta.json"); err != nil {
			t.Fatalf("orphan trash entry %s: missing meta.json", id)
		}
	}
}

// TestHumanFiles_PathLockSerializesMutations verifies the per-path lease:
// while one holder keeps the lease for a rel, a second handler's PUT on
// that rel is rejected with 409 file_busy and writes nothing; after the
// lease is released the same PUT succeeds.
func TestHumanFiles_PathLockSerializesMutations(t *testing.T) {
	h1, store, k8s := newHumanFilesRig(t)
	ctx := context.Background()
	key := humanFilesPrefix("alice") + "f.txt"
	lockKey := humanPathLockKey("alice", "f.txt")

	lock, err := h1.acquireHumanPathLock(ctx, "alice", "f.txt", humanPathLockTTL)
	if err != nil {
		t.Fatalf("manual acquire: %v", err)
	}
	if _, err := store.GetObject(ctx, lockKey); err != nil {
		t.Fatalf("lock object not stored: %v", err)
	}

	h2 := NewHumanFilesHandler(k8s, "default", store, audit.NewClient(store))
	rec := hfPutFile(t, h2, "alice", "f.txt", hfSelf(), "BBBBB")
	if rec.Code != http.StatusConflict {
		t.Fatalf("put under held lease: got %d, want 409: %s", rec.Code, rec.Body.String())
	}
	var ce humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &ce); err != nil {
		t.Fatal(err)
	}
	if ce.Code != "file_busy" {
		t.Fatalf("error code = %q, want file_busy", ce.Code)
	}
	if _, err := store.GetObject(ctx, key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the blocked put still wrote the file (err=%v)", err)
	}

	lock.Release(ctx)
	// Release CASes the lease to an expired tombstone; it must not delete the
	// object (a delete could remove a successor's lease).
	tomb, err := store.GetObject(ctx, lockKey)
	if err != nil {
		t.Fatalf("release removed the lease object: %v", err)
	}
	var tp humanPathLockPayload
	if err := json.Unmarshal(tomb, &tp); err != nil {
		t.Fatalf("tombstone decode: %v", err)
	}
	if tp.Owner != "" || !tp.expired(time.Now().UTC()) {
		t.Fatalf("released lease = %+v, want an expired tombstone", tp)
	}
	if rec := hfPutFile(t, h2, "alice", "f.txt", hfSelf(), "BBBBB"); rec.Code != http.StatusOK {
		t.Fatalf("put after release: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if data, err := store.GetObject(ctx, key); err != nil || string(data) != "BBBBB" {
		t.Fatalf("file after release = %q err=%v, want BBBBB", data, err)
	}
}

// TestHumanFiles_PathLockExpiredLeaseCanBeStolen verifies the steal path:
// a lease whose expiresAt is in the past (a crashed holder) is taken over
// by a CAS write — quickly, with a new owner and a fresh expiry — and the
// stolen lease releases cleanly.
func TestHumanFiles_PathLockExpiredLeaseCanBeStolen(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()
	lockKey := humanPathLockKey("alice", "f.txt")

	past := time.Now().UTC().Add(-10 * time.Minute)
	old := humanPathLockPayload{
		Owner:      "00000000-0000-4000-8000-000000000000",
		Path:       "f.txt",
		AcquiredAt: past.Add(-time.Minute).Format(time.RFC3339),
		ExpiresAt:  past.Format(time.RFC3339),
	}
	body, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(ctx, lockKey, body); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	lock, err := hfh.acquireHumanPathLock(ctx, "alice", "f.txt", humanPathLockTTL)
	if err != nil {
		t.Fatalf("acquire over an expired lease: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("stealing an expired lease took %v, want < 3s", d)
	}
	cur, err := store.GetObject(ctx, lockKey)
	if err != nil {
		t.Fatalf("lock object after steal: %v", err)
	}
	var p humanPathLockPayload
	if err := json.Unmarshal(cur, &p); err != nil {
		t.Fatal(err)
	}
	if p.Owner == "" || p.Owner == old.Owner {
		t.Fatalf("steal did not change the owner: %q", p.Owner)
	}
	exp, err := time.Parse(time.RFC3339, p.ExpiresAt)
	if err != nil {
		t.Fatalf("steal lease expiresAt parse: %v", err)
	}
	now := time.Now().UTC()
	if exp.Before(now.Add(4*time.Minute)) || exp.After(now.Add(6*time.Minute)) {
		t.Fatalf("stolen lease expires %v, want ≈ now+5min", exp)
	}

	lock.Release(ctx)
	tomb, err := store.GetObject(ctx, lockKey)
	if err != nil {
		t.Fatalf("release removed the lease object: %v", err)
	}
	var tp humanPathLockPayload
	if err := json.Unmarshal(tomb, &tp); err != nil {
		t.Fatalf("tombstone decode: %v", err)
	}
	if tp.Owner != "" || !tp.expired(time.Now().UTC()) {
		t.Fatalf("released lease after steal = %+v, want an expired tombstone", tp)
	}
}

// TestHumanFiles_GetSnapshotHandlesMultipartETag verifies the GET path for
// ETags that cannot be verified locally (multipart md5-N): the stat reports
// the multipart form, the ranged open binds to that same form, and the
// GET still reports the multipart ETag verbatim (quoted on the wire).
func TestHumanFiles_GetSnapshotHandlesMultipartETag(t *testing.T) {
	base := ossfake.NewMemory()
	ctx := context.Background()
	key := humanFilesPrefix("alice") + "big.bin"
	content := []byte("multipart payload")
	if err := base.PutObject(ctx, key, content); err != nil {
		t.Fatal(err)
	}
	wrapped := &multipartETagOSS{Memory: base, key: key}
	_, _, k8s := newHumanFilesRig(t)
	hfh := NewHumanFilesHandler(k8s, "default", wrapped, audit.NewClient(wrapped))

	rec := httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, "alice", "big.bin", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("body = %q, want %q", rec.Body.Bytes(), content)
	}
	if got, want := rec.Result().Header.Get("ETag"), `"`+md5Hex(content)+`-3"`; got != want {
		t.Fatalf("ETag = %q, want the quoted multipart form %q", got, want)
	}
}

// racyReleaseOSS forces the round-6 interleaving: the first lock-object
// access after arming performs B's CAS takeover, and a GetObject that raced
// the takeover returns the pre-takeover bytes (what the released holder read
// before B acquired). A release built as "read owner, then unconditional
// delete" therefore deletes B's lease; a CAS release cannot.
type racyReleaseOSS struct {
	*ossfake.Memory
	lockKey string
	steal   []byte
	armed   bool
}

func (r *racyReleaseOSS) maybeSteal(ctx context.Context, key string) []byte {
	if !r.armed || key != r.lockKey {
		return nil
	}
	r.armed = false
	cur, err := r.Memory.GetObject(ctx, key)
	if err != nil {
		return nil
	}
	_ = r.Memory.PutObjectIfMatch(ctx, key, r.steal, md5Hex(cur))
	return cur
}

func (r *racyReleaseOSS) GetObject(ctx context.Context, key string) ([]byte, error) {
	if stale := r.maybeSteal(ctx, key); stale != nil {
		return stale, nil
	}
	return r.Memory.GetObject(ctx, key)
}

func (r *racyReleaseOSS) PutObjectIfMatch(ctx context.Context, key string, data []byte, etag string) error {
	r.maybeSteal(ctx, key)
	return r.Memory.PutObjectIfMatch(ctx, key, data, etag)
}

// TestReviewerLeaseReleaseMustNotDeleteSuccessor is the round-6 ordering: the
// holder reads its own owner, a successor CAS-acquires the expired lease, and
// the holder's release must not remove the successor's lease. Because the
// release window is read-then-delete, an unconditional delete lands on the
// successor and lets a third writer acquire the same path while the second
// still holds it.
func TestReviewerLeaseReleaseMustNotDeleteSuccessor(t *testing.T) {
	base := ossfake.NewMemory()
	ctx := context.Background()
	lockKey := humanPathLockKey("alice", "f.txt")

	past := time.Now().UTC().Add(-10 * time.Minute)
	seed, err := json.Marshal(humanPathLockPayload{
		Owner:      "00000000-0000-4000-8000-000000000000",
		Path:       "f.txt",
		AcquiredAt: past.Add(-time.Minute).Format(time.RFC3339),
		ExpiresAt:  past.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := base.PutObject(ctx, lockKey, seed); err != nil {
		t.Fatal(err)
	}

	stealPayload, err := json.Marshal(humanPathLockPayload{
		Owner:      "11111111-1111-4111-8111-111111111111",
		Path:       "f.txt",
		AcquiredAt: time.Now().UTC().Format(time.RFC3339),
		ExpiresAt:  time.Now().UTC().Add(humanPathLockTTL).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	racy := &racyReleaseOSS{Memory: base, lockKey: lockKey, steal: stealPayload}
	_, _, k8s := newHumanFilesRig(t)
	h := NewHumanFilesHandler(k8s, "default", racy, audit.NewClient(base))

	lockA, err := h.acquireHumanPathLock(ctx, "alice", "f.txt", humanPathLockTTL)
	if err != nil {
		t.Fatalf("A acquire: %v", err)
	}

	racy.armed = true // B takes over during A's release window
	lockA.Release(ctx)

	cur, err := base.GetObject(ctx, lockKey)
	if err != nil {
		t.Fatalf("release removed the lease object: %v", err)
	}
	var p humanPathLockPayload
	if err := json.Unmarshal(cur, &p); err != nil {
		t.Fatal(err)
	}
	if p.Owner != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("A's release replaced B's lease: owner = %q", p.Owner)
	}

	if _, err := h.acquireHumanPathLock(ctx, "alice", "f.txt", humanPathLockTTL); !errors.Is(err, errHumanPathBusy) {
		t.Fatalf("a third writer acquired the path while B holds it: err=%v", err)
	}
}

// stealLeaseOSS takes the lease over at a controlled point: the first
// StatMeta of the locked file (the handler's oldSize probe) rewrites the
// lease to a foreign live holder, so the fence before the write must fail.
type stealLeaseOSS struct {
	*ossfake.Memory
	fileKey string
	lockKey string
	armed   bool
}

func (s *stealLeaseOSS) StatMeta(ctx context.Context, key string) (oss.ObjectMeta, error) {
	if s.armed && key == s.fileKey {
		s.armed = false
		if lease, err := s.Memory.GetObject(ctx, s.lockKey); err == nil {
			payload, merr := json.Marshal(humanPathLockPayload{
				Owner:      "22222222-2222-4222-8222-222222222222",
				Path:       "f.txt",
				AcquiredAt: time.Now().UTC().Format(time.RFC3339),
				ExpiresAt:  time.Now().UTC().Add(humanPathLockTTL).Format(time.RFC3339),
			})
			if merr == nil {
				_ = s.Memory.PutObjectIfMatch(ctx, s.lockKey, payload, md5Hex(lease))
			}
		}
	}
	return s.Memory.StatMeta(ctx, key)
}

// TestReviewerExpiredHolderMustNotMutateFile is the fencing half of the
// round-6 finding: a holder whose lease was taken over mid-operation must not
// go on to write the file.
func TestReviewerExpiredHolderMustNotMutateFile(t *testing.T) {
	base := ossfake.NewMemory()
	ctx := context.Background()
	fileKey := humanFilesPrefix("alice") + "f.txt"
	if err := base.PutObject(ctx, fileKey, []byte("AAAAA")); err != nil {
		t.Fatal(err)
	}
	wrapped := &stealLeaseOSS{
		Memory:  base,
		fileKey: fileKey,
		lockKey: humanPathLockKey("alice", "f.txt"),
		armed:   true,
	}
	_, _, k8s := newHumanFilesRig(t)
	h := NewHumanFilesHandler(k8s, "default", wrapped, audit.NewClient(base))

	rec := hfPutFile(t, h, "alice", "f.txt", hfSelf(), "BBBBB")
	if rec.Code != http.StatusConflict {
		t.Fatalf("write by a holder that lost the lease: got %d, want 409: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "lease_lost" {
		t.Fatalf("error code = %q, want lease_lost", coded.Code)
	}
	if data, err := base.GetObject(ctx, fileKey); err != nil || string(data) != "AAAAA" {
		t.Fatalf("file after lost-lease write = %q err=%v, want the original AAAAA", data, err)
	}
}

// stallOnTombstoneOSS blocks the first typed conditional write on one key
// until the test releases it — a deterministic "Verify passed, then the
// handler stalled" point.
type stallOnTombstoneOSS struct {
	*ossfake.Memory
	key     string
	entered chan struct{}
	release chan struct{}
	armed   bool
}

func (s *stallOnTombstoneOSS) PutObjectIfMatchWithType(ctx context.Context, key string, data []byte, contentType, matchETag string) error {
	if s.armed && key == s.key {
		s.armed = false
		close(s.entered)
		<-s.release
	}
	return s.Memory.PutObjectIfMatchWithType(ctx, key, data, contentType, matchETag)
}

// TestReviewerPostVerifyTakeoverMustNotDeleteSuccessor is round 7: DELETE A
// passes Verify, stalls long enough for its lease to expire, a real API PUT B
// acquires the lease and returns 200, then A resumes. The removal must not
// take B with it: A's conditional write targets the version it archived, so it
// fails and B stays live while the trash holds A.
func TestReviewerPostVerifyTakeoverMustNotDeleteSuccessor(t *testing.T) {
	base := ossfake.NewMemory()
	ctx := context.Background()
	key := humanFilesPrefix("alice") + "f.txt"
	if err := base.PutObject(ctx, key, []byte("AAAAA")); err != nil {
		t.Fatal(err)
	}

	stalled := &stallOnTombstoneOSS{
		Memory:  base,
		key:     key,
		entered: make(chan struct{}),
		release: make(chan struct{}),
		armed:   true,
	}
	_, _, k8s := newHumanFilesRig(t)
	h1 := NewHumanFilesHandler(k8s, "default", stalled, audit.NewClient(base))
	h1.pathLockTTL = 2 * time.Second // real, short TTL for the test
	h2 := NewHumanFilesHandler(k8s, "default", base, audit.NewClient(base))

	type result struct {
		code int
		body string
	}
	done := make(chan result, 1)
	go func() {
		rec := httptest.NewRecorder()
		h1.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "f.txt", hfSelf(), nil))
		done <- result{rec.Code, rec.Body.String()}
	}()

	select {
	case <-stalled.entered: // A passed Verify and is about to write the tombstone
	case <-time.After(5 * time.Second):
		t.Fatal("delete never reached the tombstone write")
	}
	time.Sleep(2200 * time.Millisecond) // its lease expires for real
	if rec := hfPutFile(t, h2, "alice", "f.txt", hfSelf(), "BBBBB"); rec.Code != http.StatusOK {
		t.Fatalf("successor write under the expired lease: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	close(stalled.release)

	got := <-done
	if got.code != http.StatusConflict {
		t.Fatalf("stalled delete: got %d, want 409 version_conflict: %s", got.code, got.body)
	}
	var coded humanFileCodedError
	if err := json.Unmarshal([]byte(got.body), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "version_conflict" {
		t.Fatalf("code = %q, want version_conflict", coded.Code)
	}
	if data, err := base.GetObject(ctx, key); err != nil || string(data) != "BBBBB" {
		t.Fatalf("successor's version after the stalled delete = %q err=%v, want BBBBB", data, err)
	}
	// The trash entry A wrote must not survive a failed delete.
	if ids := hfTrashIDs(t, base, "alice"); len(ids) != 0 {
		t.Fatalf("failed delete left trash entries: %v", ids)
	}
}

// TestHumanFiles_TombstoneIsInvisible pins the tombstone contract: a deleted
// path is not readable and not listed, and a later write resurrects it.
func TestHumanFiles_TombstoneIsInvisible(t *testing.T) {
	h, store, _ := newHumanFilesRig(t)
	if rec := hfPutFile(t, h, "alice", "gone.txt", hfSelf(), "hello"); rec.Code != http.StatusOK {
		t.Fatalf("put: %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	h.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "gone.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	assertSoftDeleted(t, h, store, "alice", "gone.txt")

	listReq := hfReq(t, http.MethodGet, "alice", "", hfSelf(), nil)
	access, status, msg := h.authorizeHumanFile(listReq.Context(), "alice", listReq.PathValue("path"), false, false)
	if access == nil {
		t.Fatalf("authorize list: %d %s", status, msg)
	}
	list := httptest.NewRecorder()
	h.listDirectory(list, listReq, access, "alice", "")
	if strings.Contains(list.Body.String(), "gone.txt") {
		t.Fatalf("listing still contains the deleted path: %s", list.Body.String())
	}

	if rec := hfPutFile(t, h, "alice", "gone.txt", hfSelf(), "back"); rec.Code != http.StatusOK {
		t.Fatalf("re-put over tombstone: %d %s", rec.Code, rec.Body.String())
	}
	get := httptest.NewRecorder()
	h.getFile(get, hfReq(t, http.MethodGet, "alice", "gone.txt", hfSelf(), nil))
	if get.Code != http.StatusOK || get.Body.String() != "back" {
		t.Fatalf("GET after resurrect = %d %q", get.Code, get.Body.String())
	}
}

// TestHumanFiles_EmptyFileIsNotATombstone guards the marker's specificity: a
// legitimate zero-byte upload is served, not treated as deleted.
func TestHumanFiles_EmptyFileIsNotATombstone(t *testing.T) {
	h, store, _ := newHumanFilesRig(t)
	if rec := hfPutFile(t, h, "alice", "empty.txt", hfSelf(), ""); rec.Code != http.StatusOK {
		t.Fatalf("put empty: %d %s", rec.Code, rec.Body.String())
	}
	meta, err := store.StatMeta(context.Background(), humanFilesPrefix("alice")+"empty.txt")
	if err != nil {
		t.Fatal(err)
	}
	if isHumanFileTombstone(meta) {
		t.Fatalf("an empty upload was marked as a tombstone: %+v", meta)
	}
	rec := httptest.NewRecorder()
	h.getFile(rec, hfReq(t, http.MethodGet, "alice", "empty.txt", hfSelf(), nil))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("GET empty file = %d %q, want 200 with an empty body", rec.Code, rec.Body.String())
	}
}

// stallRestoreTargetOSS is a pass-through storage client that blocks on the
// first PutObjectIfAbsent for one key until the test releases it. The
// restore handler makes that call when it requests the restored path's
// lease — after it has taken the trash entry lease and read the entry's
// meta and content, before it writes anything — so the blocked window is
// exactly the restore/purge overlap the entry lease must close.
type stallRestoreTargetOSS struct {
	inner   oss.StorageClient
	key     string
	entered chan struct{}
	release chan struct{}
	armed   bool
}

var _ oss.StorageClient = (*stallRestoreTargetOSS)(nil)

func (s *stallRestoreTargetOSS) PutObjectIfAbsent(ctx context.Context, key string, data []byte) error {
	if s.armed && key == s.key {
		s.armed = false
		close(s.entered)
		<-s.release
	}
	return s.inner.PutObjectIfAbsent(ctx, key, data)
}

func (s *stallRestoreTargetOSS) PutObjectIfMatchStrict(ctx context.Context, key string, data []byte, matchETag string) error {
	return strictPut(ctx, s.inner, key, data, matchETag)
}

func (s *stallRestoreTargetOSS) ListObjectsDetailed(ctx context.Context, prefix string) ([]oss.ObjectInfo, error) {
	return s.inner.ListObjectsDetailed(ctx, prefix)
}

func (s *stallRestoreTargetOSS) ListObjectsRecursive(ctx context.Context, prefix, startAfter string, limit int) ([]oss.ObjectInfo, string, error) {
	return s.inner.ListObjectsRecursive(ctx, prefix, startAfter, limit)
}

func (s *stallRestoreTargetOSS) PutObject(ctx context.Context, key string, data []byte) error {
	return s.inner.PutObject(ctx, key, data)
}

func (s *stallRestoreTargetOSS) PutObjectIfMatch(ctx context.Context, key string, data []byte, matchETag string) error {
	return s.inner.PutObjectIfMatch(ctx, key, data, matchETag)
}

func (s *stallRestoreTargetOSS) PutObjectIfMatchWithType(ctx context.Context, key string, data []byte, contentType, matchETag string) error {
	return s.inner.PutObjectIfMatchWithType(ctx, key, data, contentType, matchETag)
}

func (s *stallRestoreTargetOSS) PutFile(ctx context.Context, localPath, key string) error {
	return s.inner.PutFile(ctx, localPath, key)
}

func (s *stallRestoreTargetOSS) GetObject(ctx context.Context, key string) ([]byte, error) {
	return s.inner.GetObject(ctx, key)
}

func (s *stallRestoreTargetOSS) Stat(ctx context.Context, key string) error {
	return s.inner.Stat(ctx, key)
}

func (s *stallRestoreTargetOSS) StatMeta(ctx context.Context, key string) (oss.ObjectMeta, error) {
	return s.inner.StatMeta(ctx, key)
}

func (s *stallRestoreTargetOSS) DeleteObject(ctx context.Context, key string) error {
	return s.inner.DeleteObject(ctx, key)
}

func (s *stallRestoreTargetOSS) Mirror(ctx context.Context, src, dst string, opts oss.MirrorOptions) error {
	return s.inner.Mirror(ctx, src, dst, opts)
}

func (s *stallRestoreTargetOSS) ListObjects(ctx context.Context, prefix string) ([]string, error) {
	return s.inner.ListObjects(ctx, prefix)
}

func (s *stallRestoreTargetOSS) DeletePrefix(ctx context.Context, prefix string) error {
	return s.inner.DeletePrefix(ctx, prefix)
}

// TestHumanFiles_TrashRestorePurgeQuotaRace is the maintainer's round-8
// repro: quota 10 bytes, a 6-byte file soft-deleted, and a restore paused
// after it read the trash entry but before it took the target path lease.
// An admin purge and a 10-byte upload that fits only if the purge freed
// the 6 bytes must both be rejected while the restore holds the entry, and
// the terminal state must be 6 used, never 16 against a 10-byte quota.
func TestHumanFiles_TrashRestorePurgeQuotaRace(t *testing.T) {
	base := ossfake.NewMemory()
	ctx := context.Background()

	stalled := &stallRestoreTargetOSS{
		inner:   base,
		key:     humanPathLockKey("alice", "f.txt"),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	_, _, k8s := newHumanFilesRig(t)
	h := NewHumanFilesHandler(k8s, "default", stalled, audit.NewClient(base))

	// Quota 10 bytes; the 6-byte seed file leaves 4 bytes of headroom.
	if rec := hfPutQuota(t, h, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, h, "alice", "f.txt", hfSelf(), "012345"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}
	del := httptest.NewRecorder()
	h.deleteFile(del, hfReq(t, http.MethodDelete, "alice", "f.txt", hfSelf(), nil))
	if del.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", del.Code, del.Body.String())
	}
	var delResp struct {
		TrashID string `json:"trashId"`
	}
	if err := json.Unmarshal(del.Body.Bytes(), &delResp); err != nil {
		t.Fatal(err)
	}

	// Start the restore: it stops once it has the entry lease and the
	// entry's bytes, at the moment it requests the target path lease.
	stalled.armed = true
	type restoreResult struct {
		code int
		body string
	}
	restore := make(chan restoreResult, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.restoreTrash(rec, hfTrashReq(t, http.MethodPost, "alice", delResp.TrashID, hfSelf(), ""))
		restore <- restoreResult{rec.Code, rec.Body.String()}
	}()
	select {
	case <-stalled.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("restore never requested the target path lease")
	}

	// Purge in the window: the entry is being restored, so it must be
	// rejected instead of freeing the bytes the restore will land.
	purge := httptest.NewRecorder()
	h.purgeTrash(purge, hfTrashReq(t, http.MethodDelete, "alice", delResp.TrashID, hfAdmin(), ""))
	if purge.Code != http.StatusConflict {
		t.Fatalf("purge during restore: got %d, want 409: %s", purge.Code, purge.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(purge.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "file_busy" {
		t.Fatalf("purge code = %q, want file_busy", coded.Code)
	}

	// A 10-byte upload fits only if the purge freed the trashed 6 bytes;
	// while the entry is counted it must be rejected.
	if rec := hfPutFile(t, h, "alice", "g.txt", hfSelf(), "0123456789"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload in the window: got %d, want 413: %s", rec.Code, rec.Body.String())
	}

	close(stalled.release)
	select {
	case res := <-restore:
		if res.code != http.StatusOK {
			t.Fatalf("restore: got %d, want 200: %s", res.code, res.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("restore did not finish after release")
	}

	// Terminal state: the restored 6 bytes are the entire usage, the ledger
	// agrees, and the entry is gone — the pre-fix terminal state was 16
	// used against a 10-byte quota with all three requests green.
	get := httptest.NewRecorder()
	h.getFile(get, hfReq(t, http.MethodGet, "alice", "f.txt", hfSelf(), nil))
	if get.Code != http.StatusOK || get.Body.String() != "012345" {
		t.Fatalf("restored file: %d %q", get.Code, get.Body.String())
	}
	rec := hfGetQuota(t, h, "alice", hfSelf())
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 6 {
		t.Fatalf("live usage = %d, want 6", q.UsedBytes)
	}
	ledger, _, err := h.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if ledger.UsedBytes != 6 {
		t.Fatalf("ledger usage = %d, want 6", ledger.UsedBytes)
	}
	if ids := hfTrashIDs(t, base, "alice"); len(ids) != 0 {
		t.Fatalf("trash entry survived restore: %v", ids)
	}
}

// stallPurgeContentStatOSS is a pass-through storage client that blocks on
// the second Stat of one key until the test releases it. The purge handler
// stats the entry's content twice (existence check, then the 404
// re-check) immediately before its commit, identically in the unfixed
// build (right before DeletePrefix) and the fixed build (right before the
// commit-boundary Verify), so the stalled window sits exactly at the
// commit boundary: after the meta read has captured the size, before
// anything irreversible happens.
type stallPurgeContentStatOSS struct {
	inner   oss.StorageClient
	key     string
	stats   int
	entered chan struct{}
	release chan struct{}
	armed   bool
}

var _ oss.StorageClient = (*stallPurgeContentStatOSS)(nil)

// The handler acquires the entry lease first, then stats the entry's content
// before its commit-boundary fence. Parking on that first Stat keeps the stale
// holder *before* the fence, which is the window the fix has to close.
func (s *stallPurgeContentStatOSS) Stat(ctx context.Context, key string) error {
	if s.armed && key == s.key {
		s.stats++
		if s.stats == 1 {
			close(s.entered)
			<-s.release
		}
	}
	return s.inner.Stat(ctx, key)
}

func (s *stallPurgeContentStatOSS) StatMeta(ctx context.Context, key string) (oss.ObjectMeta, error) {
	return s.inner.StatMeta(ctx, key)
}

func (s *stallPurgeContentStatOSS) PutObjectIfMatchStrict(ctx context.Context, key string, data []byte, matchETag string) error {
	return strictPut(ctx, s.inner, key, data, matchETag)
}

func (s *stallPurgeContentStatOSS) ListObjectsDetailed(ctx context.Context, prefix string) ([]oss.ObjectInfo, error) {
	return s.inner.ListObjectsDetailed(ctx, prefix)
}

func (s *stallPurgeContentStatOSS) ListObjectsRecursive(ctx context.Context, prefix, startAfter string, limit int) ([]oss.ObjectInfo, string, error) {
	return s.inner.ListObjectsRecursive(ctx, prefix, startAfter, limit)
}

func (s *stallPurgeContentStatOSS) PutObject(ctx context.Context, key string, data []byte) error {
	return s.inner.PutObject(ctx, key, data)
}

func (s *stallPurgeContentStatOSS) PutObjectIfMatch(ctx context.Context, key string, data []byte, matchETag string) error {
	return s.inner.PutObjectIfMatch(ctx, key, data, matchETag)
}

func (s *stallPurgeContentStatOSS) PutObjectIfMatchWithType(ctx context.Context, key string, data []byte, contentType, matchETag string) error {
	return s.inner.PutObjectIfMatchWithType(ctx, key, data, contentType, matchETag)
}

func (s *stallPurgeContentStatOSS) PutObjectIfAbsent(ctx context.Context, key string, data []byte) error {
	return s.inner.PutObjectIfAbsent(ctx, key, data)
}

func (s *stallPurgeContentStatOSS) PutFile(ctx context.Context, localPath, key string) error {
	return s.inner.PutFile(ctx, localPath, key)
}

func (s *stallPurgeContentStatOSS) GetObject(ctx context.Context, key string) ([]byte, error) {
	return s.inner.GetObject(ctx, key)
}

func (s *stallPurgeContentStatOSS) DeleteObject(ctx context.Context, key string) error {
	return s.inner.DeleteObject(ctx, key)
}

func (s *stallPurgeContentStatOSS) Mirror(ctx context.Context, src, dst string, opts oss.MirrorOptions) error {
	return s.inner.Mirror(ctx, src, dst, opts)
}

func (s *stallPurgeContentStatOSS) ListObjects(ctx context.Context, prefix string) ([]string, error) {
	return s.inner.ListObjects(ctx, prefix)
}

func (s *stallPurgeContentStatOSS) DeletePrefix(ctx context.Context, prefix string) error {
	return s.inner.DeletePrefix(ctx, prefix)
}

// TestHumanFiles_TrashPurgeAfterLeaseExpiryQuotaRace is the maintainer's
// round-9 repro: quota 10 bytes, a 6-byte file in the trash, and a purge
// paused after it read the entry (meta + two content stats) but before its
// commit, long enough for its entry lease to expire. A second handler
// restores the entry (taking over the expired lease, landing the bytes in
// files/ and removing the entry) and the stale purge then resumes. The
// resume must abort with 409 lease_lost without deleting or deducting: the
// unfixed resume deleted nothing (the entry was already gone) yet still
// deducted the 6 bytes, so a 10-byte upload then fit and usage ran to 16
// against a 10-byte quota with every request green.
func TestHumanFiles_TrashPurgeAfterLeaseExpiryQuotaRace(t *testing.T) {
	base := ossfake.NewMemory()
	ctx := context.Background()

	stalled := &stallPurgeContentStatOSS{
		inner:   base,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	_, _, k8s := newHumanFilesRig(t)
	h1 := NewHumanFilesHandler(k8s, "default", stalled, audit.NewClient(base))
	h1.pathLockTTL = 2 * time.Second // real, short TTL for the test
	h2 := NewHumanFilesHandler(k8s, "default", base, audit.NewClient(base))

	// Quota 10 bytes; the 6-byte seed file leaves 4 bytes of headroom.
	if rec := hfPutQuota(t, h1, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, h1, "alice", "f.txt", hfSelf(), "012345"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}
	del := httptest.NewRecorder()
	h1.deleteFile(del, hfReq(t, http.MethodDelete, "alice", "f.txt", hfSelf(), nil))
	if del.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", del.Code, del.Body.String())
	}
	var delResp struct {
		TrashID string `json:"trashId"`
	}
	if err := json.Unmarshal(del.Body.Bytes(), &delResp); err != nil {
		t.Fatal(err)
	}

	// Start the purge: it stops on the first Stat of the entry's content —
	// after the lease is acquired and the size captured, before the
	// commit-boundary fence/DeletePrefix.
	stalled.key = humanTrashPrefix("alice") + delResp.TrashID + "/content"
	stalled.armed = true
	type purgeResult struct {
		code int
		body string
	}
	purge := make(chan purgeResult, 1)
	go func() {
		rec := httptest.NewRecorder()
		h1.purgeTrash(rec, hfTrashReq(t, http.MethodDelete, "alice", delResp.TrashID, hfAdmin(), ""))
		purge <- purgeResult{rec.Code, rec.Body.String()}
	}()
	select {
	case <-stalled.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("purge never reached its commit boundary")
	}

	// Let the purge's entry lease expire for real, then restore the entry
	// from a second handler: it takes over the expired lease, lands the
	// bytes in files/ and removes the entry.
	time.Sleep(2200 * time.Millisecond)
	restore := httptest.NewRecorder()
	h2.restoreTrash(restore, hfTrashReq(t, http.MethodPost, "alice", delResp.TrashID, hfSelf(), ""))
	if restore.Code != http.StatusOK {
		t.Fatalf("restore after lease expiry: got %d, want 200: %s", restore.Code, restore.Body.String())
	}

	// Release the stale purge: it must abort at the fence without
	// deleting or deducting. Non-fatal on purpose: the unfixed build
	// resumes all the way to 200, and the checks below then show the
	// terminal state (purge 200 / ledger 0 / upload 200).
	close(stalled.release)
	var res purgeResult
	select {
	case res = <-purge:
	case <-time.After(5 * time.Second):
		t.Fatal("stale purge did not finish after release")
	}
	if res.code != http.StatusConflict {
		t.Errorf("stale purge resume: got %d, want 409 lease_lost: %s", res.code, res.body)
	}
	var coded humanFileCodedError
	if err := json.Unmarshal([]byte(res.body), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "lease_lost" {
		t.Errorf("stale purge code = %q, want lease_lost", coded.Code)
	}

	// Terminal state: the restored 6 bytes are the entire usage, the
	// ledger agrees, and a 10-byte upload must not fit — the unfixed
	// terminal state is 16 used against a 10-byte quota with all three
	// requests green.
	get := httptest.NewRecorder()
	h1.getFile(get, hfReq(t, http.MethodGet, "alice", "f.txt", hfSelf(), nil))
	if get.Code != http.StatusOK || get.Body.String() != "012345" {
		t.Fatalf("restored file: %d %q", get.Code, get.Body.String())
	}
	rec := hfGetQuota(t, h1, "alice", hfSelf())
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 6 {
		t.Errorf("live usage = %d, want 6", q.UsedBytes)
	}
	ledger, _, err := h1.readQuotaLedger(ctx, "alice")
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if ledger.UsedBytes != 6 {
		t.Errorf("ledger usage = %d, want 6", ledger.UsedBytes)
	}
	if rec := hfPutFile(t, h1, "alice", "g.txt", hfSelf(), "0123456789"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("upload after the stale purge: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
}

// --- Round 4 P1-A regressions: usedBytes must not swallow NotExist --------

// ghostStatOSS simulates the listing/stat race window: its stat answers
// os.ErrNotExist for the first `faults` calls on `key`, and when `ghost` is
// set its listing carries `key` as a phantom entry (a listing snapshot
// taken before the key was deleted out-of-band).
type ghostStatOSS struct {
	*ossfake.Memory
	key    string
	faults int
	ghost  bool
}

func (g *ghostStatOSS) StatMeta(ctx context.Context, key string) (oss.ObjectMeta, error) {
	if key == g.key && g.faults > 0 {
		g.faults--
		return oss.ObjectMeta{}, os.ErrNotExist
	}
	return g.Memory.StatMeta(ctx, key)
}

func (g *ghostStatOSS) ListObjectsDetailed(ctx context.Context, prefix string) ([]oss.ObjectInfo, error) {
	infos, err := g.Memory.ListObjectsDetailed(ctx, prefix)
	if err != nil {
		return nil, err
	}
	if g.ghost && strings.HasPrefix(g.key, prefix) {
		infos = append(infos, oss.ObjectInfo{Name: strings.TrimPrefix(g.key, prefix)})
	}
	return infos, nil
}

// TestHumanFiles_QuotaStatNotExistRetriesInsteadOfZero is the round-4 P1-A
// regression: a listed key whose stat answers NotExist on the first pass
// (the listing/stat race window) must be re-verified, not silently counted
// as zero — counting it zero is exactly how the truncated space-name key
// bypassed the quota.
func TestHumanFiles_QuotaStatNotExistRetriesInsteadOfZero(t *testing.T) {
	_, store, k8s := newHumanFilesRig(t)
	ctx := context.Background()

	key := humanFilesPrefix("alice") + "meeting notes.txt"
	if err := store.PutObject(ctx, key, []byte("012345")); err != nil {
		t.Fatal(err)
	}

	// The first stat of the key faults with NotExist; the retry sees the
	// object.
	ghost := &ghostStatOSS{Memory: store, key: key, faults: 1}
	h2 := NewHumanFilesHandler(k8s, "default", ghost, audit.NewClient(ghost))

	rec := hfGetQuota(t, h2, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 6 {
		t.Fatalf("usedBytes = %d, want 6 (a NotExist stat must be re-verified, not counted as zero)", q.UsedBytes)
	}
}

// TestHumanFiles_QuotaUnverifiableUsageFailsClosed is the round-4 P1-A
// regression's conservative side: a listed key that still does not exist
// after the retry (deleted out-of-band between the listing snapshot and
// both stats) makes the usage unverifiable. Every consumer must fail
// closed — GET /quota reports 500 instead of an understated total, and a
// PUT whose reservation would have to re-seed the ledger is rejected with
// 500 instead of proceeding against an unknown base.
func TestHumanFiles_QuotaUnverifiableUsageFailsClosed(t *testing.T) {
	h1, store, k8s := newHumanFilesRig(t)
	ctx := context.Background()

	// Seed the quota (and its ledger) while the store is consistent...
	if rec := hfPutQuota(t, h1, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	// ...then drop the ledger so the next reservation must re-seed it from
	// live usage through the faulty scan.
	if err := store.DeleteObject(ctx, humanQuotaLedgerKey("alice")); err != nil {
		t.Fatal(err)
	}

	// The listing carries a key whose stats answer NotExist: deleted
	// out-of-band between the listing snapshot and the scan.
	key := humanFilesPrefix("alice") + "gone.txt"
	ghost := &ghostStatOSS{Memory: store, key: key, faults: 4, ghost: true}
	h2 := NewHumanFilesHandler(k8s, "default", ghost, audit.NewClient(ghost))

	if rec := hfGetQuota(t, h2, "alice", hfSelf()); rec.Code != http.StatusInternalServerError {
		t.Fatalf("get quota with unverifiable usage: got %d, want 500: %s", rec.Code, rec.Body.String())
	}
	// The conservative write gate: the reservation cannot be computed, so
	// the upload is rejected with 500 — not accepted (200) and not a quota
	// verdict (413).
	if rec := hfPutFile(t, h2, "alice", "victim.txt", hfSelf(), "012345"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("put with unverifiable usage: got %d, want 500: %s", rec.Code, rec.Body.String())
	}
	if _, err := store.StatMeta(ctx, humanFilesPrefix("alice")+"victim.txt"); err == nil {
		t.Fatal("the rejected write landed in the store")
	}

	// Once the listing and the store agree again, usage is verifiable and
	// the flow recovers: the quota re-seeds from zero and the upload fits.
	ghost.ghost = false
	rec := hfGetQuota(t, h2, "alice", hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota after recovery: %d %s", rec.Code, rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if q.UsedBytes != 0 {
		t.Fatalf("usedBytes after recovery = %d, want 0", q.UsedBytes)
	}
	if rec := hfPutFile(t, h2, "alice", "victim.txt", hfSelf(), "012345"); rec.Code != http.StatusOK {
		t.Fatalf("put after recovery: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// --- Presigned (direct) uploads, #P4a ---------------------------------------

// hfPostFile runs a POST through the files dispatcher (postFile),
// optionally with a query string (presign=1 / ttl / sha256).
func hfPostFile(t *testing.T, hfh *humanFilesHandler, name, path string, caller *authpkg.CallerIdentity, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := hfReq(t, http.MethodPost, name, path, caller, nil)
	if query != "" {
		req.URL.RawQuery = query
	}
	rec := httptest.NewRecorder()
	hfh.postFile(rec, req)
	return rec
}

// hfGetUsed returns GET /quota's live usedBytes for alice.
func hfGetUsed(t *testing.T, hfh *humanFilesHandler, name string) int64 {
	t.Helper()
	rec := hfGetQuota(t, hfh, name, hfSelf())
	if rec.Code != http.StatusOK {
		t.Fatalf("get quota: %d %s", rec.Code, rec.Body.String())
	}
	var q humanQuotaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	return q.UsedBytes
}

func TestHumanFiles_PresignAccessControl(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)
	for _, tc := range []struct {
		name   string
		caller *authpkg.CallerIdentity
	}{
		{"another human", hfBob()},
		{"team leader", hfLeader()},
		{"worker", hfWorker()},
		{"ghost human", hfCaller(authpkg.RoleHuman, "ghost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := hfPostFile(t, hfh, "alice", "big.bin", tc.caller, "presign=1")
			if rec.Code != http.StatusNotFound {
				t.Fatalf("presign: got %d, want 404: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// hfPresign issues a presign as the file's owner and decodes the response.
func hfPresign(t *testing.T, hfh *humanFilesHandler, name, path, query string) humanPresignResponse {
	t.Helper()
	rec := hfPostFile(t, hfh, name, path, hfSelf(), query)
	if rec.Code != http.StatusOK {
		t.Fatalf("presign: %d %s", rec.Code, rec.Body.String())
	}
	var pr humanPresignResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil {
		t.Fatal(err)
	}
	return pr
}

// hfStagingKey returns the object key the presigned URL targets: the fake
// store answers "https://fake.example/<key>", and the key must sit in the
// hidden .uploads/ area, never in files/.
func hfStagingKey(t *testing.T, pr *humanPresignResponse) string {
	t.Helper()
	key := strings.TrimPrefix(pr.URL, "https://fake.example/")
	if !strings.HasPrefix(key, "humans/") || !strings.Contains(key, "/.uploads/") {
		t.Fatalf("presigned url %q does not target the hidden staging area", pr.URL)
	}
	return key
}

// hfGetLive fetches a file through the ordinary GET path and returns the
// raw response.
func hfGetLive(t *testing.T, hfh *humanFilesHandler, name, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	hfh.getFile(rec, hfReq(t, http.MethodGet, name, path, hfSelf(), nil))
	return rec
}

func TestHumanFiles_PresignIssue(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()

	// Default TTL: the URL targets the STAGING area (never the final
	// path), the 100 MiB release cap, and an expiry about five minutes out.
	rec := hfPostFile(t, hfh, "alice", "big.bin", hfSelf(), "presign=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("presign: %d %s", rec.Code, rec.Body.String())
	}
	var pr humanPresignResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil {
		t.Fatal(err)
	}
	if pr.Method != "PUT" {
		t.Fatalf("method = %q, want PUT", pr.Method)
	}
	stageKey := strings.TrimPrefix(pr.URL, "https://fake.example/")
	if !strings.HasPrefix(stageKey, "humans/alice/.uploads/") {
		t.Fatalf("url %q must target the staging area", pr.URL)
	}
	if !strings.HasSuffix(stageKey, "/big.bin") {
		t.Fatalf("url %q must carry the file name", pr.URL)
	}
	session := strings.TrimSuffix(strings.TrimPrefix(stageKey, "humans/alice/.uploads/"), "/big.bin")
	if session == "" || strings.Contains(session, "/") {
		t.Fatalf("url %q has no opaque session segment", pr.URL)
	}
	if pr.MaxBytes != defaultHumanFilePresignMaxBytes {
		t.Fatalf("maxBytes = %d, want %d", pr.MaxBytes, defaultHumanFilePresignMaxBytes)
	}
	if pr.Fields == nil {
		t.Fatal("fields must be a (possibly empty) object, not null")
	}
	expiresAt, err := time.Parse(time.RFC3339, pr.ExpiresAt)
	if err != nil {
		t.Fatalf("expiresAt %q is not RFC3339: %v", pr.ExpiresAt, err)
	}
	if d := expiresAt.Sub(time.Now().UTC()); d < 4*time.Minute || d > 6*time.Minute {
		t.Fatalf("default ttl = %v, want ~5m", d)
	}

	// The issue is recorded so the commit binds to this session; nothing is
	// published or counted before the commit.
	state, _, serr := hfh.readPresignCommitState(ctx, "alice")
	if serr != nil {
		t.Fatal(serr)
	}
	if got := state.Commits["big.bin"].Session; got != session {
		t.Fatalf("recorded session = %q, want %q", got, session)
	}
	if _, err := store.StatMeta(ctx, "humans/alice/files/big.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no object may exist at the final path before commit: %v", err)
	}
	if got := hfGetUsed(t, hfh, "alice"); got != 0 {
		t.Fatalf("usedBytes = %d, want 0 before commit", got)
	}

	// A custom ?ttl= is honored within the cap.
	rec = hfPostFile(t, hfh, "alice", "other.bin", hfSelf(), "presign=1&ttl=120")
	if rec.Code != http.StatusOK {
		t.Fatalf("presign ttl=120: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil {
		t.Fatal(err)
	}
	expiresAt, err = time.Parse(time.RFC3339, pr.ExpiresAt)
	if err != nil {
		t.Fatalf("expiresAt %q is not RFC3339: %v", pr.ExpiresAt, err)
	}
	if d := expiresAt.Sub(time.Now().UTC()); d < 110*time.Second || d > 130*time.Second {
		t.Fatalf("requested ttl = %v, want ~2m", d)
	}
}

func TestHumanFiles_PresignParamValidation(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)
	for _, q := range []string{
		"presign=1&ttl=abc",
		"presign=1&ttl=0",
		"presign=1&ttl=-5",
		"presign=1&ttl=999999", // above the 60m cap
		"presign=1&sha256=zzz",
		"presign=1&sha256=" + strings.Repeat("a", 63), // 63 hex chars
	} {
		rec := hfPostFile(t, hfh, "alice", "big.bin", hfSelf(), q)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("presign %q: got %d, want 400: %s", q, rec.Code, rec.Body.String())
		}
	}
	// A POST that is neither a presign nor a commit is a 404.
	if rec := hfPostFile(t, hfh, "alice", "big.bin", hfSelf(), ""); rec.Code != http.StatusNotFound {
		t.Fatalf("plain POST: got %d, want 404: %s", rec.Code, rec.Body.String())
	}
	// A trailing slash names a directory, not a file.
	if rec := hfPostFile(t, hfh, "alice", "dir/", hfSelf(), "presign=1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("dir presign: got %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestHumanFiles_PresignQuotaFull(t *testing.T) {
	hfh, _, _ := newHumanFilesRig(t)
	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, hfh, "alice", "full.txt", hfSelf(), "0123456789"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}
	// used == quota: no room left, so no URL is issued.
	rec := hfPostFile(t, hfh, "alice", "more.bin", hfSelf(), "presign=1")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("presign at quota: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "quota_exceeded" {
		t.Fatalf("code = %q, want quota_exceeded", coded.Code)
	}
}

func TestHumanFiles_PresignUnsupportedStore(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	hfh.oss = ossfake.NewNoPresign(store)
	rec := hfPostFile(t, hfh, "alice", "big.bin", hfSelf(), "presign=1")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("presign on non-presign store: got %d, want 500: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "presign_unsupported" {
		t.Fatalf("code = %q, want presign_unsupported", coded.Code)
	}
}

func TestHumanFiles_CommitNormalAndIdempotent(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()
	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":100}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	// Issue, then simulate the client's direct upload landing at the
	// staging key.
	pr := hfPresign(t, hfh, "alice", "big.bin", "presign=1")
	stageKey := hfStagingKey(t, &pr)
	if err := store.PutObject(ctx, stageKey, []byte(strings.Repeat("x", 40))); err != nil {
		t.Fatal(err)
	}
	// While the bytes sit in staging, the path is invisible: no object at
	// the final key and no charge.
	if _, err := store.StatMeta(ctx, "humans/alice/files/big.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no object may exist at the final path before commit: %v", err)
	}
	if got := hfGetLive(t, hfh, "alice", "big.bin"); got.Code != http.StatusNotFound {
		t.Fatalf("GET before commit: got %d, want 404", got.Code)
	}
	if got := hfGetUsed(t, hfh, "alice"); got != 0 {
		t.Fatalf("usedBytes before commit = %d, want 0", got)
	}
	rec := hfPostFile(t, hfh, "alice", "big.bin/commit", hfSelf(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("commit: %d %s", rec.Code, rec.Body.String())
	}
	var cr humanPresignCommitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &cr); err != nil {
		t.Fatal(err)
	}
	if cr.Path != "files/big.bin" || cr.Size != 40 || cr.ETag == "" {
		t.Fatalf("commit response = %+v", cr)
	}
	// The publish landed, is served by the ordinary GET, and the staging
	// object is cleaned up.
	if got := hfGetLive(t, hfh, "alice", "big.bin"); got.Code != http.StatusOK || got.Body.String() != strings.Repeat("x", 40) {
		t.Fatalf("GET after commit: %d %q", got.Code, got.Body.String())
	}
	if _, err := store.StatMeta(ctx, stageKey); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging object must be removed after commit: %v", err)
	}
	if got := hfGetUsed(t, hfh, "alice"); got != 40 {
		t.Fatalf("usedBytes after commit = %d, want 40", got)
	}
	// A repeated commit of the same version is a no-op: 200 again, and
	// the charge is not doubled.
	rec = hfPostFile(t, hfh, "alice", "big.bin/commit", hfSelf(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("repeat commit: %d %s", rec.Code, rec.Body.String())
	}
	if got := hfGetUsed(t, hfh, "alice"); got != 40 {
		t.Fatalf("usedBytes after repeat commit = %d, want 40", got)
	}
	// Pin the idempotent path itself, not just its accounting effect: the
	// repeat is audited as the idempotent action and the accounting action
	// appears exactly once (the ledger baseline alone would also keep the
	// charge flat, which is why this assertion exists).
	var commits, idempotent int
	for _, line := range auditEvents(t, store) {
		switch eventFields(t, line)["action"] {
		case "human_file_presign_commit":
			commits++
		case "human_file_presign_commit_idempotent":
			idempotent++
		}
	}
	if commits != 1 || idempotent != 1 {
		t.Fatalf("audit accounting=%d idempotent=%d, want 1 and 1", commits, idempotent)
	}
}

func TestHumanFiles_CommitSizeExceededStaysStaged(t *testing.T) {
	t.Setenv("HUMAN_FILE_PRESIGN_MAX_BYTES", "100")
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()

	pr := hfPresign(t, hfh, "alice", "big.bin", "presign=1")
	if pr.MaxBytes != 100 {
		t.Fatalf("maxBytes = %d, want 100 (env override)", pr.MaxBytes)
	}
	stageKey := hfStagingKey(t, &pr)
	// The direct upload lands over the limit.
	if err := store.PutObject(ctx, stageKey, []byte(strings.Repeat("y", 150))); err != nil {
		t.Fatal(err)
	}
	rec := hfPostFile(t, hfh, "alice", "big.bin/commit", hfSelf(), "")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("commit over-limit: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "size_exceeded" {
		t.Fatalf("code = %q, want size_exceeded", coded.Code)
	}
	// The rejection is invisible: the staged object is kept (it ages out
	// with the staging TTL), nothing lands at the final path, and nothing
	// is accounted.
	if _, err := store.StatMeta(ctx, stageKey); err != nil {
		t.Fatalf("staged object must survive a size rejection: %v", err)
	}
	if _, err := store.StatMeta(ctx, "humans/alice/files/big.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no object may land at the final path: %v", err)
	}
	if got := hfGetUsed(t, hfh, "alice"); got != 0 {
		t.Fatalf("usedBytes after rejection = %d, want 0", got)
	}
}

func TestHumanFiles_CommitObjectMissing(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()
	// No presign was ever issued: there is no session to commit.
	rec := hfPostFile(t, hfh, "alice", "ghost.bin/commit", hfSelf(), "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("commit without presign: got %d, want 404: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "object_missing" {
		t.Fatalf("code = %q, want object_missing", coded.Code)
	}
	// A presign was issued but the upload never landed.
	pr := hfPresign(t, hfh, "alice", "late.bin", "presign=1")
	stageKey := hfStagingKey(t, &pr)
	if _, err := store.StatMeta(ctx, stageKey); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging object must not exist before the upload: %v", err)
	}
	rec = hfPostFile(t, hfh, "alice", "late.bin/commit", hfSelf(), "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("commit before upload: got %d, want 404: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "object_missing" {
		t.Fatalf("code = %q, want object_missing", coded.Code)
	}
}

func TestHumanFiles_CommitQuotaExceeded(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()
	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":100}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	pr := hfPresign(t, hfh, "alice", "big.bin", "presign=1")
	stageKey := hfStagingKey(t, &pr)
	if err := store.PutObject(ctx, stageKey, []byte(strings.Repeat("z", 150))); err != nil {
		t.Fatal(err)
	}
	rec := hfPostFile(t, hfh, "alice", "big.bin/commit", hfSelf(), "")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("commit over quota: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "quota_exceeded" {
		t.Fatalf("code = %q, want quota_exceeded", coded.Code)
	}
	// A quota rejection is not a publish: nothing lands at the final path,
	// the staged object is kept (invisible, ages out with the staging TTL),
	// and the usage is unchanged.
	if _, err := store.StatMeta(ctx, "humans/alice/files/big.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no object may land at the final path: %v", err)
	}
	if got := hfGetLive(t, hfh, "alice", "big.bin"); got.Code != http.StatusNotFound {
		t.Fatalf("GET after rejection: got %d, want 404", got.Code)
	}
	if _, err := store.StatMeta(ctx, stageKey); err != nil {
		t.Fatalf("staged object must survive a quota rejection: %v", err)
	}
	if got := hfGetUsed(t, hfh, "alice"); got != 0 {
		t.Fatalf("usedBytes after rejection = %d, want 0", got)
	}
}

func TestHumanFiles_CommitDeltaAccounting(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()
	// Quota 100 with 10 bytes already used: a replacement with 95 bytes
	// must be gated on the delta (10 - 10 + 95 = 95 <= 100). Charging the
	// full new size (10 + 95 = 105 > 100) would wrongly reject it.
	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":100}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), "0123456789"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}
	pr := hfPresign(t, hfh, "alice", "a.txt", "presign=1")
	stageKey := hfStagingKey(t, &pr)
	if err := store.PutObject(ctx, stageKey, []byte(strings.Repeat("r", 95))); err != nil {
		t.Fatal(err)
	}
	// While the replacement sits in staging, the live version is served
	// byte-for-byte intact and the usage is unchanged.
	if got := hfGetLive(t, hfh, "alice", "a.txt"); got.Code != http.StatusOK || got.Body.String() != "0123456789" {
		t.Fatalf("live file while staged: %d %q", got.Code, got.Body.String())
	}
	if got := hfGetUsed(t, hfh, "alice"); got != 10 {
		t.Fatalf("usedBytes while staged = %d, want 10", got)
	}
	rec := hfPostFile(t, hfh, "alice", "a.txt/commit", hfSelf(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delta commit: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := hfGetUsed(t, hfh, "alice"); got != 95 {
		t.Fatalf("usedBytes after replacement = %d, want 95", got)
	}
	if got := hfGetLive(t, hfh, "alice", "a.txt"); got.Code != http.StatusOK || got.Body.String() != strings.Repeat("r", 95) {
		t.Fatalf("published file: %d %q", got.Code, got.Body.String())
	}
}

func TestHumanFiles_CommitChecksumVerification(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()
	content := []byte(strings.Repeat("c", 40))
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])

	pr := hfPresign(t, hfh, "alice", "bin.dat", "presign=1")
	stageKey := hfStagingKey(t, &pr)
	if err := store.PutObject(ctx, stageKey, content); err != nil {
		t.Fatal(err)
	}
	// A digest that does not match the staged bytes: 409; the bytes stay
	// staged (invisible) and nothing lands at the final path.
	rec := hfPostFile(t, hfh, "alice", "bin.dat/commit", hfSelf(), "sha256="+strings.Repeat("ab", 32))
	if rec.Code != http.StatusConflict {
		t.Fatalf("commit with bad digest: got %d, want 409: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "checksum_mismatch" {
		t.Fatalf("code = %q, want checksum_mismatch", coded.Code)
	}
	if _, err := store.StatMeta(ctx, stageKey); err != nil {
		t.Fatalf("staged object must survive a checksum rejection: %v", err)
	}
	if _, err := store.StatMeta(ctx, "humans/alice/files/bin.dat"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no object may land at the final path: %v", err)
	}
	// The matching digest publishes and books the charge. The rejected
	// commit left the session in flight, so the retry commits it.
	rec = hfPostFile(t, hfh, "alice", "bin.dat/commit", hfSelf(), "sha256="+digest)
	if rec.Code != http.StatusOK {
		t.Fatalf("commit with good digest: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := hfGetUsed(t, hfh, "alice"); got != 40 {
		t.Fatalf("usedBytes after commit = %d, want 40", got)
	}
}

// TestHumanFiles_PresignRejectedCommitKeepsLiveVersion is the maintainer's
// replacement control: a larger replacement of a live file is staged, the
// commit is rejected by the quota, and the live version must come back
// byte-for-byte intact — while the staged bytes stay invisible to GET and
// list.
func TestHumanFiles_PresignRejectedCommitKeepsLiveVersion(t *testing.T) {
	hfh, store, _ := newHumanFilesRig(t)
	ctx := context.Background()
	// Quota 10 with 9 bytes used: the presign pre-check still passes (the
	// area is not yet full), but the 12-byte replacement would bring usage
	// to 12 > 10, so the commit's quota gate rejects it.
	if rec := hfPutQuota(t, hfh, "alice", hfAdmin(), `{"quotaBytes":10}`); rec.Code != http.StatusOK {
		t.Fatalf("set quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, hfh, "alice", "a.txt", hfSelf(), "012345678"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}
	pr := hfPresign(t, hfh, "alice", "a.txt", "presign=1")
	stageKey := hfStagingKey(t, &pr)
	// A 12-byte replacement staged: old 9, new 12, quota 10 -> rejected.
	if err := store.PutObject(ctx, stageKey, []byte(strings.Repeat("r", 12))); err != nil {
		t.Fatal(err)
	}
	rec := hfPostFile(t, hfh, "alice", "a.txt/commit", hfSelf(), "")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("commit: got %d, want 413: %s", rec.Code, rec.Body.String())
	}
	var coded humanFileCodedError
	if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
		t.Fatal(err)
	}
	if coded.Code != "quota_exceeded" {
		t.Fatalf("code = %q, want quota_exceeded", coded.Code)
	}
	// The live version is served byte-for-byte intact...
	if got := hfGetLive(t, hfh, "alice", "a.txt"); got.Code != http.StatusOK || got.Body.String() != "012345678" {
		t.Fatalf("live file after rejection: %d %q", got.Code, got.Body.String())
	}
	// ...the listing still shows only the live entry (the staging object
	// is not a files/ entry), and the usage is unchanged.
	list := httptest.NewRecorder()
	hfh.getFile(list, hfReq(t, http.MethodGet, "alice", "", hfSelf(), nil))
	if list.Code != http.StatusOK {
		t.Fatalf("list: %d %s", list.Code, list.Body.String())
	}
	var lr humanFileListResponse
	if err := json.Unmarshal(list.Body.Bytes(), &lr); err != nil {
		t.Fatal(err)
	}
	if len(lr.Entries) != 1 || lr.Entries[0].Name != "a.txt" || lr.Entries[0].Size != 9 {
		t.Fatalf("listing after rejection = %+v, want only a.txt (9)", lr.Entries)
	}
	if got := hfGetUsed(t, hfh, "alice"); got != 9 {
		t.Fatalf("usedBytes after rejection = %d, want 9", got)
	}
	// The staged bytes themselves remain reachable only at the staging
	// key, outside the file API.
	if data, err := store.GetObject(ctx, stageKey); err != nil || string(data) != strings.Repeat("r", 12) {
		t.Fatalf("staged object after rejection: %v %q", err, data)
	}
}

// stallCommitPublishOSS is a pass-through storage client that blocks the
// first PutObject for one key until the test releases it. The commit
// handler makes that call when it publishes the staged bytes — after it
// has taken the per-path lease, re-checked the session, and reserved the
// quota — so the blocked window is exactly the lease hold that a
// concurrent PUT or DELETE on the same path must observe as file_busy.
type stallCommitPublishOSS struct {
	inner   oss.StorageClient
	key     string
	entered chan struct{}
	release chan struct{}
	armed   bool
}

var _ oss.StorageClient = (*stallCommitPublishOSS)(nil)

func (s *stallCommitPublishOSS) PutObject(ctx context.Context, key string, data []byte) error {
	if s.armed && key == s.key {
		s.armed = false
		close(s.entered)
		<-s.release
	}
	return s.inner.PutObject(ctx, key, data)
}

func (s *stallCommitPublishOSS) PresignUpload(ctx context.Context, key string, maxBytes int64, contentType, sha256Hex string, ttl time.Duration) (string, string, map[string]string, error) {
	return s.inner.(oss.PresignUploader).PresignUpload(ctx, key, maxBytes, contentType, sha256Hex, ttl)
}

func (s *stallCommitPublishOSS) PutObjectIfMatchStrict(ctx context.Context, key string, data []byte, matchETag string) error {
	return strictPut(ctx, s.inner, key, data, matchETag)
}

func (s *stallCommitPublishOSS) ListObjectsDetailed(ctx context.Context, prefix string) ([]oss.ObjectInfo, error) {
	return s.inner.ListObjectsDetailed(ctx, prefix)
}

func (s *stallCommitPublishOSS) ListObjectsRecursive(ctx context.Context, prefix, startAfter string, limit int) ([]oss.ObjectInfo, string, error) {
	return s.inner.ListObjectsRecursive(ctx, prefix, startAfter, limit)
}

func (s *stallCommitPublishOSS) PutObjectIfMatch(ctx context.Context, key string, data []byte, matchETag string) error {
	return s.inner.PutObjectIfMatch(ctx, key, data, matchETag)
}

func (s *stallCommitPublishOSS) PutObjectIfMatchWithType(ctx context.Context, key string, data []byte, contentType, matchETag string) error {
	return s.inner.PutObjectIfMatchWithType(ctx, key, data, contentType, matchETag)
}

func (s *stallCommitPublishOSS) PutObjectIfAbsent(ctx context.Context, key string, data []byte) error {
	return s.inner.PutObjectIfAbsent(ctx, key, data)
}

func (s *stallCommitPublishOSS) PutFile(ctx context.Context, localPath, key string) error {
	return s.inner.PutFile(ctx, localPath, key)
}

func (s *stallCommitPublishOSS) GetObject(ctx context.Context, key string) ([]byte, error) {
	return s.inner.GetObject(ctx, key)
}

func (s *stallCommitPublishOSS) Stat(ctx context.Context, key string) error {
	return s.inner.Stat(ctx, key)
}

func (s *stallCommitPublishOSS) StatMeta(ctx context.Context, key string) (oss.ObjectMeta, error) {
	return s.inner.StatMeta(ctx, key)
}

func (s *stallCommitPublishOSS) DeleteObject(ctx context.Context, key string) error {
	return s.inner.DeleteObject(ctx, key)
}

func (s *stallCommitPublishOSS) Mirror(ctx context.Context, src, dst string, opts oss.MirrorOptions) error {
	return s.inner.Mirror(ctx, src, dst, opts)
}

func (s *stallCommitPublishOSS) ListObjects(ctx context.Context, prefix string) ([]string, error) {
	return s.inner.ListObjects(ctx, prefix)
}

func (s *stallCommitPublishOSS) DeletePrefix(ctx context.Context, prefix string) error {
	return s.inner.DeletePrefix(ctx, prefix)
}

// TestHumanFiles_PresignCommitPublishVsConcurrentMutation is the
// maintainer's concurrency control: a commit paused between taking the
// per-path lease and publishing the staged bytes. A concurrent in-API PUT
// and DELETE on the same path must each be rejected with file_busy while
// the publish is held — neither may half-write or delete the live file —
// and the terminal state after the release is the published bytes, with
// no stray trash entry and the delta-charged usage.
func TestHumanFiles_PresignCommitPublishVsConcurrentMutation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, h *humanFilesHandler) *httptest.ResponseRecorder
	}{
		{"concurrent PUT", func(t *testing.T, h *humanFilesHandler) *httptest.ResponseRecorder {
			t.Helper()
			return hfPutFile(t, h, "alice", "race.bin", hfSelf(), "newer-content")
		}},
		{"concurrent DELETE", func(t *testing.T, h *humanFilesHandler) *httptest.ResponseRecorder {
			t.Helper()
			rec := httptest.NewRecorder()
			h.deleteFile(rec, hfReq(t, http.MethodDelete, "alice", "race.bin", hfSelf(), nil))
			return rec
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := ossfake.NewMemory()
			stalled := &stallCommitPublishOSS{
				inner:   base,
				key:     "humans/alice/files/race.bin",
				entered: make(chan struct{}),
				release: make(chan struct{}),
			}
			_, _, k8s := newHumanFilesRig(t)
			h := NewHumanFilesHandler(k8s, "default", stalled, audit.NewClient(base))
			ctx := context.Background()

			if rec := hfPutQuota(t, h, "alice", hfAdmin(), `{"quotaBytes":100}`); rec.Code != http.StatusOK {
				t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
			}
			if rec := hfPutFile(t, h, "alice", "race.bin", hfSelf(), "0123456789"); rec.Code != http.StatusOK {
				t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
			}
			pr := hfPresign(t, h, "alice", "race.bin", "presign=1")
			stageKey := hfStagingKey(t, &pr)
			if err := base.PutObject(ctx, stageKey, []byte(strings.Repeat("n", 20))); err != nil {
				t.Fatal(err)
			}

			// Start the commit: it stops once it has the lease and is
			// about to publish the staged bytes.
			stalled.armed = true
			type commitResult struct {
				code int
				body string
			}
			commit := make(chan commitResult, 1)
			go func() {
				rec := httptest.NewRecorder()
				h.postFile(rec, hfReq(t, http.MethodPost, "alice", "race.bin/commit", hfSelf(), nil))
				commit <- commitResult{rec.Code, rec.Body.String()}
			}()
			select {
			case <-stalled.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("commit never reached the publish write")
			}

			// While the commit holds the lease mid-publish, the concurrent
			// mutation must be rejected instead of applied.
			rec := tc.mutate(t, h)
			if rec.Code != http.StatusConflict {
				t.Fatalf("mutation in the window: got %d, want 409: %s", rec.Code, rec.Body.String())
			}
			var coded humanFileCodedError
			if err := json.Unmarshal(rec.Body.Bytes(), &coded); err != nil {
				t.Fatal(err)
			}
			if coded.Code != "file_busy" {
				t.Fatalf("mutation code = %q, want file_busy", coded.Code)
			}
			// The live file is still the old bytes, and nothing was
			// archived to the trash.
			if got := hfGetLive(t, h, "alice", "race.bin"); got.Code != http.StatusOK || got.Body.String() != "0123456789" {
				t.Fatalf("live file in the window: %d %q", got.Code, got.Body.String())
			}
			if ids := hfTrashIDs(t, base, "alice"); len(ids) != 0 {
				t.Fatalf("trash in the window = %v, want empty", ids)
			}

			close(stalled.release)
			select {
			case res := <-commit:
				if res.code != http.StatusOK {
					t.Fatalf("commit: got %d, want 200: %s", res.code, res.body)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("commit did not finish after release")
			}

			// Terminal state: the staged bytes are live, the seed bytes
			// are gone, the usage is the new size (delta against the
			// 10-byte seed), and the staging object is cleaned up.
			if got := hfGetLive(t, h, "alice", "race.bin"); got.Code != http.StatusOK || got.Body.String() != strings.Repeat("n", 20) {
				t.Fatalf("published file: %d %q", got.Code, got.Body.String())
			}
			if got := hfGetUsed(t, h, "alice"); got != 20 {
				t.Fatalf("usedBytes = %d, want 20", got)
			}
			if _, err := base.StatMeta(ctx, stageKey); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staging object must be removed after commit: %v", err)
			}
			if ids := hfTrashIDs(t, base, "alice"); len(ids) != 0 {
				t.Fatalf("terminal trash = %v, want empty", ids)
			}
		})
	}
}

// TestHumanFiles_PresignCommitKeepsNewerSession is the maintainer's overlap
// regression: pause commit A before it publishes, issue and upload B to the
// same path, then finish A. The settlement must advance the Committed
// baseline without erasing B's session — otherwise B's commit is answered as
// an A retry (200) while GET keeps serving A's bytes.
func TestHumanFiles_PresignCommitKeepsNewerSession(t *testing.T) {
	base := ossfake.NewMemory()
	stalled := &stallCommitPublishOSS{
		inner:   base,
		key:     "humans/alice/files/race.bin",
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	_, _, k8s := newHumanFilesRig(t)
	h := NewHumanFilesHandler(k8s, "default", stalled, audit.NewClient(base))
	ctx := context.Background()

	if rec := hfPutQuota(t, h, "alice", hfAdmin(), `{"quotaBytes":1000}`); rec.Code != http.StatusOK {
		t.Fatalf("put quota: %d %s", rec.Code, rec.Body.String())
	}
	if rec := hfPutFile(t, h, "alice", "race.bin", hfSelf(), "old"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}

	// Session A: sign, stage its bytes.
	prA := hfPresign(t, h, "alice", "race.bin", "presign=1")
	stageA := hfStagingKey(t, &prA)
	if err := base.PutObject(ctx, stageA, []byte("content-from-A")); err != nil {
		t.Fatal(err)
	}

	stalled.armed = true
	type commitResult struct {
		code int
		body humanPresignCommitResponse
	}
	commitA := make(chan commitResult, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.postFile(rec, hfReq(t, http.MethodPost, "alice", "race.bin/commit", hfSelf(), nil))
		var body humanPresignCommitResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		commitA <- commitResult{rec.Code, body}
	}()
	select {
	case <-stalled.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("commit A never reached the publish write")
	}

	// While A holds the lease mid-publish, the client signs and uploads B to
	// the same path: the newer session must survive A's settlement.
	prB := hfPresign(t, h, "alice", "race.bin", "presign=1")
	stageB := hfStagingKey(t, &prB)
	if stageA == stageB {
		t.Fatalf("the second presign reused A's staging key %q", stageA)
	}
	if err := base.PutObject(ctx, stageB, []byte("content-from-B")); err != nil {
		t.Fatal(err)
	}
	close(stalled.release)

	resA := <-commitA
	if resA.code != http.StatusOK {
		t.Fatalf("commit A: %d", resA.code)
	}

	state, _, err := h.readPresignCommitState(ctx, "alice")
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	entry := state.Commits["race.bin"]
	if entry.Session == "" {
		t.Fatal("settlement erased the newer (B) session")
	}
	if entry.Session == "" || entry.Committed != resA.body.ETag {
		t.Fatalf("settled entry = %+v, want the B session with A's etag as the committed baseline", entry)
	}

	// B's commit must publish B, not be answered as an A retry.
	recB := httptest.NewRecorder()
	h.postFile(recB, hfReq(t, http.MethodPost, "alice", "race.bin/commit", hfSelf(), nil))
	if recB.Code != http.StatusOK {
		t.Fatalf("commit B: %d %s", recB.Code, recB.Body.String())
	}
	live := hfGetLive(t, h, "alice", "race.bin")
	if live.Code != http.StatusOK || live.Body.String() != "content-from-B" {
		t.Fatalf("live file = %d %q, want B's content", live.Code, live.Body.String())
	}
}

// --- Recursive flat listing (P4a PR-A) ----------------------------------------

// hfRecursiveReq builds a request against the files root (the exact
// GET .../files route) with a query string, mirroring hfTrashReq.
func hfRecursiveReq(t *testing.T, name string, caller *authpkg.CallerIdentity, query string) *http.Request {
	t.Helper()
	req := hfReq(t, http.MethodGet, name, "", caller, nil)
	if query != "" {
		req.URL.RawQuery = query
	}
	return req
}

// seedRecursiveArea fills alice's area with a multi-level tree plus every
// shape a flat listing must hide: a .keep marker, a tombstone, a
// legitimate empty file, and out-of-band reserved-prefix objects.
func seedRecursiveArea(t *testing.T, h *humanFilesHandler, store *ossfake.Memory) {
	t.Helper()
	ctx := context.Background()
	for _, put := range []struct{ path, content string }{
		{"a.txt", "hello"},               // 5 bytes
		{"docs/b.txt", "world!"},         // 6
		{"docs/nested/c.txt", "x"},       // 1
		{"x/y/z/deep.txt", "0123456789"}, // 10, four levels deep
		{"empty.txt", ""},                // 0, a legitimate empty file
	} {
		if rec := hfPutFile(t, h, "alice", put.path, hfAdmin(), put.content); rec.Code != http.StatusOK {
			t.Fatalf("seed %s: %d %s", put.path, rec.Code, rec.Body.String())
		}
	}
	// gone.txt is soft-deleted: it becomes a zero-byte tombstone.
	if rec := hfPutFile(t, h, "alice", "gone.txt", hfAdmin(), "doomed"); rec.Code != http.StatusOK {
		t.Fatalf("seed gone: %d", rec.Code)
	}
	del := httptest.NewRecorder()
	h.deleteFile(del, hfReq(t, http.MethodDelete, "alice", "gone.txt", hfAdmin(), nil))
	if del.Code != http.StatusOK {
		t.Fatalf("delete gone: %d %s", del.Code, del.Body.String())
	}
	// Out-of-band shapes the files API cannot create; the flat listing
	// must filter them the way validateHumanFilePath rejects them.
	for _, key := range []string{
		"humans/alice/files/.keep",
		"humans/alice/files/docs/.keep",
		"humans/alice/files/docs/nested/.keep",
		"humans/alice/files/.sync/state.json",
		"humans/alice/files/.control/quota.json",
		"humans/alice/files/.trash/rogue.txt",
	} {
		if err := store.PutObject(ctx, key, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
}

// TestHumanFiles_RecursiveListFlatAndSorted walks the seeded area in one
// page and checks the contract: every file at every depth in one sorted
// flat stream, sizes and ETags straight from the listing, "files/"-
// addressed paths, and none of the hidden shapes (.keep, .sync/.control/
// .trash, the tombstone) leaking through.
func TestHumanFiles_RecursiveListFlatAndSorted(t *testing.T) {
	h, store, _ := newHumanFilesRig(t)
	seedRecursiveArea(t, h, store)

	before := store.StatMetaCalls.Load()
	rec := httptest.NewRecorder()
	h.listFiles(rec, hfRecursiveReq(t, "alice", hfSelf(), "recursive=1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("recursive list: %d %s", rec.Code, rec.Body.String())
	}
	var resp humanFileRecursiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []struct {
		path string
		size int64
		etag string
	}{
		{"files/a.txt", 5, md5Hex([]byte("hello"))},
		{"files/docs/b.txt", 6, md5Hex([]byte("world!"))},
		{"files/docs/nested/c.txt", 1, md5Hex([]byte("x"))},
		{"files/empty.txt", 0, md5Hex(nil)},
		{"files/x/y/z/deep.txt", 10, md5Hex([]byte("0123456789"))},
	}
	if len(resp.Entries) != len(want) {
		t.Fatalf("entries = %+v, want %d entries (hidden shapes leaked?)", resp.Entries, len(want))
	}
	for i, w := range want {
		e := resp.Entries[i]
		if e.Path != w.path {
			t.Fatalf("entries[%d].Path = %q, want %q (sorted flat order): %+v", i, e.Path, w.path, resp.Entries)
		}
		if e.Size != w.size {
			t.Fatalf("entries[%d].Size = %d, want %d", i, e.Size, w.size)
		}
		if e.ETag != w.etag {
			t.Fatalf("entries[%d].ETag = %q, want %q", i, e.ETag, w.etag)
		}
	}
	if resp.NextKey != nil {
		t.Fatalf("NextKey = %q, want nil (single page)", *resp.NextKey)
	}
	// T3: only the zero-byte entries took a stat — the tombstone
	// (excluded) and the legitimate empty file (kept).
	if stats := store.StatMetaCalls.Load() - before; stats != 2 {
		t.Fatalf("StatMeta calls during the list = %d, want 2 (zero-byte entries only)", stats)
	}
}

// TestHumanFiles_RecursiveListCursorPagination walks the seeded area with
// limit=2 and checks the cursor contract: NextKey is the last full key of
// the page, passing it back as ?cursor= keeps the walk contiguous (the
// union is the full sorted flat list, no key twice, none skipped), and
// NextKey is nil only when the walk is exhausted. Page sizes are bounded
// by limit, not equal to it: the store pages raw keys, so hidden objects
// (tombstones, .keep, the reserved prefixes) consume page slots and can
// shrink a page to zero entries.
func TestHumanFiles_RecursiveListCursorPagination(t *testing.T) {
	h, store, _ := newHumanFilesRig(t)
	seedRecursiveArea(t, h, store)

	var all []humanFileRecursiveEntry
	seen := map[string]bool{}
	cursor := ""
	for page := 0; page < 20; page++ {
		q := "recursive=1&limit=2"
		if cursor != "" {
			q += "&cursor=" + url.QueryEscape(cursor)
		}
		rec := httptest.NewRecorder()
		h.listFiles(rec, hfRecursiveReq(t, "alice", hfSelf(), q))
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d: %d %s", page, rec.Code, rec.Body.String())
		}
		var resp humanFileRecursiveResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("page %d decode: %v", page, err)
		}
		if len(resp.Entries) > 2 {
			t.Fatalf("page %d: %d entries, want at most limit 2: %+v", page, len(resp.Entries), resp.Entries)
		}
		for _, e := range resp.Entries {
			if seen[e.Path] {
				t.Fatalf("path %q appeared on two pages (cursor gap or overlap)", e.Path)
			}
			seen[e.Path] = true
			all = append(all, e)
		}
		if resp.NextKey == nil {
			break
		}
		if !strings.HasPrefix(*resp.NextKey, "humans/alice/files/") {
			t.Fatalf("page %d: cursor %q is not a full key under the area", page, *resp.NextKey)
		}
		cursor = *resp.NextKey
	}
	want := []string{
		"files/a.txt", "files/docs/b.txt", "files/docs/nested/c.txt",
		"files/empty.txt", "files/x/y/z/deep.txt",
	}
	if len(all) != len(want) {
		t.Fatalf("walk collected %d entries, want %d: %+v", len(all), len(want), all)
	}
	for i, w := range want {
		if all[i].Path != w {
			t.Fatalf("walk order = %+v, entry %d is %q, want %q (pages must stay in global key order)", all, i, all[i].Path, w)
		}
	}
}

// TestHumanFiles_RecursiveListLimitBounds pins the limit parameter's
// bounds: the unit table for the clamp plus the handler-level outcome of
// an over-cap limit (clamped, not rejected).
func TestHumanFiles_RecursiveListLimitBounds(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"", 1000, true},
		{"1", 1, true},
		{"1000", 1000, true},
		{"10000", 10000, true},
		{"10001", 10000, true},
		{"999999", 10000, true},
		{"0", 0, false},
		{"-1", 0, false},
		{"abc", 0, false},
	} {
		n, err := clampHumanFileListLimit(tc.in)
		if (err == nil) != tc.ok {
			t.Fatalf("clamp(%q) err = %v, want ok=%v", tc.in, err, tc.ok)
		}
		if tc.ok && n != tc.want {
			t.Fatalf("clamp(%q) = %d, want %d", tc.in, n, tc.want)
		}
	}

	// Handler level: an over-cap limit is clamped, not 400.
	h, store, _ := newHumanFilesRig(t)
	seedRecursiveArea(t, h, store)
	rec := httptest.NewRecorder()
	h.listFiles(rec, hfRecursiveReq(t, "alice", hfSelf(), "recursive=1&limit=999999"))
	if rec.Code != http.StatusOK {
		t.Fatalf("limit=999999: got %d, want 200 (clamped to 10000): %s", rec.Code, rec.Body.String())
	}
	var resp humanFileRecursiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Entries) != 5 || resp.NextKey != nil {
		t.Fatalf("clamped walk = %d entries, nextKey=%v, want all 5 and nil", len(resp.Entries), resp.NextKey)
	}
}

// TestHumanFiles_RecursiveListTombstoneExcluded checks the soft-delete
// contract from the flat view: a deleted path is absent while a
// legitimate empty file at the same size stays.
func TestHumanFiles_RecursiveListTombstoneExcluded(t *testing.T) {
	h, _, _ := newHumanFilesRig(t)
	if rec := hfPutFile(t, h, "alice", "gone.txt", hfSelf(), "doomed"); rec.Code != http.StatusOK {
		t.Fatalf("put: %d", rec.Code)
	}
	if rec := hfPutFile(t, h, "alice", "empty.txt", hfSelf(), ""); rec.Code != http.StatusOK {
		t.Fatalf("put empty: %d", rec.Code)
	}
	del := httptest.NewRecorder()
	h.deleteFile(del, hfReq(t, http.MethodDelete, "alice", "gone.txt", hfSelf(), nil))
	if del.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", del.Code, del.Body.String())
	}

	rec := httptest.NewRecorder()
	h.listFiles(rec, hfRecursiveReq(t, "alice", hfSelf(), "recursive=1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("recursive list: %d %s", rec.Code, rec.Body.String())
	}
	var resp humanFileRecursiveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(resp.Entries))
	for _, e := range resp.Entries {
		paths = append(paths, e.Path)
	}
	if len(paths) != 1 || paths[0] != "files/empty.txt" {
		t.Fatalf("entries = %v, want only files/empty.txt (the tombstone must be absent)", paths)
	}
}

// TestHumanFiles_RecursiveListPermissions reuses the P2 matrix on the new
// route: non-access callers get the same 404 as a non-existent human,
// area-access callers get 200.
func TestHumanFiles_RecursiveListPermissions(t *testing.T) {
	h, _, _ := newHumanFilesRig(t)
	if rec := hfPutFile(t, h, "alice", "a.txt", hfSelf(), "secret"); rec.Code != http.StatusOK {
		t.Fatalf("seed: %d", rec.Code)
	}

	for _, tc := range []struct {
		name   string
		caller *authpkg.CallerIdentity
	}{
		{"another human", hfBob()},
		{"human with username mismatch", hfCaller(authpkg.RoleHuman, "carol")},
		{"team leader", hfLeader()},
		{"worker", hfWorker()},
		{"unauthenticated (no identity in context)", nil},
	} {
		rec := httptest.NewRecorder()
		h.listFiles(rec, hfRecursiveReq(t, "alice", tc.caller, "recursive=1"))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: got %d, want 404: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Existence probing: bob's response must be identical to the response
	// for a non-existent human.
	r1 := httptest.NewRecorder()
	h.listFiles(r1, hfRecursiveReq(t, "alice", hfBob(), "recursive=1"))
	r2 := httptest.NewRecorder()
	h.listFiles(r2, hfRecursiveReq(t, "ghost", hfBob(), "recursive=1"))
	if r1.Code != r2.Code || r1.Body.String() != r2.Body.String() {
		t.Fatalf("probe leak: existing=%d %q vs missing=%d %q",
			r1.Code, r1.Body.String(), r2.Code, r2.Body.String())
	}

	for _, caller := range []*authpkg.CallerIdentity{hfSelf(), hfAdmin(), hfManager()} {
		rec := httptest.NewRecorder()
		h.listFiles(rec, hfRecursiveReq(t, "alice", caller, "recursive=1"))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got %d, want 200: %s", caller.Username, rec.Code, rec.Body.String())
		}
	}
}

// TestHumanFiles_ListNoPerFileStat is the mutation gate for the list-size
// refactor: a one-level listing must take no stat for files whose size the
// listing already carries — only the zero-byte entries (the tombstone
// check) may stat. Restoring the per-file stat must turn this test red.
func TestHumanFiles_ListNoPerFileStat(t *testing.T) {
	h, store, _ := newHumanFilesRig(t)
	for _, put := range []struct{ path, content string }{
		{"a.txt", "hello"},       // 5
		{"docs/b.txt", "world!"}, // 6, one level down
		{"sub/x.txt", "y"},       // 1, one level down
		{"empty.txt", ""},        // 0 → the only stat-eligible entry
	} {
		if rec := hfPutFile(t, h, "alice", put.path, hfAdmin(), put.content); rec.Code != http.StatusOK {
			t.Fatalf("seed %s: %d %s", put.path, rec.Code, rec.Body.String())
		}
	}

	before := store.StatMetaCalls.Load()
	rec := httptest.NewRecorder()
	h.getFile(rec, hfReq(t, http.MethodGet, "alice", "", hfSelf(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list root: %d %s", rec.Code, rec.Body.String())
	}
	var root humanFileListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &root); err != nil {
		t.Fatalf("decode: %v", err)
	}
	sizes := map[string]int64{}
	for _, e := range root.Entries {
		sizes[e.Name] = e.Size
	}
	// The sizes must still be exact (a.txt 5, empty.txt 0) — the
	// listing carried them; only empty.txt (zero-byte, tombstone check)
	// took a stat.
	if sizes["a.txt"] != 5 || sizes["empty.txt"] != 0 || sizes["docs"] != 0 {
		t.Fatalf("entry sizes = %v, want a.txt 5 / empty.txt 0 / docs 0", sizes)
	}
	if stats := store.StatMetaCalls.Load() - before; stats != 1 {
		t.Fatalf("StatMeta calls during the list = %d, want 1 (only the zero-byte entry)", stats)
	}
}

func TestFileBrowserMutations(t *testing.T) {
	h, _, k := newHumanFilesRig(t)
	if err := k.Create(context.Background(), &v1beta1.Team{ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"}}); err != nil {
		t.Fatal(err)
	}
	for _, team := range []bool{false, true} {
		name := "alice"
		if team {
			name = "alpha"
		}
		run := func(method, digest string, caller *authpkg.CallerIdentity) int {
			req := hfReq(t, method, name, "dir/file.txt", caller, strings.NewReader("v1"))
			req.Header.Set("If-None-Match", "*")
			req.Header.Set("X-File-SHA256", digest)
			rec := httptest.NewRecorder()
			if team {
				h.mutateTeamFile(rec, req)
			} else if method == "PUT" {
				h.putFile(rec, req)
			} else {
				h.deleteFile(rec, req)
			}
			return rec.Code
		}
		if team && run("PUT", "", hfSelf()) != 403 {
			t.Fatal("non-admin write")
		}
		if status := run("PUT", "", hfAdmin()); status/100 != 2 {
			t.Fatal(team, status)
		}
		if run("PUT", "", hfAdmin()) != 412 || run("DELETE", "wrong", hfAdmin()) != 412 {
			t.Fatal("missing version guard", team)
		}
		if status := run("DELETE", fmt.Sprintf("%x", sha256.Sum256([]byte("v1"))), hfAdmin()); status/100 != 2 {
			t.Fatal(team, status)
		}
	}
	live, err := h.hasLiveChild(context.Background(), humanFilesPrefix("alice")+"dir/")
	if err != nil || live {
		t.Fatal(live, err)
	}
	hfPutFile(t, h, "alice", "dir/.keep", hfSelf(), "")
	live, err = h.hasLiveChild(context.Background(), humanFilesPrefix("alice")+"dir/")
	if err != nil || !live {
		t.Fatal(live, err)
	}
}

func TestDeleteEmptyDirectoryMarker(t *testing.T) {
	const dir = "资料/p p t/"
	for _, child := range []string{"", "a.txt", "empty.txt", "nested/.keep", "deleted.txt", ".keep"} {
		t.Run("child-"+child, func(t *testing.T) {
			h, store, _ := newHumanFilesRig(t)
			put := func(name, data string) {
				t.Helper()
				if res := hfPutFile(t, h, "alice", dir+name, hfSelf(), data); res.Code >= 300 {
					t.Fatal(res.Body.String())
				}
			}
			remove := func(name string, directory bool) *httptest.ResponseRecorder {
				req := hfReq(t, http.MethodDelete, "alice", dir+name, hfSelf(), nil)
				if directory {
					req.URL.RawQuery = "emptyDirectory=1"
				}
				rec := httptest.NewRecorder()
				h.deleteFile(rec, req)
				return rec
			}
			put(".keep", "")
			if child != "" {
				data := "content"
				if child == "empty.txt" || child == "nested/.keep" {
					data = ""
				}
				put(child, data)
				if child == "deleted.txt" && remove(child, false).Code != 200 {
					t.Fatal("delete child")
				}
			}
			res := remove(".keep", true)
			if child == "" || child == "deleted.txt" {
				if res.Code != 200 || !strings.Contains(res.Body.String(), "trashId") {
					t.Fatal(res.Code, res.Body.String())
				}
				if live, err := h.hasLiveChild(t.Context(), humanFilesPrefix("alice")+dir); err != nil || live {
					t.Fatal(live, err)
				}
			} else {
				if res.Code != 409 {
					t.Fatal(res.Code, res.Body.String())
				}
				for _, name := range []string{child, ".keep"} {
					meta, err := store.StatMeta(t.Context(), humanFilesPrefix("alice")+dir+name)
					if err != nil || isHumanFileTombstone(meta) {
						t.Fatal(name, err)
					}
				}
			}
		})
	}
}
