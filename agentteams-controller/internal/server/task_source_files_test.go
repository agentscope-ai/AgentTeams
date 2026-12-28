package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestTaskSourceFileReachesAssignedWorker(t *testing.T) {
	const deck = "PK\x03\x04\x00\xffslides"
	const name = "新版 演示.pptx"
	for _, tc := range []struct {
		source, request string
	}{
		{"$deck", `{"leader":"lead-cr","title":"PPT","relatedSources":["$edit"]}`},
		{"$edit", `{"leader":"lead-cr","title":"PPT","relatedSources":["$deck"]}`},
		{"$deck", `{"leader":"lead-cr","title":"PPT"}`},
	} {
		t.Run(tc.source, func(t *testing.T) {
			h, store := taskCreateFixture(t)
			var downloads atomic.Int32
			taskCreateSourceServer(t, h, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/_matrix/client/v1/media/download/test/deck" {
					downloads.Add(1)
					_, _ = w.Write([]byte(deck))
					return
				}
				id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				content := map[string]string{"msgtype": "m.text", "body": "请优化这份 PPT"}
				if id == "$deck" {
					content = map[string]string{"msgtype": "m.file", "body": "优化幻灯片", "filename": name, "url": "mxc://test/deck"}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"event_id": id, "room_id": "!source:test", "sender": "@human:test", "type": "m.room.message", "content": content})
			})
			manager := &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "default"}
			for _, want := range []int{201, 200} {
				w := callTaskCreate(h, manager, tc.source, tc.request)
				if w.Code != want || downloads.Load() != 1 || strings.Contains(w.Body.String(), "mxc://") {
					t.Fatalf("create status %d, downloads %d", w.Code, downloads.Load())
				}
			}
			// Use the registered handoff, including the real CR/MXID mismatch.
			id := sourceMainTaskID("default", "alpha", "lead-cr", tc.source)
			root := "teams/alpha/shared/tasks/"
			key := root + id + "/meta.json"
			raw, err := store.GetObject(t.Context(), key)
			var main map[string]any
			if err != nil || json.Unmarshal(raw, &main) != nil {
				t.Fatalf("missing registered task: %v", err)
			}
			child := map[string]any{"main_task_id": id, "task_id": "child", "assigned_to": "worker-cr"}
			main["status"], main["tasks"] = "in_progress", []map[string]any{child}
			putTask(store, key, main)
			inputs, _, err := h.taskBeginInputs(httptest.NewRequest("POST", "/", nil), root+"child/meta.json", child, nil)
			if err != nil || len(inputs) != 1 || inputs[0].TaskID != id || !inputs[0].ReadOnly || inputs[0].Purpose != "mainInput" || len(inputs[0].Files) != 1 {
				t.Fatalf("begin inputs %+v, err %v", inputs, err)
			}
			file := inputs[0].Files[0]
			if file.Name != name || file.Version == "" || file.Kind != "input" {
				t.Fatalf("wrong input %+v", file)
			}
			read := func(worker, team string) *httptest.ResponseRecorder {
				r := httptest.NewRequest("GET", "/files?team=alpha&artifactId="+url.QueryEscape(file.ArtifactID)+"&version="+url.QueryEscape(file.Version), nil)
				r.SetPathValue("id", id)
				w := httptest.NewRecorder()
				h.GetTaskFiles(w, withCaller(r, &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: worker, Team: team}))
				return w
			}
			sum := sha256.Sum256([]byte(deck))
			if w := read("worker-cr", "alpha"); w.Code != 200 || w.Body.String() != deck ||
				w.Header().Get("X-Content-SHA256") != hex.EncodeToString(sum[:]) || strings.Trim(w.Header().Get("ETag"), `"`) != file.Version {
				t.Fatalf("download: %d %q", w.Code, w.Body.String())
			}
			if read("lead-cr", "alpha").Code != 404 || read("worker-cr", "foreign").Code != 403 {
				t.Fatal("input access escaped assignment or team")
			}
			main["task_origin"].(map[string]any)["source_count"] = 2
			putTask(store, key, main)
			if _, _, err := h.taskBeginInputs(httptest.NewRequest("POST", "/", nil), root+"child/meta.json", child, nil); err == nil {
				t.Fatal("accepted incomplete input set")
			}
		})
	}
}

