package v1beta1

import "fmt"

// The resource identity is a Harness plus an optional account service.
// Profile IDs are private to deployment, image selection and login adapters.
// Reading a pre-split resource never changes its image or account volume.
type accountProfile struct {
	harness, service, profile string
	workerOnly                bool
}

var accountProfiles = [...]accountProfile{
	{"codex", "chatgpt", "codex-chatgpt", false},
	{"qwenpaw", "chatgpt", "qwenpaw-chatgpt", true},
	{"deepseek-harness", "chatgpt", "deepseek-harness-chatgpt", true},
	{"qoder", "qoder", "qoder-subscription", true},
	{"antigravity", "antigravity", "antigravity", false},
}

func RuntimeFields(profile string) (runtime, subscription string) {
	for _, p := range accountProfiles {
		if p.profile == profile {
			return p.harness, p.service
		}
	}
	return profile, ""
}

// ResolveProfile accepts legacy profile IDs when no service was supplied.
// Reject unknown combinations before they can fall back to gateway credentials.
func ResolveProfile(runtime, subscription string) (string, error) {
	if subscription == "" {
		if runtime == "qoder" {
			return "", fmt.Errorf("Qoder requires subscription qoder and individual account login")
		}
		return runtime, nil
	}
	for _, p := range accountProfiles {
		if p.harness == runtime && p.service == subscription {
			return p.profile, nil
		}
	}
	return "", fmt.Errorf("runtime %q does not support subscription %q", runtime, subscription)
}

func WorkerOnlyProfile(profile string) bool {
	for _, p := range accountProfiles {
		if p.profile == profile {
			return p.workerOnly
		}
	}
	return false
}

// Controllers validate the pair at admission and again before reconciliation.
// Never dispatch an invalid pair as an empty (default) runtime.
func deploymentRuntime(runtime, subscription string) string {
	profile, err := ResolveProfile(runtime, subscription)
	if err != nil {
		return "invalid-subscription"
	}
	return profile
}

func (s *WorkerSpec) DeploymentRuntime() string {
	return deploymentRuntime(s.Runtime, s.Subscription)
}

func (s *ManagerSpec) DeploymentRuntime() string {
	return deploymentRuntime(s.Runtime, s.Subscription)
}
