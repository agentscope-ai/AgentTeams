package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

func taskReviewCmd(accepted bool) *cobra.Command {
	action := "reject"
	if accepted {
		action = "accept"
	}
	var submission, note, team, replacement, replacementNodes, resumeInput string
	cmd := &cobra.Command{Use: action + " <task-id>", Short: "Record your business review of an exact submitted candidate", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !taskIdentifier.MatchString(args[0]) || strings.TrimSpace(submission) == "" || strings.TrimSpace(note) == "" {
			return fmt.Errorf("valid task id, exact submission identity and business review note required")
		}
		query := url.Values{}
		if team != "" {
			query.Set("team", team)
		}
		body := map[string]any{"submissionId": submission, "note": note}
		if resumeInput != "" {
			if replacement != "" || replacementNodes != "" {
				return fmt.Errorf("cannot combine --resume-input with immediate replacement")
			}
			body["resumeInput"] = resumeInput
		}
		if replacement != "" {
			if strings.TrimSpace(replacement) == "" {
				return fmt.Errorf("replacement spec must not be blank")
			}
			body["replacementSpec"] = replacement
		}
		if replacementNodes != "" {
			var nodes []map[string]any
			if json.Unmarshal([]byte(replacementNodes), &nodes) != nil || len(nodes) == 0 || strings.TrimSpace(replacement) == "" {
				return fmt.Errorf("replacement nodes must be a nonempty JSON array with correction requirements")
			}
			body["replacementNodes"] = nodes
		}
		headers := http.Header{}
		if run := os.Getenv("AGENTTEAMS_RUN_ID"); run != "" {
			headers.Set("X-AgentTeams-Run-ID", run)
		}
		response, err := NewAPIClient().doWithHeadersContext(cmd.Context(), http.MethodPost,
			"/api/v1/tasks/"+url.PathEscape(args[0])+"/"+action+"?"+query.Encode(), body, headers)
		if err != nil {
			return err
		}
		var result json.RawMessage
		if err := decodeJSONResponse(response, &result); err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}
	cmd.Flags().StringVar(&submission, "submission", "", "Exact candidate submission ID from the task-system notification")
	cmd.Flags().StringVar(&note, "note", "", "Your business validation evidence or rejection reason")
	if !accepted {
		cmd.Flags().StringVar(&resumeInput, "resume-input", "", "Retry a BLOCKED execution once when this exact main attachment is available")
		cmd.Flags().StringVar(&replacement, "replacement-spec", "", "Explicit correction requirements for a new execution in the same main task")
		cmd.Flags().StringVar(&replacementNodes, "replacement-nodes", "", "JSON execution DAG replacing the failed step (for example correction then independent review)")
	}
	cmd.Flags().StringVar(&team, "team", "", "Task's owning Team when its ID is ambiguous")
	_ = cmd.MarkFlagRequired("submission")
	_ = cmd.MarkFlagRequired("note")
	return cmd
}
