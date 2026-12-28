package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskbranch"
	"github.com/spf13/cobra"
)

type branchOutput struct{ bytes.Buffer }

func (b *branchOutput) Write(p []byte) (int, error) {
	if len(p)+b.Len() > taskbranch.MaxBytes {
		return 0, errors.New("git output exceeds branch report limit")
	}
	return b.Buffer.Write(p)
}

func observeBranch(ctx context.Context, shared, id string, s *taskbranch.Snapshot, include []string, follow bool) error {
	if !taskIdentifier.MatchString(id) || !taskIdentifier.MatchString(s.Directory) || !filepath.IsAbs(shared) {
		return errors.New("invalid task checkout")
	}
	root, e := filepath.EvalSymlinks(shared)
	if e != nil {
		return e
	}
	dir := filepath.Join(root, "tasks", id, "workspace", s.Directory)
	if real, e := filepath.EvalSymlinks(dir); e != nil || dir != real {
		return errors.New("task checkout missing or symlinked")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "--literal-pathspecs", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "color.ui=false"}, args...)...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1"}
		var out branchOutput
		cmd.Stdout = &out
		if e := cmd.Run(); e != nil || !utf8.Valid(out.Bytes()) {
			return "", fmt.Errorf("cannot read bounded Git %s observation", args[0])
		}
		return strings.TrimSuffix(out.String(), "\n"), nil
	}
	top, e := git("rev-parse", "--show-toplevel")
	if e != nil || top != dir {
		return errors.New("expected checkout root in task workspace")
	}
	s.Branch, e = git("symbolic-ref", "--short", "HEAD")
	if e != nil {
		return e
	}
	s.Head, e = git("rev-parse", "HEAD")
	if e != nil {
		return e
	}
	s.Files = []taskbranch.File{}
	if !s.Valid() {
		return errors.New("invalid repository, baseline or development branch")
	}
	base, e := git("rev-parse", "--verify", "refs/remotes/origin/"+s.Base+"^{commit}")
	if e != nil {
		base, e = git("rev-parse", "--verify", "refs/heads/"+s.Base+"^{commit}")
	}
	if e != nil || base != s.BaseSHA {
		return errors.New("source branch does not match approved baseline")
	}
	if _, e = git("merge-base", "--is-ancestor", s.BaseSHA, s.Head); e != nil {
		return errors.New("HEAD is not descended from baseline")
	}
	status, e := git("status", "--porcelain=v1", "-z")
	if e != nil {
		return e
	}
	s.Dirty = status != ""
	// Include tracked changes only. New untracked files affect dirty state but
	// must be staged explicitly before their names or contents can be shared.
	diff := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color"}
	stats, e := git(append(diff, "--numstat", "-z", s.BaseSHA, "--")...)
	if e != nil {
		return e
	}
	wanted := map[string]bool{}
	for _, p := range include {
		if follow {
			// Pin exact, existing baseline files. A clean file is valid before
			// its first edit and after a revert. Never accept a directory or glob.
			entry, err := git("ls-tree", "-z", s.BaseSHA, "--", p)
			if err != nil || !(strings.HasPrefix(entry, "100644 blob ") || strings.HasPrefix(entry, "100755 blob ")) || !strings.HasSuffix(entry, "\t"+p+"\x00") || strings.Count(entry, "\x00") != 1 {
				return errors.New("watch requires a regular file in the approved baseline")
			}
		}
		wanted[p] = true
	}
	budget := taskbranch.MaxBytes
	for _, entry := range strings.Split(stats, "\x00") {
		if entry == "" {
			continue
		}
		fields := strings.SplitN(entry, "\t", 3)
		if len(fields) != 3 || len(s.Files) >= 512 {
			return errors.New("unsupported Git change list")
		}
		f := taskbranch.File{Path: fields[2]}
		if fields[0] != "-" {
			f.Additions, e = strconv.Atoi(fields[0])
			if e != nil {
				return e
			}
			f.Deletions, e = strconv.Atoi(fields[1])
			if e != nil {
				return e
			}
		}
		if wanted[f.Path] {
			if fields[0] == "-" {
				return errors.New("cannot inline binary diff")
			}
			f.Diff, e = git(append(diff, s.BaseSHA, "--", f.Path)...)
			if e != nil {
				return e
			}
			budget -= len(f.Diff)
			if budget < 0 {
				return errors.New("inline diffs too large")
			}
			delete(wanted, f.Path)
		}
		s.Files = append(s.Files, f)
	}
	if (!follow && len(wanted) != 0) || !s.Valid() {
		return errors.New("invalid branch observation or requested path not changed")
	}
	if head, e := git("rev-parse", "HEAD"); e != nil || head != s.Head {
		return errors.New("commit changed during observation")
	}
	if branch, e := git("symbolic-ref", "--short", "HEAD"); e != nil || branch != s.Branch {
		return errors.New("branch changed during observation")
	}
	return nil
}