func TestTaskSourceFileFailsBeforeRegistration(t *testing.T) {
	for _, tc := range []struct {
		name, uri, sender string
		want              int
	}{
		{"../deck.pptx", "mxc://test/file", "@human:test", 400},
		{"deck.pptx", "https://example.invalid/file", "@human:test", 400},
		{"deck.pptx", "mxc://test/../file", "@human:test", 400},
		{"deck.pptx", "mxc://test/file", "@other:test", 403},
		{"deck.pptx", "mxc://test/file", "@human:test", 503},
		{"deck.pptx", "mxc://test/large", "@human:test", 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTTEAMS_FILE_MAX_SIZE", "4")
			h, store := taskCreateFixture(t)
			taskCreateSourceServer(t, h, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/large") {
					_, _ = w.Write([]byte("12345"))
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/$deck") {
					http.NotFound(w, r)
					return
				}
				content := map[string]string{"msgtype": "m.file", "body": tc.name, "url": tc.uri}
				_ = json.NewEncoder(w).Encode(map[string]any{"event_id": "$deck", "room_id": "!source:test", "sender": tc.sender, "type": "m.room.message", "content": content})
			})
			w := callTaskCreate(h, &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "default"}, "$deck", `{"title":"PPT","leader":"lead-cr"}`)
			id := sourceMainTaskID("default", "alpha", "lead-cr", "$deck")
			_, err := store.GetObject(t.Context(), "teams/alpha/shared/tasks/"+id+"/meta.json")
			if w.Code != tc.want || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("status %d, want %d, task lookup %v", w.Code, tc.want, err)
			}
		})
	}
}

func TestTaskSourceFileTextOnly(t *testing.T) {
	const room, sender = "!source:test", "@human:test"
	for _, tc := range []struct {
		name, body, reply string
		want              int
	}{
		{"named", "请修改演示.pptx", "", 1},
		{"quoted exact", "请修改《演示.pptx》", "", 1},
		{"quoted longer", "请修改《年度演示.pptx》", "", 0},
		{"longer", "请修改年度演示.pptx", "", 0},
		{"quoted verb", "请修改《修改演示.pptx》", "", 0},
		{"quoted space", "请修改《年度 演示.pptx》", "", 0},
		{"reply", "请优化这个", "$file", 1},
		{"unrelated", "请查询天气", "", 0},
		{"prefix", "修改 old-演示.pptx", "", 0},
		{"suffix", "修改演示.pptx.bak", "", 0},
		{"duplicate", "修改演示.pptx", "", 0},
		{"multiple", "修改演示.pptx 和 B.pptx", "", 0},
		{"gap", "修改演示.pptx", "", 0},
		{"foreign room", "修改演示.pptx", "", 0},
		{"foreign sender", "修改演示.pptx", "", 0},
		{"reply room", "修改演示.pptx", "$other", 0},
		{"reply sender", "修改演示.pptx", "$other", 0},
		{"reply text", "修改演示.pptx", "$other", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store := taskCreateFixture(t)
			text := taskTimelineEvent{ID: "$text", Room: room, Sender: sender, Type: "m.room.message"}
			text.Content.Body, text.Content.Msgtype = tc.body, "m.text"
			if tc.reply != "" {
				text.Content.Relation = json.RawMessage(`{"m.in_reply_to":{"event_id":"` + tc.reply + `"}}`)
			}
			file := taskTimelineEvent{ID: "$file", Room: room, Sender: sender, Type: "m.room.message"}
			file.Content.Body, file.Content.Msgtype, file.Content.URL = "演示.pptx", "m.file", "mxc://test/deck"
			other := file
			other.ID = "$other"
			page := []taskTimelineEvent{text, file}
			switch tc.name {
			case "reply":
				page = page[:1] // Direct replies can refer beyond this page.
			case "duplicate", "multiple":
				if tc.name == "multiple" {
					other.Content.Filename = "B.pptx"
				}
				page = append(page, other)
			case "gap":
				gap := text
				gap.ID = "$gap"
				page = []taskTimelineEvent{text, gap, file}
			case "foreign room":
				page[1].Room = "!other:test"
			case "foreign sender":
				page[1].Sender = "@other:test"
			case "reply room":
				other.Room = "!other:test"
			case "reply sender":
				other.Sender = "@other:test"
			case "reply text":
				other.Content.Msgtype = "m.text"
			}
			var downloads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				enc := json.NewEncoder(w)
				switch r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:] {
				case "messages":
					_ = enc.Encode(map[string]any{"chunk": page})
				case "$text":
					_ = enc.Encode(text)
				case "$file":
					_ = enc.Encode(file)
				case "$other":
					_ = enc.Encode(other)
				case "deck":
					downloads.Add(1)
					_, _ = w.Write([]byte("deck"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			h.coordination.deps.MatrixConfig.ServerURL = server.URL
			manager := &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "default"}
			w := callTaskCreate(h, manager, "$text", `{"title":"demo","leader":"lead-cr"}`)
			if w.Code != 201 || int(downloads.Load()) != tc.want {
				t.Fatalf("status %d, downloads %d, want %d", w.Code, downloads.Load(), tc.want)
			}
			id := sourceMainTaskID("default", "alpha", "lead-cr", "$text")
			meta, err := store.GetObject(t.Context(), "teams/alpha/shared/tasks/"+id+"/meta.json")
			if err != nil {
				t.Fatal(err)
			}
			files, err := h.mainInputFiles(t.Context(), mainInputPrefix(meta, "alpha", id))
			if err != nil || len(files) != tc.want || (tc.want == 1 && files[0].Name != "演示.pptx") {
				t.Fatalf("inputs %+v, err %v", files, err)
			}
		})
	}
}
