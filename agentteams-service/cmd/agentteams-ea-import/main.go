// Command agentteams-ea-import migrates ExternalAgent CRs into the R3 native
// res.external_agents table.
//
// It reads the external-agents.json file written by agentteams-export
// (kubectl List, bare array or single object), classifies every agent as
// create / update / unchanged, and upserts only with -apply. The default is a
// dry-run: nothing is written, but the report shows every agent, the changed
// field paths, the worker roster action and whether the bt- binding is
// preserved. CRs are never deleted or modified.
//
// Existing work.tasks rows point at the EA by assignee_id = agent name, so
// the importer preserves the name and binding fields verbatim; agent_uid is
// assigned by the service for new rows. No owner Human is fabricated for an
// assistant: ownerHuman is copied as-is and reported if absent from
// res.humans.
//
// Usage:
//
//	agentteams-ea-import -export-dir agentteams-export            # dry-run
//	agentteams-ea-import -export-dir agentteams-export -apply     # write
//	agentteams-ea-import -in external-agents.json -res-dsn ... -apply
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

func main() {
	inFile := flag.String("in", "", "external-agents.json path (default: <export-dir>/external-agents.json)")
	exportDir := flag.String("export-dir", "agentteams-export", "agentteams-export directory (used when -in is empty)")
	resDSN := flag.String("res-dsn", os.Getenv("AGENTTEAMS_SERVICE_RES_DSN"), "res schema DSN (default env AGENTTEAMS_SERVICE_RES_DSN)")
	opsDSN := flag.String("ops-dsn", os.Getenv("AGENTTEAMS_SERVICE_OPS_DSN"), "ops schema DSN; when set the importer runs migrations first")
	apply := flag.Bool("apply", false, "write changes (default: dry-run, no database writes)")
	reportPath := flag.String("report", "", "write the JSON report to this file (in addition to the summary)")
	flag.Parse()

	path := strings.TrimSpace(*inFile)
	if path == "" {
		path = filepath.Join(*exportDir, "external-agents.json")
	}
	docs, err := loadItems(path)
	if err != nil {
		log.Fatalf("agentteams-ea-import: %v", err)
	}
	if !*apply {
		fmt.Fprintln(os.Stderr, "agentteams-ea-import: DRY-RUN (no database writes; pass -apply to persist)")
	}
	if strings.TrimSpace(*resDSN) == "" {
		log.Fatal("agentteams-ea-import: -res-dsn or AGENTTEAMS_SERVICE_RES_DSN is required")
	}
	ctx := context.Background()
	lg := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if strings.TrimSpace(*opsDSN) != "" {
		if err := db.Migrate(ctx, *resDSN, *opsDSN, "agentteams-ea-import", lg); err != nil {
			log.Fatalf("agentteams-ea-import: migrate: %v", err)
		}
	}
	pool, err := db.Open(ctx, *resDSN)
	if err != nil {
		log.Fatalf("agentteams-ea-import: open res: %v", err)
	}
	defer pool.Close()
	store := resources.NewSQLStore(pool)

	result, err := store.ImportExternalAgents(ctx, docs, *apply)
	if err != nil {
		log.Fatalf("agentteams-ea-import: import: %v", err)
	}
	mode := "dry-run"
	if result.Applied {
		mode = "applied"
	}
	fmt.Printf("external agents (%s): total=%d created=%d updated=%d unchanged=%d errors=%d\n",
		mode, len(result.Items), result.Created, result.Updated, result.Unchanged, result.Errors)
	for _, item := range result.Items {
		binding := "none"
		if item.BindingPreserved {
			binding = "preserved"
		}
		fmt.Printf("  %-24s action=%-9s role=%-9s team=%-12s status=%-8s binding=%-9s joinCodes=%d",
			item.Name, item.Action, item.Role, item.Team, item.Status, binding, item.JoinCodes)
		if item.OwnerHuman != "" {
			fmt.Printf(" owner=%s", item.OwnerHuman)
		}
		if item.Roster != "" {
			fmt.Printf(" roster=%s", item.Roster)
		}
		if item.OwnerMissing {
			fmt.Print(" ownerMissing=true")
		}
		if item.AgentUID != "" {
			fmt.Printf(" uid=%s", item.AgentUID)
		}
		if len(item.Changed) > 0 {
			fmt.Printf(" changed=%s", strings.Join(item.Changed, ","))
		}
		if item.Error != "" {
			fmt.Printf(" ERROR=%s", item.Error)
		}
		fmt.Println()
	}
	if strings.TrimSpace(*reportPath) != "" {
		raw, merr := json.MarshalIndent(result, "", "  ")
		if merr != nil {
			log.Fatalf("agentteams-ea-import: encode report: %v", merr)
		}
		if werr := os.WriteFile(*reportPath, append(raw, '\n'), 0o644); werr != nil {
			log.Fatalf("agentteams-ea-import: write report: %v", werr)
		}
	}
	if result.Errors > 0 {
		// Non-zero so the cutover chain stops and the operator resolves the
		// reported team/owner/DB errors; the imported rows remain inspectable.
		os.Exit(1)
	}
}

// loadItems accepts the three shapes kubectl/agentteams-export produce: a
// List object, a bare array, or one object.
func loadItems(path string) ([]json.RawMessage, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%s is empty", path)
	}
	switch trimmed[0] {
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("decode array: %w", err)
		}
		return items, nil
	case '{':
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			return nil, fmt.Errorf("decode object: %w", err)
		}
		if itemsRaw, ok := probe["items"]; ok {
			var items []json.RawMessage
			if err := json.Unmarshal(itemsRaw, &items); err != nil {
				return nil, fmt.Errorf("decode items: %w", err)
			}
			return items, nil
		}
		return []json.RawMessage{trimmed}, nil
	default:
		return nil, fmt.Errorf("%s is neither a List, array nor object", path)
	}
}
