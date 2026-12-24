package config

import "testing"

// TestLoadConfigHarnessWorkspaceBase covers the controller-side base for
// per-worker harness roots: the dedicated override wins, then the existing
// agent FS dir, then the historical /root/agentteams-fs/agents layout.
func TestLoadConfigHarnessWorkspaceBase(t *testing.T) {
	cases := []struct {
		name       string
		harness    string
		agentFSDir string
		want       string
	}{
		{"default", "", "", "/root/agentteams-fs/agents"},
		{"agent_fs_dir_fallback", "", "/data/agents", "/data/agents"},
		{"dedicated_override_wins", "/data/harness", "/data/agents", "/data/harness"},
		{"trimmed_override", "  /data/harness  ", "", "/data/harness"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTTEAMS_HARNESS_WORKSPACE_BASE_DIR", tc.harness)
			t.Setenv("AGENTTEAMS_AGENT_FS_DIR", tc.agentFSDir)
			cfg := LoadConfig()
			if got := cfg.WorkerEnv.HarnessWorkspaceBaseDir; got != tc.want {
				t.Fatalf("HarnessWorkspaceBaseDir = %q, want %q", got, tc.want)
			}
		})
	}
}
