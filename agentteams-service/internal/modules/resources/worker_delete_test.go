package resources

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

type deleteTestStore struct {
	*fakeStore
	softDeleteCalls int
	lastDeleteName  string
	lastDeleteVer   int64
	lastDeleteAudit *AuditMeta
	softDeleteErr   error
}

func (s *deleteTestStore) SoftDelete(_ context.Context, name string, expectedVersion int64, a *AuditMeta) error {
	s.softDeleteCalls++
	s.lastDeleteName = name
	s.lastDeleteVer = expectedVersion
	s.lastDeleteAudit = a
	if s.softDeleteErr != nil {
		return s.softDeleteErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rows[name]; !ok {
		return ErrNotFound
	}
	delete(s.rows, name)
	return nil
}

func deleteTestHandler(store *deleteTestStore, memberships *fakeMemberships) *Handler {
	if memberships == nil {
		memberships = &fakeMemberships{byName: map[string]*WorkerMembership{}}
	}
	return &Handler{
		Store:       store,
		Memberships: memberships,
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestDeleteWorkerNative(t *testing.T) {
	store := &deleteTestStore{fakeStore: newFakeStore(hSeedWorker("w1", "team-a"))}
	h := deleteTestHandler(store, nil)
	rec := hServe(h, http.MethodDelete, "/api/v1/workers/w1", "", adminID(), nil)
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("delete = %d %q", rec.Code, rec.Body.String())
	}
	if store.softDeleteCalls != 1 || store.lastDeleteName != "w1" || store.lastDeleteVer != 1 {
		t.Fatalf("soft delete = %d calls name=%q version=%d", store.softDeleteCalls, store.lastDeleteName, store.lastDeleteVer)
	}
	if store.lastDeleteAudit == nil || store.lastDeleteAudit.Action != "worker.delete" {
		t.Fatalf("audit = %+v", store.lastDeleteAudit)
	}
	if _, err := store.Get(context.Background(), "w1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("worker still visible: %v", err)
	}

	rec = hServe(h, http.MethodDelete, "/api/v1/workers/w1", "", adminID(), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d, want 404", rec.Code)
	}
}

func TestDeleteWorkerNativeGates(t *testing.T) {
	store := &deleteTestStore{fakeStore: newFakeStore(hSeedWorker("w1", "team-a"), hSeedWorker("w2", "team-a"))}
	memberships := &fakeMemberships{byName: map[string]*WorkerMembership{
		"w2": {WorkerName: "w2", TeamUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", TeamSlug: "team-a", Role: "worker"},
	}}
	h := deleteTestHandler(store, memberships)

	rec := hServe(h, http.MethodDelete, "/api/v1/workers/w1", "", humanL2ID(), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("human delete = %d, want 403", rec.Code)
	}
	if store.softDeleteCalls != 0 {
		t.Fatal("forbidden delete touched store")
	}

	rec = hServe(h, http.MethodDelete, "/api/v1/workers/w2", "", adminID(), nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "worker is a member of team team-a") {
		t.Fatalf("member delete = %d %s", rec.Code, rec.Body.String())
	}
	if store.softDeleteCalls != 0 {
		t.Fatal("member delete touched store")
	}

	rec = hServe(h, http.MethodDelete, "/api/v1/workers/missing", "", managerID(), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing delete = %d, want 404", rec.Code)
	}
}

func TestDeleteWorkerNativeConflictRetriesOnce(t *testing.T) {
	store := &deleteTestStore{
		fakeStore:     newFakeStore(hSeedWorker("w1", "team-a")),
		softDeleteErr: ErrConflict,
	}
	h := deleteTestHandler(store, nil)
	rec := hServe(h, http.MethodDelete, "/api/v1/workers/w1", "", adminID(), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflict = %d, want 409", rec.Code)
	}
	if store.softDeleteCalls != 2 {
		t.Fatalf("retry calls = %d, want 2", store.softDeleteCalls)
	}
}
