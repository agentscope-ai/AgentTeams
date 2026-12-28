//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"testing"
)

// TestWorkerImport covers R2-4c: new rows are created without an outbox
// event, re-imports skip, --force updates spec/status while keeping
// generation, and malformed/deleted rows do not materialize.
func TestWorkerImport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	doc := json.RawMessage(`{
	  "metadata": {"name": "imp-worker", "uid": "crd-w"},
	  "spec": {"workerName": "Imported", "model": "m1", "runtime": "qwenpaw", "env": {"FOO": "bar"}, "skills": ["s1"]},
	  "status": {"phase": "Running", "containerState": "running", "matrixUserID": "@w:mtx", "roomID": "!r:mtx", "agentStatus": "idle", "runningTaskCount": 2}
	}`)
	res, err := h.store.ImportWorkers(ctx, []json.RawMessage{doc}, false)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res.Created != 1 || res.Updated != 0 || res.Skipped != 0 {
		t.Fatalf("first import = %+v", res)
	}
	if got := h.count(t, "ops.outbox"); got != 0 {
		t.Fatalf("outbox = %d, want 0 (import must not provision)", got)
	}
	w, err := h.store.Get(ctx, "imp-worker")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if w.Model != "m1" || w.Env["FOO"] != "bar" || w.ObservedPhase != "Running" || w.MatrixUserID != "@w:mtx" {
		t.Fatalf("imported worker = %+v", w)
	}
	if w.Generation != 1 || w.Version != 1 {
		t.Fatalf("gen/ver = %d/%d", w.Generation, w.Version)
	}
	if w.RunningTaskCount == nil || *w.RunningTaskCount != 2 {
		t.Fatalf("runningTaskCount = %v", w.RunningTaskCount)
	}
	// B+ (R4b grants G1): worker_uid is issued once at first import.
	if len(w.WorkerUID) != 26 {
		t.Fatalf("worker_uid = %q, want 26-char ULID", w.WorkerUID)
	}
	uidFirst := w.WorkerUID

	res, err = h.store.ImportWorkers(ctx, []json.RawMessage{doc}, false)
	if err != nil || res.Skipped != 1 {
		t.Fatalf("re-import = %+v err=%v", res, err)
	}

	doc2 := json.RawMessage(`{
	  "metadata": {"name": "imp-worker", "uid": "crd-w"},
	  "spec": {"workerName": "Imported", "model": "m2", "runtime": "qwenpaw"},
	  "status": {"phase": "Sleeping"}
	}`)
	res, err = h.store.ImportWorkers(ctx, []json.RawMessage{doc2}, true)
	if err != nil || res.Updated != 1 {
		t.Fatalf("force import = %+v err=%v", res, err)
	}
	w2, err := h.store.Get(ctx, "imp-worker")
	if err != nil || w2.WorkerUID != uidFirst {
		t.Fatalf("worker_uid changed on update: %q -> %q", uidFirst, w2.WorkerUID)
	}
	w, err = h.store.Get(ctx, "imp-worker")
	if err != nil {
		t.Fatalf("get after force: %v", err)
	}
	if w.Model != "m2" || w.ObservedPhase != "Sleeping" {
		t.Fatalf("force-updated worker = %+v", w)
	}
	if w.Generation != 1 || w.Version != 2 {
		t.Fatalf("force gen/ver = %d/%d, want 1/2", w.Generation, w.Version)
	}
	if got := h.count(t, "ops.outbox"); got != 0 {
		t.Fatalf("outbox after force = %d, want 0", got)
	}

	res, err = h.store.ImportWorkers(ctx, []json.RawMessage{json.RawMessage(`{"metadata":{}}`)}, false)
	if err != nil || len(res.Errors) != 1 {
		t.Fatalf("bad item = %+v err=%v", res, err)
	}

	if _, err := h.store.Create(ctx, worker("deleted-w"), meta("worker.create")); err != nil {
		t.Fatalf("create deleted-w: %v", err)
	}
	if err := h.store.SoftDelete(ctx, "deleted-w", 1, meta("worker.delete")); err != nil {
		t.Fatalf("delete deleted-w: %v", err)
	}
	deletedDoc := json.RawMessage(`{"metadata":{"name":"deleted-w"},"spec":{"model":"x","runtime":"qwenpaw"},"status":{}}`)
	res, err = h.store.ImportWorkers(ctx, []json.RawMessage{deletedDoc}, true)
	if err != nil || res.Skipped != 1 {
		t.Fatalf("deleted import = %+v err=%v", res, err)
	}
	res, err = h.store.ImportWorkersForProjection(ctx, []json.RawMessage{deletedDoc})
	if err != nil || res.Updated != 1 {
		t.Fatalf("projection restore = %+v err=%v", res, err)
	}
	if w, err = h.store.Get(ctx, "deleted-w"); err != nil {
		t.Fatalf("get restored worker: %v", err)
	}
	if w.Model != "x" {
		t.Fatalf("restored worker = %+v", w)
	}
}
