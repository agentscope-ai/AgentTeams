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
//   - existing ACL rows are never deleted or overwritten (owner inserts also
//     synchronize projects.owner_type/owner_id).
//
// -owner-map supplies an explicit project -> human owner mapping. Entries
// must resolve to exactly one live res.humans row and unmatched or ambiguous
// entries fail closed before any write. An explicit mapping takes precedence
// over the legacy requester, but never overwrites an existing owner.
//
// Re-running with -apply is safe: existing rows are counted and never
// re-inserted. Use -apply to write.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

type cliOptions struct {
	workDSN         string
	resDSN          string
	apply           bool
	reportPath      string
	ownerMapPath    string
	excludeProjects stringListFlag
}

func parseFlags(args []string) (*cliOptions, error) {
	opts := &cliOptions{}
	fs := flag.NewFlagSet("project-acl-migrate", flag.ContinueOnError)
	fs.StringVar(&opts.workDSN, "work-dsn", os.Getenv("AGENTTEAMS_SERVICE_WORK_DSN"), "work schema DSN")
	fs.StringVar(&opts.resDSN, "res-dsn", os.Getenv("AGENTTEAMS_SERVICE_RES_DSN"), "res schema DSN")
	fs.BoolVar(&opts.apply, "apply", false, "write add-only rows (default: dry-run)")
	fs.StringVar(&opts.reportPath, "report", "", "report output path (.json)")
	fs.StringVar(&opts.ownerMapPath, "owner-map", "", "JSON object mapping project_uid (or unique project_key) to a live human username or human_uid")
	fs.Var(&opts.excludeProjects, "exclude-projects", "project_uid or project_key values to skip before planning/writes; repeat the flag or pass comma-separated values (default: none)")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return opts, nil
}

func main() {
	opts, err := parseFlags(os.Args[1:])
	if err != nil {
		if err == flag.ErrHelp {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "project-acl-migrate: %v\n", err)
		os.Exit(2)
	}
	if opts.workDSN == "" || opts.resDSN == "" {
		fmt.Fprintln(os.Stderr, "project-acl-migrate: -work-dsn and -res-dsn are required")
		os.Exit(2)
	}
	var ownerMap map[string]string
	if opts.ownerMapPath != "" {
		ownerMap, err = loadOwnerMapFile(opts.ownerMapPath)
		if err != nil {
			fatal("owner map", err)
		}
	}
	ctx := context.Background()
	work, err := db.Open(ctx, opts.workDSN)
	if err != nil {
		fatal("open work", err)
	}
	defer work.Close()
	res, err := db.Open(ctx, opts.resDSN)
	if err != nil {
		fatal("open res", err)
	}
	defer res.Close()
	store := &task.Store{DB: work, Res: res}
	rep, err := store.BackfillLegacyProjectACLWithOptions(ctx, opts.apply, task.LegacyACLBackfillOptions{
		ExcludeProjects: opts.excludeProjects,
		OwnerMap:        ownerMap,
	})
	if err != nil {
		fatal("backfill", err)
	}
	raw, _ := json.MarshalIndent(rep, "", "  ")
	if opts.reportPath == "" {
		opts.reportPath = fmt.Sprintf("project-acl-migration-%s.json", time.Now().UTC().Format("20060102-150405"))
	}
	if dir := reportsDir(opts.reportPath); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fatal("mkdir report", err)
		}
	}
	if err := os.WriteFile(opts.reportPath, raw, 0o644); err != nil {
		fatal("write report", err)
	}
	fmt.Printf("project-acl-migrate: projects=%d excluded=%d owner_inserted=%d team_inserted=%d needs_owner=%d needs_team=%d actions=%d dry_run=%v report=%s\n",
		rep.Projects, rep.Excluded, rep.OwnerInserted, rep.TeamInserted, rep.NeedsOwner, rep.NeedsTeam, len(rep.Actions), rep.DryRun, opts.reportPath)
	if rep.OwnerMapEntries > 0 {
		fmt.Printf("project-acl-migrate: owner_map_entries=%d owner_map_projects=%d owner_map_inserted=%d owner_map_conflicts=%d owner_map_ignored=%d\n",
			rep.OwnerMapEntries, rep.OwnerMapProjects, rep.OwnerMapInserted, rep.OwnerMapConflicts, len(rep.OwnerMapIgnoredProjects))
	}
	if len(rep.UnmatchedExclusions) > 0 {
		fmt.Fprintf(os.Stderr, "project-acl-migrate: warning: -exclude-projects values matched no project: %s\n", strings.Join(rep.UnmatchedExclusions, ", "))
	}
	if len(rep.OwnerMapIgnoredProjects) > 0 {
		fmt.Fprintf(os.Stderr, "project-acl-migrate: warning: -owner-map entries for excluded projects were ignored: %s\n", strings.Join(rep.OwnerMapIgnoredProjects, ", "))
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

func loadOwnerMapFile(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read owner map: %w", err)
	}
	out, err := parseOwnerMapJSON(raw)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// parseOwnerMapJSON accepts exactly one JSON object whose values are
// non-empty strings. Duplicate or blank identifiers/owners are rejected
// rather than silently overwritten by encoding/json.
func parseOwnerMapJSON(raw []byte) (map[string]string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decode owner map: %w", err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("owner map must be a JSON object mapping project identifier to human username or human_uid")
	}
	out := map[string]string{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("decode owner map key: %w", err)
		}
		key, ok := tok.(string)
		if !ok {
			return nil, fmt.Errorf("owner map keys must be strings")
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("owner map project identifier must not be empty")
		}
		var human string
		if err := dec.Decode(&human); err != nil {
			return nil, fmt.Errorf("owner map value for project %q must be a human username or human_uid string", key)
		}
		human = strings.TrimSpace(human)
		if human == "" {
			return nil, fmt.Errorf("owner map value for project %q must not be empty", key)
		}
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("owner map has duplicate project identifier %q", key)
		}
		out[key] = human
	}
	tok, err = dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decode owner map: %w", err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '}' {
		return nil, fmt.Errorf("owner map must be a JSON object")
	}
	if tok, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("owner map has unexpected trailing JSON token %v", tok)
		}
		return nil, fmt.Errorf("decode owner map trailing data: %w", err)
	}
	return out, nil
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
