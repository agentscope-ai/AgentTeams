// Command agentteams-verify compares an agentteams-export directory with the
// active service resource tables and reports missing, extra, field, UID, and
// relation differences. It is the read-only reconciliation gate for the
// CRD-to-DB migration.
//
// Exit codes: 0 consistent, 1 differences found, 2 input/database/audit error.
// ExternalAgent inventory (external-agents.json) is compared against
// res.external_agents in every mode; -strict promotes the remaining unmigrated
// Loop inventory to differences.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("agentteams-verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	exportDir := fs.String("export-dir", "agentteams-export", "directory written by agentteams-export")
	resDSN := fs.String("res-dsn", os.Getenv("AGENTTEAMS_SERVICE_RES_DSN"), "res schema DSN (default env AGENTTEAMS_SERVICE_RES_DSN)")
	opsDSN := fs.String("ops-dsn", os.Getenv("AGENTTEAMS_SERVICE_OPS_DSN"), "ops schema DSN (required with -record-audit)")
	jsonOut := fs.String("json-out", "", "write the JSON report to this file instead of stdout")
	recordAudit := fs.Bool("record-audit", false, "record one resource.reconcile audit row in ops.audit_events when differences are found")
	strict := fs.Bool("strict", false, "treat unmigrated Loop inventory as differences (ExternalAgent is always verified)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(*resDSN) == "" {
		fmt.Fprintln(stderr, "agentteams-verify: -res-dsn or AGENTTEAMS_SERVICE_RES_DSN is required")
		return 2
	}
	if *recordAudit {
		if strings.TrimSpace(*opsDSN) == "" {
			fmt.Fprintln(stderr, "agentteams-verify: -record-audit requires -ops-dsn or AGENTTEAMS_SERVICE_OPS_DSN")
			return 2
		}
		if _, err := db.SchemaOf(*opsDSN); err != nil {
			fmt.Fprintf(stderr, "agentteams-verify: ops DSN: %v\n", err)
			return 2
		}
	}
	exp, err := resources.LoadMigrationExport(*exportDir)
	if err != nil {
		fmt.Fprintf(stderr, "agentteams-verify: %v\n", err)
		return 2
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, *resDSN)
	if err != nil {
		fmt.Fprintf(stderr, "agentteams-verify: open res: %v\n", err)
		return 2
	}
	defer pool.Close()
	store := resources.NewSQLStore(pool)
	report, err := store.VerifyMigration(ctx, exp, resources.VerifyOptions{Strict: *strict})
	if err != nil {
		fmt.Fprintf(stderr, "agentteams-verify: %v\n", err)
		return 2
	}
	if err := writeVerifyReport(stdout, *jsonOut, report); err != nil {
		fmt.Fprintf(stderr, "agentteams-verify: write report: %v\n", err)
		return 2
	}
	if *recordAudit && len(report.Differences) > 0 {
		if err := recordVerificationAudit(ctx, *opsDSN, report); err != nil {
			fmt.Fprintf(stderr, "agentteams-verify: record audit: %v\n", err)
			return 2
		}
	}
	if len(report.Differences) > 0 {
		return 1
	}
	return 0
}

func writeVerifyReport(stdout io.Writer, path string, report *resources.VerifyReport) error {
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if strings.TrimSpace(path) != "" {
		return os.WriteFile(path, raw, 0o644)
	}
	_, err = stdout.Write(raw)
	return err
}