// Observe immediately, then publish only changes. Stop on any failed
// observation or rejected write, including loss of execution ownership.
func reportBranch(ctx context.Context, shared, id string, initial taskbranch.Snapshot, paths []string, duration, interval time.Duration, publish func(taskbranch.Snapshot) error) error {
	deadline := time.Now().Add(duration)
	var previous *taskbranch.Snapshot
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := initial
		if err := observeBranch(ctx, shared, id, &current, paths, duration > 0); err != nil {
			return err
		}
		if duration > 0 && !time.Now().Before(deadline) {
			if previous == nil {
				return errors.New("watch expired before initial registration")
			}
			return nil
		}
		if previous != nil && previous.Branch != current.Branch {
			return errors.New("development branch changed while watching")
		}
		if previous == nil || !reflect.DeepEqual(*previous, current) {
			if err := publish(current); err != nil {
				return err
			}
			previous = &current
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(interval, remaining)):
			if !time.Now().Before(deadline) {
				return nil
			}
		}
	}
}

func taskBranchCmd() *cobra.Command {
	var s taskbranch.Snapshot
	var team string
	var include, watched []string
	var duration time.Duration
	cmd := &cobra.Command{Use: "branch <task-id>", Short: "Register or refresh a local development branch and verify readback", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		process := os.Getenv("AGENTTEAMS_PROCESS_ID")
		if process == "" {
			return errors.New("native task execution identity unavailable")
		}
		shared := os.Getenv("TEAMHARNESS_SHARED_DIR")
		if shared == "" {
			shared = os.Getenv("AGENTTEAMS_SHARED_DIR")
		}
		if duration < 0 || duration > time.Hour || (duration > 0 && len(include) > 0) || (duration == 0 && len(watched) > 0) || len(watched) > 32 {
			return errors.New("use --include-diff for one report, or --watch-for up to 1h with up to 32 --watch-diff paths")
		}
		if duration > 0 {
			include = watched
		}
		return reportBranch(cmd.Context(), shared, args[0], s, include, duration, 5*time.Second, func(s taskbranch.Snapshot) error {
			response, err := NewAPIClient().doWithHeadersContext(cmd.Context(), http.MethodPost, "/api/v1/tasks/"+url.PathEscape(args[0])+"/branch?team="+url.QueryEscape(team), s, http.Header{"X-AgentTeams-Process-ID": {process}})
			if err != nil {
				return err
			}
			var ack map[string]any
			if err := decodeJSONResponse(response, &ack); err != nil {
				return err
			}
			if ack["executionId"] != args[0] || ack["head"] != s.Head || ack["branch"] != s.Branch || ack["repo"] != s.Repo {
				return errors.New("branch readback mismatch")
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(ack)
		})
	}}
	f := cmd.Flags()
	f.StringVar(&team, "team", "", "Team name")
	f.StringVar(&s.Directory, "directory", "", "Checkout directory directly under the task workspace")
	f.StringVar(&s.Repo, "repo", "", "Repository owner/name")
	f.StringVar(&s.Base, "base", "", "Approved source branch")
	f.StringVar(&s.BaseSHA, "base-sha", "", "Full approved source commit SHA")
	f.StringArrayVar(&include, "include-diff", nil, "Reviewed non-sensitive tracked path to share as a diff (repeatable)")
	f.DurationVar(&duration, "watch-for", 0, "Refresh changes every 5s for a bounded editing session (up to 1h)")
	f.StringArrayVar(&watched, "watch-diff", nil, "Share all edits to this explicitly authorized baseline file during --watch-for (repeatable)")
	return cmd
}
