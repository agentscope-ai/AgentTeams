package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func coordinationFixture(t *testing.T) (*CoordinationHandler, *ossfake.Memory) {
	return coordinationFixtureWithStatus(t, false)
}

func coordinationFixtureWithStatus(t *testing.T, statusSubresource bool) (*CoordinationHandler, *ossfake.Memory) {
	t.Helper()
	leader := workerCR("lead-cr", "lead-runtime")
	leader.Spec.Runtime = "qwenpaw"
	leader.Status.MatrixUserID = "@lead:test"
	worker := workerCR("worker-cr", "worker-runtime")
	worker.Spec.Runtime = "qwenpaw"
	worker.Status.MatrixUserID = "@worker:test"
	tm := teamWithWorkers("alpha", v1beta1.TeamWorkerRef{Name: "lead-cr", Role: "team_leader"}, v1beta1.TeamWorkerRef{Name: "worker-cr", Role: "worker"})
	manager := &v1beta1.Manager{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}, Spec: v1beta1.ManagerSpec{Runtime: "qwenpaw"}, Status: v1beta1.ManagerStatus{MatrixUserID: "@manager:test"}}
	builder := fake.NewClientBuilder().WithScheme(newTaskTestScheme(t)).WithObjects(tm, leader, worker, manager)
	if statusSubresource {
		builder.WithStatusSubresource(worker)
	}
	k := builder.Build()
	store := ossfake.NewMemory()
	putProject(store, "teams/alpha/shared/projects/p1/meta.json", map[string]any{"project_id": "p1", "team_id": "alpha", "status": "active", "room_id": "!task:test", "reply_route": map[string]any{"target_user": "@manager:test"}, "requester_reply_route": map[string]any{"target_user": "@human:test", "target_session": "!source:test"}})
	putProject(store, "teams/alpha/shared/tasks/t1/meta.json", map[string]any{"task_id": "t1", "project_id": "p1", "main_task_id": "p1", "status": "assigned", "assigned_to": "@worker:test", "notifyTxn": "delegate-1", "submission_id": "sub-1", "task_notifications": map[string]any{"assigned": map[string]any{"event": map[string]any{"handoff": "x"}}}})
	putTaskRecord(store, "teams/alpha/shared/tasks/p1/meta.json", map[string]any{"task_id": "p1", "project_id": "p1", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "room_id": "!task:test", "reply_route": map[string]any{"target_user": "@manager:test"}, "requester_reply_route": map[string]any{"target_user": "@human:test", "target_session": "!source:test"}, "tasks": []any{map[string]any{"task_id": "t1", "status": "assigned"}}})
	return NewCoordinationHandler(ServerDeps{Client: k, Namespace: "default", OSS: store, ContainerPrefix: "agentteams-worker-"}), store
}

func TestManagedHarnessesUseTheirRegisteredMatrixRecipient(t *testing.T) {
	for _, runtime := range []string{"qwenpaw", "openclaw", "hermes", "deepseek-harness", "openhuman", "codex"} {
		t.Run(runtime, func(t *testing.T) {
			h, _ := coordinationFixture(t)
			worker := workerCR("worker-cr", "worker-runtime")
			worker.Spec.Runtime, worker.Status.MatrixUserID = runtime, "@worker:test"
			var event coordinationEvent
			if err := h.targetWorker(&event, worker); err != nil || event.Recipient != "@worker:test" || event.RecipientRuntime != runtime {
				t.Fatalf("registered recipient missing: %+v %v", event, err)
			}
			t.Setenv("AGENTTEAMS_COORDINATION_TRANSPORT", "matrix")
			if coordinationTransport("task_assigned", runtime) != "matrix" || coordinationTransport("main_task_ready", runtime) != "matrix" {
				t.Fatal("managed Harness would receive a QwenPaw-specific HTTP notification")
			}
		})
	}
	if coordinationRuntimeSupported("unknown") || coordinationRuntimeSupported("copaw") {
		t.Fatal("unadapted/EOL runtimes must not be advertised as supported")
	}
}

func TestMainTaskSessionUsesItsTeamScopedReceipt(t *testing.T) {
	a := coordinationEvent{Kind: "main_task_ready", MainTaskID: "same-task", ID: "team-a-receipt"}
	b := a
	b.ID = "team-b-receipt"
	if coordinationSession(a) == coordinationSession(b) {
		t.Fatal("different team receipts share a closure session")
	}
}

