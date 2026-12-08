package task

import "testing"

func TestLegacyProjectKey(t *testing.T) {
	long := make([]rune, 200)
	for i := range long {
		long[i] = 'a'
	}
	cases := []struct {
		name string
		meta map[string]any
		want string
	}{
		{"project_id wins", map[string]any{"project_id": "p1", "projectId": "p2", "title": "T"}, "p1"},
		{"projectId fallback", map[string]any{"projectId": "p2", "title": "T"}, "p2"},
		{"title fallback", map[string]any{"title": "Some Title"}, "Some Title"},
		{"missing", map[string]any{"status": "active"}, ""},
		{"long title clamped", map[string]any{"title": string(long)}, string(long[:projectKeyMaxRunes])},
	}
	for _, tc := range cases {
		if got := legacyProjectKey(tc.meta); got != tc.want {
			t.Errorf("%s: legacyProjectKey = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestLegacyOwnerScope(t *testing.T) {
	cases := []struct {
		name       string
		meta       map[string]any
		wantScope  string
		wantTeamID string
	}{
		{"team_id", map[string]any{"team_id": "biz"}, "team", "biz"},
		{"team fallback", map[string]any{"team": "ops"}, "team", "ops"},
		{"team_id preferred over team", map[string]any{"team_id": "a", "team": "b"}, "team", "a"},
		{"global when no team field", map[string]any{"title": "x"}, "global", ""},
		{"global for empty meta", map[string]any{}, "global", ""},
	}
	for _, tc := range cases {
		scope, teamID := legacyOwnerScope(tc.meta)
		if scope != tc.wantScope || teamID != tc.wantTeamID {
			t.Errorf("%s: legacyOwnerScope = (%q,%q), want (%q,%q)", tc.name, scope, teamID, tc.wantScope, tc.wantTeamID)
		}
	}
}
