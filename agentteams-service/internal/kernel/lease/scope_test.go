package lease

import "testing"

// TestRoleScopesAreDistinct pins the per-role scopes apart: the scheduler, the
// T6 recovery scanner and the task outbox publisher must not share one scope or
// they starve each other on the exclusive runtime lease.
func TestRoleScopesAreDistinct(t *testing.T) {
	scopes := map[string]string{
		"scheduler": ScopeTaskForgeScheduler,
		"scanner":   ScopeTaskForgeScanner,
		"notify":    ScopeTaskForgeNotify,
	}
	seen := map[string]string{}
	for role, scope := range scopes {
		if scope == "" {
			t.Fatalf("%s scope is empty", role)
		}
		if other, dup := seen[scope]; dup {
			t.Fatalf("%s and %s share scope %q", role, other, scope)
		}
		seen[scope] = role
		if scope == ScopeTaskForgeWrite {
			t.Fatalf("%s reuses the legacy shared scope %q", role, scope)
		}
	}
}
