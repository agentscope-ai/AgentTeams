// Command agentteams-import imports controller CR JSON into the service res
// schema. It is the offline arm of R2-4: the service DB is the authority
// and the controller annotations are optional projections.
//
// Inputs: -humans, -workers, -teams, -managers and/or -model-access-tables,
// each a kubectl List ("items": [...]), an array, or one object. Humans/workers
// are imported before teams so memberships can refer to rows that already
// exist. -loops is inventory-only: Loop CR is compatibility-only and is not
// migrated into the service-native work.loops store. Output: one summary line
// per kind plus per-item errors on stderr.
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
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

func main() {
	legacyFile := flag.String("file", "", "legacy alias for -teams")
	teamsFile := flag.String("teams", "", "Team JSON file (List, array or single object)")
	workersFile := flag.String("workers", "", "Worker JSON file (List, array or single object)")
	humansFile := flag.String("humans", "", "Human JSON file (List, array or single object)")
	managersFile := flag.String("managers", "", "Manager JSON file (List, array or single object)")
	modelTablesFile := flag.String("model-access-tables", "", "ModelAccessTable JSON file (List, array or single object)")
	loopsFile := flag.String("loops", "", "Loop CR JSON file (inventory only; not imported into work.loops)")
	allowUnmigratedLoops := flag.Bool("allow-unmigrated-loops", false, "allow import to continue when the Loop inventory is non-empty")
	forceWorkers := flag.Bool("force-workers", false, "update existing worker rows (default: skip them)")
	resDSN := flag.String("res-dsn", os.Getenv("AGENTTEAMS_SERVICE_RES_DSN"), "res schema DSN (default env AGENTTEAMS_SERVICE_RES_DSN)")
	opsDSN := flag.String("ops-dsn", os.Getenv("AGENTTEAMS_SERVICE_OPS_DSN"), "ops schema DSN; when set the importer runs migrations first")
	dryRun := flag.Bool("dry-run", false, "parse and count only; no database writes")
	flag.Parse()

	teamsPath := *teamsFile
	if teamsPath == "" {
		teamsPath = *legacyFile
	}
	if teamsPath == "" && *workersFile == "" && *humansFile == "" && *managersFile == "" && *modelTablesFile == "" && *loopsFile == "" {
		log.Fatal("agentteams-import: at least one of -humans / -workers / -teams / -managers / -model-access-tables / -loops is required")
	}

	var humanItems, workerItems, teamItems, managerItems, modelTableItems, loopItems []json.RawMessage
	var err error
	if *humansFile != "" {
		if humanItems, err = loadItems(*humansFile); err != nil {
			log.Fatalf("agentteams-import: humans: %v", err)
		}
	}
	if *workersFile != "" {
		if workerItems, err = loadItems(*workersFile); err != nil {
			log.Fatalf("agentteams-import: workers: %v", err)
		}
	}
	if teamsPath != "" {
		if teamItems, err = loadItems(teamsPath); err != nil {
			log.Fatalf("agentteams-import: teams: %v", err)
		}
	}
	if *managersFile != "" {
		if managerItems, err = loadItems(*managersFile); err != nil {
			log.Fatalf("agentteams-import: managers: %v", err)
		}
	}
	if *modelTablesFile != "" {
		if modelTableItems, err = loadItems(*modelTablesFile); err != nil {
			log.Fatalf("agentteams-import: model-access-tables: %v", err)
		}
	}
	if *loopsFile != "" {
		if loopItems, err = loadItems(*loopsFile); err != nil {
			log.Fatalf("agentteams-import: loops: %v", err)
		}
	}
	if err := checkLoopInventory(loopItems, *allowUnmigratedLoops); err != nil {
		log.Fatalf("agentteams-import: %v", err)
	}
	if *dryRun {
		fmt.Printf("parsed humans=%d workers=%d teams=%d managers=%d modelAccessTables=%d loops=%d (dry-run)\n",
			len(humanItems), len(workerItems), len(teamItems), len(managerItems), len(modelTableItems), len(loopItems))
		return
	}
	if *resDSN == "" {
		log.Fatal("agentteams-import: -res-dsn or AGENTTEAMS_SERVICE_RES_DSN is required")
	}
	ctx := context.Background()
	if *opsDSN != "" {
		lg := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
		if err := db.Migrate(ctx, *resDSN, *opsDSN, "agentteams-import", lg); err != nil {
			log.Fatalf("agentteams-import: migrate: %v", err)
		}
	}
	pool, err := db.Open(ctx, *resDSN)
	if err != nil {
		log.Fatalf("agentteams-import: open res: %v", err)
	}
	defer pool.Close()
	store := resources.NewSQLStore(pool)
	failed := false

	if len(humanItems) > 0 {
		result, err := store.ImportHumans(ctx, humanItems)
		if err != nil {
			log.Fatalf("agentteams-import: humans: %v", err)
		}
		fmt.Printf("imported humans: created=%d updated=%d unchanged=%d errors=%d\n",
			result.Created, result.Updated, result.Unchanged, len(result.Errors))
		for _, e := range result.Errors {
			fmt.Fprintln(os.Stderr, "human error:", e)
		}
		failed = failed || len(result.Errors) > 0
	}

	if len(workerItems) > 0 {
		result, err := store.ImportWorkers(ctx, workerItems, *forceWorkers)
		if err != nil {
			log.Fatalf("agentteams-import: workers: %v", err)
		}
		fmt.Printf("imported workers: created=%d updated=%d skipped=%d errors=%d\n",
			result.Created, result.Updated, result.Skipped, len(result.Errors))
		for _, e := range result.Errors {
			fmt.Fprintln(os.Stderr, "worker error:", e)
		}
		failed = failed || len(result.Errors) > 0
	}

	if len(teamItems) > 0 {
		result, err := store.ImportTeams(ctx, teamItems)
		if err != nil {
			log.Fatalf("agentteams-import: teams: %v", err)
		}
		fmt.Printf("imported teams: created=%d updated=%d unchanged=%d errors=%d\n",
			result.Created, result.Updated, result.Unchanged, len(result.Errors))
		for _, e := range result.Errors {
			fmt.Fprintln(os.Stderr, "team error:", e)
		}
		failed = failed || len(result.Errors) > 0
	}
	if len(managerItems) > 0 {
		result, err := store.ImportManagers(ctx, managerItems)
		if err != nil {
			log.Fatalf("agentteams-import: managers: %v", err)
		}
		fmt.Printf("imported managers: created=%d updated=%d unchanged=%d errors=%d\n",
			result.Created, result.Updated, result.Unchanged, len(result.Errors))
		for _, e := range result.Errors {
			fmt.Fprintln(os.Stderr, "manager error:", e)
		}
		failed = failed || len(result.Errors) > 0
	}
	if len(modelTableItems) > 0 {
		for i, item := range modelTableItems {
			name, _, err := store.ImportModelAccessTable(ctx, item)
			if err != nil {
				fmt.Fprintf(os.Stderr, "model access table[%d] error: %v\n", i, err)
				failed = true
				continue
			}
			fmt.Printf("imported model access table: %s\n", name)
		}
	}
	if failed {
		os.Exit(1)
	}
}

