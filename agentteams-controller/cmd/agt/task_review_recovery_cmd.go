package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

func taskInterventionCmd(approve bool) *cobra.Command {
	name, summary := "recover-review", "Reopen the exact failed Leader review without rerunning the Worker"
	if approve {
		name, summary = "approve", "Approve a submitted result as a human and request independent Leader review"
	}
	var team, submission, event string
	cmd := &cobra.Command{Use: name + " <execution-id>", Short: summary, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !taskIdentifier.MatchString(args[0]) || submission == "" || (!approve && event == "") {
				return fmt.Errorf("exact execution, submission and applicable notification identities required")
			}
			endpoint := "/api/v1/tasks/" + url.PathEscape(args[0]) + "/" + name
			if team != "" {
				endpoint += "?" + url.Values{"team": {team}}.Encode()
			}
			body := map[string]string{"submissionId": submission}
			if !approve {
				body["eventId"] = event
			}
			var response json.RawMessage
			if err := NewAPIClient().DoJSON(http.MethodPost, endpoint, body, &response); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(response)
		}}
	cmd.Flags().StringVar(&team, "team", "", "Owning Team if the ID is ambiguous")
	cmd.Flags().StringVar(&submission, "submission", "", "Exact submissionId from task get")
	_ = cmd.MarkFlagRequired("submission")
	if !approve {
		cmd.Flags().StringVar(&event, "event", "", "Failed notifications.submitted.eventId from task get")
		_ = cmd.MarkFlagRequired("event")
	}
	return cmd
}
