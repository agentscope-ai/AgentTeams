package task

import "testing"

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
