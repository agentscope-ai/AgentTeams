package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
)

func pubEvent(seq int64, anchor memory.Anchor, eventType, payload string, published bool) meta.Event {
	e := meta.Event{
		Seq: seq, AggregateType: "entry", AggregateID: "e" + string(rune(0x61+int(seq))),
		Anchor: anchor, EventType: eventType, Payload: payload, CreatedAt: testNow,
	}
	if published {
		t := testNow
		e.PublishedAt = &t
	}
	return e
}

// TestPublisherDeliversPendingInSeqOrder: a pass stamps published_at on every
// pending row in seq order (design L157 worker semantics).
func TestPublisherDeliversPendingInSeqOrder(t *testing.T) {
	a := memory.Anchor{Kind: memory.KindAgent, ID: "worker-1"}
	out := &fakeOutbox{events: []meta.Event{
		pubEvent(2, a, EventEntryUpdated, `{"event_type":"memory.entry.updated"}`, false),
		pubEvent(1, a, EventEntryCreated, `{"event_type":"memory.entry.created"}`, false),
	}}
	p := NewOutboxPublisher(out)
	p.Now = func() time.Time { return testNow }
	p.publishOnce(context.Background())
	if out.events[0].PublishedAt == nil || out.events[1].PublishedAt == nil {
		t.Fatalf("rows not stamped: %+v", out.events)
	}
	if !out.events[0].PublishedAt.Equal(testNow.UTC()) {
		t.Fatalf("stamp = %v, want %v", out.events[0].PublishedAt, testNow.UTC())
	}
}

// TestPublisherRecordsMalformedPayloadFailure: a row whose payload is not a
// JSON object keeps published_at NULL and accumulates attempts/last_error
// (design failure semantics: attempts++/last_error).
func TestPublisherRecordsMalformedPayloadFailure(t *testing.T) {
	a := memory.Anchor{Kind: memory.KindTeam, ID: "t-1"}
	out := &fakeOutbox{events: []meta.Event{
		pubEvent(1, a, EventEntryCreated, `not-json`, false),
		pubEvent(2, a, "", `{"event_type":"memory.entry.created"}`, false),
	}}
	var lines []string
	p := NewOutboxPublisher(out)
	p.Now = func() time.Time { return testNow }
	p.Log = func(event string, kv ...any) { lines = append(lines, event) }
	p.publishOnce(context.Background())
	if out.events[0].PublishedAt != nil {
		t.Fatalf("malformed row stamped published")
	}
	if out.events[0].Attempts != 1 || out.events[0].LastError == "" {
		t.Fatalf("malformed row = attempts %d last_error %q", out.events[0].Attempts, out.events[0].LastError)
	}
	if out.events[1].Attempts != 1 || out.events[1].LastError == "" {
		t.Fatalf("empty event_type row = attempts %d last_error %q", out.events[1].Attempts, out.events[1].LastError)
	}
	if len(lines) != 2 {
		t.Fatalf("failure log lines = %d, want 2: %v", len(lines), lines)
	}
}

// TestPublisherNeverRetouchesPublished: rows already carrying published_at
// are skipped by the pass (idempotent under concurrent read-faces).
func TestPublisherNeverRetouchesPublished(t *testing.T) {
	a := memory.Anchor{Kind: memory.KindHuman, ID: "alice"}
	old := time.Unix(1600000000, 0).UTC()
	out := &fakeOutbox{events: []meta.Event{
		{Seq: 1, AggregateType: "entry", AggregateID: "e1", Anchor: a,
			EventType: EventEntryCreated, Payload: `{"event_type":"memory.entry.created"}`,
			CreatedAt: testNow, PublishedAt: &old},
		pubEvent(2, a, EventEntryUpdated, `{"event_type":"memory.entry.updated"}`, false),
	}}
	p := NewOutboxPublisher(out)
	p.Now = func() time.Time { return testNow }
	p.publishOnce(context.Background())
	if !out.events[0].PublishedAt.Equal(old) {
		t.Fatalf("already-published row restamped: %v", out.events[0].PublishedAt)
	}
	if out.events[1].PublishedAt == nil {
		t.Fatalf("pending row not stamped")
	}
}

// TestPublisherRunStopsOnCancel: Run performs one immediate pass and then
// exits promptly once the context is canceled.
func TestPublisherRunStopsOnCancel(t *testing.T) {
	a := memory.Anchor{Kind: memory.KindAgent, ID: "worker-1"}
	out := &fakeOutbox{events: []meta.Event{
		pubEvent(1, a, EventEntryCreated, `{"event_type":"memory.entry.created"}`, false),
	}}
	p := NewOutboxPublisher(out)
	p.Interval = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Run did not stop after cancel")
	}
	if out.events[0].PublishedAt == nil {
		t.Fatalf("immediate pass did not stamp the row")
	}
}
