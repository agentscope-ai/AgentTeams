package resources

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

type fakeManagerStore struct {
	records []*ManagerRecord
	err     error
}

func (f *fakeManagerStore) ListManagers(context.Context) ([]*ManagerRecord, error) {
	return f.records, f.err
}

func (f *fakeManagerStore) GetManager(_ context.Context, name string) (*ManagerRecord, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, rec := range f.records {
		if rec.Name == name {
			return rec, nil
		}
	}
	return nil, ErrNotFound
}

func managerRecordForTest() *ManagerRecord {
	return &ManagerRecord{
		ManagerUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		Name:       "manager",
		Document: []byte(`{
			"metadata":{"name":"manager"},
			"spec":{"approvalMode":"ask","model":"model-a","runtime":"qwenpaw","env":{"FOO":"bar"},"state":"Sleeping"},
			"status":{"ready":true,"phase":"Running","matrixUserID":"@mgr:mtx","roomID":"!mgr-dm:mtx","version":"1.2.8","message":"ok","welcomeSent":true}
		}`),
	}
}

func TestManagerHandlerReads(t *testing.T) {
	h := &Handler{
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Managers: &fakeManagerStore{records: []*ManagerRecord{managerRecordForTest()}},
	}

	rec := hServe(h, http.MethodGet, "/api/v1/managers", "", managerID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":1`) || !strings.Contains(rec.Body.String(), `"roomID":"!mgr-dm:mtx"`) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"env"`) {
		t.Fatalf("list leaked env: %s", rec.Body.String())
	}

	rec = hServe(h, http.MethodGet, "/api/v1/managers/manager", "", managerID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"Sleeping"`) ||
		!strings.Contains(rec.Body.String(), `"envEditable":true`) || !strings.Contains(rec.Body.String(), `"FOO":"bar"`) {
		t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
	}

	rec = hServe(h, http.MethodGet, "/api/v1/managers/manager", "", humanL2ID(), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("human read = %d, want 403", rec.Code)
	}
	rec = hServe(h, http.MethodGet, "/api/v1/managers", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d, want 401", rec.Code)
	}
	rec = hServe(h, http.MethodGet, "/api/v1/managers/missing", "", managerID(), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing = %d, want 404", rec.Code)
	}
}

func TestManagerRoomIDScopedToHuman(t *testing.T) {
	base := &ManagerRecord{
		Name:     "manager",
		Document: []byte(`{"metadata":{"name":"manager"},"spec":{"model":"m"},"status":{"roomID":"!mgr-dm:mtx"}}`),
	}
	mkHandler := func(labels string) *Handler {
		doc := `{"metadata":{"name":"admin","labels":` + labels + `},"spec":{"permissionLevel":1},"status":{"matrixUserID":"@admin:mtx","managerRooms":{"manager":"!own-dm:mtx"}}}`
		return &Handler{
			Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
			Managers: &fakeManagerStore{records: []*ManagerRecord{base}},
			Humans:   &fakeHumanStore{records: []*HumanRecord{{Username: "admin", Document: []byte(doc)}}},
		}
	}

	rec := hServe(mkHandler(`{}`), http.MethodGet, "/api/v1/managers/manager", "", adminID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"roomID":"!own-dm:mtx"`) {
		t.Fatalf("non-system-admin room = %d %s", rec.Code, rec.Body.String())
	}
	rec = hServe(mkHandler(`{"agentteams.io/system-admin":"true"}`), http.MethodGet, "/api/v1/managers/manager", "", adminID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"roomID":"!mgr-dm:mtx"`) {
		t.Fatalf("system-admin room = %d %s", rec.Code, rec.Body.String())
	}

	// A caller with a stale Matrix identity must not see another admin's DM.
	stale := &identity.Identity{Role: identity.RoleAdmin, Username: "admin", MatrixUserID: "@other:mtx"}
	rec = hServe(mkHandler(`{}`), http.MethodGet, "/api/v1/managers/manager", "", stale, nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"roomID"`) {
		t.Fatalf("stale identity leaked room = %d %s", rec.Code, rec.Body.String())
	}
}

type fakeManagerRefresher struct {
	lists int
	gets  []string
}

func (f *fakeManagerRefresher) RefreshManager(_ context.Context, name, _ string) error {
	f.gets = append(f.gets, name)
	return nil
}

func (f *fakeManagerRefresher) RefreshManagers(context.Context, string) error {
	f.lists++
	return nil
}

func TestManagerHandlerReadThrough(t *testing.T) {
	refresher := &fakeManagerRefresher{}
	h := &Handler{
		Log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		Managers:       &fakeManagerStore{records: []*ManagerRecord{managerRecordForTest()}},
		ManagerRefresh: refresher,
	}
	rec := hServe(h, http.MethodGet, "/api/v1/managers", "", managerID(), nil)
	if rec.Code != http.StatusOK || refresher.lists != 1 {
		t.Fatalf("list = %d refresh lists=%d", rec.Code, refresher.lists)
	}
	rec = hServe(h, http.MethodGet, "/api/v1/managers/manager", "", managerID(), nil)
	if rec.Code != http.StatusOK || len(refresher.gets) != 1 || refresher.gets[0] != "manager" {
		t.Fatalf("get = %d refresh gets=%v", rec.Code, refresher.gets)
	}
	// Unauthorized callers must not trigger controller traffic.
	rec = hServe(h, http.MethodGet, "/api/v1/managers", "", humanL2ID(), nil)
	if rec.Code != http.StatusForbidden || refresher.lists != 1 {
		t.Fatalf("human list = %d refresh lists=%d", rec.Code, refresher.lists)
	}
}

type fakeManagerDelete struct {
	deleted []string
	err     error
}

func (f *fakeManagerDelete) SoftDeleteManager(_ context.Context, name string) error {
	if f.err != nil {
		return f.err
	}
	f.deleted = append(f.deleted, name)
	return nil
}

func TestManagerNativeDelete(t *testing.T) {
	del := &fakeManagerDelete{}
	h := &Handler{
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		Managers:      &fakeManagerStore{records: []*ManagerRecord{managerRecordForTest()}},
		ManagerDelete: del,
	}
	rec := hServe(h, http.MethodDelete, "/api/v1/managers/manager", "", managerID(), nil)
	if rec.Code != http.StatusNoContent || len(del.deleted) != 1 || del.deleted[0] != "manager" {
		t.Fatalf("delete = %d deleted=%v", rec.Code, del.deleted)
	}
	rec = hServe(h, http.MethodDelete, "/api/v1/managers/manager", "", humanL2ID(), nil)
	if rec.Code != http.StatusForbidden || len(del.deleted) != 1 {
		t.Fatalf("human delete = %d deleted=%v", rec.Code, del.deleted)
	}
	rec = hServe(h, http.MethodDelete, "/api/v1/managers/missing", "", managerID(), nil)
	// The fake deleter accepts every name; the real SQLStore returns
	// ErrNotFound. This case is covered in the store test.
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete missing setup = %d", rec.Code)
	}
	del.err = ErrNotFound
	rec = hServe(h, http.MethodDelete, "/api/v1/managers/missing", "", managerID(), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing = %d, want 404", rec.Code)
	}
}
