package resources

import "testing"

func TestNewTeamUID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		uid, err := NewTeamUID()
		if err != nil {
			t.Fatalf("NewTeamUID: %v", err)
		}
		if !ValidTeamUID(uid) {
			t.Fatalf("invalid uid %q", uid)
		}
		if seen[uid] {
			t.Fatalf("duplicate uid %q", uid)
		}
		seen[uid] = true
	}
	if ValidTeamUID("") || ValidTeamUID("01TEAM0000000000000000001") {
		t.Fatal("ValidTeamUID accepted an invalid value")
	}
}
