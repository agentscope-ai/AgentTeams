package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

type workerMatrixHistoryFaultStorage struct {
	*ossfake.Memory
	failDeletion bool
}

func (s *workerMatrixHistoryFaultStorage) DeletePrefix(ctx context.Context, prefix string) error {
	if s.failDeletion {
		return errors.New("injected result deletion failure")
	}
	return s.Memory.DeletePrefix(ctx, prefix)
}

func TestWorkerMatrixHistoryResumesItsPageAfterControllerRestart(t *testing.T) {
	storage := &workerMatrixHistoryFaultStorage{Memory: ossfake.NewMemory()}
	store, start, etag := startMatrixStore(t, storage)
	ctx := t.Context()
	var history []WorkerMatrixInput
	for i := 0; i <= workerMatrixHistoryPage; i++ {
		history = append(history, matrixInput(fmt.Sprintf("$delivered-%d", i)))
	}
	state, etag, err := store.Ingest(ctx, "worker", start, etag, WorkerMatrixConsumer{}, history, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range state.Pending {
		row, err := store.Input(ctx, "worker", key)
		if err != nil {
			t.Fatal(err)
		}
		row.Execution = json.RawMessage(`{"state":"active","checkpoint":{"delivery":"delivered"}}`)
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		if err := storage.PutObject(ctx, row.MemberPrefix+"/runtime/matrix/events/"+key+".json", data); err != nil {
			t.Fatal(err)
		}
	}
	// Leave one already-delivered entry indexed, as happens when the previous
	// Controller lost its retirement CAS after it persisted delivery.
	indexedKey := state.Pending[0]
	state.Pending = []string{indexedKey}
	if _, _, err := store.commit(ctx, state, etag); err != nil {
		t.Fatal(err)
	}
	countReclaimed := func() int {
		t.Helper()
		count := 0
		for _, source := range history {
			row, err := store.Input(ctx, "worker", WorkerMatrixEventKey(source.RoomID, source.EventID))
			if err != nil {
				t.Fatal(err)
			}
			if row.Input.Content["body"] == nil {
				count++
			}
		}
		return count
	}
	storage.failDeletion = true
	if err := store.ReclaimHistory(ctx, "worker", start); err == nil || countReclaimed() != 0 {
		t.Fatalf("failed cleanup acknowledged progress: %v", err)
	}
	storage.failDeletion = false
	if err := store.ReclaimHistory(ctx, "worker", start); err != nil {
		t.Fatal(err)
	}
	if got := countReclaimed(); got != workerMatrixHistoryPage {
		t.Fatalf("reclaimed %d events in first page, expected %d", got, workerMatrixHistoryPage)
	}
	store = &WorkerMatrixStore{Storage: storage}
	if err := store.ReclaimHistory(ctx, "worker", start); err != nil {
		t.Fatal(err)
	}
	if got := countReclaimed(); got != len(history) {
		t.Fatalf("reclaimed %d of %d events after restart", got, len(history))
	}
	state, _, err = store.Load(ctx, "worker")
	if err != nil || len(state.Pending) != 0 {
		t.Fatalf("consumed event still indexed after compensation: %+v %v", state, err)
	}
}
