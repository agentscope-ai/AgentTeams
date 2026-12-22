package main

import (
	"fmt"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"
)

func getTasksCmd() *cobra.Command {
	var team string
	var archived, all bool
	var from, limit int
	var output string
	cmd := &cobra.Command{
		Use:   "tasks",
		Short: "List authorized team tasks, owners, status and dependencies",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != "json" {
				return fmt.Errorf("task inspection requires -o json")
			}
			if from < 0 || limit < 1 || limit > 200 {
				return fmt.Errorf("from must be nonnegative and limit must be 1..200")
			}
			query := url.Values{"from": {strconv.Itoa(from)}, "limit": {strconv.Itoa(limit)}}
			if archived {
				query.Set("scope", "archived")
			} else if all {
				query.Set("scope", "all")
			}
			if team != "" {
				query.Set("team", team)
			}
			data, err := NewAPIClient().DoRaw("GET", "/api/v1/tasks?"+query.Encode())
			if err != nil {
				return err
			}
			printRawJSON(data)
			return nil
		},
	}
	cmd.Flags().IntVar(&from, "from", 0, "Zero-based offset in filtered main tasks")
	cmd.Flags().IntVar(&limit, "limit", 50, "Main tasks per page (1..200), including their execution rows")
	cmd.Flags().BoolVar(&archived, "archived", false, "Only archived tasks")
	cmd.Flags().BoolVar(&all, "all", false, "Include active and archived tasks, excluding deleted tasks")
	cmd.MarkFlagsMutuallyExclusive("archived", "all")
	cmd.Flags().StringVar(&team, "team", "", "Filter by team")
	cmd.Flags().StringVarP(&output, "output", "o", "json", "Output format (json)")
	return cmd
}

func tracingCmd() *cobra.Command {
	cmd := traceListCmd("tracing", "")
	cmd.Short = "Query authorized execution traces by Agent, team, session or task"
	cmd.Long = "Query execution traces using your Controller identity. Agent filters identify Worker resources, including team Leaders. Without time bounds, queries default to the last 24 hours; session queries cover all time. Results are paginated; use --page and --limit to read additional pages."
	var team string
	var related bool
	task := &cobra.Command{
		Use:   "task <project-id> <task-id>",
		Short: "Read all task turns and observations from Langfuse",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			query := url.Values{}
			if team != "" {
				query.Set("team", team)
			}
			if related {
				query.Set("includeRelated", "true")
			}
			path := "/api/v1/projects/" + url.PathEscape(args[0]) + "/tasks/" + url.PathEscape(args[1]) + "/traces?" + query.Encode()
			data, err := NewAPIClient().DoRaw("GET", path)
			if err != nil {
				return err
			}
			printRawJSON(data)
			return nil
		},
	}
	task.Flags().StringVar(&team, "team", "", "Owning team (required when project IDs are ambiguous)")
	task.Flags().BoolVar(&related, "related", false, "Include dependency ancestors/descendants and actual causal trace links")
	cmd.AddCommand(task)
	cmd.AddCommand(traceListCmd("list", ""), traceListCmd("worker <name>", "worker"), traceListCmd("session <id>", "session"), traceShowCmd())
	return cmd
}
