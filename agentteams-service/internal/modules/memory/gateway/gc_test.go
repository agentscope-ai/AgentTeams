package gateway

import (
	"context"
	"errors"
	"testing"
	"time"
)

// gc_test.go exercises the GC worker's sweep invariants against fakes:
// delete only at refcount 0, young-object grace, fail-closed on list/count
// error, delete-failure-as-backlog, and the Run loop shape.

var gcNow = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

// fakeGCStore is an in-memory GCObjectStore with call logs and error
// injection.
type fakeGCStore struct {
	objects      []GCObject
	deleted      []string
	listCalls    int
	listErr      error
	deleteErrFor map[string]error
}

func (f *fakeGCStore) ListObjects(ctx context.Context, prefix string) ([]GCObject, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]GCObject, len(f.objects))
	copy(out, f.objects)
	return out, nil
}

func (f *fakeGCStore) DeleteObject(ctx context.Context, key string) error {
	if err := f.deleteErrFor[key]; err != nil {
		return err
	}
	f.deleted = append(f.deleted, key)
	return nil
}

// fakeRefs is an in-memory RefCounter with error injection.
type fakeRefs struct {
	counts  map[string]int
	failKey string // RefCountForObjectKey fails for exactly this key
}

func (f *fakeRefs) RefCountForObjectKey(ctx context.Context, objectKey string) (int, error) {
	if f.failKey == objectKey {
		return 0, errors.New("count boom")
	}
	return f.counts[objectKey], nil
}

func gcWorkerWith(store *fakeGCStore, refs *fakeRefs) *GCWorker {
	w := NewGCWorker(refs, store)
	w.Now = func() time.Time { return gcNow }
	w.Interval = time.Millisecond
	return w
}

func gcOld() time.Time { return gcNow.Add(-24 * time.Hour) }

func TestGCSweepDeletesOnlyUnreferencedOldObjects(t *testing.T) {
	store := &fakeGCStore{objects: []GCObject{
		{Key: "memory-exports/human/h1/referenced.json", LastModified: gcOld()},
		{Key: "memory-exports/human/h1/orphan.json", LastModified: gcOld()},
		{Key: "memory-exports/team/t1/young.json", LastModified: gcNow.Add(-1 * time.Minute)},
		{Key: "memory-exports/agent/a1/nomtime.json"}, // zero LastModified
	}}
	refs := &fakeRefs{counts: map[string]int{"memory-exports/human/h1/referenced.json": 2}}
	w := gcWorkerWith(store, refs)

	res, err := w.Sweep(context.Background())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(res.Deleted) != 1 || res.Deleted[0] != "memory-exports/human/h1/orphan.json" {
		t.Fatalf("deleted = %v", res.Deleted)
	}
	if len(store.deleted) != 1 || store.deleted[0] != "memory-exports/human/h1/orphan.json" {
		t.Fatalf("store.deleted = %v", store.deleted)
	}
	if res.Scanned != 4 || res.Kept != 3 || res.Failed != 0 {
		t.Fatalf("result = %+v", res)
	}
}

// TestGCSweepFailClosedOnListError pins invariant 4: a listing failure
// deletes nothing.
func TestGCSweepFailClosedOnListError(t *testing.T) {
	store := &fakeGCStore{listErr: errors.New("store down")}
	refs := &fakeRefs{counts: map[string]int{}}
	w := gcWorkerWith(store, refs)
	_, err := w.Sweep(context.Background())
	if err == nil {
		t.Fatal("want list error")
	}
	if len(store.deleted) != 0 {
		t.Fatalf("deleted despite list failure: %v", store.deleted)
	}
}

// TestGCSweepFailClosedOnCountError pins invariant 4 (two-phase): the
// unreferenced-old orphan PRECEDES the failing key in listing order, so a
// pass that deleted it before finishing the count phase would be wrong.
func TestGCSweepFailClosedOnCountError(t *testing.T) {
	store := &fakeGCStore{objects: []GCObject{
		{Key: "memory-exports/human/h1/orphan.json", LastModified: gcOld()},
		{Key: "memory-exports/human/h1/broken.json", LastModified: gcOld()},
	}}
	refs := &fakeRefs{counts: map[string]int{}, failKey: "memory-exports/human/h1/broken.json"}
	w := gcWorkerWith(store, refs)
	_, err := w.Sweep(context.Background())
	if err == nil {
		t.Fatal("want count error")
	}
	if len(store.deleted) != 0 {
		t.Fatalf("deleted despite count failure: %v", store.deleted)
	}
}

// TestGCSweepDeleteFailureIsBacklog pins invariant 4's second half: one
// failed delete does not stop the pass; the object stays (backlog) and
// the sweep continues with the remaining orphans.
func TestGCSweepDeleteFailureIsBacklog(t *testing.T) {
	store := &fakeGCStore{
		objects: []GCObject{
			{Key: "memory-exports/human/h1/failing.json", LastModified: gcOld()},
			{Key: "memory-exports/human/h1/orphan.json", LastModified: gcOld()},
		},
		deleteErrFor: map[string]error{"memory-exports/human/h1/failing.json": errors.New("503")},
	}
	refs := &fakeRefs{counts: map[string]int{}}
	w := gcWorkerWith(store, refs)
	res, err := w.Sweep(context.Background())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if res.Failed != 1 || len(res.Deleted) != 1 || res.Deleted[0] != "memory-exports/human/h1/orphan.json" {
		t.Fatalf("result = %+v", res)
	}
}

func TestGCSweepEmptyPrefix(t *testing.T) {
	store := &fakeGCStore{}
	refs := &fakeRefs{counts: map[string]int{}}
	w := gcWorkerWith(store, refs)
	res, err := w.Sweep(context.Background())
	if err != nil || res.Scanned != 0 || len(res.Deleted) != 0 {
		t.Fatalf("res = %+v err = %v", res, err)
	}
}

// TestGCWorkerRunImmediatePassAndCancel pins the Run shape: one immediate
// pass at start, then exit on ctx cancel.
func TestGCWorkerRunImmediatePassAndCancel(t *testing.T) {
	store := &fakeGCStore{}
	refs := &fakeRefs{counts: map[string]int{}}
	w := gcWorkerWith(store, refs)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if store.listCalls < 1 {
		t.Fatalf("list calls = %d, want >= 1", store.listCalls)
	}
}
