package server

import (
	"context"
	"encoding/json"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

func f044LargeHandoffEvent() coordinationEvent {
	return coordinationEvent{
		Kind: "handoff", Protocol: "task/v1", ID: "0123456789abcdef0123456789abcdef",
		Actor: "@manager:test", Recipient: "@lead:test", ActorName: "default", ActorRole: authpkg.RoleManager,
		RecipientName: "lead", RecipientKind: "worker", RecipientRuntime: "qwenpaw",
		RoomID: "!room:test", Team: "alpha", StorageTeam: "alpha", OriginEventID: "origin-1",
		SourceRoute: map[string]any{"target_session": "!source:test", "target_user": "@human:test"},
		Tasks:       []mainTaskRequest{{TaskID: "main-1", Title: "PA-02", Spec: strings.Repeat("x", 42000)}},
	}
}

func TestLegacyHandoffPreservesPendingTaskWithoutRestartingTaskFlow(t *testing.T) {
	e := f044LargeHandoffEvent()
	e.Protocol = ""
	full, err := json.Marshal(coordinationPayload(e))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(full), "start_task") || !strings.Contains(string(full), "task plan") || !strings.Contains(string(full), "main-1") {
		t.Fatal("pending handoff must reuse the registered Task through the common protocol")
	}
}

// The Matrix wire payload must stay small even when the handoff task
// spec is E-H-sized; the full payload remains available from the receipt.
func TestMatrixHandoffNotificationStaysBelowPDULimit(t *testing.T) {
	e := f044LargeHandoffEvent()
	content := fitMatrixNotification(e, coordinationMatrixNotification(e, map[string]any{}))
	n := matrixContentBytes(content)
	t.Logf("42KB-spec handoff wire content = %d bytes", n)
	if n > matrixNotificationBudgetBytes {
		t.Fatalf("handoff wire content = %d bytes, want <= %d", n, matrixNotificationBudgetBytes)
	}
	wire := coordinationMap(content, "org.agentteams.coordination")
	meta := coordinationMap(wire, "channel_meta")
	if _, ok := meta["teamharness_main_tasks"]; ok {
		t.Fatal("wire payload must not duplicate full task specs")
	}
	if _, ok := wire["input"]; ok {
		t.Fatal("wire payload must not embed control.input; the runtime must use the receipt's canonical input")
	}
	pointer, _ := wire["text"].(string)
	if !strings.Contains(pointer, e.ID) {
		t.Fatalf("wire payload lost the receipt pointer: %q", pointer)
	}
	if body, _ := content["body"].(string); !strings.Contains(body, "main-1") {
		t.Fatalf("handoff body lost the task pointer: %q", body)
	}
	if coordinationString(wire, "session_id") != coordinationSession(e) {
		t.Fatal("wire payload lost session_id")
	}
	coord := coordinationMap(meta, "teamharness_coordination")
	if coordinationString(coord, "id") != e.ID || coordinationString(coord, "kind") != "handoff" {
		t.Fatal("wire payload lost coordination identity")
	}
	if meta["sender_id"] != e.Actor || meta["agent_matrix_user_id"] != e.Recipient || meta["room_id"] != e.RoomID {
		t.Fatal("wire payload lost sender/recipient/room")
	}
	full, err := json.Marshal(coordinationPayload(e))
	if err != nil {
		t.Fatal(err)
	}
	if len(full) < len(e.Tasks[0].Spec) {
		t.Fatal("receipt payload lost the full task spec")
	}
	if strings.Contains(string(full), "start_task") || !strings.Contains(string(full), "main-1") {
		t.Fatal("receipt payload lost task content")
	}
}

func TestFitMatrixNotificationCompactsOversizeContent(t *testing.T) {
	e := f044LargeHandoffEvent()
	k := map[string]any{
		"msgtype":                     "m.text",
		"body":                        strings.Repeat("y", 70000),
		"org.agentteams.coordination": map[string]any{"session_id": coordinationSession(e)},
	}
	fit := fitMatrixNotification(e, k)
	if n := matrixContentBytes(fit); n > matrixNotificationBudgetBytes {
		t.Fatalf("compacted content = %d bytes, want <= %d", n, matrixNotificationBudgetBytes)
	}
	compact, ok := fit["org.agentteams.coordination"].(map[string]any)
	if !ok {
		t.Fatal("compacted content lost the receipt pointer")
	}
	if _, ok := compact["input"]; ok {
		t.Fatal("compacted control must drop input so oversized specs cannot survive the fallback")
	}
}

