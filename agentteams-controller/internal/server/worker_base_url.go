package server

import (
	"fmt"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// workerBaseURL resolves a Worker's QwenPaw app base URL from the effective
// container prefix and the system-wins console port, so every proxy dials the
// port the container actually listens on.
func workerBaseURL(containerPrefix, name string, env map[string]string) string {
	return fmt.Sprintf("http://%s%s:%s", containerPrefix, name, service.EffectiveWorkerConsolePort(env))
}
