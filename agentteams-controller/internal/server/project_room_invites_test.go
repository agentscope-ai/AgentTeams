package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
)

type inviteSyncCall struct {
	roomID       string
	matrixUserID string
}

type inviteSyncTestMatrix struct {
	matrix.Client

	mu       sync.Mutex
	calls    []inviteSyncCall
	errors   map[string]error
	invited  map[string]bool
	sequence []inviteSyncCall
}

func (m *inviteSyncTestMatrix) InviteToRoom(_ context.Context, roomID, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, inviteSyncCall{roomID: roomID, matrixUserID: userID})
	key := roomID + "\x00" + userID
	if err := m.errors[key]; err != nil {
		return err
	}
	// Real Matrix invites are idempotent for already-joined/invited users.
	if !m.invited[key] {
		m.invited[key] = true
		m.sequence = append(m.sequence, inviteSyncCall{roomID: roomID, matrixUserID: userID})
	}
	return nil
}

func (m *inviteSyncTestMatrix) snapshot() (calls []inviteSyncCall, sequence []inviteSyncCall) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]inviteSyncCall(nil), m.calls...), append([]inviteSyncCall(nil), m.sequence...)
}

func newInviteSyncTestMatrix() *inviteSyncTestMatrix {
	return &inviteSyncTestMatrix{errors: map[string]error{}, invited: map[string]bool{}}
}

func TestProjectRoomInviteSyncOnceInvitesDirectHumans(t *testing.T) {
	var gotPath, gotMethod string
	var gotHeaders http.Header
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotHeaders = r.URL.Path, r.Method, r.Header.Clone()
		_, _ = w.Write([]byte(`{"invites":[
			{"room_id":"!room-a:mtx","matrix_user_id":"@alice:mtx"},
			{"room_id":"!room-a:mtx","matrix_user_id":"@alice:mtx"},
			{"room_id":"!room-b:mtx","matrix_user_id":"@bob:mtx"},
			{"room_id":"","matrix_user_id":"@ignored:mtx"},
			{"room_id":"!room-c:mtx","matrix_user_id":""}
		]}`))
	}))
	defer svc.Close()

	matrixClient := newInviteSyncTestMatrix()
	fixed := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	syncer := NewProjectRoomInviteSyncer(matrixClient, svc.URL+"/", "internal-token")
	syncer.Now = func() time.Time { return fixed }
	if !syncer.NeedLeaderElection() {
		t.Fatal("project room invite sync must be leader-only")
	}
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != projectRoomInvitesPath {
		t.Fatalf("request = %s %s, want GET %s", gotMethod, gotPath, projectRoomInvitesPath)
	}
	if got := gotHeaders.Get("Authorization"); got != "Bearer internal-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := gotHeaders.Get(internalTimestampHeader); got != fixed.Format(time.RFC3339) {
		t.Fatalf("timestamp = %q, want %q", got, fixed.Format(time.RFC3339))
	}
	if gotHeaders.Get(internalRequestIDHeader) == "" {
		t.Fatal("request id missing")
	}
	calls, _ := matrixClient.snapshot()
	want := []inviteSyncCall{
		{roomID: "!room-a:mtx", matrixUserID: "@alice:mtx"},
		{roomID: "!room-b:mtx", matrixUserID: "@bob:mtx"},
	}
	if len(calls) != len(want) {
		t.Fatalf("invite calls = %+v, want %+v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("invite call[%d] = %+v, want %+v", i, calls[i], want[i])
		}
	}
}

func TestProjectRoomInviteSyncRepeatIsIdempotent(t *testing.T) {
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"invites":[{"room_id":"!room-a:mtx","matrix_user_id":"@alice:mtx"}]}`))
	}))
	defer svc.Close()

	matrixClient := newInviteSyncTestMatrix()
	syncer := NewProjectRoomInviteSyncer(matrixClient, svc.URL, "internal-token")
	ctx := context.Background()
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("first SyncOnce: %v", err)
	}
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("second SyncOnce: %v", err)
	}
	calls, sequence := matrixClient.snapshot()
	if len(calls) != 2 {
		t.Fatalf("invite attempts = %d, want 2 across two poll cycles", len(calls))
	}
	if len(sequence) != 1 {
		t.Fatalf("distinct accepted invitations = %+v, want 1", sequence)
	}
}

func TestProjectRoomInviteSyncLogsAndContinuesAfterInviteError(t *testing.T) {
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"invites":[
			{"room_id":"!room-a:mtx","matrix_user_id":"@alice:mtx"},
			{"room_id":"!room-b:mtx","matrix_user_id":"@bob:mtx"}
		]}`))
	}))
	defer svc.Close()

	matrixClient := newInviteSyncTestMatrix()
	matrixClient.errors["!room-a:mtx\x00@alice:mtx"] = errors.New("temporary invite failure")
	syncer := NewProjectRoomInviteSyncer(matrixClient, svc.URL, "internal-token")
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	calls, _ := matrixClient.snapshot()
	if len(calls) != 2 {
		t.Fatalf("invite calls = %+v, want both targets attempted", calls)
	}
}

func TestProjectRoomInviteSyncRetriesServiceError(t *testing.T) {
	var serviceCalls int32
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&serviceCalls, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"invites":[{"room_id":"!room-a:mtx","matrix_user_id":"@alice:mtx"}]}`))
	}))
	defer svc.Close()

	matrixClient := newInviteSyncTestMatrix()
	syncer := NewProjectRoomInviteSyncer(matrixClient, svc.URL, "internal-token")
	ctx := context.Background()
	if err := syncer.SyncOnce(ctx); err == nil {
		t.Fatal("500 response did not surface an error")
	}
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("retry SyncOnce: %v", err)
	}
	if got := atomic.LoadInt32(&serviceCalls); got != 2 {
		t.Fatalf("service calls = %d, want 2", got)
	}
	inviteCalls, _ := matrixClient.snapshot()
	if len(inviteCalls) != 1 {
		t.Fatalf("invite calls after retry = %+v, want 1", inviteCalls)
	}
}

func TestProjectRoomInviteSyncDisabledWithoutMatrixClient(t *testing.T) {
	var calls int32
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(`{"invites":[{"room_id":"!room-a:mtx","matrix_user_id":"@alice:mtx"}]}`))
	}))
	defer svc.Close()

	syncer := NewProjectRoomInviteSyncer(nil, svc.URL, "internal-token")
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce without Matrix: %v", err)
	}
	if err := syncer.Start(context.Background()); err != nil {
		t.Fatalf("Start without Matrix: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("service calls = %d, want 0 when Matrix is unavailable", got)
	}
}

func TestProjectRoomInviteSyncStartStopsWithContext(t *testing.T) {
	first := make(chan struct{}, 1)
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case first <- struct{}{}:
		default:
		}
		_, _ = w.Write([]byte(`{"invites":[]}`))
	}))
	defer svc.Close()

	syncer := NewProjectRoomInviteSyncer(newInviteSyncTestMatrix(), svc.URL, "internal-token")
	syncer.Interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- syncer.Start(ctx) }()
	select {
	case <-first:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("sync did not poll before timeout")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sync did not stop with context")
	}
}
