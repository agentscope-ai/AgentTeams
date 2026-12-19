package main

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestExcludeProjectsFlag(t *testing.T) {
	fs := flag.NewFlagSet("project-acl-migrate", flag.ContinueOnError)
	var got stringListFlag
	fs.Var(&got, "exclude-projects", "")
	if err := fs.Parse([]string{
		"-exclude-projects", " uid1, uid2 ",
		"-exclude-projects", "uid3,uid1,",
	}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if want := []string{"uid1", "uid2", "uid3"}; !slices.Equal([]string(got), want) {
		t.Fatalf("exclusions = %v, want %v", []string(got), want)
	}
	if got.String() != "uid1,uid2,uid3" {
		t.Fatalf("String() = %q", got.String())
	}
}

func TestParseFlagsOwnerMap(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_WORK_DSN", "")
	t.Setenv("AGENTTEAMS_SERVICE_RES_DSN", "")
	opts, err := parseFlags([]string{
		"-work-dsn", "work-dsn",
		"-res-dsn", "res-dsn",
		"-owner-map", "/tmp/owner-map.json",
		"-exclude-projects", "p1,p2",
		"-report", "/tmp/report.json",
		"-apply",
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if opts.ownerMapPath != "/tmp/owner-map.json" || opts.workDSN != "work-dsn" ||
		opts.resDSN != "res-dsn" || opts.reportPath != "/tmp/report.json" || !opts.apply {
		t.Fatalf("options = %+v", opts)
	}
	if want := []string{"p1", "p2"}; !slices.Equal([]string(opts.excludeProjects), want) {
		t.Fatalf("exclusions = %v, want %v", []string(opts.excludeProjects), want)
	}
}

func TestParseOwnerMapJSON(t *testing.T) {
	got, err := parseOwnerMapJSON([]byte(`{" p1 ":" alice ","p2":"h2"}`))
	if err != nil {
		t.Fatalf("parse valid map: %v", err)
	}
	if len(got) != 2 || got["p1"] != "alice" || got["p2"] != "h2" {
		t.Fatalf("parsed map = %v", got)
	}
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "not an object", raw: `[]`, want: "JSON object"},
		{name: "null", raw: `null`, want: "JSON object"},
		{name: "non-string value", raw: `{"p1":1}`, want: "human username or human_uid"},
		{name: "null value", raw: `{"p1":null}`, want: "must not be empty"},
		{name: "duplicate key", raw: `{"p1":"alice","p1":"bob"}`, want: "duplicate"},
		{name: "duplicate trimmed key", raw: `{"p1":"alice"," p1 ":"bob"}`, want: "duplicate"},
		{name: "blank key", raw: `{" ":"alice"}`, want: "must not be empty"},
		{name: "blank value", raw: `{"p1":""}`, want: "must not be empty"},
		{name: "trailing data", raw: `{"p1":"alice"} {}`, want: "trailing"},
		{name: "empty input", raw: ``, want: "decode owner map"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseOwnerMapJSON([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLoadOwnerMapFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner-map.json")
	if err := os.WriteFile(path, []byte(`{"01PROJECT00000000000000001":"alice"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadOwnerMapFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(got) != 1 || got["01PROJECT00000000000000001"] != "alice" {
		t.Fatalf("loaded map = %v", got)
	}
	if _, err := loadOwnerMapFile(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing file accepted")
	}
}
