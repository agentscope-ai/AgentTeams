package v1beta1

import "fmt"

// The resource identity is a Harness plus an optional account service.
// Profile IDs are private to deployment, image selection and login adapters.
type accountProfile struct {
	harness, service, profile string
	workerOnly                bool
}

var accountProfiles = [...]accountProfile{
	{"codex", "chatgpt", "codex-chatgpt", false},
	{"qwenpaw", "chatgpt", "qwenpaw-chatgpt", true},
	{"deepseek-harness", "chatgpt", "deepseek-harness-chatgpt", true},
	{"qoder", "qoder", "qoder-subscription", true},
	{"antigravity", "google-ai", "antigravity", false},
}

func RuntimeFields(profile string) (runtime, subscription string) {
	for _, p := range accountProfiles {
		if p.profile == profile {
			return p.harness, p.service
		}
	}
	return profile, ""
}

// ResolveProfile maps the two public fields to a private deployment profile.
// Reject unknown combinations before they can fall back to gateway credentials.
func ResolveProfile(runtime, subscription string) (string, error) {
	if subscription == "" {
		if runtime == "qoder" || runtime == "antigravity" {
			return "", fmt.Errorf("%s requires a subscription and individual account login", runtime)
		}
		if harness, service := RuntimeFields(runtime); service != "" {
			return "", fmt.Errorf("use runtime %q with subscription %q", harness, service)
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
	if subscription == "" && runtime != "qoder" {
		return runtime
	}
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
