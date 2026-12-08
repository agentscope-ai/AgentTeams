package config

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

// TestCfgMigrationVersionsContiguous is the ledger discipline for the cfg
// schema: versions must be 0001..NNNN with no gaps or duplicates (the
// G3 1054 trap class: DDL and code drifting apart silently).
func TestCfgMigrationVersionsContiguous(t *testing.T) {
	names, err := migrations.SQLFiles(migrations.CfgSQL, "cfg")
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

// parseCfgDDL maps table name -> column set from the embedded DDL.
func parseCfgDDL(t *testing.T) map[string]map[string]bool {
	t.Helper()
	names, err := migrations.SQLFiles(migrations.CfgSQL, "cfg")
	if err != nil {
		t.Fatalf("SQLFiles: %v", err)
	}
	createRe := regexp.MustCompile(`(?i)CREATE TABLE IF NOT EXISTS (\w+) \(`)
	col := map[string]map[string]bool{}
	for _, n := range names {
		b, err := migrations.SQL(migrations.CfgSQL, "cfg", n)
		if err != nil {
			t.Fatalf("SQL %s: %v", n, err)
		}
		src := string(b)
		loc := createRe.FindStringSubmatchIndex(src)
		if loc == nil {
			continue
		}
		table := src[loc[2]:loc[3]]
		// Body = between the CREATE TABLE ( and the first top-level ");".
		body := src[loc[1]:]
		var keep []string
		for _, ln := range strings.Split(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(ln), ")") {
				break
			}
			keep = append(keep, ln)
		}
		body = strings.Join(keep, "\n")
		cols := map[string]bool{}
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			up := strings.ToUpper(line)
			if strings.HasPrefix(up, "PRIMARY KEY") || strings.HasPrefix(up, "UNIQUE KEY") ||
				strings.HasPrefix(up, "KEY ") || strings.HasPrefix(up, "INDEX ") ||
				strings.HasPrefix(up, "CONSTRAINT") || strings.HasPrefix(up, "FOREIGN KEY") ||
				strings.HasPrefix(up, ")") {
				continue
			}
			name := strings.Fields(line)[0]
			name = strings.Trim(name, " \t\"'")
			if !regexp.MustCompile(`^[a-z][a-z0-9_]*$`).MatchString(name) {
				continue
			}
			cols[name] = true
		}
		col[table] = cols
	}
	if len(col) == 0 {
		t.Fatal("no CREATE TABLE found in cfg migrations")
	}
	return col
}

// storeSQLRefs returns the SQL string literals in the store sources.
func storeSQLRefs(t *testing.T) []string {
	t.Helper()
	var src string
	for _, f := range []string{"store.go", "store_ops.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		src += string(b) + "\n"
	}
	qRe := regexp.MustCompile(`"(INSERT INTO .*?|SELECT .*? FROM \w+[^"]*)"`)
	return qRe.FindAllString(src, -1)
}

var insertRe = regexp.MustCompile(`(?i)INSERT INTO (\w+) \(([^)]*)\)`)
var selectRe = regexp.MustCompile(`(?i)SELECT (.+?) FROM (\w+)`)
var updateRe = regexp.MustCompile(`(?i)ON DUPLICATE KEY UPDATE (.+)$`)
var skipTokens = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "AND": true, "OR": true,
	"ORDER": true, "BY": true, "COALESCE": true, "VALUES": true, "NULL": true,
	"TRUE": true, "FALSE": true,
}

// TestCfgStoreMatchesDDL is the drift gate: every table and column the
// store references must exist in the embedded cfg DDL. A mismatch is the
// 1054 "unknown column" / 1146 "no such table" class that only shows up
// at migration time (the G3 binary/kernel mismatch lesson).
func TestCfgStoreMatchesDDL(t *testing.T) {
	dl := parseCfgDDL(t)
	refs := storeSQLRefs(t)
	if len(refs) == 0 {
		t.Fatal("no SQL strings found in store sources")
	}
	seen := map[string]int{}
	for _, s := range refs {
		if m := insertRe.FindStringSubmatch(s); m != nil {
			seen[m[1]]++
			if _, ok := dl[m[1]]; !ok {
				t.Errorf("INSERT into unknown table %q", m[1])
				continue
			}
			for _, c := range strings.Split(m[2], ",") {
				c = strings.Trim(strings.TrimSpace(c), "\"'")
				if !dl[m[1]][c] {
					t.Errorf("table %s: INSERT references unknown column %q", m[1], c)
				}
			}
			if u := updateRe.FindStringSubmatch(s); u != nil {
				for _, pair := range strings.Split(u[1], ",") {
					c := strings.TrimSpace(pair)
					if i := strings.Index(c, "="); i >= 0 {
						c = strings.TrimSpace(c[:i])
					}
					if !dl[m[1]][c] {
						t.Errorf("table %s: UPDATE references unknown column %q", m[1], c)
					}
				}
			}
		}
		if m := selectRe.FindStringSubmatch(s); m != nil {
			seen[m[2]]++
			if _, ok := dl[m[2]]; !ok {
				t.Errorf("SELECT from unknown table %q", m[2])
				continue
			}
			for _, tok := range strings.FieldsFunc(m[1], func(r rune) bool { return r == ',' || r == '(' || r == ')' }) {
				tok = strings.Trim(tok, " \t\"'")
				if tok == "" {
					continue
				}
				if c := tok[0]; c >= '0' && c <= '9' {
					continue
				}
				if skipTokens[tok] || skipTokens[strings.ToUpper(tok)] {
					continue
				}
				if !dl[m[2]][tok] {
					t.Errorf("table %s: SELECT references unknown column %q", m[2], tok)
				}
			}
		}
	}
	// Every table the store claims to own must be referenced in code.
	for _, want := range []string{"model_providers", "model_routes", "model_grants", "mcp_servers", "module_pins", "runtime_surfaces", "runtime_defaults", "policies", "channels", "features"} {
		if seen[want] == 0 {
			t.Errorf("expected store to reference table %q", want)
		}
	}
}
