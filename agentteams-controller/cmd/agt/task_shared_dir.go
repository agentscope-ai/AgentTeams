package main

import (
	"os"
	"path/filepath"
)

// taskSharedDir resolves the team shared directory for native task commands.
// Worker shells do not export TEAMHARNESS_SHARED_DIR, so fall back to the
// standard AgentTeams layout and locate the task by its meta.json.
func taskSharedDir(taskID string) string {
	for _, key := range []string{"TEAMHARNESS_SHARED_DIR", "AGENTTEAMS_SHARED_DIR"} {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	for _, pattern := range []string{
		filepath.Join("/root/agentteams-fs/teams", "*", "shared", "tasks", taskID, "meta.json"),
		filepath.Join("/root/agentteams-fs", "shared", "tasks", taskID, "meta.json"),
	} {
		matches, _ := filepath.Glob(pattern)
		if len(matches) > 0 {
			return filepath.Dir(filepath.Dir(filepath.Dir(matches[0])))
		}
	}
	return ""
}
