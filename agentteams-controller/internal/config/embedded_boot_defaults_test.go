package config

import (
	"strings"
	"testing"
)

func TestLoadConfigEmbeddedBootDefaults(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "embedded")
	t.Setenv("AGENTTEAMS_STORAGE_PROVIDER", "minio")
	t.Setenv("AGENTTEAMS_FS_ENDPOINT", "")
	t.Setenv("AGENTTEAMS_MATRIX_URL", "")
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", "")

	cfg := LoadConfig()

	if got := cfg.MatrixServerURL; got != "http://127.0.0.1:6167" {
		t.Fatalf("MatrixServerURL = %q, want the embedded loopback default", got)
	}
	if got := cfg.WorkerEnv.MatrixURL; got != "http://127.0.0.1:6167" {
		t.Fatalf("WorkerEnv.MatrixURL = %q, want the embedded loopback default", got)
	}
	if got := cfg.WorkerEnv.FSEndpoint; got != "http://127.0.0.1:9000" {
		t.Fatalf("WorkerEnv.FSEndpoint = %q, want the embedded MinIO default", got)
	}
}

func TestLoadConfigEmbeddedExternalS3RequiresEndpoint(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "embedded")
	t.Setenv("AGENTTEAMS_STORAGE_PROVIDER", "s3")
	t.Setenv("AGENTTEAMS_FS_ENDPOINT", "")

	defer func() {
		got := recover()
		if got == nil {
			t.Fatal("LoadConfig must reject an external S3 provider without AGENTTEAMS_FS_ENDPOINT")
		}
		if msg, ok := got.(string); !ok || !strings.Contains(msg, "AGENTTEAMS_FS_ENDPOINT is required") {
			t.Fatalf("panic = %v, want the actionable endpoint error", got)
		}
	}()
	LoadConfig()
}
