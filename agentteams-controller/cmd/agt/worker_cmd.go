package main

import (
	"fmt"
	"net/url"
	"os"
	"time"

	"github.com/spf13/cobra"
)

func workerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Worker lifecycle operations",
	}
	cmd.AddCommand(workerWakeCmd())
	cmd.AddCommand(workerSleepCmd())
	cmd.AddCommand(workerEnsureReadyCmd())
	cmd.AddCommand(workerStatusCmd())
	cmd.AddCommand(workerWaitReadyCmd())
	cmd.AddCommand(workerReportReadyCmd())
	cmd.AddCommand(workerRuntimeCmd(true), workerRuntimeCmd(false))
	return cmd
}

// Wait without changing lifecycle state or asking an agent to poll repeatedly.
func workerWaitReadyCmd() *cobra.Command {
	var name, output string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "wait-ready",
		Short: "Wait for an existing Worker to report ready",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateWorkerName(name); err != nil {
				return err
			}
			if timeout <= 0 {
				return fmt.Errorf("--timeout must be positive")
			}
			status, err := waitForWorkerReady(NewAPIClient(), name, timeout)
			if err != nil {
				return err
			}
			if output == "json" {
				printJSON(status)
			} else {
				fmt.Printf("worker/%s ready\n", name)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Existing Worker name (required)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format (json)")
	cmd.Flags().DurationVar(&timeout, "timeout", 45*time.Second, "Maximum readiness wait; timeout does not delete or recreate the Worker")
	return cmd
}

// ---------------------------------------------------------------------------
// worker wake
// ---------------------------------------------------------------------------

func workerWakeCmd() *cobra.Command {
	var name string

	cmd := &cobra.Command{
		Use:   "wake",
		Short: "Wake a sleeping Worker",
		Long: `Start a stopped/sleeping Worker container.

  agt worker wake --name alice`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			client := NewAPIClient()
			var resp lifecycleResp
			if err := client.DoJSON("POST", "/api/v1/workers/"+name+"/wake", nil, &resp); err != nil {
				return fmt.Errorf("wake worker: %w", err)
			}
			fmt.Printf("worker/%s phase=%s\n", resp.Name, resp.Phase)
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Worker name (required)")
	return cmd
}

// ---------------------------------------------------------------------------
// worker sleep
// ---------------------------------------------------------------------------

func workerSleepCmd() *cobra.Command {
	var name string

	cmd := &cobra.Command{
		Use:   "sleep",
		Short: "Put a Worker to sleep",
		Long: `Stop a running Worker container (preserves state).

  agt worker sleep --name alice`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			client := NewAPIClient()
			var resp lifecycleResp
			if err := client.DoJSON("POST", "/api/v1/workers/"+name+"/sleep", nil, &resp); err != nil {
				return fmt.Errorf("sleep worker: %w", err)
			}
			fmt.Printf("worker/%s phase=%s\n", resp.Name, resp.Phase)
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Worker name (required)")
	return cmd
}

// ---------------------------------------------------------------------------
// worker ensure-ready
// ---------------------------------------------------------------------------

func workerEnsureReadyCmd() *cobra.Command {
	var name string

	cmd := &cobra.Command{
		Use:   "ensure-ready",
		Short: "Ensure a Worker is running and ready",
		Long: `Start the Worker if sleeping, then report current phase.

  agt worker ensure-ready --name alice`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			client := NewAPIClient()
			var resp lifecycleResp
			if err := client.DoJSON("POST", "/api/v1/workers/"+name+"/ensure-ready", nil, &resp); err != nil {
				return fmt.Errorf("ensure-ready: %w", err)
			}
			fmt.Printf("worker/%s phase=%s\n", resp.Name, resp.Phase)
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Worker name (required)")
	return cmd
}

// ---------------------------------------------------------------------------
// worker status
// ---------------------------------------------------------------------------

func workerStatusCmd() *cobra.Command {
	var (
		name   string
		team   string
		output string
	)

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show Worker runtime status",
		Long: `Show runtime status for a single Worker or all Workers in a team.

  agt worker status --name alice
  agt worker status --team alpha-team`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" && team == "" {
				return fmt.Errorf("--name or --team is required")
			}

			client := NewAPIClient()

			if name != "" {
				var resp workerResp
				if err := client.DoJSON("GET", "/api/v1/workers/"+name+"/status", nil, &resp); err != nil {
					return fmt.Errorf("worker status: %w", err)
				}
				if output == "json" {
					printJSON(resp)
					return nil
				}
				printDetail(workerDetail(resp))
				return nil
			}

			// --team: resolve every member through the same runtime-status
			// endpoint as --name so JSON and table output share one schema.
			resp, err := getTeamWorkerStatuses(client, team)
			if err != nil {
				return err
			}
			if output == "json" {
				printJSON(resp)
				return nil
			}
			if resp.Total == 0 {
				fmt.Printf("No workers found in team %s.\n", team)
				return nil
			}
			headers := []string{"NAME", "PHASE", "STATE", "MODEL", "RUNTIME"}
			var rows [][]string
			for _, detail := range resp.Workers {
				rows = append(rows, []string{
					detail.Name,
					or(detail.Phase, "Pending"),
					or(detail.ContainerState, "unknown"),
					detail.Model,
					or(detail.Runtime, "openclaw"),
				})
			}
			printTable(headers, rows)
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Worker name")
	cmd.Flags().StringVar(&team, "team", "", "Team name (show all workers in team)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format (json)")
	return cmd
}

func getTeamWorkerStatuses(client *APIClient, team string) (workerListResp, error) {
	var resp workerListResp
	if err := client.DoJSON("GET", "/api/v1/workers?team="+url.QueryEscape(team), nil, &resp); err != nil {
		return workerListResp{}, fmt.Errorf("list team workers: %w", err)
	}
	for i := range resp.Workers {
		var detail workerResp
		if err := client.DoJSON("GET", "/api/v1/workers/"+url.PathEscape(resp.Workers[i].Name)+"/status", nil, &detail); err != nil {
			return workerListResp{}, fmt.Errorf("worker %s status: %w", resp.Workers[i].Name, err)
		}
		resp.Workers[i] = detail
	}
	return resp, nil
}

// ---------------------------------------------------------------------------
// worker report-ready
// ---------------------------------------------------------------------------

func workerReportReadyCmd() *cobra.Command {
	var (
		name     string
		interval time.Duration
	)

	cmd := &cobra.Command{
		Use:   "report-ready",
		Short: "Report worker readiness to controller",
		Long: `Report this worker as ready to the controller, with optional periodic heartbeat.

  # One-shot ready report
  agt worker report-ready

  # Ready report + periodic heartbeat every 60s (default)
  agt worker report-ready --heartbeat

  # Custom heartbeat interval
  agt worker report-ready --heartbeat --interval 30s

Worker name is read from --name, AGENTTEAMS_WORKER_CR_NAME, or AGENTTEAMS_WORKER_NAME env var.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				name = os.Getenv("AGENTTEAMS_WORKER_CR_NAME")
			}
			if name == "" {
				name = os.Getenv("AGENTTEAMS_WORKER_NAME")
			}
			if name == "" {
				return fmt.Errorf("--name, AGENTTEAMS_WORKER_CR_NAME, or AGENTTEAMS_WORKER_NAME is required")
			}

			heartbeat := cmd.Flags().Changed("heartbeat") || cmd.Flags().Changed("interval")
			matrixSyncReady, _ := cmd.Flags().GetBool("matrix-sync-ready")

			client := NewAPIClient()
			path := "/api/v1/workers/" + name + "/ready"
			if os.Getenv("AGENTTEAMS_AGENT_ROLE") == "manager" {
				path = "/api/v1/managers/" + name + "/ready"
			}

			readyReport := map[string]any{}
			if os.Getenv("AGENTTEAMS_WORKER_SKILL_HOT_RELOAD") == "1" && os.Getenv("AGENTTEAMS_AGENT_ROLE") != "manager" {
				readyReport["skillHotReload"] = true
			}
			if matrixSyncReady {
				readyReport["matrixSyncReady"] = true
				readyReport["processId"] = os.Getenv("AGENTTEAMS_PROCESS_ID")
			}
			var runtimeReport any
			if len(readyReport) > 0 {
				runtimeReport = readyReport
			}

			// Initial ready report with retries
			var lastErr error
			for attempt := 1; attempt <= 5; attempt++ {
				if err := client.DoJSON("POST", path, runtimeReport, nil); err != nil {
					lastErr = err
					fmt.Fprintf(os.Stderr, "report-ready attempt %d/5 failed: %v\n", attempt, err)
					time.Sleep(time.Duration(attempt) * 2 * time.Second)
					// Re-read token on retry (projected tokens may rotate)
					client = NewAPIClient()
					continue
				}
				fmt.Fprintf(os.Stderr, "worker/%s reported ready\n", name)
				lastErr = nil
				break
			}
			if lastErr != nil {
				return fmt.Errorf("report-ready failed after 5 attempts: %w", lastErr)
			}

			if !heartbeat {
				return nil
			}

			// Heartbeat loop
			for {
				time.Sleep(interval)
				if err := client.DoJSON("POST", path, runtimeReport, nil); err != nil {
					fmt.Fprintf(os.Stderr, "heartbeat failed: %v (will retry)\n", err)
					// Re-read token on failure (may have rotated)
					client = NewAPIClient()
				}
			}
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Worker name (default: AGENTTEAMS_WORKER_CR_NAME or AGENTTEAMS_WORKER_NAME env)")
	cmd.Flags().Bool("heartbeat", false, "Send periodic heartbeat after initial ready report")
	cmd.Flags().Bool("matrix-sync-ready", false, "Include matrixSyncReady=true in the ready report (requires AGENTTEAMS_PROCESS_ID)")
	cmd.Flags().DurationVar(&interval, "interval", 60*time.Second, "Heartbeat interval (requires --heartbeat)")
	return cmd
}

// ---------------------------------------------------------------------------
// Response type
// ---------------------------------------------------------------------------

type lifecycleResp struct {
	Name  string `json:"name"`
	Phase string `json:"phase"`
}
