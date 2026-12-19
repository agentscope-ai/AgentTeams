package policy

import "testing"

func TestParseAllowlist(t *testing.T) {
	for _, tc := range []struct {
		def string
		ok  bool
	}{
		{`{"assignee_ids":["w1"]}`, true},
		{`{"team_ids":["team-a"]}`, true},
		{`{}`, false},
		{`{"other":1}`, false},
		{`not-json`, false},
	} {
		_, ok := parseAllowlist([]byte(tc.def))
		if ok != tc.ok {
			t.Errorf("parseAllowlist(%s) ok=%v want %v", tc.def, ok, tc.ok)
		}
	}
	if !contains([]string{"w1", " w2 "}, "w2") {
		t.Error("contains should trim entries")
	}
	if contains([]string{"w1"}, "w2") {
		t.Error("contains matched the wrong value")
	}
}
