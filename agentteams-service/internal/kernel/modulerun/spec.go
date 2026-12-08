// Package modulerun turns an installed module bundle manifest into the
// kernel supervisor contract (MFGraph M1.0a W3): the process command, working
// directory, environment, health/ready paths and restart bound come from the
// manifest, so a module is started from its signed bundle declaration rather
// than from kernel code.
package modulerun

import (
	"fmt"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/supervisor"
)

const (
	// SocketPlaceholder is replaced in runtime.entrypoint/runtime.args with
	// the kernel-provided UDS path.
	SocketPlaceholder = "{socket}"
	// DefaultReadyTimeout bounds the first /readyz wait when the manifest
	// does not declare health.timeout_seconds.
	DefaultReadyTimeout = 30 * time.Second
	// DefaultStopTimeout bounds SIGTERM -> SIGKILL. Module processes are
	// required to finish their own shutdown within 8s (MFGraph: a 7s internal
	// budget plus 1s margin), so the kernel waits 8s before killing.
	DefaultStopTimeout = 8 * time.Second
	// DefaultMaxRestarts is the crash-restart bound for supervised modules.
	DefaultMaxRestarts = 3
)

// BuildSpec derives the supervisor Spec for one installed module version.
//
// dir is the installed version directory (<modules>/<module>/<version>); the
// manifest runtime.entrypoint/runtime.args are relative to it. Every
// {socket} placeholder in the command is replaced with socket. env is the
// deployment environment (may contain secrets; supervisor never logs it).
func BuildSpec(man *module.BundleManifest, dir, socket string, env []string) (supervisor.Spec, error) {
	if man == nil {
		return supervisor.Spec{}, fmt.Errorf("modulerun: manifest is required")
	}
	if strings.TrimSpace(man.Module) == "" || strings.TrimSpace(man.Version) == "" {
		return supervisor.Spec{}, fmt.Errorf("modulerun: manifest module/version are required")
	}
	if man.Runtime == nil {
		return supervisor.Spec{}, fmt.Errorf("modulerun: module %s %s has no runtime declaration", man.Module, man.Version)
	}
	if man.Runtime.Type != "binary" {
		return supervisor.Spec{}, fmt.Errorf("modulerun: module %s runtime type %q is not a supervised binary", man.Module, man.Runtime.Type)
	}
	if len(man.Runtime.Entrypoint) == 0 {
		return supervisor.Spec{}, fmt.Errorf("modulerun: module %s runtime.entrypoint is required", man.Module)
	}
	if strings.TrimSpace(socket) == "" {
		return supervisor.Spec{}, fmt.Errorf("modulerun: module %s socket path is required", man.Module)
	}

	parts := make([]string, 0, len(man.Runtime.Entrypoint)+len(man.Runtime.Args))
	parts = append(parts, man.Runtime.Entrypoint...)
	parts = append(parts, man.Runtime.Args...)
	command := make([]string, 0, len(parts))
	replaced := false
	for _, part := range parts {
		if strings.Contains(part, SocketPlaceholder) {
			part = strings.ReplaceAll(part, SocketPlaceholder, socket)
			replaced = true
		}
		command = append(command, part)
	}
	if !replaced && !envHasKey(env, "MODULE_SOCKET") {
		return supervisor.Spec{}, fmt.Errorf("modulerun: module %s command has no %s placeholder and env has no MODULE_SOCKET", man.Module, SocketPlaceholder)
	}

	spec := supervisor.Spec{
		ID:          man.Module,
		Version:     man.Version,
		SocketPath:  socket,
		Command:     command,
		Dir:         dir,
		Env:         env,
		StopTimeout: DefaultStopTimeout,
		MaxRestarts: DefaultMaxRestarts,
	}
	if man.Health != nil {
		if p := strings.TrimSpace(man.Health.Path); p != "" {
			spec.HealthPath = p
		}
		if p := strings.TrimSpace(man.Health.Ready); p != "" {
			spec.ReadyPath = p
		}
		if man.Health.TimeoutSeconds > 0 {
			spec.ReadyTimeout = time.Duration(man.Health.TimeoutSeconds) * time.Second
		}
	}
	if spec.ReadyTimeout <= 0 {
		spec.ReadyTimeout = DefaultReadyTimeout
	}
	if spec.HealthPath == "" {
		spec.HealthPath = "/healthz"
	}
	if spec.ReadyPath == "" {
		spec.ReadyPath = "/readyz"
	}
	return spec, nil
}

func envHasKey(env []string, key string) bool {
	prefix := key + "="
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}
