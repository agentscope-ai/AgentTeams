package task

import "testing"

// TestValidProjectUID pins the legacy *reference* shape: read paths keep
// addressing old rows whose uids are 1-26 bytes and not ULIDs. It is NOT the
// new-project contract — see TestIsProjectULID (project_uid_test.go) for the
// strict 26-character Crockford ULID rule applied on create.
func TestValidProjectUID(t *testing.T) {
	for _, valid := range []string{"p", "e2e-r101-proj-0123456789", "12345678901234567890123456"} {
		if !validProjectUID(valid) {
			t.Fatalf("valid project uid rejected: %q", valid)
		}
	}
	for _, invalid := range []string{"", "123456789012345678901234567"} {
		if validProjectUID(invalid) {
			t.Fatalf("invalid project uid accepted: %q", invalid)
		}
	}
}
