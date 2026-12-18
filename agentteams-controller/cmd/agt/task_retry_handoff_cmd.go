package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

func taskRetryHandoffCmd() *cobra.Command {
	var team, attempt string
	cmd := &cobra.Command{
		Use: "retry-handoff <main-task-id>", Short: "Retry the exact failed first delivery for an unplanned task",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !taskIdentifier.MatchString(args[0]) || !strings.HasPrefix(attempt, "matrix:$") {
				return fmt.Errorf("valid task id and --attempt from task.notifications.handoff.retryNativeId required")
			}
			endpoint := "/api/v1/tasks/" + url.PathEscape(args[0]) + "/retry-handoff"
			if team != "" {
				endpoint += "?" + url.Values{"team": {team}}.Encode()
			}
			var result json.RawMessage
			if err := NewAPIClient().DoJSON(http.MethodPost, endpoint, map[string]string{"nativeId": attempt}, &result); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	cmd.Flags().StringVar(&team, "team", "", "Task's owning Team when its ID is ambiguous")
	cmd.Flags().StringVar(&attempt, "attempt", "", "Failed delivery id from agt task get")
	_ = cmd.MarkFlagRequired("attempt")
	return cmd
}