func f044TestHandler(t *testing.T, homeserverURL string) *CoordinationHandler {
	t.Helper()
	creds := &service.FileCredentialStore{Dir: t.TempDir()}
	if err := creds.Save(context.Background(), "default", &service.WorkerCredentials{MatrixToken: "test-manager-token"}); err != nil {
		t.Fatal(err)
	}
	return NewCoordinationHandler(ServerDeps{
		Provisioner:  service.NewProvisioner(service.ProvisionerConfig{Creds: creds}),
		MatrixConfig: matrix.Config{ServerURL: homeserverURL},
	})
}

func TestSendMatrixEventReturnsTypedHTTPFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-manager-token" {
			t.Errorf("authorization = %q", got)
		}
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte(`{"errcode":"M_TOO_LARGE","error":"M_TOO_LARGE: PDU exceeds 65535 bytes"}`))
	}))
	defer srv.Close()
	h := f044TestHandler(t, srv.URL)
	_, err := h.sendMatrixEvent(context.Background(), "manager", "default", "!room:test", "txn-1", "m.room.message", map[string]any{"msgtype": "m.text", "body": "x"}, false)
	me, ok := err.(*matrixSendError)
	if !ok {
		t.Fatalf("error = %T %v, want *matrixSendError", err, err)
	}
	if me.StatusCode != http.StatusRequestEntityTooLarge || me.ErrCode != "M_TOO_LARGE" {
		t.Fatalf("status/errcode = %d/%q", me.StatusCode, me.ErrCode)
	}
	if me.PDUBytes <= 0 {
		t.Fatalf("PDUBytes = %d", me.PDUBytes)
	}
	if !strings.Contains(err.Error(), "M_TOO_LARGE") || !strings.Contains(err.Error(), "413") {
		t.Fatalf("error detail lost cause: %v", err)
	}
}

func TestMatrixFailureClassification(t *testing.T) {
	if !matrixSendFailurePermanent(&matrixSendError{StatusCode: http.StatusRequestEntityTooLarge, ErrCode: "M_TOO_LARGE"}) {
		t.Fatal("413 must be permanent")
	}
	if !matrixSendFailurePermanent(&matrixSendError{StatusCode: http.StatusForbidden, ErrCode: "M_USER_DEACTIVATED"}) {
		t.Fatal("deactivated account must be permanent")
	}
	if !matrixAuthRefreshable(&matrixSendError{StatusCode: http.StatusUnauthorized, ErrCode: "M_UNKNOWN_TOKEN"}, authpkg.RoleManager) {
		t.Fatal("manager 401 should attempt one token refresh")
	}
	if matrixAuthRefreshable(&matrixSendError{StatusCode: http.StatusUnauthorized}, authpkg.RoleTeamLeader) {
		t.Fatal("non-manager auth failure must not refresh the manager token")
	}
	if matrixSendFailurePermanent(&matrixSendError{StatusCode: http.StatusServiceUnavailable}) {
		t.Fatal("503 should stay retryable")
	}
	if matrixSendFailurePermanent(&matrixSendError{StatusCode: 0, ErrorText: "connection refused"}) {
		t.Fatal("network error should stay retryable")
	}
}

func TestMatrixTokenFetchFailureIsRetryable(t *testing.T) {
	err := &matrixSendError{TokenFetch: true, ErrorText: "read credential: i/o timeout"}
	if matrixSendFailurePermanent(err) {
		t.Fatal("local credential read failure must stay retryable")
	}
	if matrixAuthRefreshable(err, authpkg.RoleManager) {
		t.Fatal("local credential read failure must not trigger the manager token refresh")
	}
	if got := err.Error(); !strings.Contains(got, "matrix token unavailable") || strings.Contains(got, "status=") {
		t.Fatalf("unexpected message: %q", got)
	}
	if !matrixSendFailurePermanent(&matrixSendError{StatusCode: http.StatusUnauthorized}) {
		t.Fatal("a real 401 must still be permanent")
	}
}

func TestMatrixSendErrorTruncatesOnRuneBoundary(t *testing.T) {
	err := &matrixSendError{StatusCode: http.StatusInternalServerError, ErrorText: strings.Repeat("错", 200)}
	got := err.Error()
	if !utf8.ValidString(got) {
		t.Fatalf("error text is not valid UTF-8: %q", got)
	}
	if strings.ContainsRune(got, utf8.RuneError) || !strings.HasSuffix(got, "...") {
		t.Fatalf("unexpected truncation: %q", got)
	}
	if !strings.Contains(got, "status=500") {
		t.Fatalf("status lost: %q", got)
	}
}
