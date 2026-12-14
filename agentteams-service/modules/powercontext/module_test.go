package powercontext

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
)

func TestModuleLifecycle(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "adapter.py"), []byte("import time\ntime.sleep(60)\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := &Module{
		Dir: dir, Python: python, Socket: filepath.Join(dir, "powercontext", "pc.sock"),
		StopWait: 5 * time.Second,
	}
	if err := m.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := m.Health(context.Background()).Status; got != module.StatusDown {
		t.Fatalf("health = %s, want down without server", got)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestModuleInitValidation(t *testing.T) {
	m := &Module{}
	if err := m.Init(context.Background()); err == nil {
		t.Fatal("empty module accepted")
	}
	m = &Module{Dir: ".", Python: "python3", Socket: "/tmp/x.sock"}
	if err := m.Init(context.Background()); err == nil {
		t.Fatal("relative python accepted")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "adapter.py"), []byte("pass\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	m = &Module{Dir: dir, Python: filepath.Join(dir, "missing-python"), Socket: filepath.Join(dir, "pc.sock")}
	if err := m.Init(context.Background()); err == nil {
		t.Fatal("missing python accepted")
	} else if !strings.Contains(err.Error(), "python") {
		t.Fatalf("missing python error = %v", err)
	}
}
