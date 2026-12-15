// Command project-acl-migrate is the non-destructive legacy-project ACL
// backfill for 1.2.8 -> work-schema ACL authority.
//
// For every existing work.projects row (unless named by -exclude-projects) it
// reports (default dry-run) the add-only actions that restore legacy
// visibility under the new ACL rules:
//   - created_by human requester -> project_members(role=owner);
//   - non-human/absent requester -> an acl.backfill.needs_owner audit marker
//     (no owner is fabricated);
//   - owner team ref (uid or slug) -> work.project_teams(team_uid, rw,
//     workspace_scope=workstreams/<team_uid>/) when resolvable in res.teams;
//   - old global projects get no team grant (L1-only);
//   - nothing is deleted or overwritten.
//
// Re-running with -apply is safe: existing rows are counted and never
// re-inserted. Use -apply to write.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func main() {
	workDSN := flag.String("work-dsn", os.Getenv("AGENTTEAMS_SERVICE_WORK_DSN"), "work schema DSN")
	resDSN := flag.String("res-dsn", os.Getenv("AGENTTEAMS_SERVICE_RES_DSN"), "res schema DSN")
	apply := flag.Bool("apply", false, "write add-only rows (default: dry-run)")
	reportPath := flag.String("report", "", "report output path (.json)")
	var excludeProjects stringListFlag
	flag.Var(&excludeProjects, "exclude-projects", "project_uid or project_key values to skip before planning/writes; repeat the flag or pass comma-separated values (default: none)")
	flag.Parse()
	if *workDSN == "" || *resDSN == "" {
		fmt.Fprintln(os.Stderr, "project-acl-migrate: -work-dsn and -res-dsn are required")
		os.Exit(2)
	}
	ctx := context.Background()
	work, err := db.Open(ctx, *workDSN)
	if err != nil {
		fatal("open work", err)
	}
	defer work.Close()
	res, err := db.Open(ctx, *resDSN)
	if err != nil {
		fatal("open res", err)
	}
	defer res.Close()
	store := &task.Store{DB: work, Res: res}
	rep, err := store.BackfillLegacyProjectACLWithOptions(ctx, *apply, task.LegacyACLBackfillOptions{
		ExcludeProjects: excludeProjects,
	})
	if err != nil {
		fatal("backfill", err)
	}
	raw, _ := json.MarshalIndent(rep, "", "  ")
	if *reportPath == "" {
		*reportPath = fmt.Sprintf("state/r1-2/PROJECT-ACL-MIGRATION-%s.json", time.Now().UTC().Format("20060102-150405"))
	}
	if dir := reportsDir(*reportPath); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fatal("mkdir report", err)
		}
	}
	if err := os.WriteFile(*reportPath, raw, 0o644); err != nil {
		fatal("write report", err)
	}
	fmt.Printf("project-acl-migrate: projects=%d excluded=%d owner_inserted=%d team_inserted=%d needs_owner=%d needs_team=%d actions=%d dry_run=%v report=%s\n",
		rep.Projects, rep.Excluded, rep.OwnerInserted, rep.TeamInserted, rep.NeedsOwner, rep.NeedsTeam, len(rep.Actions), rep.DryRun, *reportPath)
	if len(rep.UnmatchedExclusions) > 0 {
		fmt.Fprintf(os.Stderr, "project-acl-migrate: warning: -exclude-projects values matched no project: %s\n", strings.Join(rep.UnmatchedExclusions, ", "))
	}
}

// stringListFlag accepts either repeated flags or comma-separated values.
type stringListFlag []string

func (f *stringListFlag) String() string { return strings.Join(*f, ",") }

func (f *stringListFlag) Set(raw string) error {
	seen := map[string]bool{}
	for _, item := range *f {
		seen[item] = true
	}
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		*f = append(*f, item)
	}
	return nil
}

func fatal(what string, err error) {
	fmt.Fprintf(os.Stderr, "project-acl-migrate: %s: %v\n", what, err)
	os.Exit(1)
}

func reportsDir(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[:i]
		}
	}
	return ""
}