// loadItems accepts the three shapes kubectl users produce: a List object, a
// bare array, or one object.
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
		return []json.RawMessage{json.RawMessage(trimmed)}, nil
	default:
		return nil, fmt.Errorf("%s is not a JSON object or array", path)
	}
}

// loopInventorySummary extracts the stable fields a migration operator needs
// to inspect a non-empty Loop bundle. It intentionally does not imply that
// the CR maps losslessly to work.loops (goal/owner/target/history are absent).
func loopInventorySummary(items []json.RawMessage) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		var cr struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				TaskID   string `json:"taskID"`
				TeamName string `json:"teamName"`
				LoopType string `json:"loopType"`
			} `json:"spec"`
		}
		_ = json.Unmarshal(item, &cr)
		out = append(out, fmt.Sprintf("%s(task=%s, team=%s, type=%s)", cr.Metadata.Name, cr.Spec.TaskID, cr.Spec.TeamName, cr.Spec.LoopType))
	}
	return out
}

// checkLoopInventory fails closed on non-empty Loop CR bundles. Loop CR is
// compatibility-only: loop execution belongs to the service-native work.loops
// store, and importing CR fields would lose goal/owner/target/occurrence data.
func checkLoopInventory(items []json.RawMessage, allow bool) error {
	if len(items) == 0 {
		return nil
	}
	summary := strings.Join(loopInventorySummary(items), "; ")
	if allow {
		fmt.Fprintf(os.Stderr, "warning: skipping %d unmigrated Loop CR(s) (%s); Loop CR is compatibility-only and is not imported into work.loops\n", len(items), summary)
		return nil
	}
	return fmt.Errorf("%d Loop CR(s) in loops.json (%s); Loop CR is compatibility-only and is not migrated to work.loops; inspect them and re-run with -allow-unmigrated-loops to import other resources while explicitly leaving loops unmigrated", len(items), summary)
}
