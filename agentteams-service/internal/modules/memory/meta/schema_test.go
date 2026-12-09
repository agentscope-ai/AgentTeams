package meta

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

// TestMemMigrationVersionsContiguous is the ledger discipline for the mem
// schema: versions must be 0001..NNNN with no gaps or duplicates (the 1054
// trap class: DDL and code drifting apart silently).
func TestMemMigrationVersionsContiguous(t *testing.T) {
	names, err := migrations.SQLFiles(migrations.MemSQL, "mem")
	if err != nil {
		t.Fatalf("SQLFiles: %v", err)
	}
	for i, n := range names {
		v, err := strconv.Atoi(migrations.Version(n))
		if err != nil {
			t.Fatalf("version of %q: %v", n, err)
		}
		if v != i+1 {
			t.Fatalf("gap or duplicate at index %d: got %s, want %04d", i, n, i+1)
		}
	}
}

type memColumn struct {
	line string
}

// parseMemDDL maps table -> column -> normalized column definition line.
func parseMemDDL(t *testing.T) map[string]map[string]memColumn {
	t.Helper()
	names, err := migrations.SQLFiles(migrations.MemSQL, "mem")
	if err != nil {
		t.Fatalf("SQLFiles: %v", err)
	}
	createRe := regexp.MustCompile(`(?i)CREATE TABLE IF NOT EXISTS (\w+) \(`)
	colNameRe := regexp.MustCompile(`^([a-z][a-z0-9_]*) `)
	out := map[string]map[string]memColumn{}
	for _, n := range names {
		raw, err := migrations.SQL(migrations.MemSQL, "mem", n)
		if err != nil {
			t.Fatalf("SQL %s: %v", n, err)
		}
		src := string(raw)
		loc := createRe.FindStringSubmatchIndex(src)
		if loc == nil {
			continue
		}
		table := src[loc[2]:loc[3]]
		body := src[loc[1]:]
		cols := map[string]memColumn{}
		for _, ln := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(ln)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, ")") {
				break
			}
			up := strings.ToUpper(trimmed)
			if strings.HasPrefix(up, "PRIMARY KEY") || strings.HasPrefix(up, "UNIQUE KEY") ||
				strings.HasPrefix(up, "KEY ") || strings.HasPrefix(up, "INDEX ") ||
				strings.HasPrefix(up, "CONSTRAINT") || strings.HasPrefix(up, "FOREIGN KEY") {
				continue
			}
			m := colNameRe.FindStringSubmatch(trimmed)
			if m == nil {
				continue
			}
			// Strip the inline -- comment so type comparisons stay stable.
			def := trimmed
			if i := strings.Index(def, "--"); i >= 0 {
				def = strings.TrimSpace(def[:i])
			}
			cols[m[1]] = memColumn{line: def}
		}
		out[table] = cols
	}
	if len(out) == 0 {
		t.Fatal("no CREATE TABLE found in mem migrations")
	}
	return out
}

// TestMemSchemaIsTheSkeleton pins the W0b schema tables and the placement
// reconciliation: the anchor registry stays pc_anchors, and the memory
// domain never adds a second one (memory_anchors).
func TestMemSchemaIsTheSkeleton(t *testing.T) {
	ddl := parseMemDDL(t)
	want := []string{"pc_anchors", "memory_promotions", "memory_exports", "knowledge_nodes", "knowledge_edges",
		"memory_outbox", "storage_refs", "memory_export_jobs"}
	for _, table := range want {
		if _, ok := ddl[table]; !ok {
			t.Errorf("missing mem table %q", table)
		}
	}
	if _, dup := ddl["memory_anchors"]; dup {
		t.Fatal("memory_anchors must not exist: the anchor registry is pc_anchors")
	}
	pc := ddl["pc_anchors"]
	if pc == nil {
		t.Fatal("pc_anchors DDL not found")
	}
	// Every anchor-scoped table keys its rows by the same (anchor_type,
	// anchor_id) pair as pc_anchors. storage_refs is owner-scoped (it is the
	// GC reference table for any owner kind), so it is not part of this set.
	anchorScoped := []string{"memory_promotions", "memory_exports", "knowledge_nodes", "knowledge_edges", "memory_outbox", "memory_export_jobs"}
	for _, table := range anchorScoped {
		cols, ok := ddl[table]
		if !ok {
			continue
		}
		at, okType := cols["anchor_type"]
		ai, okID := cols["anchor_id"]
		if !okType || !okID {
			t.Errorf("table %s: missing anchor_type/anchor_id (anchor identity must reference pc_anchors)", table)
			continue
		}
		if at.line != pc["anchor_type"].line || ai.line != pc["anchor_id"].line {
			t.Errorf("table %s: anchor columns drift from pc_anchors: %q / %q", table, at.line, ai.line)
		}
	}
}

var (
	memInsertRe  = regexp.MustCompile(`(?i)INSERT INTO\s+(\w+)\s*\(([^)]*)\)`)
	memFromRe    = regexp.MustCompile(`(?i)FROM\s+(\w+)`)
	memUpdateRe  = regexp.MustCompile("(?i)ON DUPLICATE KEY UPDATE\\s+([^`]+)")
	memConstRe   = regexp.MustCompile("eventColumns\\s*=\\s*`([^`]+)`")
	memCommentRe = regexp.MustCompile(`//[^\n]*`)
)

// TestMetaStoreMatchesDDL is the drift gate: every table and column the
// MySQL store references must exist in the embedded mem DDL. A mismatch is
// the 1054 "unknown column" / 1146 "no such table" class that only shows up
// at migration time.
func TestMetaStoreMatchesDDL(t *testing.T) {
	ddl := parseMemDDL(t)
	raw, err := os.ReadFile("mysql.go")
	if err != nil {
		t.Fatalf("read mysql.go: %v", err)
	}
	src := memCommentRe.ReplaceAllString(string(raw), "")
	if m := memConstRe.FindStringSubmatch(src); m != nil {
		for _, c := range strings.Split(m[1], ",") {
			c = strings.TrimSpace(c)
			if _, ok := ddl["memory_outbox"][c]; !ok {
				t.Errorf("eventColumns references unknown memory_outbox column %q", c)
			}
		}
	}
	for _, m := range memInsertRe.FindAllStringSubmatch(src, -1) {
		table := m[1]
		cols, ok := ddl[table]
		if !ok {
			t.Errorf("INSERT into unknown mem table %q", table)
			continue
		}
		for _, c := range strings.Split(m[2], ",") {
			c = strings.TrimSpace(c)
			if _, ok := cols[c]; !ok {
				t.Errorf("table %s: INSERT references unknown column %q", table, c)
			}
		}
	}
	for _, m := range memFromRe.FindAllStringSubmatch(src, -1) {
		if _, ok := ddl[m[1]]; !ok {
			t.Errorf("FROM unknown mem table %q", m[1])
		}
	}
	for _, m := range memUpdateRe.FindAllStringSubmatch(src, -1) {
		for _, pair := range strings.Split(m[1], ",") {
			pair = strings.TrimSpace(pair)
			col := strings.TrimSpace(strings.SplitN(pair, "=", 2)[0])
			if col == "" || strings.HasPrefix(strings.ToUpper(col), "VALUES") {
				continue
			}
			found := false
			for _, cols := range ddl {
				if _, ok := cols[col]; ok {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("ON DUPLICATE KEY UPDATE references unknown column %q", col)
			}
		}
	}
}
