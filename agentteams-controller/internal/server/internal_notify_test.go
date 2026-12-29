package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
)

// notifyTestMatrix records the notification the controller sends to the task
// room; only the methods the notification handler uses are implemented.
type notifyTestMatrix struct {
	matrix.Client
	roomState    map[string]any
	sentRoom     string
	sentBody     string
	sentMentions []string
	plainRoom    string
	plainBody    string
}

func (m *notifyTestMatrix) GetRoomState(context.Context, string, string, string, string) (map[string]any, error) {
	if m.roomState == nil {
		return nil, nil
	}
	return m.roomState, nil
}

func (m *notifyTestMatrix) SendNotification(_ context.Context, roomID, body string, mentionUserIDs []string) error {
	m.sentRoom, m.sentBody, m.sentMentions = roomID, body, mentionUserIDs
	return nil
}

func (m *notifyTestMatrix) SendMessageAsAdmin(_ context.Context, roomID, body string) error {
	m.plainRoom, m.plainBody = roomID, body
	return nil
}

func notifyTestAPI(t *testing.T, roomState map[string]any) (*internalAPI, *notifyTestMatrix) {
	t.Helper()
	meta, _ := json.Marshal(map[string]any{"task_id": "exec-one", "title": "独立 QA 复跑", "room_id": "!task:test", "main_task_id": "main"})
	matrixClient := &notifyTestMatrix{roomState: roomState}
	return &internalAPI{
		token:      "shared-internal-token",
		matrix:     matrixClient,
		taskReader: serviceAcceptReader{meta: map[string][]byte{"exec-one": meta}},
	}, matrixClient
}

func callSubmittedNotification(t *testing.T, api *internalAPI, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/internal/v1/notify/task-submitted?token=shared-internal-token", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	api.taskSubmittedNotification(recorder, request)
	return recorder
}

// The Leader wake-up must carry a structured Matrix mention: a body-only
// "@user" prefix was delivered but never started an idle Harness turn in the
// live squad7 chain, while a human nudge carrying m.mentions did.
func TestSubmittedNotificationMentionsTheLeader(t *testing.T) {
	api, matrixClient := notifyTestAPI(t, map[string]any{"leaderWorker": map[string]any{"userId": "@pi-lead7:test"}})
	recorder := callSubmittedNotification(t, api, `{"event_kind":"task.submit","event_id":"$e1","task_id":"exec-one"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d %s", recorder.Code, recorder.Body.String())
	}
	if matrixClient.sentRoom != "!task:test" {
		t.Fatalf("notification room = %q", matrixClient.sentRoom)
	}
	if len(matrixClient.sentMentions) != 1 || matrixClient.sentMentions[0] != "@pi-lead7:test" {
		t.Fatalf("notification mentions = %v", matrixClient.sentMentions)
	}
	if !strings.Contains(matrixClient.sentBody, "子任务已提交") || !strings.Contains(matrixClient.sentBody, "exec-one") {
		t.Fatalf("notification body = %q", matrixClient.sentBody)
	}
	if matrixClient.plainBody != "" {
		t.Fatalf("mention-aware send did not replace the plain admin send: %q", matrixClient.plainBody)
	}
}

func TestSubmittedNotificationWithoutLeaderFallsBackToPlainAdminMessage(t *testing.T) {
	api, matrixClient := notifyTestAPI(t, nil)
	if recorder := callSubmittedNotification(t, api, `{"event_kind":"task.submit","event_id":"$e2","task_id":"exec-one"}`); recorder.Code != http.StatusOK {
		t.Fatalf("status = %d %s", recorder.Code, recorder.Body.String())
	}
	if matrixClient.plainRoom != "!task:test" || matrixClient.sentRoom != "" {
		t.Fatalf("plain fallback room=%q mention room=%q", matrixClient.plainRoom, matrixClient.sentRoom)
	}
}

func TestSubmittedNotificationDeduplicatesDeliveries(t *testing.T) {
	api, matrixClient := notifyTestAPI(t, map[string]any{"leaderWorker": map[string]any{"userId": "@pi-lead7:test"}})
	body := `{"event_kind":"task.submit","event_id":"$e3","task_id":"exec-one"}`
	if recorder := callSubmittedNotification(t, api, body); recorder.Code != http.StatusOK {
		t.Fatalf("first delivery = %d %s", recorder.Code, recorder.Body.String())
	}
	matrixClient.sentRoom = ""
	if recorder := callSubmittedNotification(t, api, body); recorder.Code != http.StatusNoContent {
		t.Fatalf("duplicate delivery = %d %s", recorder.Code, recorder.Body.String())
	}
	if matrixClient.sentRoom != "" {
		t.Fatal("duplicate delivery sent a second notification")
	}
}
