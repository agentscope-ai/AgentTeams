package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func TestFinalArtifactUsesOriginalManagerMediaAndAttachmentRelation(t *testing.T) {
	h, store, leader := taskCompleteFixture(t)
	w := callTaskCompleteWithOutputs(t, h, leader, "Final report")
	if w.Code != 200 {
		t.Fatalf("complete: %d %s", w.Code, w.Body.String())
	}
	data, _ := store.GetObject(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	var main struct {
		Completion taskCompletion `json:"task_completion"`
	}
	_ = json.Unmarshal(data, &main)
	event, err := h.coordination.resolve(t.Context(), coordinationEvent{Kind: "main_task_completed", MainTaskID: "main"}, leader)
	if err != nil {
		t.Fatal(err)
	}
	uploads, sends, warnings := 0, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer original-manager-token" {
			t.Error("file not sent as original Manager")
		}
		switch {
		case r.URL.Path == "/_matrix/media/v3/upload":
			uploads++
			body, _ := io.ReadAll(r.Body)
			if string(body) != "Verified report\n" || r.URL.Query().Get("filename") != "report.md" {
				t.Errorf("wrong uploaded file: %s %s", r.URL, body)
			}
			if uploads > 1 {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			_, _ = w.Write([]byte(`{"content_uri":"mxc://test/file-one"}`))
		case strings.Contains(r.URL.Path, "/rooms/!source:test/send/m.room.message/file-txn"):
			sends++
			var content map[string]any
			_ = json.NewDecoder(r.Body).Decode(&content)
			if content["msgtype"] != "m.file" || content["url"] != "mxc://test/file-one" || coordinationString(coordinationMap(content, "m.relates_to"), "event_id") != "$report" || content["org.agentteams.progress_only"] != true {
				t.Errorf("invalid native attachment event: %+v", content)
			}
			_, _ = w.Write([]byte(`{"event_id":"$artifact"}`))
		case strings.Contains(r.URL.Path, "/rooms/!source:test/send/m.room.message/reference-txn"):
			var content map[string]any
			_ = json.NewDecoder(r.Body).Decode(&content)
			file := coordinationMap(content, "org.agentteams.task_artifact")
			if content["url"] != nil || file["referenceOnly"] != true || file["sensitive"] == true ||
				file["team"] != "alpha" || file["version"] != main.Completion.Artifacts[0].Version {
				t.Errorf("invalid reference: %+v", content)
			}
			_, _ = w.Write([]byte(`{"event_id":"$reference"}`))
		case strings.Contains(r.URL.Path, "/rooms/!source:test/send/m.room.message/warning-txn"):
			warnings++
			var content map[string]any
			_ = json.NewDecoder(r.Body).Decode(&content)
			file := coordinationMap(content, "org.agentteams.task_artifact")
			if content["msgtype"] != "m.notice" || content["url"] != nil || file["sensitive"] != true ||
				file["artifactId"] != main.Completion.Artifacts[0].ArtifactID || file["taskId"] != "t1" || file["team"] != "alpha" ||
				file["version"] != main.Completion.Artifacts[0].Version || coordinationString(coordinationMap(content, "m.relates_to"), "event_id") != "$report" {
				t.Errorf("invalid warning: %+v", content)
			}
			_, _ = w.Write([]byte(`{"event_id":"$warning"}`))
		default:
			t.Errorf("unexpected file route: %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	creds := &service.FileCredentialStore{Dir: t.TempDir()}
	if err := creds.Save(t.Context(), "default", &service.WorkerCredentials{MatrixToken: "original-manager-token"}); err != nil {
		t.Fatal(err)
	}
	h.coordination.deps.Provisioner = service.NewProvisioner(service.ProvisionerConfig{Creds: creds})
	h.coordination.deps.MatrixConfig = matrix.Config{ServerURL: server.URL}
	id, err := h.coordination.projectTaskArtifact(t.Context(), event, main.Completion.Artifacts[0], "$report", "file-txn")
	if err != nil || id != "$artifact" || uploads != 1 || sends != 1 {
		t.Fatalf("native artifact not projected: id=%s err=%v uploads=%d sends=%d", id, err, uploads, sends)
	}
	flagged := main.Completion.Artifacts[0]
	flagged.Name = "credentials.json"
	id, err = h.coordination.projectTaskArtifact(t.Context(), event, flagged, "$report", "warning-txn")
	if err != nil || id != "$warning" || warnings != 1 || uploads != 1 {
		t.Fatalf("expected warning without uploading the flagged file: id=%s err=%v uploads=%d warnings=%d", id, err, uploads, warnings)
	}
	id, err = h.coordination.projectTaskArtifact(t.Context(), event, main.Completion.Artifacts[0], "$report", "reference-txn")
	if err != nil || id != "$reference" || uploads != 2 {
		t.Fatalf("expected task reference on 413, got %q %v", id, err)
	}
}

func TestFinalAttachmentSendsCaptionAndArtifactInOneEvent(t *testing.T) {
	for _, test := range []struct{ name, mediaType, msgtype, suffix string }{
		{"window.mp4", "video/mp4", "m.video", "-user-video"},
		{"window.png", "image/png", "m.image", "-user-media"},
		{"notes.pdf", "application/pdf", "m.file", "-user-media"},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkFinalAttachmentProjection(t, test.name, test.mediaType, test.msgtype, test.suffix)
		})
	}
}

func checkFinalAttachmentProjection(t *testing.T, name, mediaType, msgtype, suffix string) {
	h, store, leader := taskCompleteFixture(t)
	w := callTaskCompleteWithOutputs(t, h, leader, "雨滴滑过暖光映照的窗玻璃。")
	if w.Code != http.StatusOK {
		t.Fatalf("complete: %d %s", w.Code, w.Body.String())
	}
	e, err := h.coordination.resolve(t.Context(), coordinationEvent{Kind: "main_task_completed", MainTaskID: "main"}, leader)
	if err != nil || len(e.Artifacts) != 1 {
		t.Fatalf("completion event: %+v %v", e, err)
	}
	e.Artifacts[0].Name = name
	uploads, sends := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_matrix/media/v3/upload":
			uploads++
			if r.Header.Get("Content-Type") != mediaType || r.URL.Query().Get("filename") != name {
				t.Errorf("wrong media upload: %s", r.URL)
			}
			_, _ = w.Write([]byte(`{"content_uri":"mxc://test/window"}`))
		case strings.HasSuffix(r.URL.Path, suffix):
			sends++
			var content map[string]any
			_ = json.NewDecoder(r.Body).Decode(&content)
			if content["msgtype"] != msgtype || content["filename"] != name ||
				content["body"] != e.FinalReport || content["url"] != "mxc://test/window" ||
				content["m.relates_to"] != nil || content["org.agentteams.progress_only"] != true {
				t.Errorf("unexpected captioned attachment: %+v", content)
			}
			_, _ = w.Write([]byte(`{"event_id":"$video"}`))
		default:
			t.Errorf("unexpected projection: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	creds := &service.FileCredentialStore{Dir: t.TempDir()}
	if err := creds.Save(t.Context(), "default", &service.WorkerCredentials{MatrixToken: "original-manager-token"}); err != nil {
		t.Fatal(err)
	}
	h.coordination.deps.Provisioner = service.NewProvisioner(service.ProvisionerConfig{Creds: creds})
	h.coordination.deps.MatrixConfig = matrix.Config{ServerURL: server.URL}
	delivery := coordinationDelivery{Transport: "matrix"}
	persist := func() error {
		payload, _ := json.Marshal(delivery)
		return store.PutObject(t.Context(), "verified-delivery.json", payload)
	}
	for range 2 {
		if err := h.coordination.projectFinalReport(t.Context(), e, &delivery, e.FinalReport, persist); err != nil {
			t.Fatal(err)
		}
		if err := h.coordination.projectFinalArtifacts(t.Context(), e, &delivery, persist); err != nil {
			t.Fatal(err)
		}
	}
	if uploads != 1 || sends != 1 || delivery.UserEventID != "$video" ||
		delivery.MatrixEventID != "$video" || delivery.ArtifactEvents[e.Artifacts[0].ArtifactID] != "$video" {
		t.Fatalf("report and file must share a persisted receipt: %+v uploads=%d sends=%d", delivery, uploads, sends)
	}
}

func TestFinalArtifactsResumePartialProgressAndDoNotRepeatReport(t *testing.T) {
	h, store, leader := taskCompleteFixture(t)
	w := callTaskCompleteWithOutputs(t, h, leader, "Final report")
	var result struct {
		Notification taskNotificationStatus `json:"notification"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &result)
	key := coordinationPending + result.Notification.EventID + ".json"
	data, _ := store.GetObject(t.Context(), key)
	var delivery coordinationDelivery
	_ = json.Unmarshal(data, &delivery)
	// Two stable file identities exercise partial progress independent of content.
	first := delivery.Event.Artifacts[0]
	second := first
	second.ArtifactID = "another-output"
	var main map[string]any
	data, _ = store.GetObject(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	_ = json.Unmarshal(data, &main)
	completion := coordinationMap(main, "task_completion")
	completion["artifacts"] = []taskFinalArtifact{first, second}
	putTask(store, "teams/alpha/shared/tasks/main/meta.json", main)
	delivery.Event.Artifacts = []taskFinalArtifact{first, second}
	delivery.UserEventID = "$already-reported"
	counts := map[string]int{}
	fail := true
	h.coordination.projectArtifact = func(_ context.Context, _ coordinationEvent, file taskFinalArtifact, parent, txn string) (string, error) {
		counts[file.ArtifactID]++
		if file.ArtifactID == second.ArtifactID && fail {
			return "", io.ErrUnexpectedEOF
		}
		return "$" + file.ArtifactID, nil
	}
	persisted := 0
	persist := func() error { persisted++; return nil }
	h.coordination.advance(t.Context(), &delivery, persist)
	if delivery.Status == "completed" || delivery.ArtifactEvents[first.ArtifactID] == "" || persisted != 1 {
		t.Fatalf("partial artifact failure misreported: %+v persists=%d", delivery, persisted)
	}
	fail = false
	h.coordination.advance(t.Context(), &delivery, persist)
	if delivery.Status != "completed" || counts[first.ArtifactID] != 1 || counts[second.ArtifactID] != 2 {
		t.Fatalf("artifact resume repeated sent file: %+v counts=%v", delivery, counts)
	}
	for _, caller := range []*authpkg.CallerIdentity{{Role: authpkg.RoleManager, Username: "default"}, {Role: authpkg.RoleManager, Username: "unrelated"}} {
		saved, _ := json.Marshal(delivery)
		if err := store.PutObject(t.Context(), key, saved); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/api/v1/coordination/events/"+result.Notification.EventID, nil)
		r.SetPathValue("id", result.Notification.EventID)
		ww := httptest.NewRecorder()
		h.coordination.GetEvent(ww, withCaller(r, caller))
		want := 404
		if caller.Username == "default" {
			want = 200
		}
		if ww.Code != want {
			t.Fatalf("Manager receipt access: %d want %d %s", ww.Code, want, ww.Body.String())
		}
	}
}

func TestLeaderAcceptanceDoesNotPublishStageFiles(t *testing.T) {
	h, store, leader := taskCompleteFixture(t)
	key := "teams/alpha/shared/tasks/main/meta.json"
	main, _ := h.coordination.read(t.Context(), key)
	main["task_plan"] = map[string]any{"id": "plan", "request": map[string]any{"overview": "Published plan"}}
	putTask(store, key, main)
	key = "teams/alpha/shared/tasks/t1/meta.json"
	stage, _ := h.coordination.read(t.Context(), key)
	stage["execution"] = map[string]any{"checkpoint": map[string]any{"delivery": "delivered", "reply_event": "$result"}}
	files := coordinationMap(coordinationMap(stage, "task_files"), "artifacts")
	request := coordinationMap(coordinationMap(stage, "task_submission"), "request")
	ref := request["artifacts"].([]any)[0].(string)
	refs := make([]string, 1000)
	file := coordinationMap(files, ref)
	for i := range refs {
		id := fmt.Sprintf("%064x", i)
		files[id] = map[string]any{"artifactId": id, "name": fmt.Sprintf("file-%d.txt", i), "kind": "output", "version": file["version"], "sha256": file["sha256"], "size": file["size"]}
		refs[i] = id
	}
	request["artifacts"] = refs
	putTask(store, key, stage)
	e, err := h.coordination.resolve(t.Context(), coordinationEvent{Kind: "main_task_ready", MainTaskID: "main"}, leader)
	if err != nil {
		t.Fatal(err)
	}
	notices, reports := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["msgtype"] == "m.file" || body["org.agentteams.task_artifact"] != nil {
			t.Errorf("unexpected file or upload: %s", r.URL)
		}
		switch {
		case strings.Contains(r.URL.Path, "/rooms/!task:test/send/org.agentteams.coordination/"):
			notices++
			_, _ = w.Write([]byte(`{"event_id":"$ready"}`))
		case strings.Contains(r.URL.Path, "/rooms/!source:test/send/m.room.message/") && body["msgtype"] == "m.text" && body["body"] == "All checks passed":
			reports++
			_, _ = w.Write([]byte(`{"event_id":"$final"}`))
		default:
			t.Errorf("unexpected Matrix request: %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	creds := &service.FileCredentialStore{Dir: t.TempDir()}
	for _, name := range []string{"lead-cr", "default"} {
		if err := creds.Save(t.Context(), name, &service.WorkerCredentials{MatrixToken: "test-token"}); err != nil {
			t.Fatal(err)
		}
	}
	h.coordination.deps.Provisioner = service.NewProvisioner(service.ProvisionerConfig{Creds: creds})
	h.coordination.deps.MatrixConfig = matrix.Config{ServerURL: server.URL}
	d := coordinationDelivery{Event: e, Transport: "matrix", Status: "queued"}
	h.coordination.advance(t.Context(), &d, func() error { return nil })
	if d.NativeID != "matrix:$ready" || len(d.ArtifactEvents) != 0 {
		t.Fatalf("acceptance failed: status=%s error=%s", d.Status, d.Error)
	}
	w := callTaskComplete(h, leader, "All checks passed")
	var result struct {
		Notification taskNotificationStatus `json:"notification"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("complete: %d %s", w.Code, w.Body.String())
	}
	for range 2 {
		h.coordination.step(t.Context(), coordinationPending+result.Notification.EventID+".json")
	}
	if notices != 1 || reports != 1 {
		t.Fatalf("expected one acceptance notice and one final report, got %d and %d", notices, reports)
	}
}
