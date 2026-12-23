package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

func taskPersistCmd() *cobra.Command {
	var mode, goal, team, generation string
	cmd := &cobra.Command{Use: "persist <main-task-id>", Short: "Configure continuous monitoring of a main task", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !taskIdentifier.MatchString(args[0]) || !taskIdentifier.MatchString(mode) || mode == "observe" {
			return fmt.Errorf("valid task ID and monitoring mode required")
		}
		query := url.Values{}
		if team != "" {
			query.Set("team", team)
		}
		response, err := NewAPIClient().doWithHeadersContext(cmd.Context(), http.MethodPost, "/api/v1/tasks/"+url.PathEscape(args[0])+"/persist?"+query.Encode(), map[string]string{"mode": mode, "goal": goal, "generation": generation}, nil)
		if err != nil {
			return err
		}
		var result json.RawMessage
		if err := decodeJSONResponse(response, &result); err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}
	cmd.Flags().StringVar(&mode, "mode", "", "Harness template name or off")
	cmd.Flags().StringVar(&goal, "goal", "", "Optional monitoring goal")
	cmd.Flags().StringVar(&generation, "generation", "", "Stop only the matching monitoring generation")
	cmd.Flags().StringVar(&team, "team", "", "Owning Team")
	return cmd
}
