package server

import "testing"

func TestRoomWorkerBreakdown(t *testing.T) {
	for _, tc := range []struct {
		workers map[string]int64
		valid   bool
	}{
		{map[string]int64{"lead": 8, "writer": 2}, true},
		{map[string]int64{"a": 6}, true},
		{map[string]int64{"a": 6, "b": 5}, false},
		{map[string]int64{"a": -1}, false},
		{map[string]int64{"a": 0}, false},
		{map[string]int64{"unexpected/name": 1}, false},
	} {
		u := roomTokens{Input: 8, Output: 2, Cached: 7, Workers: tc.workers}
		u.validateWorkers()
		if (u.Workers != nil) != tc.valid || u.Input != 8 || u.Output != 2 {
			t.Fatalf("unexpected breakdown for %v", tc.workers)
		}
	}
}
