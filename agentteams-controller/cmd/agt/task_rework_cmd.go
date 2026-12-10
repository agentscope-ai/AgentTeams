package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

func taskReworkCmd() *cobra.Command {
	var submission, spec, note, team string
	cmd := &cobra.Command{
		Use:   "rework <execution-id>",
		Short: "Reopen an accepted step and replay its downstream dependencies",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !taskIdentifier.MatchString(args[0]) || strings.TrimSpace(submission) == "" || strings.TrimSpace(spec) == "" || strings.TrimSpace(note) == "" {
				return fmt.Errorf("valid execution id, accepted submission, correction requirements and reason required")
			}
			endpoint := "/api/v1/tasks/" + url.PathEscape(args[0]) + "/rework"
			if team != "" {
				endpoint += "?" + (url.Values{"team": {team}}).Encode()
			}
			body := map[string]string{"submissionId": submission, "spec": spec, "note": note}
			response, err := NewAPIClient().doWithHeadersContext(cmd.Context(), http.MethodPost, endpoint, body, nil)
			if err != nil {
				return err
			}
			var result json.RawMessage
			if err := decodeJSONResponse(response, &result); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	cmd.Flags().StringVar(&submission, "submission", "", "Exact accepted submission ID to rework")
	cmd.Flags().StringVar(&spec, "spec", "", "Correction requirements for the selected step")
	cmd.Flags().StringVar(&note, "note", "", "Reason to reopen that accepted step")
	cmd.Flags().StringVar(&team, "team", "", "Owning Team when the execution ID is ambiguous")
	return cmd
}