func TestMatrixAssignmentCarriesMentionsAndNextTask(t *testing.T) {
	e := coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "dev", DeliveryID: "d1", Recipient: "@worker:test", Actor: "@lead:test", RoomID: "!task:test"}
	p := map[string]any{"tasks": []any{map[string]any{"task_id": "analysis", "title": "需求分析"}, map[string]any{"task_id": "dev", "title": "开发 <CSV>", "depends_on": []any{"analysis"}}}}
	content := coordinationMatrixAssignment(e, p)
	if strings.Contains(content["body"].(string), "需求分析") || !strings.Contains(content["body"].(string), "开发 <CSV>") || !strings.Contains(content["formatted_body"].(string), "&lt;CSV&gt;") {
		t.Fatal("unexpected assignment text or unsafe HTML")
	}
	if content["m.mentions"].(map[string]any)["user_ids"].([]string)[0] != "@worker:test" {
		t.Fatal("assignment did not mention its registered Worker")
	}
	if content["org.agentteams.coordination"].(map[string]any)["session_id"] != "coordination-task:dev:d1" {
		t.Fatal("task execution lost its isolated session")
	}
	e.ActorRole = authpkg.RoleTeamLeader
	p["tasks"].([]any)[1].(map[string]any)["revision_of"] = "failed"
	correction := coordinationMatrixAssignment(e, p)["body"].(string)
	if !strings.Contains(correction, "审核意见") || strings.Contains(correction, "已验收通过") {
		t.Fatalf("first correction must follow the review decision: %s", correction)
	}
}

func TestMatrixReviewWaitsForDurableAcceptanceAndQueuesMatrixClosure(t *testing.T) {
	t.Setenv("AGENTTEAMS_COORDINATION_TRANSPORT", "matrix")
	h, store := coordinationFixture(t)
	putTaskRecord(store, "teams/alpha/shared/tasks/p1/meta.json", map[string]any{"task_id": "p1", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "room_id": "!task:test", "tasks": []any{map[string]any{"task_id": "t1", "status": "submitted"}}})
	task := map[string]any{"task_id": "t1", "main_task_id": "p1", "status": "submitted", "assigned_to": "@worker:test", "submission_id": "submission-1"}
	putTaskRecord(store, "teams/alpha/shared/tasks/t1/meta.json", task)
	e, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "task_submitted", TaskID: "t1", SubmissionID: "submission-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	d := coordinationDelivery{Event: e, Transport: "matrix", Status: "running", NativeID: "matrix:$review", MatrixEventID: "$review"}
	h.advance(context.Background(), &d, func() error { return nil })
	if d.Status != "running" {
		t.Fatal("message delivery was mistaken for acceptance")
	}
	task["status"] = "completed"
	putTaskRecord(store, "teams/alpha/shared/tasks/t1/meta.json", task)
	putTaskRecord(store, "teams/alpha/shared/tasks/p1/meta.json", map[string]any{"task_id": "p1", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "room_id": "!task:test", "tasks": []any{map[string]any{"task_id": "t1", "status": "completed"}}})
	h.advance(context.Background(), &d, func() error { return nil })
	ready, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "main_task_ready"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := store.GetObject(context.Background(), coordinationPending+ready.ID+".json")
	if err != nil {
		t.Fatal(err)
	}
	var closure coordinationDelivery
	_ = json.Unmarshal(data, &closure)
	if d.Status != "completed" || closure.Transport != "matrix" {
		t.Fatalf("review=%s closure=%+v", d.Status, closure)
	}
}

func TestMatrixFinalRelaysCanonicalReportWithoutManagerExecution(t *testing.T) {
	h, store := coordinationFixture(t)
	putTaskRecord(store, "teams/alpha/shared/tasks/p1/meta.json", map[string]any{"task_id": "p1", "task_kind": "main", "team_id": "alpha", "status": "completed", "room_id": "!task:test", "reply_route": map[string]any{"target_user": "@manager:test"}, "requester_reply_route": map[string]any{"target_user": "@human:test", "target_session": "!source:test"}})
	_ = store.PutObject(context.Background(), "teams/alpha/shared/tasks/p1/result.md", []byte("Saved accepted report"))
	e, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "main_task_completed", Text: "untrusted report"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("final relay called Manager execution API") }))
	defer native.Close()
	h.managerURL = func(string) string { return native.URL }
	calls := 0
	h.projectEvent = func(_ context.Context, _ coordinationEvent, kind, name, room, txn, text string) (string, error) {
		calls++
		if kind != "manager" || name != "default" || room != "!source:test" || text != "Saved accepted report" {
			t.Fatal("wrong report identity or route")
		}
		return "$final", nil
	}
	d := coordinationDelivery{Event: e, Transport: "matrix", Status: "queued"}
	h.advance(context.Background(), &d, func() error { return nil })
	if d.Status != "completed" || d.UserEventID != "$final" || calls != 1 {
		t.Fatalf("final not delivered: %+v", d)
	}
}

func TestMatrixFinalCannotInventMissingReport(t *testing.T) {
	h, store := coordinationFixture(t)
	putTaskRecord(store, "teams/alpha/shared/tasks/p1/meta.json", map[string]any{"task_id": "p1", "task_kind": "main", "team_id": "alpha", "status": "completed", "room_id": "!task:test"})
	e, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "main_task_completed", Text: "caller supplied report"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	h.projectEvent = func(context.Context, coordinationEvent, string, string, string, string, string) (string, error) {
		t.Fatal("missing canonical report was projected as success")
		return "", nil
	}
	d := coordinationDelivery{Event: e, Transport: "matrix", Status: "queued"}
	h.advance(context.Background(), &d, func() error { return nil })
	if d.Status != "failed" || d.Error != "no saved final user report" {
		t.Fatalf("missing report not visible: %+v", d)
	}
}

