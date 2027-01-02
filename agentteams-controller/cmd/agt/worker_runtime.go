package main

import (
	"encoding/json"
	"fmt"
	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"net/http"
	"net/url"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

func workerRuntimeCmd(switchRuntime bool) *cobra.Command {
	var name, target, subscription, id, output string
	cmd := &cobra.Command{Use: "runtime-status", Short: "Read the current Worker Harness handoff", Args: cobra.NoArgs}
	if switchRuntime {
		cmd.Use, cmd.Short = "switch-runtime", "Stop the current Worker instance and start it with a different Harness"
		cmd.Flags().StringVar(&target, "runtime", "", "Target Harness (required)")
		cmd.MarkFlagRequired("runtime")
		cmd.Flags().StringVar(&subscription, "subscription", "", "Target account service")
		cmd.Flags().StringVar(&id, "request-id", "", "Stable handoff ID for retrying a specific request")
	}
	cmd.Flags().StringVar(&name, "name", "", "Worker name (required)")
	cmd.MarkFlagRequired("name")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format (json)")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if err := validateWorkerName(name); err != nil {
			return err
		}
		if output != "" && output != "json" {
			return fmt.Errorf("unsupported output format %q", output)
		}
		client := NewAPIClient()
		path := "/api/v1/workers/" + url.PathEscape(name) + "/runtime-handoff"
		resp, err := client.Do(http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		etag := resp.Header.Get("ETag")
		var state service.WorkerRuntimeStatus
		if err = decodeJSONResponse(resp, &state); err != nil {
			return err
		}
		if switchRuntime {
			requestID := id
			op := state.Handoff
			sameTarget := op != nil && op.TargetRuntime == target && op.TargetSubscription == subscription
			retry := sameTarget && (id == "" || id == op.ID)
			// A later start can change the active Harness without replacing the
			// completed handoff. Compare registered runtimes so a restart of the
			// same Harness still reuses the request and its native selection.
			if retry && id == "" && op.Phase == "completed" {
				retry = state.ActiveStart != nil && op.Target != nil && state.ActiveStart.Runtime == op.Target.Runtime
			}
			if requestID == "" {
				// Replaying a failed target's ID only reads the old operation.
				// A fresh ID asks the Controller to recheck it under If-Match.
				if retry && state.TargetFailure == "" {
					requestID = op.ID
				} else {
					requestID = uuid.NewString()
				}
			}
			profile, err := v1.ResolveProfile(target, subscription)
			if err != nil {
				return err
			}
			if !service.ValidWorkerHandoffRequest(requestID, profile) {
				return fmt.Errorf("invalid handoff ID or target Harness %q", target)
			}
			headers := make(http.Header)
			if etag == "" {
				headers.Set("If-None-Match", "*")
			} else {
				headers.Set("If-Match", etag)
			}
			request := map[string]string{"request_id": requestID, "target_runtime": target, "target_subscription": subscription}
			// A handoff started by another client may specify a native model
			// and effort. Both are part of the Controller's retry identity.
			if retry {
				if op.NativeModel != "" {
					request["nativeModel"] = op.NativeModel
				}
				if op.NativeEffort != "" {
					request["nativeEffort"] = op.NativeEffort
				}
			}
			resp, err = client.doWithHeaders(http.MethodPost, path, request, headers)
			if err != nil {
				return fmt.Errorf("handoff %s: %w", requestID, err)
			}
			state = service.WorkerRuntimeStatus{}
			if err = decodeJSONResponse(resp, &state); err != nil {
				return fmt.Errorf("handoff %s: %w", requestID, err)
			}
		}
		if output == "json" {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(state)
		}
		if op := state.Handoff; op != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "worker/%s %s → %s  phase=%s  request=%s\n", name, op.Source.Runtime, op.TargetRuntime, op.Phase, op.ID)
			if state.TargetFailure != "" {
				fmt.Fprintln(cmd.OutOrStdout(), state.TargetFailure)
			}
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "worker/%s has no recorded Harness handoff\n", name)
		}
		return nil
	}
	return cmd
}
