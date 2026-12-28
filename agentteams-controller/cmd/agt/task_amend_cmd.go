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

func taskAmendCmd() *cobra.Command {
	var remove bool
	var title, spec, note, team, replacementNodes, resolvedBy string
	cmd := &cobra.Command{Use: "amend <task-id>", Short: "Update an execution or add correction steps to a main Task", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		rename := cmd.Flags().Changed("title")
		if rename && (strings.TrimSpace(title) == "" || remove || spec != "" || replacementNodes != "" || resolvedBy != "") {
			return fmt.Errorf("use --title with --note alone")
		}
		if !taskIdentifier.MatchString(args[0]) || (!rename && !remove && resolvedBy == "" && strings.TrimSpace(spec) == "") || (remove && (spec != "" || replacementNodes != "")) || strings.TrimSpace(note) == "" {
			return fmt.Errorf("valid task ID, updated requirements and change note required")
		}
		query := url.Values{}
		if team != "" {
			query.Set("team", team)
		}
		body := map[string]any{"spec": spec, "note": note}
		if rename {
			body = map[string]any{"title": title, "note": note}
		}
		if resolvedBy != "" {
			if !taskIdentifier.MatchString(resolvedBy) || remove || spec != "" || replacementNodes != "" || resolvedBy == args[0] {
				return fmt.Errorf("use --resolved-by with a distinct completed task and --note only")
			}
			body["resolvedBy"] = resolvedBy
		}
		if remove {
			body = map[string]any{"remove": true, "note": note}
		}
		if replacementNodes != "" {
			var nodes []map[string]any
			if json.Unmarshal([]byte(replacementNodes), &nodes) != nil || len(nodes) == 0 {
				return fmt.Errorf("replacement nodes must be a nonempty JSON array")
			}
			body["replacementNodes"] = nodes
		}
		headers := http.Header{}
		if run := os.Getenv("AGENTTEAMS_RUN_ID"); run != "" {
			headers.Set("X-AgentTeams-Run-ID", run)
		}
		response, err := NewAPIClient().doWithHeadersContext(cmd.Context(), http.MethodPost, "/api/v1/tasks/"+url.PathEscape(args[0])+"/amend?"+query.Encode(), body, headers)
		if err != nil {
			return err
		}
		var result json.RawMessage
		if err := decodeJSONResponse(response, &result); err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}
	cmd.Flags().StringVar(&resolvedBy, "resolved-by", "", "Archive a reviewed blocker or rejected revision covered by this completed continuation in the same plan")
	cmd.Flags().StringVar(&title, "title", "", "Rename your main Task without changing the original request; use with --note alone")
	cmd.Flags().StringVar(&spec, "spec", "", "Updated execution requirements")
	cmd.Flags().StringVar(&note, "note", "", "Reason for the change")
	cmd.Flags().StringVar(&team, "team", "", "Task's owning Team when its ID is ambiguous")
	cmd.Flags().StringVar(&replacementNodes, "replacement-nodes", "", "DAG to replace an unfinished execution or add correction steps to the main Task (acceptedInputIds selects completed execution IDs per appended node, [] selects none)")
	cmd.Flags().BoolVar(&remove, "remove", false, "Remove an unstarted planned step and pass its prerequisites to consumers")
	return cmd
}
