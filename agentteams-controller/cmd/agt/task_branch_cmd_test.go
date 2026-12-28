package main

import (
	"context"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskbranch"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	observe := func(files ...string) error { return observeBranch(context.Background(), root, "t1", &s, files) }
	if observe() == nil {
		t.Fatal("source branch accepted")
	}
	run("checkout", "-b", "dev/t1")
	if e := observe(); e != nil || s.Dirty || len(s.Files) != 0 || s.Head != s.BaseSHA {
		t.Fatalf("initial: %+v %v", s, e)
	}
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
