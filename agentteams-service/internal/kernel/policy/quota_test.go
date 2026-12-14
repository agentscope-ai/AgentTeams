package policy

import "testing"

func TestExtractMaxTasks(t *testing.T) {
	for _, tc := range []struct {
		def string
		max int
		ok  bool
	}{
		{`{"max_tasks": 5}`, 5, true},
		{`{"max_tasks": 0}`, 0, false},
		{`{"max_tasks": -1}`, 0, false},
		{`{"other": 1}`, 0, false},
		{`not-json`, 0, false},
	} {
		max, ok := ExtractMaxTasks([]byte(tc.def))
		if max != tc.max || ok != tc.ok {
			t.Errorf("ExtractMaxTasks(%s) = %d,%v want %d,%v", tc.def, max, ok, tc.max, tc.ok)
		}
	}
}
