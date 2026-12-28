package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
)

var taskIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func taskCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "task", Short: "Operate on tasks through the public task API"}
	var team string
	get := &cobra.Command{
		Use: "get <task-id>", Short: "Read task state and current submission as JSON", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !taskIdentifier.MatchString(args[0]) {
				return fmt.Errorf("invalid task id")
			}
			endpoint := "/api/v1/tasks/" + url.PathEscape(args[0])
			if team != "" {
				endpoint += "?" + url.Values{"team": {team}}.Encode()
			}
			var response json.RawMessage
			if err := NewAPIClient().DoJSON(http.MethodGet, endpoint, nil, &response); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(response)
		},
	}
	get.Flags().StringVar(&team, "team", "", "Task's owning Team when its ID is ambiguous")
	cmd.AddCommand(get)
	cmd.AddCommand(taskCreateCmd())
	cmd.AddCommand(taskPlanCmd())
	cmd.AddCommand(taskBeginCmd())
	cmd.AddCommand(taskBranchCmd())
	cmd.AddCommand(taskSubmitCmd())
	cmd.AddCommand(taskReviewCmd(true))
	cmd.AddCommand(taskReviewCmd(false))
	cmd.AddCommand(taskCompleteCmd())
	cmd.AddCommand(taskCancelCmd(), taskPersistCmd())
	cmd.AddCommand(taskRetryHandoffCmd())
	cmd.AddCommand(taskRetryExecutionCmd())
	cmd.AddCommand(taskInterventionCmd(false), taskInterventionCmd(true))
	cmd.AddCommand(taskAmendCmd())
	cmd.AddCommand(taskReworkCmd())
	cmd.AddCommand(taskFilesCmd())
	return cmd
}

func taskRetryExecutionCmd() *cobra.Command {
	var team, mainID, reason, instructions, reviewToken string
	var generation uint64
	cmd := &cobra.Command{
		Use: "retry-execution <execution-id>", Short: "Retry one stalled execution after verifying prior effects and approvals", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !taskIdentifier.MatchString(args[0]) || !taskIdentifier.MatchString(mainID) || strings.TrimSpace(team) == "" || strings.TrimSpace(reason) == "" || generation == 0 {
				return fmt.Errorf("valid execution id, --team, --main, --generation and --reason required")
			}
			endpoint := "/api/v1/tasks/" + url.PathEscape(args[0]) + "/retry-execution?" + url.Values{"team": {team}}.Encode()
			var result json.RawMessage
			payload := map[string]any{"mainTaskId": mainID, "generation": generation, "reason": reason}
			if cmd.Flags().Changed("review-token") {
				if reviewToken == "" || instructions != "" {
					return fmt.Errorf("blocker review requires a nonempty token and no replacement instructions")
				}
				payload["reviewToken"] = reviewToken
			}
			if strings.TrimSpace(instructions) != "" {
				payload["instructions"] = instructions
			}
			if err := NewAPIClient().DoJSON(http.MethodPost, endpoint, payload, &result); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	cmd.Flags().StringVar(&team, "team", "", "Owning team")
	cmd.Flags().StringVar(&mainID, "main", "", "Main task ID")
	cmd.Flags().Uint64Var(&generation, "generation", 0, "Observed executionGeneration from agt task get")
	cmd.Flags().StringVar(&reason, "reason", "", "Reason for the retry")
	cmd.Flags().StringVar(&reviewToken, "review-token", "", "Request BLOCKED review only, using recovery.reviewToken from task get")
	cmd.Flags().StringVar(&instructions, "instructions", "", "Owning Leader only: append recovery context to the replacement assignment")
	return cmd
}
