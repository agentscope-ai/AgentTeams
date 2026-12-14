package main

import (
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

func main() {
	rootCmd := newRootCommand(filepath.Base(os.Args[0]))
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func newRootCommand(commandName string) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   commandName,
		Short: "AgentTeams resource management CLI",
		Long: `AgentTeams CLI — manages Workers, Teams, Humans, and Managers via the
agentteams-controller REST API.

Environment variables:
  AGENTTEAMS_CONTROLLER_URL
      Controller base URL (default: http://localhost:8090)
  AGENTTEAMS_AUTH_TOKEN
      Bearer token for authentication
  AGENTTEAMS_AUTH_TOKEN_FILE
      Path to a file containing the bearer token (K8s projected volume)`,
	}

	rootCmd.AddCommand(applyCmd())
	rootCmd.AddCommand(createCmd())
	rootCmd.AddCommand(getCmd())
	rootCmd.AddCommand(updateCmd())
	rootCmd.AddCommand(deleteCmd())
	rootCmd.AddCommand(projectCmd())
	rootCmd.AddCommand(taskCmd())
	rootCmd.AddCommand(timeCmd())
	rootCmd.AddCommand(taskRoomCmd())
	rootCmd.AddCommand(tracingCmd())
	rootCmd.AddCommand(monitoringCmd())
	rootCmd.AddCommand(logsCmd())
	rootCmd.AddCommand(workerCmd())
	rootCmd.AddCommand(promptCmd())
	rootCmd.AddCommand(messageCmd())
	rootCmd.AddCommand(assistantCmd())
	rootCmd.AddCommand(statusCmd())
	rootCmd.AddCommand(versionCmd())
	rootCmd.AddCommand(llmPreflightCmd())
	rootCmd.AddCommand(gatewayCmd())
	switch os.Getenv("AGENTTEAMS_AGENT_ROLE") {
	case "team_leader", "team-leader", "leader", "human":
		rootCmd.AddCommand(skillCmd())
	default:
		if canManageWorkerSkills() {
			rootCmd.AddCommand(skillCmd())
		}
	}
	rootCmd.AddCommand(rotateCmd())
	rootCmd.AddCommand(modulesCmd())
	rootCmd.AddCommand(operationsCmd())
	return rootCmd
}
