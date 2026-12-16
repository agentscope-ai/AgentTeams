//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/modelcatalog"
)

func newModelCatalogTestStore(t *testing.T) (*modelcatalog.Store, *harness) {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()
	for _, table := range []string{"model_template", "model_template_catalog", "model_catalog"} {
		if _, err := h.ops.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			t.Fatalf("clean %s: %v", table, err)
		}
	}
	return modelcatalog.NewStore(h.ops), h
}

func TestModelCatalogMigrationAndSeedAreIdempotent(t *testing.T) {
	_, h := newModelCatalogTestStore(t)
	ctx := context.Background()
	lg, err := klog.New("error", io.Discard)
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	// Re-run the full migration line on the already-migrated schemas.
	if err := db.Migrate(ctx, os.Getenv("AGENTTEAMS_TEST_RES_DSN"),
		os.Getenv("AGENTTEAMS_TEST_OPS_DSN"), "it-modelcatalog", lg); err != nil {
		t.Fatalf("idempotent migrate: %v", err)
	}
	if err := modelcatalog.Seed(ctx, h.ops, "it-seed", lg); err != nil {
		t.Fatalf("first seed: %v", err)
	}
	var templates int
	if err := h.ops.QueryRowContext(ctx, "SELECT COUNT(*) FROM model_template").Scan(&templates); err != nil {
		t.Fatalf("count templates: %v", err)
	}
	if templates != 197 {
		t.Fatalf("template rows = %d, want 197", templates)
	}
	var (
		catalogVersion string
		sha            string
		templateCount  int
		projectLicense string
		modelsLicense  string
		importedAt     time.Time
	)
	if err := h.ops.QueryRowContext(ctx, `SELECT catalog_version, catalog_sha256, template_count,
	project_license, models_dev_license, imported_at
	FROM model_template_catalog WHERE catalog_id = ?`, modelcatalog.PlatformCatalogID).
		Scan(&catalogVersion, &sha, &templateCount, &projectLicense, &modelsLicense, &importedAt); err != nil {
		t.Fatalf("read catalog metadata: %v", err)
	}
	if catalogVersion != "2026.12.16.1" || len(sha) != 64 || templateCount != 197 {
		t.Fatalf("catalog metadata = version %q sha %q count %d", catalogVersion, sha, templateCount)
	}
	if projectLicense != "Apache-2.0" || modelsLicense != "MIT" {
		t.Fatalf("license metadata = %q / %q", projectLicense, modelsLicense)
	}
	// Second startup: same version+digest+count is a no-op, including the
	// imported_at timestamp; rows are not duplicated.
	if err := modelcatalog.Seed(ctx, h.ops, "it-seed-2", lg); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	var secondImportedAt time.Time
	if err := h.ops.QueryRowContext(ctx,
		"SELECT imported_at FROM model_template_catalog WHERE catalog_id = ?",
		modelcatalog.PlatformCatalogID).Scan(&secondImportedAt); err != nil {
		t.Fatalf("read second imported_at: %v", err)
	}
	if !secondImportedAt.Equal(importedAt) {
		t.Fatalf("second seed changed imported_at: %v -> %v", importedAt, secondImportedAt)
	}
	var again int
	if err := h.ops.QueryRowContext(ctx, "SELECT COUNT(*) FROM model_template").Scan(&again); err != nil || again != 197 {
		t.Fatalf("template rows after second seed = %d err=%v", again, err)
	}
}

