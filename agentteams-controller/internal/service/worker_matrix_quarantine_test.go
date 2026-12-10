package service

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func TestWorkerMatrixQuarantinePersistsBeforeCursorAndDoesNotReserveWork(t *testing.T) {
	storage := &matrixFaultStore{Memory: ossfake.NewMemory()}
	s, start, etag := startMatrixStore(t, storage)
	ctx := t.Context()
	q := WorkerMatrixQuarantine{RoomID: "!room:test", EventID: "$malformed", Reason: "malformed_message", Digest: strings.Repeat("a", 64)}
	key := WorkerMatrixEventKey(q.RoomID, q.EventID)
	path := "agents/worker/runtime/matrix/intake-quarantine/" + key + ".json"
	consumer := matrixConsumer("hermes", "next")
	healthy := []WorkerMatrixInput{matrixInput("$healthy")}
	storage.failKey = path
	if _, _, err := s.IngestWithQuarantine(ctx, "worker", start, etag, consumer, healthy, nil, []WorkerMatrixQuarantine{q}); err == nil {
		t.Fatal("quarantine write failure incorrectly advanced cursor")
	}
	state, current, err := s.Load(ctx, "worker")
	if err != nil || current != etag || len(state.Consumers) != 0 || len(state.Pending) != 0 {
		t.Fatalf("failed quarantine changed committed cursor or pending work: %+v %v", state, err)
	}
	storage.failKey = ""
	state, etag, err = s.IngestWithQuarantine(ctx, "worker", start, etag, consumer, healthy, nil, []WorkerMatrixQuarantine{q})
	healthyKey := WorkerMatrixEventKey(q.RoomID, "$healthy")
	if err != nil || state.Consumers[WorkerMatrixConsumerKey(consumer)].Token != "next" ||
		!slices.Equal(state.Pending, []string{healthyKey}) {
		t.Fatalf("quarantine stalled or joined healthy work: %+v %v", state, err)
	}
	if _, err := s.Input(ctx, "worker", key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("quarantined event was readable as executable work: %v", err)
	}
	b, err := storage.GetObject(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	marker, err := decodeMatrixQuarantine(b, "agents/worker", key)
	if err != nil || marker.WorkerMatrixQuarantine != q {
		t.Fatalf("quarantine evidence was not preserved: %s %v", b, err)
	}
	// A reissued unsigned Matrix view may differ without superseding evidence.
	replay := q
	replay.Digest = strings.Repeat("b", 64)
	_, etag, err = s.IngestWithQuarantine(ctx, "worker", start, etag, matrixConsumer("hermes", "next2", "next"), nil, nil, []WorkerMatrixQuarantine{replay})
	unchanged, readErr := storage.GetObject(ctx, path)
	if err != nil || readErr != nil || string(unchanged) != string(b) {
		t.Fatalf("retry rewrote first quarantine evidence: %s %v %v", unchanged, err, readErr)
	}
	// A later capable decoder can accept this event as normal work. The audit
	// sidecar must neither grant nor deny admission, nor override the ledger.
	decoded := matrixInput(q.EventID)
	state, etag, err = s.Ingest(ctx, "worker", start, etag, matrixConsumer("hermes", "next3", "next2"), []WorkerMatrixInput{decoded}, nil)
	if err != nil || !slices.Equal(state.Pending, []string{healthyKey, key}) {
		t.Fatalf("diagnostic sidecar prevented later authorized admission: %+v %v", state, err)
	}
	if _, _, err = s.IngestWithQuarantine(ctx, "worker", start, etag, matrixConsumer("hermes", "next4", "next3"), nil, nil, []WorkerMatrixQuarantine{q}); err != nil {
		t.Fatalf("quarantine replay overrode earlier accepted decision: %v", err)
	}
	if input, err := s.Input(ctx, "worker", key); err != nil || input.EventID != q.EventID {
		t.Fatalf("earlier accepted record disappeared: %+v %v", input, err)
	}
}

func TestWorkerMatrixQuarantineRejectsUnboundDuplicateMalformedAndPreservesFirstObservation(t *testing.T) {
	s, start, etag := startMatrixStore(t, ossfake.NewMemory())
	ctx := t.Context()
	q := WorkerMatrixQuarantine{RoomID: "!room:test", EventID: "$bad", Reason: "unsupported_encrypted_event", Digest: strings.Repeat("a", 64)}
	bad := q
	bad.Digest = strings.ToUpper(bad.Digest)
	cursor := matrixConsumer("hermes", "next")
	withoutDevice := cursor
	withoutDevice.Device = ""
	for _, tc := range []struct {
		consumer WorkerMatrixConsumer
		accepted []WorkerMatrixInput
		rows     []WorkerMatrixQuarantine
	}{
		{WorkerMatrixConsumer{}, nil, []WorkerMatrixQuarantine{q}},
		{withoutDevice, nil, []WorkerMatrixQuarantine{q}},
		{cursor, nil, []WorkerMatrixQuarantine{bad}},
		{cursor, nil, []WorkerMatrixQuarantine{q, q}},
		{cursor, []WorkerMatrixInput{matrixInput(q.EventID)}, []WorkerMatrixQuarantine{q}},
	} {
		if _, _, err := s.IngestWithQuarantine(ctx, "worker", start, etag, tc.consumer, tc.accepted, nil, tc.rows); !errors.Is(err, ErrWorkerStateInvalid) {
			t.Fatalf("invalid quarantine accepted: %+v %v", tc, err)
		}
	}
	_, etag, err := s.IngestWithQuarantine(ctx, "worker", start, etag, cursor, nil, nil, []WorkerMatrixQuarantine{q})
	if err != nil {
		t.Fatal(err)
	}
	q.Reason = "malformed_message"
	if _, _, err := s.IngestWithQuarantine(ctx, "worker", start, etag, matrixConsumer("hermes", "later", "next"), nil, nil, []WorkerMatrixQuarantine{q}); err != nil {
		t.Fatalf("different audit reason blocked cursor progress: %v", err)
	}
}
