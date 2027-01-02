// Command legacy-corpus-merge is the offline production path of the task/v1 design
// §5.4 legacy corpus import: it walks an exported shared/ tree, groups the
// global and team copies of each entity, merges them with the documented
// precedence rules, imports one project per merged entity through the same
// task store the HTTP importer uses, and writes a reconciliation report.
//
// It is an offline migration tool: point it at an already-migrated work/res/
// ops database (the schema migrations must have run), never at a live service
// database that is serving traffic.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"io"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

type importResult struct {
	ProjectID     string   `json:"project_id"`
	OK            bool     `json:"ok"`
	Error         string   `json:"error,omitempty"`
	Tasks         int      `json:"tasks"`
	Inserted      int      `json:"inserted"`
	Existing      int      `json:"existing"`
	Skipped       int      `json:"skipped"`
	Conflicts     int      `json:"conflicts"`
	RoomsBound    int      `json:"rooms_bound,omitempty"`
	RoomConflicts int      `json:"room_conflicts,omitempty"`
	RoomsSkipped  int      `json:"rooms_skipped,omitempty"`
	Codes         []string `json:"validation_codes,omitempty"`
}

func main() {
	corpus := flag.String("corpus", "", "path to the exported shared/ corpus tree (required)")
	report := flag.String("report", "", "optional JSON report output path")
	migrate := flag.Bool("migrate", false, "apply the work/res/ops/cfg migrations before importing (needs all four DSNs; offline tool)")
	flag.Parse()
	if *corpus == "" {
		fmt.Fprintln(os.Stderr, "legacy-corpus-merge: -corpus is required")
		os.Exit(2)
	}
	opsDSN, workDSN := os.Getenv("AGENTTEAMS_SERVICE_OPS_DSN"), os.Getenv("AGENTTEAMS_SERVICE_WORK_DSN")
	resDSN := os.Getenv("AGENTTEAMS_SERVICE_RES_DSN")
	if workDSN == "" || opsDSN == "" {
		fmt.Fprintln(os.Stderr, "legacy-corpus-merge: AGENTTEAMS_SERVICE_WORK_DSN and AGENTTEAMS_SERVICE_OPS_DSN are required")
		os.Exit(2)
	}
	if resDSN == "" {
		fmt.Fprintln(os.Stderr, "legacy-corpus-merge: AGENTTEAMS_SERVICE_RES_DSN is required (project_rooms bindings and human requester resolution)")
		os.Exit(2)
	}
	ctx := context.Background()
	if *migrate {
		cfgDSN := os.Getenv("AGENTTEAMS_SERVICE_CFG_DSN")
		lg, err := klog.New("error", io.Discard)
		if err != nil {
			fmt.Fprintln(os.Stderr, "legacy-corpus-merge: logger: ", err)
			os.Exit(1)
		}
		if err := db.MigrateAll(ctx, resDSN, opsDSN, workDSN, cfgDSN, "legacy-corpus-merge", lg); err != nil {
			fmt.Fprintln(os.Stderr, "legacy-corpus-merge: migrate: ", err)
			os.Exit(1)
		}
		fmt.Println("migrations applied")
	}
	work, err := db.Open(ctx, workDSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, "legacy-corpus-merge: open work: ", err)
		os.Exit(1)
	}
	defer work.Close()
	ops, err := db.Open(ctx, opsDSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, "legacy-corpus-merge: open ops: ", err)
		os.Exit(1)
	}
	defer ops.Close()
	res, err := db.Open(ctx, resDSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, "legacy-corpus-merge: open res: ", err)
		os.Exit(1)
	}
	defer res.Close()

	discovery, images, err := task.LoadLegacyCorpus(*corpus)
	if err != nil {
		fmt.Fprintln(os.Stderr, "legacy-corpus-merge: load corpus: ", err)
		os.Exit(1)
	}
	fmt.Printf("corpus: files=%d invalid_json=%d projects=%d (duplicated ids=%d) tasks=%d (duplicated ids=%d) missing_project_meta=%d missing_task_meta=%d orphan_stubs=%d\n",
		discovery.Files, len(discovery.InvalidJSON), discovery.ProjectImages, discovery.DuplicatedProjects,
		discovery.TaskImages, discovery.DuplicatedTasks, len(discovery.MissingProjectMeta), len(discovery.MissingTaskMeta), discovery.OrphanStubProjects)

	s := task.NewStore(work)
	s.Ops = ops
	// 12-13 §5/13-28 §7.6: import projects and project/task room bindings in
	// the same run. Without Res the room projection is silently skipped, so
	// the offline path must open it exactly like the HTTP import path.
	s.Res = res
	if schema, err := db.SchemaOf(resDSN); err == nil {
		s.ResSchema = schema
	}
	s.Now = time.Now
	actor := task.Actor{Type: "system", ID: "legacy-corpus-merge"}
	results := make([]importResult, 0, len(images))
	imported, failed, inserted, skipped, conflicts := 0, 0, 0, 0, 0
	roomsBound, roomConflicts, roomsSkipped := 0, 0, 0
	for _, img := range images {
		uid := task.NewID()
		rep, err := s.ImportLegacyProject(ctx, task.LegacyImportRequest{Path: img.ProjectID, ProjectUID: uid, Meta: img.Merged}, actor)
		if err != nil {
			fmt.Fprintf(os.Stderr, "import %s: %v\n", img.ProjectID, err)
			results = append(results, importResult{ProjectID: img.ProjectID, Error: err.Error()})
			failed++
			continue
		}
		imported++
		res := importResult{ProjectID: img.ProjectID, OK: true}
		if rep.Tasks != nil {
			res.Tasks, res.Inserted = rep.Tasks.Tasks, rep.Tasks.Inserted
			res.Existing, res.Skipped = rep.Tasks.Existing, rep.Tasks.Skipped
			res.Conflicts = rep.Tasks.Conflicts
			inserted += rep.Tasks.Inserted
			skipped += rep.Tasks.Skipped
			conflicts += rep.Tasks.Conflicts
		}
		if rep.Validation != nil {
			for _, ve := range rep.Validation.Errors {
				res.Codes = append(res.Codes, ve.Code)
			}
		}
		if rep.Rooms != nil {
			res.RoomsBound, res.RoomConflicts, res.RoomsSkipped = rep.Rooms.Bound, rep.Rooms.Conflicts, rep.Rooms.Skipped
			roomsBound += rep.Rooms.Bound
			roomConflicts += rep.Rooms.Conflicts
			roomsSkipped += rep.Rooms.Skipped
		}
		results = append(results, res)
	}
	summary := map[string]any{
		"corpus": *corpus, "discovery": discovery, "imported": imported, "failed": failed,
		"tasks_inserted": inserted, "tasks_skipped": skipped, "conflicts": conflicts, "results": results,
		"rooms_bound": roomsBound, "room_conflicts": roomConflicts, "rooms_skipped": roomsSkipped,
	}
	fmt.Printf("imported=%d/%d failed=%d tasks_inserted=%d skipped=%d conflicts=%d\n", imported, len(images), failed, inserted, skipped, conflicts)
	if *report != "" {
		data, err := json.MarshalIndent(summary, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, "legacy-corpus-merge: marshal report: ", err)
			os.Exit(1)
		}
		if err := os.WriteFile(*report, data, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "legacy-corpus-merge: write report: ", err)
			os.Exit(1)
		}
		fmt.Println("report written to", *report)
	}
	if failed > 0 {
		os.Exit(1)
	}
}
