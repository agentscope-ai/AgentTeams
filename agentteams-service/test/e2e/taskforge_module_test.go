//go:build e2e

package e2e

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestTaskForgeModuleUDSEndToEnd(t *testing.T) {
	resDSN, opsDSN := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if resDSN == "" || opsDSN == "" {
		t.Skip("e2e: AGENTTEAMS_TEST_RES_DSN / AGENTTEAMS_TEST_OPS_DSN not set")
	}
	cfg, err := mysql.ParseDSN(opsDSN)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = "work"
	workDSN := cfg.FormatDSN()
	ctx := context.Background()
	// CI jobs may only provision res/ops; create the work schema the task
	// module migrates into so the e2e run does not depend on an out-of-band
	// mysql step.
	admin, err := sql.Open("mysql", opsDSN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS work"); err != nil {
		t.Fatalf("create work database: %v", err)
	}
	_ = admin.Close()
	lg, _ := klog.New("error", os.Stderr)
	if err := db.MigrateAll(ctx, resDSN, opsDSN, workDSN, "", "e2e-module", lg); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Project create enforces that the owner is a projected Human. Seed the
	// fixture human in the resources schema before starting the module.
	resDB, err := sql.Open("mysql", resDSN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resDB.ExecContext(ctx,
		"INSERT IGNORE INTO humans (human_uid, username, human_json, updated_at) VALUES (?, ?, '{}', NOW(6))",
		"01ARZ3NDEKTSV4RRFFQ69G5FAX", "e2e-owner"); err != nil {
		_ = resDB.Close()
		t.Fatalf("seed human: %v", err)
	}
	_ = resDB.Close()
	bin := filepath.Join(t.TempDir(), "taskforge")
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	build := exec.Command(goBin, "build", "-o", bin, "./cmd/taskforge")
	build.Dir = "../.."
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatalf("build taskforge: %v", err)
	}
	socket := filepath.Join(t.TempDir(), "taskforge.sock")
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"MODULE_ID=taskforge",
		"MODULE_SOCKET="+socket,
		"MODULE_INTERNAL_TOKEN=e2e-module-token",
		"TASKFORGE_WORK_DSN="+workDSN,
		"TASKFORGE_OPS_DSN="+opsDSN,
		// The shared v1 deployment passes the resources DSN to the module
		// (project create binds the primary room in the work transaction on
		// the same database instance); the e2e mirrors that.
		"TASKFORGE_RES_DSN="+resDSN,
		"TASKFORGE_LOG_LEVEL=error",
	)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start taskforge: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	client := unixClient(socket)
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := client.Get("http://module/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("taskforge module not ready: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	resp, err := client.Get("http://module/internal/v1/tasks")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token = %d", resp.StatusCode)
	}
	project := task.NewID()
	create, _ := http.NewRequest(http.MethodPost, "http://module/internal/v1/projects", strings.NewReader(`{"project_uid":"`+project+`","project_key":"e2e-`+project+`","owner_scope":"team","owner_team_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","owner_human_uid":"e2e-owner","project_room_id":"!e2e-room:seekdb.test","project_room_kind":"project_room","name":"E2E module"}`))
	create.Header.Set("X-Atf-Internal-Token", "e2e-module-token")
	create.Header.Set("X-Atf-Actor-Type", "system")
	create.Header.Set("X-Atf-Actor", "e2e")
	create.Header.Set("Content-Type", "application/json")
	cresp, err := client.Do(create)
	if err != nil {
		t.Fatal(err)
	}
	cbody, _ := io.ReadAll(cresp.Body)
	cresp.Body.Close()
	if cresp.StatusCode != http.StatusCreated {
		t.Fatalf("create project = %d %s", cresp.StatusCode, cbody)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://module/internal/v1/tasks?project_uid="+project, nil)
	req.Header.Set("X-Atf-Internal-Token", "e2e-module-token")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "e2e")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tasks = %d %s", resp.StatusCode, raw)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("tasks json: %v (%s)", err, raw)
	}
	if _, ok := body["tasks"]; !ok {
		t.Fatalf("tasks body = %s", raw)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Logf("signal: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("module did not stop")
	}
}

func unixClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: 2 * time.Second}
		return d.DialContext(ctx, "unix", socket)
	}}, Timeout: 10 * time.Second}
}
