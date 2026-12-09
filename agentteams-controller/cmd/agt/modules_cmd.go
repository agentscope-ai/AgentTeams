package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

func modulesCmd() *cobra.Command {
	var (
		bundleDir    string
		manifestPath string
		activate     bool
		output       string
	)
	cmd := &cobra.Command{
		Use:   "modules",
		Short: "Manage kernel modules through the task runner",
	}
	update := &cobra.Command{
		Use:   "update",
		Short: "Install (and optionally activate) a module bundle",
		RunE: func(cmd *cobra.Command, args []string) error {
			client := NewAPIClient()
			body := map[string]any{"bundle_dir": bundleDir, "manifest_path": manifestPath, "activate": activate}
			var resp map[string]any
			if err := client.DoJSON("POST", "/api/v1/runner-modules/taskforge/update", body, &resp); err != nil {
				return fmt.Errorf("modules update: %w", err)
			}
			if output == "json" {
				printJSON(resp)
				return nil
			}
			printDetail([]KeyValue{
				{"Module", fmt.Sprint(resp["module"])},
				{"Version", fmt.Sprint(resp["version"])},
				{"Activated", fmt.Sprint(resp["activated"])},
			})
			return nil
		},
	}
	update.Flags().StringVar(&bundleDir, "bundle-dir", "", "extracted module bundle directory")
	update.Flags().StringVar(&manifestPath, "manifest-path", "", "bundle manifest path")
	update.Flags().BoolVar(&activate, "activate", true, "activate the installed version")
	update.Flags().StringVarP(&output, "output", "o", "", "Output format (json)")
	list := &cobra.Command{
		Use:   "list",
		Short: "List installed module versions and the active one",
		RunE: func(cmd *cobra.Command, args []string) error {
			client := NewAPIClient()
			var resp map[string]any
			if err := client.DoJSON("GET", "/api/v1/runner-modules/taskforge/modules?module=taskforge", nil, &resp); err != nil {
				return fmt.Errorf("modules list: %w", err)
			}
			printJSON(resp)
			return nil
		},
	}
	rollback := &cobra.Command{
		Use:   "rollback",
		Short: "Roll the module back to the previous version",
		RunE: func(cmd *cobra.Command, args []string) error {
			client := NewAPIClient()
			var resp map[string]any
			if err := client.DoJSON("POST", "/api/v1/runner-modules/taskforge/rollback", map[string]any{"module": "taskforge"}, &resp); err != nil {
				return fmt.Errorf("modules rollback: %w", err)
			}
			printJSON(resp)
			return nil
		},
	}
	cmd.AddCommand(update, list, rollback)
	return cmd
}
