package main

import (
	"encoding/json"
	"fmt"
	"github.com/spf13/cobra"
)

// Only allow public metadata into tool output, even with an older Controller.
type publicationReceipt struct {
	Domain     string `json:"domain"`
	Enabled    bool   `json:"enabled"`
	PendingKey bool   `json:"pendingKey"`
	Revision   string `json:"revision"`
}

func workerAPICmd() *cobra.Command {
	root := &cobra.Command{Use: "worker-api", Short: "Control a Worker's Higress chat endpoint"}
	for _, action := range []string{"status", "enable", "disable"} {
		root.AddCommand(&cobra.Command{Use: action + " NAME", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := validateWorkerName(name); err != nil {
				return err
			}
			path := "/api/v1/workers/" + name + "/publication"
			api := NewAPIClient()
			read := func() (publicationReceipt, error) {
				var state publicationReceipt
				err := api.DoJSON("GET", path, nil, &state)
				return state, err
			}
			state, err := read()
			if err != nil {
				return err
			}
			want := action == "enable"
			if action != "status" && state.Enabled != want {
				if err := api.DoJSON("POST", path, map[string]any{"action": action, "revision": state.Revision, "deferKey": true}, &publicationReceipt{}); err != nil {
					return err
				}
				state, err = read()
				if err != nil {
					return err
				}
				if state.Enabled != want {
					return fmt.Errorf("publication state changed, check status again")
				}
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(state)
		}})
	}
	return root
}
