package server

import (
	"bytes"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAvatarGateway(t *testing.T) {
	var uploaded, profile bool
	mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("missing user authorization")
		}
		switch r.URL.Path {
		case "/_matrix/media/v3/upload":
			uploaded = true
			w.Write([]byte(`{"content_uri":"mxc://test/image"}`))
		case "/_matrix/client/v3/profile/@alice:test/avatar_url":
			profile = true
			w.Write([]byte("{}"))
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer mx.Close()
	h := avatarHandler{t.TempDir(), mx.URL}
	user := &auth.CallerIdentity{Username: "alice", MatrixUserID: "@alice:test"}
	call := func(kind, name, method, body string, status int) []byte {
		r := httptest.NewRequest(method, "/api/v1/avatars/"+kind+"/"+name, strings.NewReader(body))
		r.SetPathValue("kind", kind)
		r.SetPathValue("name", name)
		r.Header.Set("Authorization", "Bearer test")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.serve(w, r, user)
		if w.Code != status {
			t.Fatalf("%s %s status %d", method, name, w.Code)
		}
		return w.Body.Bytes()
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	body := `{"preset":"open-peeps-11"}`
	call("human", "bob", "PUT", body, 403)
	call("human", "alice", "PUT", `{"preset":"../../x"}`, 400)
	call("human", "alice", "PUT", `{"preset":"animal-1"}`, 400)
	if uploaded || profile {
		t.Fatal("unexpected side effects")
	}
	if !bytes.Contains(call("human", "alice", "PUT", body, 200), []byte(`"matrixSynced":true`)) || !uploaded || !profile {
		t.Fatal("missing sync")
	}
	if !bytes.Equal(call("human", "alice", "GET", "", 200), call("presets", "open-peeps-11.png", "GET", "", 200)) {
		t.Fatal("incorrect saved avatar")
	}
	for id, kind := range avatarIDs {
		if len(call("presets", id+".png", "GET", "", 200)) == 0 {
			t.Error(id)
		}
		if kind == "agent" {
			if _, err := avatarAssets.ReadFile("avatarassets/poses/" + id + ".png"); err != nil {
				t.Error(err)
			}
		}
	}
}

func TestCustomPortraitMotion(t *testing.T) {
	h := avatarHandler{dir: t.TempDir()}
	user := &auth.CallerIdentity{Role: auth.RoleAdmin}
	call := func(method string, img []byte, status int) []byte {
		r := httptest.NewRequest(method, "/api/v1/avatars/agent/lead?motion=poses-v2", bytes.NewReader(img))
		r.SetPathValue("kind", "agent")
		r.SetPathValue("name", "lead")
		r.Header.Set("Content-Type", "image/png")
		w := httptest.NewRecorder()
		h.serve(w, r, user)
		if w.Code != status {
			t.Fatalf("expected %d got %d", status, w.Code)
		}
		if method == "GET" && w.Header().Get("x-agentteams-avatar-motion") != "poses-v2" {
			t.Fatal("missing atlas")
		}
		return w.Body.Bytes()
	}
	img := image.NewRGBA(image.Rect(0, 0, 96, 96))
	for y := 0; y < 96; y++ {
		for x := 0; x < 96; x++ {
			img.SetRGBA(x, y, color.RGBA{uint8(x), uint8(y), 255, 255})
		}
	}
	var input bytes.Buffer
	png.Encode(&input, img)
	user.Role = auth.RoleHuman
	call("PUT", input.Bytes(), 403)
	user.Role = auth.RoleAdmin
	call("PUT", input.Bytes(), 204)
	first := call("GET", nil, 200)
	sheet, err := png.Decode(bytes.NewReader(first))
	if err != nil || sheet.Bounds() != image.Rect(0, 0, 384, 480) {
		t.Fatal("invalid dimensions")
	}
	if sheet.At(30, 30) == sheet.At(96+30, 30) {
		t.Fatal("no movement")
	}
	if !bytes.Equal(first, call("GET", nil, 200)) {
		t.Fatal("cache mismatch")
	}
	img.SetRGBA(20, 20, color.RGBA{255, 0, 0, 255})
	input.Reset()
	png.Encode(&input, img)
	call("PUT", input.Bytes(), 204)
	if bytes.Equal(first, call("GET", nil, 200)) {
		t.Fatal("stale cache")
	}
}