func TestAssignmentWakesSleepingRecipientBeforeDelivery(t *testing.T) {
	h, _ := coordinationFixtureWithStatus(t, true)
	ctx := t.Context()
	w, err := h.worker(ctx, "worker-cr")
	if err != nil {
		t.Fatal(err)
	}
	sleeping := "Sleeping"
	w.Spec.State = &sleeping
	if err := h.deps.Client.Update(ctx, w); err != nil {
		t.Fatal(err)
	}
	e, err := h.resolve(ctx, coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	d := coordinationDelivery{Event: e, Transport: "matrix", Status: "queued"}
	h.advance(ctx, &d, func() error { return nil })
	got, err := h.worker(ctx, "worker-cr")
	if err != nil || got.Spec.DesiredState() != "Running" || got.Status.LastWakeAt == "" || d.NativeID != "" || d.Status != "queued" || d.Error != "" {
		t.Fatalf("recipient=%v delivery=%+v err=%v", got, d, err)
	}
}

func TestMatrixAssignmentTracksStateWithoutPostingAcceptanceChat(t *testing.T) {
	h, store := coordinationFixture(t)
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/teamharness/coordination/approvals" {
			t.Error("Matrix dispatch called Worker execution API")
		}
		_, _ = w.Write([]byte(`{"approvals":[]}`))
	}))
	defer native.Close()
	h.workerURL = func(string, map[string]string) string { return native.URL }
	e, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	acks := 0
	h.projectEvent = func(context.Context, coordinationEvent, string, string, string, string, string) (string, error) {
		acks++
		return "$ack", nil
	}
	d := coordinationDelivery{Event: e, Transport: "matrix", Status: "running", NativeID: "matrix:$assignment", MatrixEventID: "$assignment"}
	h.advance(context.Background(), &d, func() error { return nil })
	if acks != 0 || d.Status != "running" {
		t.Fatal("send was mistaken for Worker ACK")
	}
	putTaskRecord(store, "teams/alpha/shared/tasks/t1/meta.json", map[string]any{"task_id": "t1", "main_task_id": "p1", "status": "in_progress", "assigned_to": "@worker:test", "notifyTxn": "delegate-1"})
	h.advance(context.Background(), &d, func() error { return nil })
	if acks != 0 || d.Status != "running" || d.AckEventID != "" {
		t.Fatal("internal execution tracking posted an acceptance chat")
	}
	putTaskRecord(store, "teams/alpha/shared/tasks/t1/meta.json", map[string]any{"task_id": "t1", "main_task_id": "p1", "status": "submitted", "assigned_to": "@worker:test", "notifyTxn": "delegate-1"})
	h.advance(context.Background(), &d, func() error { return nil })
	if acks != 0 || d.Status != "completed" {
		t.Fatal("submission repeated ACK or did not finish tracking")
	}
}

func TestCoordinationReceiptIsReadableOnlyByActorOrActualRecipient(t *testing.T) {
	h, store := coordinationFixture(t)
	e, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(coordinationDelivery{Event: e, Transport: "matrix", Status: "queued"})
	_ = store.PutObject(context.Background(), coordinationPending+e.ID+".json", data)
	for _, tc := range []struct {
		name string
		role string
		want int
	}{{"worker-cr", authpkg.RoleWorker, 200}, {"worker-runtime", authpkg.RoleWorker, 200}, {"lead-cr", authpkg.RoleTeamLeader, 200}, {"lead-cr", authpkg.RoleWorker, 404}, {"human", authpkg.RoleHuman, 404}} {
		req := withCaller(httptest.NewRequest("GET", "/coordination/events/"+e.ID, nil), &authpkg.CallerIdentity{Role: tc.role, Username: tc.name, Team: "alpha"})
		req.SetPathValue("id", e.ID)
		response := httptest.NewRecorder()
		h.GetEvent(response, req)
		if response.Code != tc.want {
			t.Fatalf("%s/%s got %d, want %d", tc.role, tc.name, response.Code, tc.want)
		}
	}
}