func TestModelCatalogSnapshotEmptyAndTemplateResolution(t *testing.T) {
	store, h := newModelCatalogTestStore(t)
	ctx := context.Background()
	lg, err := klog.New("error", io.Discard)
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	empty, err := store.Snapshot(ctx, modelcatalog.Query{})
	if err != nil {
		t.Fatalf("empty snapshot: %v", err)
	}
	if empty.Catalog != nil || len(empty.Templates) != 0 || len(empty.Entries) != 0 {
		t.Fatalf("empty snapshot = %+v", empty)
	}
	if err := modelcatalog.Seed(ctx, h.ops, "it-seed", lg); err != nil {
		t.Fatalf("seed: %v", err)
	}
	now := time.Now().UTC()
	if _, err := h.ops.ExecContext(ctx, `INSERT INTO model_catalog
	(provider, model, wire, context_window, max_tokens, input_json, tool_calling,
	 reasoning_json, sampling_json, cost_json, compat_json, template_id,
	 provenance_json, stale, source_json, created_at, updated_at, updated_by)
	VALUES ('higress', 'qwen3.8-max', NULL, NULL, NULL, NULL, NULL, NULL, NULL,
	        NULL, NULL, 'qwen/qwen3.8-max', '{}', 0, '{"kind":"it"}', ?, ?, 'it')`,
		now, now); err != nil {
		t.Fatalf("insert entry: %v", err)
	}
	snap, err := store.Snapshot(ctx, modelcatalog.Query{Provider: "higress", Model: "qwen3.8-max"})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.Catalog == nil || snap.Catalog.CatalogVersion != "2026.12.16.1" {
		t.Fatalf("catalog = %+v", snap.Catalog)
	}
	if len(snap.Templates) != 197 {
		t.Fatalf("templates = %d, want 197", len(snap.Templates))
	}
	var seededTemplate *modelcatalog.Template
	for i := range snap.Templates {
		if snap.Templates[i].ID == "qwen/qwen3.8-max" {
			seededTemplate = &snap.Templates[i]
			break
		}
	}
	if seededTemplate == nil {
		t.Fatal("seeded qwen/qwen3.8-max template not readable")
	}
	if seededTemplate.ContextWindow == nil || *seededTemplate.ContextWindow != 1000000 ||
		seededTemplate.MaxTokens == nil || *seededTemplate.MaxTokens != 131072 ||
		seededTemplate.ToolCalling == nil || !*seededTemplate.ToolCalling ||
		len(seededTemplate.Input) != 2 || seededTemplate.Input[1] != "image" ||
		len(seededTemplate.UnknownFields) != 0 ||
		len(seededTemplate.Provenance) == 0 || len(seededTemplate.Source) == 0 {
		t.Fatalf("seeded template round trip = %+v", seededTemplate)
	}
	if len(snap.Entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(snap.Entries))
	}
	entry := snap.Entries[0]
	if entry.ContextWindow == nil || *entry.ContextWindow != 1000000 ||
		entry.MaxTokens == nil || *entry.MaxTokens != 131072 {
		t.Fatalf("inherited limits = %v/%v", entry.ContextWindow, entry.MaxTokens)
	}
	if len(entry.Input) != 2 || entry.Input[0] != "text" || entry.Input[1] != "image" {
		t.Fatalf("inherited input = %v", entry.Input)
	}
	if entry.ToolCalling == nil || !*entry.ToolCalling {
		t.Fatalf("inherited toolCalling = %v", entry.ToolCalling)
	}
	if entry.Reasoning == nil || string(entry.Reasoning) == "null" || entry.Cost == nil {
		t.Fatalf("inherited reasoning/cost = %s/%s", entry.Reasoning, entry.Cost)
	}
	var provenance map[string]map[string]any
	if err := json.Unmarshal(entry.Provenance, &provenance); err != nil {
		t.Fatalf("entry provenance: %v", err)
	}
	if provenance["contextWindow"]["source"] != "template" {
		t.Fatalf("provenance.contextWindow = %v", provenance["contextWindow"])
	}
	if provenance["contextWindow"]["reference"] != "qwen/qwen3.8-max@2026.12.16.1" {
		t.Fatalf("provenance.contextWindow.reference = %v", provenance["contextWindow"]["reference"])
	}

	// Template filter is independent of entry filtering.
	filtered, err := store.Snapshot(ctx, modelcatalog.Query{TemplateID: "qwen/qwen3.8-max"})
	if err != nil {
		t.Fatalf("template filter snapshot: %v", err)
	}
	if len(filtered.Templates) != 1 || filtered.Templates[0].ID != "qwen/qwen3.8-max" {
		t.Fatalf("filtered templates = %v", filtered.Templates)
	}
	if len(filtered.Entries) != 1 {
		t.Fatalf("filtered entries = %d, want 1 (entry filters are independent)", len(filtered.Entries))
	}
	if !strings.Contains(string(filtered.Entries[0].Provenance), `"source":"template"`) {
		t.Fatalf("provenance after filter = %s", filtered.Entries[0].Provenance)
	}
}
