package powercontext

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestManifestBoundary(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		ID              string   `json:"id"`
		Schema          string   `json:"db_schema"`
		ProtocolVersion string   `json:"protocol_version"`
		Transport       string   `json:"transport"`
		Socket          string   `json:"socket"`
		Capabilities    []string `json:"capabilities"`
		Entrypoint      struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"entrypoint"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m.ID != "powercontext" || m.Schema != "mem" || m.ProtocolVersion != "1" || m.Transport != "uds" {
		t.Fatalf("manifest = %+v", m)
	}
	if !strings.HasSuffix(m.Socket, ".sock") || strings.Contains(m.Socket, "/tmp/") || !strings.Contains(m.Socket, "/powercontext/") {
		t.Fatalf("socket = %q", m.Socket)
	}
	if len(m.Entrypoint.Args) != 1 || m.Entrypoint.Args[0] != "adapter.py" {
		t.Fatalf("entrypoint = %+v", m.Entrypoint)
	}
	if _, err := os.Stat(m.Entrypoint.Args[0]); err != nil {
		t.Fatalf("entrypoint file: %v", err)
	}
	if len(m.Capabilities) == 0 {
		t.Fatal("capabilities are empty")
	}
}

func TestAllowlistExcludesAdminSurfaces(t *testing.T) {
	raw, err := os.ReadFile("allowlist.json")
	if err != nil {
		t.Fatal(err)
	}
	var a struct {
		Prefixes []string `json:"prefixes"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatal(err)
	}
	if len(a.Prefixes) == 0 {
		t.Fatal("allowlist is empty")
	}
	var exact struct {
		Exact []string `json:"exact"`
	}
	if err := json.Unmarshal(raw, &exact); err != nil {
		t.Fatal(err)
	}
	foundHealth := false
	for _, e := range exact.Exact {
		if e == "/health/ready" {
			foundHealth = true
		}
	}
	if !foundHealth {
		t.Fatal("allowlist is missing /health/ready")
	}
	for _, p := range a.Prefixes {
		if strings.Contains(p, "dashboard") || strings.Contains(p, "/access") || strings.Contains(p, "/code") {
			t.Fatalf("admin surface in allowlist: %s", p)
		}
	}
}
