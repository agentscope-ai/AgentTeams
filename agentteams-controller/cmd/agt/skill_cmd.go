package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
)

// Limit accidental calls in agent runtimes. Controller authorization still
// uses the authenticated caller. Host CLI invocations have no agent role.
func canManageWorkerSkills() bool {
	switch os.Getenv("AGENTTEAMS_AGENT_ROLE") {
	case "", "admin", "manager":
		return true
	}
	return false
}

func skillCmd() *cobra.Command {
	root := &cobra.Command{Use: "skill", Short: "Install Worker Skills and manage the asset catalog"}
	var output string
	list := &cobra.Command{
		Use:   "list",
		Short: "List visible catalog entries, independent of Worker load status",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != "json" {
				return fmt.Errorf("skill list supports only -o json")
			}
			var result json.RawMessage
			if err := NewAPIClient().DoJSON("GET", "/api/v1/skills", nil, &result); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	list.Flags().StringVarP(&output, "output", "o", "json", "Output format (json)")
	root.AddCommand(list)
	if !canManageWorkerSkills() {
		root.Short = "Browse the visible Skill catalog (read only)"
		root.RunE = func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			return fmt.Errorf("your role can only list catalog entries, ask your Manager for changes")
		}
		return root
	}
	root.AddCommand(skillInstallCmd())
	var file string
	publish := &cobra.Command{
		Use:   "publish -f SKILL.zip",
		Short: "Publish a ZIP to the deployment catalog without assigning a Worker",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			api := NewAPIClient()
			api.HTTPClient.Timeout = 90 * time.Second
			var result any
			if err := api.DoMultipart("/api/v1/skills", "file", filepath.Base(file), data,
				map[string]string{"scope": "deployment"}, &result); err != nil {
				return err
			}
			output, err := json.MarshalIndent(result, "", "  ")
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(output))
			return nil
		},
	}
	publish.Flags().StringVarP(&file, "file", "f", "", "Skill ZIP containing one named directory with SKILL.md")
	_ = publish.MarkFlagRequired("file")
	root.AddCommand(publish)
	return root
}
