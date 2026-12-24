// Command agentteams-export captures the six legacy business CR types plus
// the R3 native ExternalAgent inventory from the controller internal export
// endpoint and writes kubectl-List files that the offline import tools can
// consume (agentteams-import for workers/teams/humans/managers/tables,
// agentteams-ea-import for external-agents.json).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	controller := flag.String("controller", os.Getenv("AGENTTEAMS_CONTROLLER_URL"), "controller base URL")
	token := flag.String("token", os.Getenv("AGENTTEAMS_INTERNAL_TOKEN"), "controller internal token")
	outDir := flag.String("out", "agentteams-export", "output directory")
	flag.Parse()
	if strings.TrimSpace(*controller) == "" {
		log.Fatal("agentteams-export: -controller or AGENTTEAMS_CONTROLLER_URL is required")
	}
	if strings.TrimSpace(*token) == "" {
		log.Fatal("agentteams-export: -token or AGENTTEAMS_INTERNAL_TOKEN is required")
	}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(*controller, "/")+"/internal/v1/resources/export", nil)
	if err != nil {
		log.Fatalf("agentteams-export: build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+*token)
	req.Header.Set("X-AT-Timestamp", time.Now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", "agentteams-export")
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		log.Fatalf("agentteams-export: request: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		log.Fatalf("agentteams-export: read response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		log.Fatalf("agentteams-export: controller status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var bundle struct {
		ExportedAt     string          `json:"exportedAt"`
		Namespace      string          `json:"namespace"`
		Counts         map[string]int  `json:"counts"`
		Workers        json.RawMessage `json:"workers"`
		Teams          json.RawMessage `json:"teams"`
		Humans         json.RawMessage `json:"humans"`
		Managers       json.RawMessage `json:"managers"`
		Loops          json.RawMessage `json:"loops"`
		Tables         json.RawMessage `json:"modelAccessTables"`
		ExternalAgents json.RawMessage `json:"externalAgents"`
	}
	if err := json.Unmarshal(body, &bundle); err != nil {
		log.Fatalf("agentteams-export: decode bundle: %v", err)
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		log.Fatalf("agentteams-export: mkdir: %v", err)
	}
	files := []struct {
		name string
		data json.RawMessage
	}{
		{name: "workers.json", data: bundle.Workers},
		{name: "teams.json", data: bundle.Teams},
		{name: "humans.json", data: bundle.Humans},
		{name: "managers.json", data: bundle.Managers},
		{name: "loops.json", data: bundle.Loops},
		{name: "model-access-tables.json", data: bundle.Tables},
		{name: "external-agents.json", data: bundle.ExternalAgents},
	}
	for _, f := range files {
		if len(f.data) == 0 {
			continue
		}
		var pretty json.RawMessage
		if err := json.Unmarshal(f.data, &pretty); err != nil {
			log.Fatalf("agentteams-export: invalid %s: %v", f.name, err)
		}
		encoded, err := json.MarshalIndent(pretty, "", "  ")
		if err != nil {
			log.Fatalf("agentteams-export: encode %s: %v", f.name, err)
		}
		if err := os.WriteFile(filepath.Join(*outDir, f.name), append(encoded, '\n'), 0o644); err != nil {
			log.Fatalf("agentteams-export: write %s: %v", f.name, err)
		}
	}
	manifest, err := json.MarshalIndent(map[string]any{
		"exportedAt": bundle.ExportedAt,
		"namespace":  bundle.Namespace,
		"counts":     bundle.Counts,
	}, "", "  ")
	if err != nil {
		log.Fatalf("agentteams-export: manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(*outDir, "manifest.json"), append(manifest, '\n'), 0o644); err != nil {
		log.Fatalf("agentteams-export: write manifest: %v", err)
	}
	fmt.Printf("exported %d workers, %d teams, %d humans, %d managers, %d loops, %d model access tables, %d external agents to %s\n",
		bundle.Counts["workers"], bundle.Counts["teams"], bundle.Counts["humans"], bundle.Counts["managers"],
		bundle.Counts["loops"], bundle.Counts["modelAccessTables"], bundle.Counts["externalAgents"], *outDir)
}
