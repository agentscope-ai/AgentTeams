package main

import (
	"fmt"
	"net/http"
	"net/url"
	"time"
	_ "time/tzdata"

	"github.com/spf13/cobra"
)

func timeCmd() *cobra.Command {
	var room, sender, zone string
	cmd := &cobra.Command{Use: "time [RFC3339 ...]", Short: "Show current or supplied timestamps in the sender's reporting timezone", RunE: func(cmd *cobra.Command, args []string) error {
		if (room == "") != (sender == "") {
			return fmt.Errorf("provide both --room and --sender")
		}
		name := zone
		if name == "" {
			path := "/api/v1/chat/timezone"
			if sender != "" {
				path += "?" + url.Values{"room": {room}, "sender": {sender}}.Encode()
			}
			var result struct {
				Effective string `json:"effectiveTimezone"`
			}
			if err := NewAPIClient().DoJSON(http.MethodGet, path, nil, &result); err != nil {
				return err
			}
			name = result.Effective
		}
		if name == "" || name == "Local" {
			return fmt.Errorf("missing IANA timezone")
		}
		loc, err := time.LoadLocation(name)
		if err != nil {
			return err
		}
		if len(args) == 0 {
			args = []string{time.Now().UTC().Format(time.RFC3339)}
		}
		for _, raw := range args {
			instant, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s = %s (%s)\n", raw, instant.In(loc).Format(time.RFC3339Nano), name)
		}
		return nil
	}}
	cmd.Flags().StringVar(&room, "room", "", "Current Matrix room ID")
	cmd.Flags().StringVar(&sender, "sender", "", "Current human Matrix sender ID")
	cmd.Flags().StringVar(&zone, "zone", "", "Explicitly requested IANA timezone")
	return cmd
}
