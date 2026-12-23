package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// The image ships these two implementation helpers. Tests link the CLI
// against a checkout of the same helpers.
var skillHelperDir = "/opt/agentteams/agent/skills/worker-management/scripts"
var installName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

type skillAssignment struct {
	Name     string   `json:"name"`
	Skills   []string `json:"skills"`
	Warnings []string `json:"skillWarnings"`
	Message  string   `json:"message"`
}

type skillInstall struct {
	worker, file, name string
	replace, quiet     bool
	hasAssignWhen      *bool
}

func skillInstallCmd() *cobra.Command {
	var in skillInstall
	cmd := &cobra.Command{
		Use:   "install --worker NAME (-f FILE.zip | --name SKILL)",
		Short: "Install one Skill in a Worker’s common directory across Harnesses",
		Long: `Run in the Manager runtime. Target agents/<worker>/skills/<skill>/ in
Worker storage regardless of the selected Harness. Each Harness syncs
from this common directory into its native runtime. Do not install into
a Harness-specific path. Assignment does not confirm runtime loading.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateWorkerName(in.worker); err != nil {
				return err
			}
			if strings.TrimSpace(in.worker) != in.worker || (in.file == "") == (in.name == "") || (in.replace && in.file == "") || (in.name != "" && !installName.MatchString(in.name)) {
				return fmt.Errorf("specify one ZIP (-f) or existing Skill (--name); --replace requires a ZIP")
			}
			return in.run(cmd)
		},
	}
	cmd.Flags().StringVar(&in.worker, "worker", "", "Target Worker")
	cmd.Flags().StringVarP(&in.file, "file", "f", "", "Single Skill ZIP in the Manager workspace")
	cmd.Flags().StringVar(&in.name, "name", "", "Existing Worker or shared catalog Skill")
	cmd.Flags().BoolVar(&in.replace, "replace", false, "Replace an existing imported Skill")
	cmd.Flags().BoolVar(&in.quiet, "no-notify", false, "Skip the Worker sync notification")
	_ = cmd.MarkFlagRequired("worker")
	return cmd
}

func (in skillInstall) run(cmd *cobra.Command) error {
	if home := os.Getenv("AGENTTEAMS_WORKER_HOME"); home != "" && filepath.Clean(home) != filepath.Clean(os.Getenv("HOME")) {
		fmt.Fprintln(cmd.ErrOrStderr(), "Warning: HOME differs from the runtime home. Check storage access if installation fails.")
	}
	api := NewAPIClient()
	read := func() (skillAssignment, error) {
		var state skillAssignment
		if err := api.DoJSON("GET", "/api/v1/workers/"+in.worker, nil, &state); err != nil {
			return state, err
		}
		if state.Name != in.worker {
			return state, fmt.Errorf("unknown Worker %q", in.worker)
		}
		return state, nil
	}
	if _, err := read(); err != nil {
		return err
	}

	push := func(args ...string) error {
		base := []string{filepath.Join(skillHelperDir, "push-worker-skills.sh"), "--worker", in.worker}
		proc := exec.CommandContext(cmd.Context(), "bash", append(base, args...)...)
		proc.Env = append(os.Environ(), "AGT_INTERNAL_SKILL_INSTALL=1")
		proc.Stdout, proc.Stderr = cmd.ErrOrStderr(), cmd.ErrOrStderr()
		return proc.Run()
	}
	var target, backup string
	if in.file != "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		parent := filepath.Join(home, "worker-skills")
		if err = os.MkdirAll(parent, 0700); err != nil {
			return err
		}
		// Extract on the same filesystem so the validated package moves atomically.
		stage, err := os.MkdirTemp(parent, ".import-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
		// The extractor returns a resolved absolute path (e.g. /private/var on macOS).
		stage, err = filepath.EvalSymlinks(stage)
		if err != nil {
			return err
		}
		extract := exec.CommandContext(cmd.Context(), "python3", filepath.Join(skillHelperDir, "safe-extract-worker-skill.py"), "--archive", in.file, "--output-dir", filepath.Join(stage, "unpacked"))
		extract.Stderr = cmd.ErrOrStderr()
		raw, err := extract.Output()
		if err != nil {
			return fmt.Errorf("validate Skill ZIP: %w", err)
		}
		var meta struct {
			Name, SkillRoot string
			HasAssignWhen   bool
		}
		if json.Unmarshal(raw, &meta) != nil || !installName.MatchString(meta.Name) || !strings.HasPrefix(meta.SkillRoot, stage+string(os.PathSeparator)) {
			return errors.New("invalid Skill extraction metadata")
		}
		in.name, in.hasAssignWhen = meta.Name, &meta.HasAssignWhen
		target = filepath.Join(parent, in.name)
		if info, err := os.Lstat(target); err == nil {
			if !in.replace || !info.IsDir() {
				return fmt.Errorf("Worker Skill already exists: %s (use --replace for an existing directory)", target)
			}
			backup = stage + ".previous"
			if err = os.Rename(target, backup); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if err = os.Rename(meta.SkillRoot, target); err != nil {
			if backup != "" {
				return errors.Join(err, os.Rename(backup, target))
			}
			return err
		}
	}
	args := []string{"--add-skill", in.name}
	if in.quiet {
		args = append(args, "--no-notify")
	}
	if err := push(args...); err != nil {
		failure := fmt.Errorf("distribute %s to %s: %w", in.name, in.worker, err)
		if backup != "" {
			if err := os.RemoveAll(target); err != nil {
				return errors.Join(failure, err)
			}
			if err := os.Rename(backup, target); err != nil {
				return errors.Join(failure, err)
			}
			if err := push("--skill", in.name, "--no-notify", "--restore-previous"); err != nil {
				return fmt.Errorf("%w; Worker Skill remote rollback failed for %s: %v", failure, in.name, err)
			}
		} else if target != "" {
			// Keep the canonical package if the update may have been accepted.
			if state, err := read(); err == nil && !slices.Contains(state.Skills, in.name) {
				return errors.Join(failure, os.RemoveAll(target))
			}
		}
		return failure
	}
	if backup != "" {
		if err := os.RemoveAll(backup); err != nil {
			return err
		}
	}
	state, err := read()
	if err != nil {
		return fmt.Errorf("verify Worker assignment: %w", err)
	}
	if !slices.Contains(state.Skills, in.name) {
		return fmt.Errorf("Worker %s did not confirm %s", in.worker, in.name)
	}
	if len(state.Warnings) > 0 || strings.Contains(state.Message, "Skill assignment warning") {
		return fmt.Errorf("%s assigned to %s; runtime unverified: %s %s", in.name, in.worker, strings.Join(state.Warnings, "; "), state.Message)
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
		"ok": true, "worker": in.worker, "skill": in.name,
		"workerSkillPath": fmt.Sprintf("agents/%s/skills/%s/", in.worker, in.name),
		"assigned":        true, "runtimeLoad": "unconfirmed", "hasAssignWhen": in.hasAssignWhen,
	})
}
