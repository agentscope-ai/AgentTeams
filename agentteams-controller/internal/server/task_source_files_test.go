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
			child["status"] = "cancelled"
			putTask(store, key, main)
			if read("worker-cr", "alpha").Code != 404 {
				t.Fatal("cancelled assignment retained access")
			}
			child["status"] = "assigned"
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
		{"named", "请修改 演示.pptx", "", 1},
		{"punctuation", "请润色：演示.pptx。", "", 1},
		{"unseparated", "请润色演示.pptx", "", 0},
		{"adjacent suffix", "请修改 演示.pptx副本", "", 0},
		{"quoted message", "> 演示.pptx\nplease edit the report", "", 0},
		{"quoted exact", "请修改《演示.pptx》", "", 1},
		{"quoted longer", "请修改《年度演示.pptx》", "", 0},
		{"longer", "请修改年度演示.pptx", "", 0},
		{"quoted verb", "请修改《修改演示.pptx》", "", 0},
		{"quoted space", "请修改《年度 演示.pptx》", "", 0},
		{"reply", "请优化这个", "$file", 1},
		{"unrelated", "请查询天气", "", 0},
		{"prefix", "修改 old-演示.pptx", "", 0},
		{"suffix", "修改 演示.pptx.bak", "", 0},
		{"duplicate", "修改 演示.pptx", "", 0},
		{"multiple", "修改 演示.pptx 和 B.pptx", "", 0},
		{"gap", "修改 演示.pptx", "", 0},
		{"foreign room", "修改 演示.pptx", "", 0},
		{"foreign sender", "修改 演示.pptx", "", 0},
		{"reply room", "修改 演示.pptx", "$other", 0},
		{"reply sender", "修改 演示.pptx", "$other", 0},
		{"reply to other text", "ordinary reply", "$other", 0},
		{"reply conflict", "请查看 B.pptx", "$file", 0},
		{"reply same name", "请查看 演示.pptx", "$file", 1},
		{"reply text", "修改 演示.pptx", "$other", 0},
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
			case "reply same name":
				page = append(page, other)
			case "reply conflict":
				other.Content.Filename = "B.pptx"
				page = append(page, other)
			case "reply to other text":
				other.Sender = "@agent:test"
				other.Content.Msgtype = "m.text"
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
			switch tc.name {
			case "duplicate", "multiple", "reply sender", "reply room", "unseparated", "adjacent suffix", "longer", "prefix", "suffix", "reply conflict":
				if w.Code != 409 || downloads.Load() != 0 {
					t.Fatalf("ambiguous or foreign attachment: %d, downloads %d", w.Code, downloads.Load())
				}
				return
			}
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

func TestTaskSourceFileSelectedBatch(t *testing.T) {
	for _, tc := range []struct {
		name, secondName string
		status           int
	}{
		{"two file types", "notes.txt", 201},
		{"ambiguous name", "sheet.csv", 409},
		{"incomplete transfer", "missing.txt", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store := taskCreateFixture(t)
			taskCreateSourceServer(t, h, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer dispatch-manager-token" {
					t.Error("unverified Matrix read")
				}
				id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				if strings.Contains(r.URL.Path, "/media/download/") {
					if id == "two" && tc.secondName == "missing.txt" {
						http.NotFound(w, r)
						return
					}
					_, _ = w.Write([]byte(id))
					return
				}
				content := map[string]string{"body": "compare", "msgtype": "m.text"}
				if id == "$one" || id == "$two" {
					name := "sheet.csv"
					if id == "$two" {
						name = tc.secondName
					}
					content = map[string]string{"body": "attachment", "filename": name, "msgtype": "m.file", "url": "mxc://test/" + id[1:]}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"event_id": id, "room_id": "!source:test", "sender": "@human:test", "type": "m.room.message", "content": content})
			})
			w := callTaskCreate(h, &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "default"}, "$one", `{"leader":"lead-cr","title":"compare","relatedSources":["$two","$edit"]}`)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
			id := sourceMainTaskID("default", "alpha", "lead-cr", "$one")
			meta, err := store.GetObject(t.Context(), "teams/alpha/shared/tasks/"+id+"/meta.json")
			if tc.status == 409 && !strings.Contains(w.Body.String(), "distinct filenames") {
				t.Fatalf("missing attachment clarification: %s", w.Body.String())
			}
			if tc.status != 201 {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("registered a partial input set")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			prefix := mainInputPrefix(meta, "alpha", id)
			if !strings.HasPrefix(prefix, "shared/tasks/"+id+"/source-input/") {
				t.Fatal("source files exposed in team output tree")
			}
			for name, want := range map[string]string{"sheet.csv": "one", "notes.txt": "two"} {
				data, err := store.GetObject(t.Context(), prefix+name)
				if err != nil || string(data) != want {
					t.Fatalf("wrong batch entry %s", name)
				}
			}
		})
	}
}

func TestRoomAttachmentTaskInput(t *testing.T) {
	for _, tc := range []struct {
		scope, joined string
		status        int
	}{{"!source:test", "!source:test", 201}, {"!other:test", "!source:test", 400}, {"!source:test", "!other:test", 403}} {
		h, store := taskCreateFixture(t)
		ref := roomScope(tc.scope) + "/" + strings.Repeat("a", 32)
		if err := store.PutObject(t.Context(), "control/room-files/"+ref, []byte("report")); err != nil {
			t.Fatal(err)
		}
		taskCreateSourceServer(t, h, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/joined_rooms") {
				json.NewEncoder(w).Encode(map[string]any{"joined_rooms": []string{tc.joined}})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"event_id": "$deck", "room_id": "!source:test", "sender": "@human:test", "type": "m.room.message", "content": map[string]any{"msgtype": "m.text", "body": "read", "com.agentteams.room_file": map[string]string{"name": "report.txt", "ref": ref}}})
		})
		w := callTaskCreate(h, &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "default"}, "$deck", `{"leader":"lead-cr","title":"PPT"}`)
		if w.Code != tc.status {
			t.Fatalf("got %d expected %d %.150s", w.Code, tc.status, w.Body.String())
		}
		if tc.status == 201 {
			id := sourceMainTaskID("default", "alpha", "lead-cr", "$deck")
			keys, err := store.ListObjects(t.Context(), "shared/tasks/"+id+"/source-input/")
			if err != nil || len(keys) != 1 {
				t.Fatalf("input missing %v %v", keys, err)
			}
		}
	}
}
