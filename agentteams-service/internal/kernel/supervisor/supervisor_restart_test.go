package supervisor

import (
	"context"
	"path/filepath"
	"testing"
)

func TestSupervisorRestart(t *testing.T) {
	socket := filepath.Join(shortTempDir(t), "restart.sock")
	sup := startHelper(t, socket)
	first, ok := sup.Status("echo")
	if !ok || first.State != StateHealthy {
		t.Fatalf("initial status = %+v", first)
	}
	if err := sup.Restart(context.Background(), "echo"); err != nil {
		t.Fatalf("restart: %v", err)
	}
	second, ok := sup.Status("echo")
	if !ok || second.State != StateHealthy || second.PID == 0 {
		t.Fatalf("post-restart status = %+v", second)
	}
	if second.PID == first.PID {
		t.Fatalf("pid did not change: %d", second.PID)
	}
	if err := sup.Restart(context.Background(), "missing"); err == nil {
		t.Fatal("unknown module restart must fail")
	}
}
