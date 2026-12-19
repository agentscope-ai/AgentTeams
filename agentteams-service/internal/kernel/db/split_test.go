package db

import (
	"strings"
	"testing"
)

func TestSplitStatements(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"single without semicolon", "ALTER TABLE a ADD COLUMN b INT", 1},
		{"single with semicolon", "ALTER TABLE a ADD COLUMN b INT;", 1},
		{"two statements", "ALTER TABLE a ADD COLUMN b INT;\nALTER TABLE c ADD COLUMN d INT;", 2},
		{"comment only", "-- nothing here\n", 0},
		{"semicolon in string", "INSERT INTO t VALUES ('a;b')", 1},
		{"doubled quote escape", "INSERT INTO t VALUES ('it''s;fine')", 1},
		{"semicolon in backtick identifier", "SELECT `a;b` FROM t", 1},
		{"line comment with semicolon", "ALTER TABLE a ADD COLUMN b INT; -- trailing; note\n", 1},
		{"block comment with semicolon", "ALTER TABLE a ADD COLUMN b INT /* a; b */;", 1},
		{"dashes inside string are not comments", "SELECT '--' AS x", 1},
		{"empty tail ignored", "ALTER TABLE a ADD COLUMN b INT;;;\n\n", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := splitStatements(tc.in)
			if len(got) != tc.want {
				t.Fatalf("splitStatements(%q) = %d statements %q, want %d", tc.in, len(got), got, tc.want)
			}
		})
	}
}

func TestSplitStatementsWidenFile(t *testing.T) {
	// A 0040-shaped file: seven ALTER statements, one per table.
	in := "-- 0040 widens actor refs\n\n" + strings.Join([]string{
		"ALTER TABLE approvals MODIFY COLUMN requested_by_uid VARCHAR(191);",
		"ALTER TABLE workflow_templates MODIFY COLUMN created_by_principal_uid VARCHAR(191);",
		"ALTER TABLE workflow_template_versions MODIFY COLUMN created_by_principal_uid VARCHAR(191);",
		"ALTER TABLE workflow_instances MODIFY COLUMN created_by_principal_uid VARCHAR(191);",
		"ALTER TABLE workflow_approvals MODIFY COLUMN reviewer_uid VARCHAR(191);",
		"ALTER TABLE workflow_checkpoints MODIFY COLUMN created_by_principal_uid VARCHAR(191);",
		"ALTER TABLE project_members MODIFY COLUMN principal_uid VARCHAR(191);",
	}, "\n") + "\n"
	got := splitStatements(in)
	if len(got) != 7 {
		t.Fatalf("got %d statements, want 7: %q", len(got), got)
	}
	for _, s := range got {
		if !strings.HasPrefix(s, "ALTER TABLE ") {
			t.Fatalf("statement %q must start with ALTER TABLE", s)
		}
		if strings.Contains(s, "--") {
			t.Fatalf("statement %q kept the comment", s)
		}
	}
}
