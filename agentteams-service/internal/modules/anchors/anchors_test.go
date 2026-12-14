package anchors

import "testing"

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