func TestMatrixAssignmentKeepsApprovalResolutionsVisibleAfterAck(t *testing.T) {
	h, store := coordinationFixture(t)
	e, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	var statuses []string
	homeserver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var content map[string]any
		_ = json.NewDecoder(r.Body).Decode(&content)
		if content["org.agentteams.progress_only"] != true {
			t.Error("approval update could wake an Agent")
		}
		statuses = append(statuses, coordinationString(coordinationMap(content, "org.agentteams.approval"), "status"))
		_, _ = w.Write([]byte(`{"event_id":"$approval"}`))
	}))
	defer homeserver.Close()
	creds := &service.FileCredentialStore{Dir: t.TempDir()}
	_ = creds.Save(context.Background(), "worker-cr", &service.WorkerCredentials{MatrixToken: "test-token"})
	h.deps.Provisioner = service.NewProvisioner(service.ProvisionerConfig{Creds: creds})
	h.deps.MatrixConfig = matrix.Config{ServerURL: homeserver.URL}
	status := "pending"
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/teamharness/coordination/approvals" {
			t.Error("unexpected Worker execution call")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"approvals": []any{map[string]any{"request_id": "approval-1", "status": status, "session_id": coordinationSession(e), "tool_name": "Bash"}}})
	}))
	defer worker.Close()
	h.workerURL = func(string, map[string]string) string { return worker.URL }
	putTaskRecord(store, "teams/alpha/shared/tasks/t1/meta.json", map[string]any{"task_id": "t1", "main_task_id": "p1", "status": "in_progress", "assigned_to": "@worker:test", "notifyTxn": "delegate-1"})
	d := coordinationDelivery{Event: e, Transport: "matrix", Status: "running", NativeID: "matrix:$assignment", AckEventID: "$ack"}
	h.advance(context.Background(), &d, func() error { return nil })
	status = "approved"
	h.advance(context.Background(), &d, func() error { return nil })
	h.advance(context.Background(), &d, func() error { return nil })
	if strings.Join(statuses, ",") != "pending,approved" || d.Status != "running" {
		t.Fatalf("approval lifecycle lost after ACK: %v, %s", statuses, d.Status)
	}
}

func TestCoordinationRoutesFromCanonicalTask(t *testing.T) {
	h, _ := coordinationFixture(t)
	e := coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1", Recipient: "http://untrusted", Text: "Execute the bounded spec."}
	got, err := h.resolve(context.Background(), e, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Recipient != "@worker:test" || got.TargetURL != "http://agentteams-worker-worker-runtime:8088" {
		t.Fatalf("wrong route: %s %s", got.Recipient, got.TargetURL)
	}
	if got.RoomID != "!task:test" {
		t.Fatalf("wrong room %s", got.RoomID)
	}
}

func TestCoordinationActorUsesRegisteredCredentialName(t *testing.T) {
	h, _ := coordinationFixture(t)
	e, err := h.resolve(context.Background(), coordinationEvent{Kind: "handoff", Recipient: "@lead:test", OriginEventID: "source-event", SourceRoute: map[string]any{"target_session": "!source:test", "target_user": "@human:test"}}, &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "manager"})
	if err != nil {
		t.Fatal(err)
	}
	if e.ActorName != "default" {
		t.Fatalf("credential lookup used alias %s", e.ActorName)
	}
	e, err = h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-runtime", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if e.ActorName != "lead-cr" {
		t.Fatalf("credential lookup used runtime name %s", e.ActorName)
	}
}

func TestCoordinationRecoveryRetainsCanonicalProjectionIdentity(t *testing.T) {
	h, _ := coordinationFixture(t)
	native := httptest.NewServer(http.NotFoundHandler())
	defer native.Close()
	h.managerURL = func(string) string { return native.URL }
	h.projectEvent = func(context.Context, coordinationEvent, string, string, string, string, string) (string, error) {
		return "receipt", nil
	}
	e, err := h.resolve(context.Background(), coordinationEvent{Kind: "handoff", Recipient: "@lead:test", OriginEventID: "old", SourceRoute: map[string]any{"target_session": "!source:test", "target_user": "@human:test"}}, &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "manager"})
	if err != nil {
		t.Fatal(err)
	}
	h.workerURL = func(string, map[string]string) string { return native.URL }
	e.ActorName = "manager"
	d := coordinationDelivery{Event: e, Status: "running", NativeID: "lost"}
	h.advance(context.Background(), &d, func() error { return nil })
	if d.Event.ActorName != "default" {
		t.Fatal("failure projection retained an obsolete actor alias")
	}
}

func TestCoordinationMissingNativeReceiptFailsWithoutReplay(t *testing.T) {
	h, _ := coordinationFixture(t)
	posts := 0
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			posts++
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer native.Close()
	h.workerURL = func(string, map[string]string) string { return native.URL }
	e, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	h.projectEvent = func(context.Context, coordinationEvent, string, string, string, string, string) (string, error) {
		return "matrix-receipt", nil
	}
	d := coordinationDelivery{Event: e, Status: "running", NativeID: "lost-receipt"}
	h.advance(context.Background(), &d, func() error { return nil })
	if d.Status != "failed" || !strings.Contains(d.Error, "receipt") || posts != 0 {
		t.Fatalf("missing receipt was not terminal: status=%s posts=%d error=%s", d.Status, posts, d.Error)
	}
}

