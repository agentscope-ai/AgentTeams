package operations

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestCatalogLoads(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(c.Operations) < 40 {
		t.Fatalf("operations = %d", len(c.Operations))
	}
	first := string(c.SkillMarkdown())
	if first != string(c.SkillMarkdown()) {
		t.Fatal("render is not deterministic")
	}
}

func TestResourcesCatalogLoads(t *testing.T) {
	c, err := LoadModule("resources")
	if err != nil {
		t.Fatalf("load resources: %v", err)
	}
	if len(c.Operations) < 16 || c.Module != "resources" {
		t.Fatalf("resources catalog = %+v", c)
	}
	if _, err := LoadModule("missing"); err == nil {
		t.Fatal("unknown module must fail")
	}
}

func TestConfigCatalogLoads(t *testing.T) {
	c, err := LoadModule("config")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if len(c.Operations) < 20 || c.Module != "config" {
		t.Fatalf("config catalog = %+v", c)
	}
}

func TestGeneratedSkillIsUpToDate(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("..", "..", "..", "skills", "task-operations", "SKILL.md")
	existing, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (run: go run ./cmd/gen-operations)", path, err)
	}
	if !bytes.Equal(existing, c.SkillMarkdown()) {
		t.Fatalf("%s is stale; run: go run ./cmd/gen-operations", path)
	}
}

func TestGeneratedResourcesSkillIsUpToDate(t *testing.T) {
	c, err := LoadModule("resources")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("..", "..", "..", "skills", "resources-operations", "SKILL.md")
	existing, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (run: go run ./cmd/gen-operations -module resources)", path, err)
	}
	if !bytes.Equal(existing, c.SkillMarkdown()) {
		t.Fatalf("%s is stale; run: go run ./cmd/gen-operations -module resources", path)
	}
}

func TestGeneratedConfigSkillIsUpToDate(t *testing.T) {
	c, err := LoadModule("config")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("..", "..", "..", "skills", "config-operations", "SKILL.md")
	existing, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (run: go run ./cmd/gen-operations -module config)", path, err)
	}
	if !bytes.Equal(existing, c.SkillMarkdown()) {
		t.Fatalf("%s is stale; run: go run ./cmd/gen-operations -module config", path)
	}
}
