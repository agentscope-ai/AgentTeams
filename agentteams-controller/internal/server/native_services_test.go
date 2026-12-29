package server

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestNativeSharedFiles(t *testing.T) {
	h, store, k := newHumanFilesRig(t)
	team := &v1.Team{ObjectMeta: metav1.ObjectMeta{Name: "blue", Namespace: "default"}, Spec: v1.TeamSpec{TeamName: "Blue Team", HumanMembers: []v1.TeamMemberSpec{{Name: "alice"}}}}
	if err := k.Create(t.Context(), team); err != nil {
		t.Fatal(err)
	}
	a := hfSelf()
	a.MatrixUserID = "@alice:s"
	a.Teams = []string{"blue"}
	a.HumanPermissionLevel = 2
	call := func(actor *auth.CallerIdentity, method, query string, code int) string {
		t.Helper()
		var b bytes.Buffer
		form := multipart.NewWriter(&b)
		part, err := form.CreateFormFile("file", "报告.txt")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(part, "hello")
		_ = form.Close()
		r := hfReq(t, method, "alice", "", actor, &b)
		r.URL.RawQuery = "team=blue&" + query
		r.Header.Set("Content-Type", form.FormDataContentType())
		w := httptest.NewRecorder()
		h.sharedFiles(w, r)
		if w.Code != code {
			t.Fatalf("%s %s got %d: %s", method, query, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	call(nil, "GET", "", 403)
	call(hfWorker(), "GET", "", 403)
	bob := hfBob()
	bob.MatrixUserID = "@bob:s"
	call(bob, "GET", "", 403)
	bob.Teams = []string{"blue"}
	call(bob, "POST", "prefix=聊天附件/", 403)
	call(a, "POST", "prefix=tasks/", 403)
	for _, query := range []string{"key=../x", "key=sub/.ssh/id", "prefix=credentials/", "key=x&prefix=y", "key=/other", "key=x%5Cz"} {
		call(a, "GET", query, 400)
	}
	for _, dir := range []string{"聊天附件", "任务文件"} {
		var result struct{ Key string }
		if err := json.Unmarshal([]byte(call(a, "POST", "prefix="+dir+"/", 200)), &result); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(result.Key, dir+"/") || !strings.HasSuffix(result.Key, "-报告.txt") {
			t.Fatal(result)
		}
		if got := call(a, "GET", "key="+url.QueryEscape(result.Key), 200); got != "hello" {
			t.Fatal(got)
		}
		if err := store.PutObject(t.Context(), "teams/Blue Team/shared/"+dir+"/worker.token", []byte("hidden")); err != nil {
			t.Fatal(err)
		}
		got := call(a, "GET", "prefix="+dir, 200)
		if !strings.Contains(got, result.Key) || strings.Contains(got, "worker.token") {
			t.Fatal(got)
		}
	}
	got := call(a, "GET", "", 200)
	if !strings.Contains(got, "teams/Blue Team/shared/") || strings.Count(got, `"isPrefix":true`) != 2 {
		t.Fatal(got)
	}
}

func TestNativeSpeech(t *testing.T) {
	t.Setenv("AGENTTEAMS_SPEECH_DASHSCOPE_API_KEY", "")
	h := newSpeechHandler()
	a := hfSelf()
	a.MatrixUserID = "@alice:s"
	a.HumanPermissionLevel = 2
	call := func(actor *auth.CallerIdentity, method string, b []byte, code int) string {
		t.Helper()
		r := hfReq(t, method, "alice", "", actor, bytes.NewReader(b))
		r.Header.Set("Content-Type", "audio/wav")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("expected %d, got %d: %s", code, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	call(hfWorker(), "POST", nil, 403)
	if !strings.Contains(call(a, "GET", nil, 200), "false") {
		t.Fatal("expected disabled")
	}
	call(a, "POST", nil, 503)
	h.key = "server-test-key"
	a.HumanPermissionLevel = 3
	call(a, "POST", nil, 403)
	a.HumanPermissionLevel = 2
	call(a, "POST", []byte("bad"), 400)
	call(a, "POST", make([]byte, 1920045), 413)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer server-test-key" || !bytes.Contains(b, []byte("data:audio/wav;base64,")) {
			t.Error("wrong ASR request")
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":" hello "}}]}`)
	}))
	defer upstream.Close()
	h.endpoint = upstream.URL
	wav := make([]byte, 46)
	copy(wav, "RIFF")
	copy(wav[8:], "WAVEfmt ")
	copy(wav[36:], "data")
	for offset, v := range map[int]uint32{4: 38, 16: 16, 20: 65537, 24: 16000, 28: 32000, 32: 1048578, 40: 2} {
		binary.LittleEndian.PutUint32(wav[offset:], v)
	}
	if got := call(a, "POST", wav, 200); !strings.Contains(got, `"text":"hello"`) {
		t.Fatal(got)
	}
}

// Exercise the actual router and Matrix authentication with no web service.
func TestNativeRoutesWithoutDashboard(t *testing.T) {
	t.Setenv("AGENTTEAMS_DASHBOARD_URL", "")
	t.Setenv("AGENTTEAMS_SPEECH_DASHSCOPE_API_KEY", "")
	_, store, k := newHumanFilesRig(t)
	var alice v1.Human
	if err := k.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "alice"}, &alice); err != nil {
		t.Fatal(err)
	}
	alice.Spec.PermissionLevel = 2
	alice.Spec.AccessibleTeams = []string{"blue"}
	if err := k.Update(t.Context(), &alice); err != nil {
		t.Fatal(err)
	}
	if err := k.Create(t.Context(), &v1.Team{ObjectMeta: metav1.ObjectMeta{Name: "blue", Namespace: "default"}}); err != nil {
		t.Fatal(err)
	}
	mw := auth.NewMiddleware(auth.NewMatrixTokenAuthenticator(k, "default", humanWhoami{}), nil, auth.NewAuthorizer(), k, "default")
	server := NewHTTPServer(":0", ServerDeps{Client: k, Namespace: "default", OSS: store, AuthMw: mw})
	for _, path := range []string{"/api/v1/avatars/presets?kind=human", "/api/v1/collaboration-files?team=blue", "/api/v1/speech"} {
		for _, status := range []int{401, 200} {
			r := httptest.NewRequest("GET", path, nil)
			if status == 200 {
				r.Header.Set("Authorization", "Bearer alice")
			} else {
				r.Header.Set("Cookie", "at_dash_sess=ignored")
			}
			w := httptest.NewRecorder()
			server.Mux.ServeHTTP(w, r)
			if w.Code != status {
				t.Fatalf("%s: want %d, got %d: %.150s", path, status, w.Code, w.Body.String())
			}
		}
	}
}