func TestCoordinationRejectsUnsafeEvents(t *testing.T) {
	for _, tc := range []struct {
		name   string
		event  coordinationEvent
		caller *authpkg.CallerIdentity
	}{
		{"wrong worker", coordinationEvent{MainTaskID: "p1", Kind: "task_submitted", TaskID: "t1", SubmissionID: "submission-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "other", Team: "alpha"}},
		{"stale delegation", coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "old"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}},
		{"human", coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "admin", Team: "alpha"}},
		{"cross team", coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "beta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := coordinationFixture(t)
			if _, err := h.resolve(context.Background(), tc.event, tc.caller); err == nil {
				t.Fatal("unsafe event accepted")
			}
		})
	}
}

func TestCoordinationFinalUsesSavedRequester(t *testing.T) {
	h, s := coordinationFixture(t)
	key := "teams/alpha/shared/tasks/p1/meta.json"
	b, _ := s.GetObject(context.Background(), key)
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	p["status"] = "completed"
	putTaskRecord(s, key, p)
	s.PutObject(context.Background(), "teams/alpha/shared/tasks/p1/result.md", []byte("Accepted canonical report"))
	got, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "main_task_completed", Text: "Caller report", Recipient: "@other:test", RoomID: "!wrong:test"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Recipient != "@manager:test" || got.RequesterRoute["target_session"] != "!source:test" {
		t.Fatal("did not preserve requester route")
	}
	if got.FinalReport != "Accepted canonical report" {
		t.Fatal("final notification did not load the saved report")
	}
	meta := coordinationPayload(got)["channel_meta"].(map[string]any)
	if meta["teamharness_final_report"] != got.FinalReport {
		t.Fatal("canonical report missing from native notification")
	}
	if got.TargetURL != "http://agentteams-manager:18799" {
		t.Fatalf("manager url %s", got.TargetURL)
	}
}

func TestCoordinationClosureRequiresReadableExecutionEvidence(t *testing.T) {
	h, store := coordinationFixture(t)
	projectKey := "teams/alpha/shared/tasks/p1/meta.json"
	putTaskRecord(store, projectKey, map[string]any{"task_id": "p1", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "tasks": []any{
		map[string]any{"task_id": "main", "status": "planned"},
		map[string]any{"task_id": "missing-leaf", "parent_task_id": "main", "status": "completed"},
	}})
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	event := coordinationEvent{MainTaskID: "p1", Kind: "main_task_ready"}
	if _, err := h.resolve(context.Background(), event, caller); err == nil {
		t.Fatal("closure admitted without the accepted leaf's evidence")
	}
	putTaskRecord(store, "teams/alpha/shared/tasks/missing-leaf/meta.json", map[string]any{"summary": "accepted output"})
	if _, err := h.resolve(context.Background(), event, caller); err != nil {
		t.Fatalf("coordinating parent need not have an execution record: %v", err)
	}
}

func TestCoordinationDurableAdmissionRestartAndDuplicate(t *testing.T) {
	h, s := coordinationFixture(t)
	calls := 0
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			calls++
			putTaskRecord(s, "teams/alpha/shared/tasks/t1/meta.json", map[string]any{"task_id": "t1", "main_task_id": "p1", "status": "submitted", "assigned_to": "@worker:test", "notifyTxn": "delegate-1"})
			_, _ = w.Write([]byte(`{"task_id":"job-1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"finished","result":{"status":"completed","output":[]}}`))
	}))
	defer native.Close()
	h.workerURL = func(string, map[string]string) string { return native.URL }
	event := coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1", Text: "Execute."}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	admit := func(event coordinationEvent) int {
		data, _ := json.Marshal(event)
		req := withCaller(httptest.NewRequest("POST", "/api/v1/coordination/events", bytes.NewReader(data)), caller)
		w := httptest.NewRecorder()
		h.PostEvent(w, req)
		return w.Code
	}
	if got := admit(event); got != 202 {
		t.Fatalf("admit %d", got)
	}
	if got := admit(event); got != 202 {
		t.Fatalf("retry %d", got)
	}
	// Existing HTTP outbox records must resume their original admission path.
	// Newly admitted managed-Harness events now use Matrix.
	legacyEvent, resolveErr := h.resolve(context.Background(), event, caller)
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	legacyKey := coordinationPending + legacyEvent.ID + ".json"
	legacyBytes, _ := s.GetObject(context.Background(), legacyKey)
	var legacy coordinationDelivery
	_ = json.Unmarshal(legacyBytes, &legacy)
	legacy.Transport = ""
	legacyBytes, _ = json.Marshal(legacy)
	_ = s.PutObject(context.Background(), legacyKey, legacyBytes)
	h.drain(context.Background())
	if calls != 1 {
		t.Fatalf("admissions %d", calls)
	}
	resolved, err := h.resolve(context.Background(), event, caller)
	if err != nil {
		t.Fatal(err)
	}
	key := coordinationPending + resolved.ID + ".json"
	data, _ := s.GetObject(context.Background(), key)
	var delivery coordinationDelivery
	_ = json.Unmarshal(data, &delivery)
	if delivery.NativeID != "job-1" {
		t.Fatal("native receipt was not durable")
	}
	// A new handler resumes the existing native run, never admits it again.
	resumed, _ := coordinationFixture(t)
	resumed.deps.OSS = s
	resumed.workerURL = h.workerURL
	resumed.projectEvent = func(context.Context, coordinationEvent, string, string, string, string, string) (string, error) {
		return "$projected", nil
	}
	delivery.NextAttempt = time.Time{}
	data, _ = json.Marshal(delivery)
	_ = s.PutObject(context.Background(), key, data)
	resumed.drain(context.Background())
	if calls != 1 {
		t.Fatal("restart admitted a duplicate execution")
	}
	archived, err := s.GetObject(context.Background(), coordinationDone+resolved.ID+".json")
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(archived, &delivery)
	if delivery.Status != "completed" {
		t.Fatalf("receipt %s %s", delivery.Status, delivery.Error)
	}
	if got := admit(event); got != 202 {
		t.Fatalf("settled retry %d", got)
	}
	event.Text = "Replace the original payload"
	if got := admit(event); got != 409 {
		t.Fatalf("changed payload %d", got)
	}
}

