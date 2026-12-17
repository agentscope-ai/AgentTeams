package auth

import "testing"

// Owner-bound external assistants follow the owner's anchors read-only
// (Phase 1): knowledge/memory GET/LIST are allowed for the assistant, never
// for an external worker and never as writes.
func TestAuthorizer_ExternalAssistantOwnerAnchors(t *testing.T) {
	az := NewAuthorizer()
	assistant := &CallerIdentity{
		Role: RoleExternalAgent, Username: "e2e-secretary-qp002",
		ExternalAgentRole: "assistant", OwnerHuman: "admin",
	}
	for _, kind := range []string{"knowledge", "memory"} {
		for _, action := range []Action{ActionGet, ActionList} {
			if err := az.Authorize(assistant, AuthzRequest{Action: action, ResourceKind: kind}); err != nil {
				t.Errorf("assistant %s %s should be allowed, got: %v", action, kind, err)
			}
		}
		for _, action := range []Action{ActionCreate, ActionUpdate, ActionDelete} {
			if err := az.Authorize(assistant, AuthzRequest{Action: action, ResourceKind: kind}); err == nil {
				t.Errorf("assistant %s %s must be denied", action, kind)
			}
		}
	}
	worker := &CallerIdentity{
		Role: RoleExternalAgent, Username: "e2e-worker-1217",
		ExternalAgentRole: "worker", Teams: []string{"deepteam"},
	}
	for _, kind := range []string{"knowledge", "memory"} {
		if err := az.Authorize(worker, AuthzRequest{Action: ActionList, ResourceKind: kind}); err == nil {
			t.Errorf("external worker %s must not inherit owner anchors", kind)
		}
	}
}
