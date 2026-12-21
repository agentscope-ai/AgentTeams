package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskblob"
	"github.com/spf13/cobra"
)

func taskFilePutCmd() *cobra.Command {
	var source, name, team, kind string
	cmd := &cobra.Command{
		Use: "put <task-id>", Short: "Publish a task file and return its immutable artifact reference", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !taskIdentifier.MatchString(args[0]) || !validTaskLocalName(name) {
				return fmt.Errorf("invalid task or task-local file name")
			}
			if kind != "intermediate" && kind != "output" {
				return fmt.Errorf("kind must be intermediate or output")
			}
			process := os.Getenv("AGENTTEAMS_PROCESS_ID")
			if process == "" {
				return fmt.Errorf("native task execution identity unavailable")
			}
			client := NewAPIClient()
			limit, err := client.taskFileLimit(cmd.Context())
			if err != nil {
				return err
			}
			data, err := snapshotTaskFile(source, limit)
			if err != nil {
				return err
			}
			defer data.Close()
			query := url.Values{"name": {name}, "kind": {kind}}
			if team != "" {
				query.Set("team", team)
			}
			var operation [16]byte
			if _, err := rand.Read(operation[:]); err != nil {
				return fmt.Errorf("generate publication identity: %w", err)
			}
			headers := http.Header{
				"Content-Type":            {"application/octet-stream"},
				"Idempotency-Key":         {hex.EncodeToString(operation[:])},
				"X-Agentteams-Process-Id": {process},
			}
			var result json.RawMessage
			if err := publishTaskFile(cmd.Context(), client, "/api/v1/tasks/"+url.PathEscape(args[0])+"/files?"+query.Encode(), data, headers, &result); err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	cmd.Flags().StringVar(&source, "source", "", "Local file to publish")
	cmd.Flags().StringVar(&name, "name", "", "Task-local artifact name")
	cmd.Flags().StringVar(&team, "team", "", "Task's owning Team when its ID is ambiguous")
	cmd.Flags().StringVar(&kind, "kind", "intermediate", "Artifact kind: intermediate or output")
	_ = cmd.MarkFlagRequired("source")
	_ = cmd.MarkFlagRequired("name")
	return cmd
}

// publishTaskFile retries once after an ambiguous or transient failure.
// Both attempts use the same identity and the same snapshot of the source.
func publishTaskFile(ctx context.Context, c *APIClient, endpoint string, data *taskblob.Snapshot, headers http.Header, result *json.RawMessage) error {
	c.HTTPClient.Timeout = 5 * time.Minute
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var response *http.Response
		response, err = c.doWithHeadersContext(ctx, http.MethodPost, endpoint, data.Reader(), headers)
		if err == nil {
			err = decodeJSONResponse(response, result)
			if err == nil {
				return nil
			}
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				switch apiErr.StatusCode {
				case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				default:
					return err
				}
			}
		}
	}
	return err
}

func snapshotTaskFile(name string, limit int64) (*taskblob.Snapshot, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("task source must be a regular file")
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%w of %d bytes", taskblob.ErrTooLarge, limit)
	}
	return taskblob.Capture(file, limit)
}

func (c *APIClient) taskFileLimit(ctx context.Context) (int64, error) {
	resp, err := c.doWithHeadersContext(ctx, http.MethodGet, "/api/v1/files/policy", nil, nil)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return taskblob.DefaultMaxBytes, nil // Controller predates the policy endpoint.
	}
	var policy taskblob.Policy
	if err := decodeJSONResponse(resp, &policy); err != nil {
		return 0, err
	}
	if policy.MaxBytes < 1 || policy.MaxBytes > taskblob.MaxSinglePut {
		return 0, fmt.Errorf("invalid controller file policy")
	}
	return policy.MaxBytes, nil
}
