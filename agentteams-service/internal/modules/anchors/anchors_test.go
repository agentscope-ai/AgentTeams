package anchors

import (
	"testing"
	"time"
)

func TestAnchorValidate(t *testing.T) {
	for _, typ := range []Type{Human, Team, Agent, Project} {
		a := Anchor{Type: typ, ID: "id", PCScopeID: "scp_1"}
		if err := a.Validate(); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
	}
	for _, a := range []Anchor{
		{Type: "unknown", ID: "id", PCScopeID: "scp_1"},
		{Type: Human, ID: "", PCScopeID: "scp_1"},
		{Type: Human, ID: "id", PCScopeID: ""},
		{Type: Human, ID: "id", PCScopeID: "scp_1", BackendKind: "other"},
	} {
		if err := a.Validate(); err == nil {
			t.Fatalf("%+v accepted", a)
		}
	}
}

// TestAnchorUpsertedEventPayload pins the memory.anchor.upserted payload:
// ids and backend kind only, deterministic field order (design §4.4 payload
// rule — never full text, never credentials).
func TestAnchorUpsertedEventPayload(t *testing.T) {
	a := Anchor{Type: Human, ID: "pc-test", PCScopeID: "scp_1bnpbh", BackendKind: "powercontext"}
	at := time.Unix(1700000000, 0).UTC()
	want := `{"event_type":"memory.anchor.upserted","anchor_type":"human","anchor_id":"pc-test","pc_scope_id":"scp_1bnpbh","backend_kind":"powercontext","timestamp":"2023-11-14T22:13:20Z"}`
	if got := anchorUpsertedEventPayload(a, at); got != want {
		t.Fatalf("payload = %s, want %s", got, want)
	}
}
