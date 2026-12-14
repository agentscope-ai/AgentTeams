package task

import "testing"

// TestParseUnixParam pins the /events window bound validation (D.3 follow-up):
// out-of-domain values must be client errors, not silent full-table matches on
// non-strict engines or 500s on strict ones.
func TestParseUnixParam(t *testing.T) {
	cases := []struct {
		raw     string
		want    int64
		wantErr bool
	}{
		{"", 0, false},
		{"0", 0, false},
		{"1763265600", 1763265600, false},
		{"253402300799", 253402300799, false},
		{"253402300800", 0, true},
		{"-1", 0, true},
		{"abc", 0, true},
		{"1e9", 0, true},
		{" 5", 0, true},
	}
	for _, tc := range cases {
		got, err := parseUnixParam("after", tc.raw)
		if tc.wantErr != (err != nil) {
			t.Fatalf("parseUnixParam(%q) err = %v, wantErr %v", tc.raw, err, tc.wantErr)
		}
		if err == nil && got != tc.want {
			t.Fatalf("parseUnixParam(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}
