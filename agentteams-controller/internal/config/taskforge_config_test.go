package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoadConfigTaskForge(t *testing.T) {
	t.Setenv("AGENTTEAMS_TASKFORGE_URL", "http://taskforge:8099")
	t.Setenv("AGENTTEAMS_TASKFORGE_CLAIMS_SECRET", "0123456789abcdef")
	t.Setenv("AGENTTEAMS_TASKFORGE_TIMEOUT", "5s")
	cfg := LoadConfig()
	if cfg.TaskForgeURL != "http://taskforge:8099" || cfg.TaskForgeClaimsSecret != "0123456789abcdef" || cfg.TaskForgeTimeout != 5*time.Second {
		t.Fatalf("taskforge config = %+v", cfg)
	}
}

func TestLoadConfigTaskForgeValidation(t *testing.T) {
	cases := []struct {
		name    string
		url     string
		secret  string
		timeout string
	}{
		{name: "invalid url", url: "ftp://x", secret: "0123456789abcdef"},
		{name: "short secret", url: "http://x", secret: "short"},
		{name: "bad timeout", url: "http://x", secret: "0123456789abcdef", timeout: "nope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTTEAMS_TASKFORGE_URL", tc.url)
			t.Setenv("AGENTTEAMS_TASKFORGE_CLAIMS_SECRET", tc.secret)
			t.Setenv("AGENTTEAMS_TASKFORGE_TIMEOUT", tc.timeout)
			defer func() {
				if recover() == nil {
					t.Fatal("expected LoadConfig to panic")
				}
			}()
			_ = LoadConfig()
		})
	}
}

func TestLoadConfigKernelTaskForgeAllowsR1Backend(t *testing.T) {
	for _, backend := range []string{"r1", "R1", " r1 "} {
		t.Run(backend, func(t *testing.T) {
			t.Setenv("AGENTTEAMS_KERNEL_TASKFORGE", "1")
			t.Setenv("AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND", backend)
			cfg := LoadConfig()
			if !cfg.WorkerEnv.KernelTaskForge {
				t.Fatalf("KernelTaskForge = false for backend %q", backend)
			}
			if !strings.EqualFold(strings.TrimSpace(cfg.TaskForgeTaskV1Backend), "r1") {
				t.Fatalf("TaskForgeTaskV1Backend = %q, want r1 (case/space variant %q)", cfg.TaskForgeTaskV1Backend, backend)
			}
		})
	}
}

func TestLoadConfigKernelTaskForgeAllowsFileBackend(t *testing.T) {
	t.Setenv("AGENTTEAMS_KERNEL_TASKFORGE", "1")
	t.Setenv("AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND", "file")
	cfg := LoadConfig()
	if !cfg.WorkerEnv.KernelTaskForge || cfg.TaskForgeTaskV1Backend != "file" {
		t.Fatalf("kernel/file config = %v/%q", cfg.WorkerEnv.KernelTaskForge, cfg.TaskForgeTaskV1Backend)
	}
}

func TestLoadConfigTaskForgeTaskListCutover(t *testing.T) {
	cfg := LoadConfig()
	if cfg.TaskForgeTaskListCutover {
		t.Fatal("task list cutover must default to false")
	}
	if cfg.TaskForgeEnabled {
		t.Fatal("taskforge must be disabled without a URL")
	}
	t.Setenv("AGENTTEAMS_TASKFORGE_URL", "http://taskforge:8099")
	t.Setenv("AGENTTEAMS_TASKFORGE_TASK_LIST_CUTOVER", "true")
	cfg = LoadConfig()
	if !cfg.TaskForgeEnabled || !cfg.TaskForgeTaskListCutover {
		t.Fatalf("enabled/cutover = %v/%v, want true/true", cfg.TaskForgeEnabled, cfg.TaskForgeTaskListCutover)
	}
}

func TestLoadConfigAuditDenyEnabledDefaultOff(t *testing.T) {
	cfg := LoadConfig()
	if cfg.AuditDenyEnabled {
		t.Fatal("AGENTTEAMS_AUDIT_DENY_ENABLED must default to false")
	}
	t.Setenv("AGENTTEAMS_AUDIT_DENY_ENABLED", "true")
	if !LoadConfig().AuditDenyEnabled {
		t.Fatal("AGENTTEAMS_AUDIT_DENY_ENABLED=true did not enable the deny-audit hook")
	}
}
