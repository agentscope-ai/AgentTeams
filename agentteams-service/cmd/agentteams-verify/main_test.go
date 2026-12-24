package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

func TestRunRequiresResDSN(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_RES_DSN", "")
	var stdout, stderr bytes.Buffer
	if code := run(nil, &stdout, &stderr); code != 2 {
		t.Fatalf("exit = %d, want 2; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "-res-dsn") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestRunRequiresOpsDSNForAudit(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_OPS_DSN", "")
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"-res-dsn", "root:@tcp(127.0.0.1:1)/res",
		"-record-audit",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit = %d, want 2; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "-record-audit requires") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestRunRejectsMissingExportManifest(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_RES_DSN", "")
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"-res-dsn", "root:@tcp(127.0.0.1:1)/res",
		"-export-dir", filepath.Join(t.TempDir(), "missing"),
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "manifest.json") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestWriteVerifyReport(t *testing.T) {
	report := &resources.VerifyReport{
		OK:             true,
		Strict:         false,
		Counts:         map[string]resources.VerifyCount{"workers": {Export: 1, DB: 1, Manifest: 1}},
		Loops:          resources.VerifyLoops{Status: "none", Items: []resources.VerifyLoop{}},
		ExternalAgents: resources.VerifyExternalAgents{Status: "not_covered", Items: []resources.VerifyExternalAgent{}},
		Differences:    []resources.VerifyDifference{},
		Warnings:       []resources.VerifyWarning{},
	}
	var stdout bytes.Buffer
	if err := writeVerifyReport(&stdout, "", report); err != nil {
		t.Fatalf("write stdout: %v", err)
	}
	var decoded resources.VerifyReport
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("stdout report is not JSON: %v", err)
	}
	if !decoded.OK || decoded.Counts["workers"].Export != 1 {
		t.Fatalf("decoded report = %+v", decoded)
	}
	path := filepath.Join(t.TempDir(), "verify.json")
	if err := writeVerifyReport(&stdout, path, report); err != nil {
		t.Fatalf("write file: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report file: %v", err)
	}
	if !json.Valid(raw) || !bytes.Contains(raw, []byte(`"ok": true`)) {
		t.Fatalf("file report = %s", raw)
	}
}