func TestCoordinationUnknownAdmissionNeverReplays(t *testing.T) {
	h, s := coordinationFixture(t)
	h.projectEvent = func(context.Context, coordinationEvent, string, string, string, string, string) (string, error) {
		return "$failure", nil
	}
	event, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	d := coordinationDelivery{Event: event, Status: "dispatching", Created: time.Now()}
	data, _ := json.Marshal(d)
	_ = s.PutObject(context.Background(), coordinationPending+event.ID+".json", data)
	h.workerURL = func(string, map[string]string) string { t.Fatal("ambiguous admission was replayed"); return "" }
	h.drain(context.Background())
	data, err = s.GetObject(context.Background(), coordinationDone+event.ID+".json")
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(data, &d)
	if d.Status != "failed" || d.FailureEventID != "$failure" {
		t.Fatal("ambiguous admission was not surfaced")
	}
}

func TestCoordinationFailureProjectionRetriesWithoutExecutingAgent(t *testing.T) {
	h, store := coordinationFixture(t)
	event, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	key := coordinationPending + event.ID + ".json"
	d := coordinationDelivery{Event: event, Status: "failed", Error: "native admission outcome unknown; operator recovery required", Created: time.Now()}
	initial, _ := json.Marshal(d)
	_ = store.PutObject(context.Background(), key, initial)
	h.workerURL = func(string, map[string]string) string { t.Fatal("failed delivery replayed"); return "" }
	projected := 0
	h.projectEvent = func(_ context.Context, _ coordinationEvent, _, _, room, txn, text string) (string, error) {
		projected++
		if room != "!task:test" || txn != event.ID+"-failure" || !strings.Contains(text, event.ID) {
			t.Fatal("failure projection lost its scope or identity")
		}
		if projected == 1 {
			return "", fmt.Errorf("Matrix temporarily unavailable")
		}
		return "$failure", nil
	}
	h.drain(context.Background())
	data, err := store.GetObject(context.Background(), key)
	if err != nil {
		t.Fatal("unprojected failure was prematurely archived")
	}
	_ = json.Unmarshal(data, &d)
	d.NextAttempt = time.Time{}
	data, _ = json.Marshal(d)
	_ = store.PutObject(context.Background(), key, data)
	h.drain(context.Background())
	data, err = store.GetObject(context.Background(), coordinationDone+event.ID+".json")
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(data, &d)
	if d.Status != "failed" || d.FailureEventID != "$failure" || projected != 2 {
		t.Fatal("failure projection did not recover")
	}
}

