package main

import (
	"context"
	"errors"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskbranch"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestObserveBranch(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "tasks", "t1", "workspace", "repo")
	if e := os.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	run := func(a ...string) string {
		t.Helper()
		c := exec.Command("git", a...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		b, e := c.CombinedOutput()
		if e != nil {
			t.Fatalf("%s %v", b, e)
		}
		return strings.TrimSpace(string(b))
	}
	write := func(name, s string) {
		if e := os.WriteFile(filepath.Join(dir, name), []byte(s), 0600); e != nil {
			t.Fatal(e)
		}
	}
	run("init", "-b", "main")
	write("a file", "start\n")
	run("add", "a file")
	commit := func() { run("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-am", "test") }
	commit()
	s := taskbranch.Snapshot{Repo: "org/repo", Directory: "repo", Base: "main", BaseSHA: run("rev-parse", "HEAD")}
	observe := func(files ...string) error { return observeBranch(context.Background(), root, "t1", &s, files, false) }
	if observe() == nil {
		t.Fatal("source branch accepted")
	}
	run("checkout", "-b", "dev/t1")
	if e := observe(); e != nil || s.Dirty || len(s.Files) != 0 || s.Head != s.BaseSHA {
		t.Fatalf("initial: %+v %v", s, e)
	}
	t.Run("follow authorized tracked changes only", func(t *testing.T) {
		for _, path := range []string{"missing", "*", "../repo", "."} {
			if observeBranch(context.Background(), root, "t1", &s, []string{path}, true) == nil {
				t.Fatalf("watched invalid path %s", path)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		err := reportBranch(ctx, root, "t1", s, []string{"a file"}, 5*time.Second, time.Millisecond, func(next taskbranch.Snapshot) error {
			calls++
			switch calls {
			case 1:
				if next.Dirty || len(next.Files) > 0 {
					t.Fatal("expected clean registration")
				}
				write("a file", "edited\n")
			case 2:
				if !next.Dirty || len(next.Files) != 1 || !strings.Contains(next.Files[0].Diff, "+edited") {
					t.Fatal("missing live edit")
				}
				write("a file", "start\n")
			case 3:
				if next.Dirty || len(next.Files) > 0 {
					t.Fatal("reverted change still visible")
				}
				run("switch", "-c", "other")
			default:
				t.Fatal("published a different branch")
			}
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "branch changed") || calls != 3 {
			t.Fatalf("%d %v", calls, err)
		}
		run("switch", "dev/t1")
		cancel()
		if err := reportBranch(ctx, root, "t1", s, nil, 5*time.Second, time.Millisecond, nil); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
	write("a file", "new\n")
	write(".env", "untracked\n")
	if e := observe(); e != nil || !s.Dirty || len(s.Files) != 1 || s.Files[0].Diff != "" || s.Files[0].Additions != 1 || s.Files[0].Deletions != 1 {
		t.Fatalf("tracked change: %+v %v", s, e)
	}
	if observe(".env") == nil {
		t.Fatal("untracked diff allowed")
	}
	commit()
	if e := observe("a file"); e != nil || s.Head == s.BaseSHA || !strings.Contains(s.Files[0].Diff, "+new") {
		t.Fatalf("commit: %+v %v", s, e)
	}
	s.BaseSHA = s.Head
	if observe() == nil {
		t.Fatal("wrong source SHA accepted")
	}
	s.Directory = "../repo"
	if observe() == nil {
		t.Fatal("path traversal allowed")
	}
}

func TestBranchSharingScopes(t *testing.T) {
	t.Setenv("AGENTTEAMS_PROCESS_ID", "test")
	for _, flags := range [][]string{
		{"--watch-for", "5m", "--include-diff", "file"},
		{"--watch-diff", "file"},
		{"--watch-for", "2h"},
		{"--watch-for", "-1s"},
	} {
		c := taskBranchCmd()
		c.SilenceErrors = true
		c.SilenceUsage = true
		c.SetArgs(append([]string{"t1"}, flags...))
		if err := c.Execute(); err == nil || !strings.Contains(err.Error(), "one report") {
			t.Fatalf("unexpected scope %v: %v", flags, err)
		}
	}
}
