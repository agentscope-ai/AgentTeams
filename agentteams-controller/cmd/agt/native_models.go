package main

import (
	"fmt"
	"net/url"

	"github.com/spf13/cobra"
)

func addNativeFlags(cmd *cobra.Command) {
	cmd.Flags().String("native-model", "", "Account model ID (empty resets to account default)")
	cmd.Flags().String("native-effort", "", "Account thinking level: low, medium, high, xhigh (empty resets)")
}

func nativeFlagsToRequest(cmd *cobra.Command, req map[string]any) {
	for flag, key := range map[string]string{"native-model": "nativeModel", "native-effort": "nativeEffort"} {
		if cmd.Flags().Changed(flag) {
			req[key], _ = cmd.Flags().GetString(flag)
		}
	}
}

func nativeModelsCmd() *cobra.Command {
	return &cobra.Command{Use: "native-models <antigravity-manager|antigravity-worker> <name>", Short: "List models and thinking levels for a signed-in member", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if args[0] != "antigravity-worker" && args[0] != "antigravity-manager" {
			return fmt.Errorf("unsupported subscription provider")
		}
		if err := validateWorkerName(args[1]); err != nil {
			return err
		}
		var models []map[string]any
		if err := NewAPIClient().DoJSON("GET", "/api/v1/native-models/"+args[0]+"/"+url.PathEscape(args[1]), nil, &models); err != nil {
			return err
		}
		printJSON(models)
		return nil
	}}
}