func TestCoordinationReadyRequiresAllExecutionLeaves(t *testing.T) {
	for _, status := range []string{"planned", "submitted", "completed"} {
		t.Run(status, func(t *testing.T) {
			h, s := coordinationFixture(t)
			p := map[string]any{"task_id": "p1", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "plan_type": "dag", "room_id": "!task:test", "tasks": []any{map[string]any{"task_id": "parent", "status": "planned"}, map[string]any{"task_id": "t1", "parent_task_id": "parent", "status": status}}}
			putTaskRecord(s, "teams/alpha/shared/tasks/p1/meta.json", p)
			got, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "main_task_ready"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
			if status != "completed" {
				if err == nil {
					t.Fatal("unaccepted leaf allowed closure")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Recipient != "@lead:test" || coordinationSession(got) != "coordination-close-task:p1:"+got.ID {
				t.Fatal("closure was not routed to the registered Leader")
			}
			if !strings.Contains(got.Text, "accepted_results") {
				t.Fatal("closure lacked accepted result context")
			}
		})
	}
}

func TestCoordinationPausedDeliveryDoesNotExpireByWallClock(t *testing.T) {
	h, store := coordinationFixture(t)
	projectKey := "teams/alpha/shared/tasks/p1/meta.json"
	p, _ := h.read(context.Background(), projectKey)
	p["status"] = "paused"
	putTaskRecord(store, projectKey, p)
	event, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	d := coordinationDelivery{Event: event, Status: "queued", Created: time.Now().Add(-24 * time.Hour)}
	data, _ := json.Marshal(d)
	key := coordinationPending + event.ID + ".json"
	_ = store.PutObject(context.Background(), key, data)
	h.projectEvent = func(context.Context, coordinationEvent, string, string, string, string, string) (string, error) {
		t.Error("paused delivery was reported as a failure")
		return "$unexpected", nil
	}
	h.drain(context.Background())
	data, err = store.GetObject(context.Background(), key)
	if err != nil {
		t.Fatal("paused delivery disappeared from the durable queue")
	}
	_ = json.Unmarshal(data, &d)
	if d.Status != "queued" || d.NativeID != "" || d.Error != "" {
		t.Fatalf("paused receipt: %+v", d)
	}
}

func TestCoordinationUsesRuntimeExecutionBudget(t *testing.T) {
	if _, forced := coordinationPayload(coordinationEvent{MainTaskID: "p1", Kind: "task_assigned"})["timeout"]; forced {
		t.Fatal("transport imposed a short execution deadline instead of the runtime budget")
	}
}

func TestCoordinationPlanHintsUseCanonicalState(t *testing.T) {
	h, s := coordinationFixture(t)
	key := "teams/alpha/shared/tasks/p1/meta.json"
	b, _ := s.GetObject(context.Background(), key)
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	p["plan_type"] = "loop"
	p["dispatch_mode"] = "automatic"
	putTaskRecord(s, key, p)
	e, err := h.resolve(context.Background(), coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1", PlanType: "dag", DispatchMode: "manual"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	meta := coordinationPayload(e)["channel_meta"].(map[string]any)["teamharness_coordination"].(map[string]any)
	if meta["plan_type"] != "loop" || meta["dispatch_mode"] != "automatic" {
		t.Fatal("plan hints did not use canonical state")
	}
	e.Kind = "task_submitted"
	input := coordinationPayload(e)["input"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(input, "common task tool") || strings.Contains(input, "check_task") {
		t.Fatal("Review must use the common Task protocol even with Project metadata")
	}
}

func TestMainTaskCoordinationDoesNotRequireProject(t *testing.T) {
	h, store := coordinationFixture(t)
	main := map[string]any{"task_id": "main1", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "room_id": "!main1:test", "dispatch_mode": "automatic", "plan_type": "dag", "tasks": []any{map[string]any{"task_id": "leaf1", "parent_task_id": "main1", "status": "completed"}}, "reply_route": map[string]any{"target_user": "@manager:test"}, "requester_reply_route": map[string]any{"target_session": "!human:test", "target_user": "@human:test"}}
	putTaskRecord(store, "teams/alpha/shared/tasks/main1/meta.json", main)
	putTaskRecord(store, "teams/alpha/shared/tasks/leaf1/meta.json", map[string]any{"task_id": "leaf1", "main_task_id": "main1", "parent_task_id": "main1", "assigned_to": "@worker:test", "status": "completed", "notifyTxn": "d1", "submission_id": "s1", "summary": "Accepted leaf"})
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	ready, err := h.resolve(context.Background(), coordinationEvent{Kind: "main_task_ready", MainTaskID: "main1"}, caller)
	if err != nil || ready.RoomID != "!main1:test" {
		t.Fatalf("no-project main rejected: %+v %v", ready, err)
	}
	if coordinationSession(ready) != "coordination-close-task:main1:"+ready.ID {
		t.Fatal("main task lost its independent closure session")
	}
	main["status"] = "completed"
	putTaskRecord(store, "teams/alpha/shared/tasks/main1/meta.json", main)
	_ = store.PutObject(context.Background(), "teams/alpha/shared/tasks/main1/result.md", []byte("Accepted final report"))
	final, err := h.resolve(context.Background(), coordinationEvent{Kind: "main_task_completed", MainTaskID: "main1"}, caller)
	if err != nil || final.FinalReport != "Accepted final report" || final.RequesterRoute["target_session"] != "!human:test" {
		t.Fatalf("wrong final report scope: %+v %v", final, err)
	}
}

func TestMainTasksInOneProjectCloseIndependently(t *testing.T) {
	h, store := coordinationFixture(t)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	ids := []string{}
	for _, id := range []string{"main-a", "main-b"} {
		p := map[string]any{"task_id": id, "task_kind": "main", "team_id": "alpha", "main_task_id": "p1", "status": "in_progress", "room_id": "!" + id + ":test", "tasks": []any{map[string]any{"task_id": id + "-leaf", "status": "completed"}}}
		putTaskRecord(store, "teams/alpha/shared/tasks/"+id+"/meta.json", p)
		putTaskRecord(store, "teams/alpha/shared/tasks/"+id+"-leaf/meta.json", map[string]any{"task_id": id + "-leaf", "main_task_id": id, "status": "completed"})
		e, err := h.resolve(context.Background(), coordinationEvent{Kind: "main_task_ready", MainTaskID: id}, caller)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, e.ID)
	}
	if ids[0] == ids[1] {
		t.Fatal("independent main tasks share a closure fence")
	}
}

func TestMainTaskRejectsCrossMainChildAndUnacceptedClosure(t *testing.T) {
	h, store := coordinationFixture(t)
	putTaskRecord(store, "teams/alpha/shared/tasks/main1/meta.json", map[string]any{"task_id": "main1", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "room_id": "!main:test", "tasks": []any{map[string]any{"task_id": "t1", "status": "submitted"}}})
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	for _, e := range []coordinationEvent{{Kind: "task_assigned", MainTaskID: "main1", TaskID: "t1", DeliveryID: "delegate-1"}, {Kind: "main_task_ready", MainTaskID: "main1"}} {
		if _, err := h.resolve(context.Background(), e, caller); err == nil {
			t.Fatal("cross-main child or unaccepted closure admitted")
		}
	}
}

// r1TestService stands up the fake task-service surface the coordination
// tests point a service-authoritative backend at (face-1
// tests): rows are served from the map by task id, missing ids answer 404.
func r1TestService(t *testing.T, rows map[string]string) *r1TaskStateBackend {
	t.Helper()
	mux := http.NewServeMux()
	for id, body := range rows {
		mux.HandleFunc("GET /internal/v1/tasks/"+id, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, body)
		})
	}
	mux.HandleFunc("GET /internal/v1/{id}", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"task not found"}`, http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cl, err := taskforge.NewClient(srv.URL, "test-secret")
	if err != nil {
		t.Fatalf("taskforge.NewClient: %v", err)
	}
	return newR1TaskStateBackend(&R1Dependencies{Client: cl, Audience: "agentteams-service"}, newTaskStateMemoryStore())
}

// face 1+2: with a service-authoritative task-state backend
// and NO task document in the object store at all, the main-task-form
// task_assigned event resolves both documents from the service rows - the
// face-2 row-column overlay (project_uid/assignee_id -> project_id/
// assigned_to) carries the coordination identity that used to 503.
func TestCoordinationMainTaskFormResolvesFromServiceRow(t *testing.T) {
	h, store := coordinationFixture(t)
	h.deps.TaskStateBackend = r1TestService(t, map[string]string{
		"m-1": `{"id":"m-1","status":"active","task_kind":"main","team_id":"alpha","project_uid":"p1","metadata_json":{"task_id":"m-1","project_id":"p1","room_id":"!m:test","tasks":[{"task_id":"t-1","title":"Node"}]}}`,
		"t-1": `{"id":"t-1","status":"assigned","project_uid":"p1","team_id":"alpha","main_task_id":"m-1","assignee_id":"@worker:test","metadata_json":{"notifyTxn":"delegate-1"}}`,
	})
	if b, err := store.GetObject(context.Background(), "teams/alpha/shared/tasks/t-1/meta.json"); err == nil {
		t.Fatalf("premise violated: object store carries task document %q", string(b))
	}
	e, err := h.resolve(context.Background(), coordinationEvent{Kind: "task_assigned", ProjectID: "p1", MainTaskID: "m-1", TaskID: "t-1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatalf("service-row resolve failed (DEF-COORD-503 chain): %v", err)
	}
	if e.Recipient != "@worker:test" || e.RoomID != "!m:test" || e.ProjectID != "p1" {
		t.Fatalf("resolved event = %+v", e)
	}
}

// face-1 fallback: a task whose row does not exist (pre-
// cutover file-only task) still resolves from the classic object-store
// document when the backend answers 404 - byte-compatible behavior with
// the pre-fix file-mode path.
func TestCoordinationTaskFormFallsBackToStoreOnRowMiss(t *testing.T) {
	h, _ := coordinationFixture(t)
	h.deps.TaskStateBackend = r1TestService(t, nil) // every id answers 404
	e, err := h.resolve(context.Background(), coordinationEvent{Kind: "task_assigned", ProjectID: "p1", TaskID: "t1", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err != nil {
		t.Fatalf("row-miss fallback resolve failed: %v", err)
	}
	if e.Recipient != "@worker:test" {
		t.Fatalf("fallback event = %+v", e)
	}
}

// face-1 no-line semantics: backend row missing AND no
// object-store document = the classic os.ErrNotExist failure surfaces
// unchanged (the conservative admission semantics stay).
func TestCoordinationTaskFormNoLineKeepsClassicError(t *testing.T) {
	h, _ := coordinationFixture(t)
	h.deps.TaskStateBackend = r1TestService(t, nil)
	_, err := h.resolve(context.Background(), coordinationEvent{Kind: "task_assigned", ProjectID: "p1", TaskID: "ghost", DeliveryID: "delegate-1"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
	if err == nil {
		t.Fatal("missing document admitted")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist semantics, got: %v", err)
	}
}
