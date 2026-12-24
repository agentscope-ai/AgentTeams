package notify

import "testing"

// A3 (13/30 section 5): the loop trigger event is additive to the 14-event
// contract and must stay in the event->signal catalog so the publisher can
// route it. This is the vocabulary drift gate for the A2/A3 loop work.
func TestLoopTriggerVocabulary(t *testing.T) {
	// A4 (13/30 section 6) adds the stalled-team escalation event too.
	if !IsKnownEventKind("team.idle_stalled") {
		t.Fatal("team.idle_stalled missing from the event catalog")
	}
	if sig, ok := MapEvent("team.idle_stalled"); !ok || !ValidSignal(sig) {
		t.Fatalf("team.idle_stalled signal %+v not in the 14-event contract", sig)
	}
	if !IsKnownEventKind("loop.trigger") {
		t.Fatal("loop.trigger missing from the event catalog")
	}
	sig, ok := MapEvent("loop.trigger")
	if !ok {
		t.Fatal("MapEvent(loop.trigger) not found")
	}
	if sig.Type != "SIG-ATTENTION" || sig.SourceEvent != "attention_raised" {
		t.Fatalf("loop.trigger = %+v, want SIG-ATTENTION/attention_raised", sig)
	}
	if !ValidSignal(sig) {
		t.Fatalf("loop.trigger signal %+v not in the 14-event contract", sig)
	}
}
