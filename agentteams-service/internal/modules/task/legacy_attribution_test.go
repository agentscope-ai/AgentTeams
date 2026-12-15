package task

import "testing"

func TestNormalizeLegacyRequester(t *testing.T) {
	cases := []struct {
		raw, typ, id string
	}{
		{"@manager:matrix-local.hiclaw.io:6867", legacyRequesterPrincipal, "manager"},
		{"matrix:@luo:matrix.local", legacyRequesterPrincipal, "luo"},
		{"room:!proj:matrix.local", legacyRequesterRoom, "!proj:matrix.local"},
		{"matrix:!room:matrix.local", legacyRequesterRoom, "!room:matrix.local"},
		{"!bare:matrix.local", legacyRequesterRoom, "!bare:matrix.local"},
		{"qq:FE537EE9D2C67DDFB1E04EFAF9E0B699", legacyRequesterChannel, "qq:FE537EE9D2C67DDFB1E04EFAF9E0B699"},
		{"  luo  ", legacyRequesterPrincipal, "luo"},
		{"manager", legacyRequesterPrincipal, "manager"},
		{"human-alpha", legacyRequesterPrincipal, "human-alpha"},
		{"team with spaces", legacyRequesterUnknown, "team with spaces"},
		{"", "", ""},
	}
	for _, tc := range cases {
		got := normalizeLegacyRequester(tc.raw)
		if got.Type != tc.typ || got.ID != tc.id {
			t.Errorf("normalizeLegacyRequester(%q) = %q/%q, want %q/%q", tc.raw, got.Type, got.ID, tc.typ, tc.id)
		}
		if got.Raw != tc.raw {
			t.Errorf("normalizeLegacyRequester(%q).Raw = %q", tc.raw, got.Raw)
		}
	}
}

func TestLegacyCreatedByFromSource(t *testing.T) {
	cases := []struct {
		raw, typ, id string
	}{
		{"", "agent", "manager"},
		{"Manager", "agent", "manager"},
		{"Manager handoff from sysdev team", "agent", "manager"},
		{"Manager task-20260613-005100", "agent", "manager"},
		{"matrix", "agent", "matrix"},
		{"qq", "agent", "qq"},
		{"custom-source", "agent", "custom-source"},
	}
	for _, tc := range cases {
		typ, id := legacyCreatedBy(tc.raw)
		if typ != tc.typ || id != tc.id {
			t.Errorf("legacyCreatedBy(%q) = %q/%q, want %q/%q", tc.raw, typ, id, tc.typ, tc.id)
		}
	}
}
