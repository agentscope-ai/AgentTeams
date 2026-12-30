package server

import (
	"encoding/json"
	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"io"
	"net/http"
	"net/http/httptest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"strings"
	"testing"
)

func TestRoomFiles(t *testing.T) {
	t.Setenv("AGENTTEAMS_FILE_MAX_SIZE", "1MiB")
	_, store, c := newHumanFilesRig(t)
	ctx := t.Context()
	var alice v1.Human
	if err := c.Get(ctx, client.ObjectKey{Name: "alice", Namespace: "default"}, &alice); err != nil {
		t.Fatal(err)
	}
	alice.Status.MatrixUserID = "@alice:test"
	if err := c.Update(ctx, &alice); err != nil {
		t.Fatal(err)
	}
	mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer alice", "Bearer agent":
			if strings.HasSuffix(r.URL.Path, "whoami") {
				io.WriteString(w, `{"user_id":"@`+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+`:test"}`)
			} else {
				io.WriteString(w, `{"joined_rooms":["!a:test"]}`)
			}
		case "Bearer left":
			io.WriteString(w, `{"joined_rooms":["!b:test"]}`)
		default:
			w.WriteHeader(401)
		}
	}))
	defer mx.Close()
	handler := NewTaskHandler(c, "default", store).roomFiles(mx.URL)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /", handler)
	mux.HandleFunc("GET /{scope}/{id}", handler)
	call := func(user, url, body string, status int) string {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+user)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s got %d expected %d: %.120s", user, url, w.Code, status, w.Body.String())
		}
		if method == "POST" && status == 200 {
			var res struct{ Ref string }
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			return "/" + res.Ref
		}
		return w.Body.String()
	}
	const upload = "/?room=!a:test"
	url := call("alice", upload, "data", 200)
	if call("agent", url, "", 200) != "data" {
		t.Fatal("read")
	}
	call("left", url, "", 403)
	call("invalid", url, "", 403)
	call("left", upload, "x", 403)
	call("left", strings.Replace(url, roomScope("!a:test"), roomScope("!b:test"), 1), "", 404)
	call("alice", upload, strings.Repeat("x", 1048577), 413)
	key := humanFilesPrefix("alice") + "private.txt"
	if err := store.PutObject(ctx, key, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	const copyURL = upload + "&copy=1"
	const src = `{"human":"alice","path":"private.txt","size":6}`
	call("agent", copyURL, src, 403)
	call("alice", copyURL, strings.Replace(src, "private", "../private", 1), 400)
	call("alice", copyURL, strings.Replace(src, "6", "7", 1), 409)
	ref := call("alice", copyURL, src, 200)
	if err := store.PutObject(ctx, key, []byte("edited")); err != nil {
		t.Fatal(err)
	}
	if call("agent", ref, "", 200) != "secret" {
		t.Fatal("shared copy changed")
	}
}
