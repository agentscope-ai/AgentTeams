package modelcatalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// The seed is embedded so an upgraded service binary always carries the
// template snapshot and its license files. The catalog is a copy of the
// platform template-library catalog (schema v1).
//
//go:embed seed/catalog.json seed/LICENSES/MODELS_DEV_LICENSE.txt seed/LICENSES/QWENPAW_LICENSE.txt
var seedFS embed.FS

const (
	seedCatalogPath          = "seed/catalog.json"
	seedModelsDevLicensePath = "seed/LICENSES/MODELS_DEV_LICENSE.txt"
	seedQwenPawLicensePath   = "seed/LICENSES/QWENPAW_LICENSE.txt"
)

// seedSourceMeta is the subset of the template library source object needed
// by the catalog metadata table. The complete source object is stored as JSON.
type seedSourceMeta struct {
	Name               string  `json:"name"`
	Project            string  `json:"project"`
	ProjectLicense     string  `json:"projectLicense"`
	ProjectLicenseFile string  `json:"projectLicenseFile"`
	CatalogVersion     string  `json:"catalogVersion"`
	PublishedAt        string  `json:"publishedAt"`
	SourceURL          string  `json:"sourceUrl"`
	QwenPawCommit      *string `json:"qwenpawCommit"`
	ModelsDev          struct {
		License     string `json:"license"`
		LicenseFile string `json:"licenseFile"`
		SourceURL   string `json:"sourceUrl"`
	} `json:"modelsDev"`
}

func parseSeedSource(doc *SeedCatalog) (*seedSourceMeta, error) {
	if !hasJSONValue(doc.Source) {
		return nil, fmt.Errorf("model catalog seed: source metadata is missing")
	}
	var meta seedSourceMeta
	if err := json.Unmarshal(doc.Source, &meta); err != nil {
		return nil, fmt.Errorf("model catalog seed: invalid source metadata: %w", err)
	}
	if meta.CatalogVersion == "" || meta.PublishedAt == "" {
		return nil, fmt.Errorf("model catalog seed: source catalogVersion/publishedAt is required")
	}
	if meta.ProjectLicense == "" || meta.ProjectLicenseFile == "" {
		return nil, fmt.Errorf("model catalog seed: QwenPaw license metadata is required")
	}
	if meta.ModelsDev.License == "" || meta.ModelsDev.LicenseFile == "" {
		return nil, fmt.Errorf("model catalog seed: models.dev license metadata is required")
	}
	return &meta, nil
}

// LoadSeed parses and validates the embedded template-library snapshot.
// The returned digest is the SHA-256 of the exact embedded catalog.json.
func LoadSeed() (*SeedCatalog, string, error) {
	raw, err := seedFS.ReadFile(seedCatalogPath)
	if err != nil {
		return nil, "", fmt.Errorf("model catalog seed: read catalog: %w", err)
	}
	digest := sha256.Sum256(raw)
	var doc SeedCatalog
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, "", fmt.Errorf("model catalog seed: decode catalog: %w", err)
	}
	if err := validateSeed(&doc); err != nil {
		return nil, "", err
	}
	if err := checkLicenseFiles(); err != nil {
		return nil, "", err
	}
	return &doc, hex.EncodeToString(digest[:]), nil
}

func validateSeed(doc *SeedCatalog) error {
	if doc.SchemaVersion != SchemaVersion {
		return fmt.Errorf("model catalog seed: schemaVersion %d, want %d", doc.SchemaVersion, SchemaVersion)
	}
	if doc.Kind != TemplateCatalogKind {
		return fmt.Errorf("model catalog seed: kind %q, want %q", doc.Kind, TemplateCatalogKind)
	}
	if strings.TrimSpace(doc.CatalogVersion) == "" {
		return fmt.Errorf("model catalog seed: catalogVersion is required")
	}
	if _, err := parseSeedSource(doc); err != nil {
		return err
	}
	if !hasJSONValue(doc.ProviderFamilies) {
		return fmt.Errorf("model catalog seed: providerFamilies is required")
	}
	if len(doc.Templates) == 0 {
		return fmt.Errorf("model catalog seed: no templates")
	}
	seen := make(map[string]struct{}, len(doc.Templates))
	for i := range doc.Templates {
		t := &doc.Templates[i]
		if t.ID == "" || t.ProviderFamily == "" || t.ModelFamily == "" || t.Name == "" {
			return fmt.Errorf("model catalog seed: template #%d missing id/family/name", i)
		}
		if t.ID != t.ProviderFamily+"/"+t.ModelFamily {
			return fmt.Errorf("model catalog seed: template %q id is not providerFamily/modelFamily", t.ID)
		}
		if _, ok := seen[t.ID]; ok {
			return fmt.Errorf("model catalog seed: duplicate template id %q", t.ID)
		}
		seen[t.ID] = struct{}{}
		if len(t.Input) == 0 {
			return fmt.Errorf("model catalog seed: template %q has empty input", t.ID)
		}
		if !hasJSONValue(t.Provenance) || !json.Valid(t.Provenance) {
			return fmt.Errorf("model catalog seed: template %q has invalid provenance", t.ID)
		}
		if !hasJSONValue(t.Source) || !json.Valid(t.Source) {
			return fmt.Errorf("model catalog seed: template %q has invalid source", t.ID)
		}
		for _, field := range []json.RawMessage{t.Reasoning, t.Sampling, t.Cost, t.Compat} {
			if len(field) > 0 && !json.Valid(field) {
				return fmt.Errorf("model catalog seed: template %q has invalid capability JSON", t.ID)
			}
		}
	}
	return nil
}

func checkLicenseFiles() error {
	modelsDev, err := seedFS.ReadFile(seedModelsDevLicensePath)
	if err != nil {
		return fmt.Errorf("model catalog seed: read models.dev license: %w", err)
	}
	if !bytes.Contains(modelsDev, []byte("MIT License")) {
		return fmt.Errorf("model catalog seed: embedded models.dev license lacks MIT text")
	}
	qwenpaw, err := seedFS.ReadFile(seedQwenPawLicensePath)
	if err != nil {
		return fmt.Errorf("model catalog seed: read QwenPaw license: %w", err)
	}
	if !bytes.Contains(qwenpaw, []byte("Apache License")) {
		return fmt.Errorf("model catalog seed: embedded QwenPaw license lacks Apache text")
	}
	return nil
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// Seed loads the embedded template library and installs it idempotently.
// actor is recorded as model_template_catalog.imported_by.
func Seed(ctx context.Context, db *sql.DB, actor string, lg *slog.Logger) error {
	doc, digest, err := LoadSeed()
	if err != nil {
		return err
	}
	store := &Store{DB: db, Log: lg}
	return store.SeedCatalog(ctx, doc, digest, actor)
}

// SeedCatalog installs one parsed snapshot. It is a no-op when the same
// catalogVersion and digest are already present with the expected template
// count; a reused catalogVersion with different bytes is rejected (the
// snapshot version must be bumped). The template set is replaced only inside
// one transaction.
func (s *Store) SeedCatalog(ctx context.Context, doc *SeedCatalog, catalogSHA256, actor string) error {
	if s == nil || s.DB == nil {
		return fmt.Errorf("model catalog: store has no database")
	}
	if err := validateSeed(doc); err != nil {
		return err
	}
	meta, err := parseSeedSource(doc)
	if err != nil {
		return err
	}
	if actor == "" {
		actor = SeedActor
	}
	now := s.now()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("model catalog: begin seed tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existingVersion, existingSHA string
	var existingCount int
	err = tx.QueryRowContext(ctx,
		"SELECT catalog_version, catalog_sha256, template_count FROM model_template_catalog WHERE catalog_id = ? FOR UPDATE",
		PlatformCatalogID).Scan(&existingVersion, &existingSHA, &existingCount)
	hasExisting := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("model catalog: read current catalog: %w", err)
	}
	if hasExisting && existingVersion == doc.CatalogVersion && existingSHA != catalogSHA256 {
		return fmt.Errorf("model catalog: catalogVersion %q already installed with a different sha256", doc.CatalogVersion)
	}
	if hasExisting && existingVersion == doc.CatalogVersion && existingSHA == catalogSHA256 {
		var templateRows int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM model_template").Scan(&templateRows); err != nil {
			return fmt.Errorf("model catalog: count templates: %w", err)
		}
		if templateRows == len(doc.Templates) {
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("model catalog: commit seed no-op: %w", err)
			}
			if s.Log != nil {
				s.Log.Debug("model catalog template seed already current",
					"catalog_version", doc.CatalogVersion, "templates", templateRows)
			}
			return nil
		}
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO model_template_catalog (
  catalog_id, catalog_version, schema_version, source_catalog_version,
  source_published_at, source_url, source_commit, project_license,
  project_license_file, models_dev_license, models_dev_license_file,
  catalog_sha256, template_count, source_json, provider_families_json,
  imported_at, imported_by
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
  catalog_version = VALUES(catalog_version),
  schema_version = VALUES(schema_version),
  source_catalog_version = VALUES(source_catalog_version),
  source_published_at = VALUES(source_published_at),
  source_url = VALUES(source_url),
  source_commit = VALUES(source_commit),
  project_license = VALUES(project_license),
  project_license_file = VALUES(project_license_file),
  models_dev_license = VALUES(models_dev_license),
  models_dev_license_file = VALUES(models_dev_license_file),
  catalog_sha256 = VALUES(catalog_sha256),
  template_count = VALUES(template_count),
  source_json = VALUES(source_json),
  provider_families_json = VALUES(provider_families_json),
  imported_at = VALUES(imported_at),
  imported_by = VALUES(imported_by)`,
		PlatformCatalogID, doc.CatalogVersion, doc.SchemaVersion, meta.CatalogVersion,
		meta.PublishedAt, nullableString(meta.SourceURL), nullableStringPtr(meta.QwenPawCommit),
		meta.ProjectLicense, meta.ProjectLicenseFile, meta.ModelsDev.License,
		meta.ModelsDev.LicenseFile, catalogSHA256, len(doc.Templates),
		string(doc.Source), string(doc.ProviderFamilies), now, actor,
	); err != nil {
		return fmt.Errorf("model catalog: upsert catalog metadata: %w", err)
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM model_template"); err != nil {
		return fmt.Errorf("model catalog: clear templates: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO model_template (
  id, provider_family, model_family, name, aliases_json, context_window,
  max_tokens, input_json, tool_calling, reasoning_json, sampling_json,
  cost_json, compat_json, stale, unknown_fields_json, provenance_json,
  source_json, catalog_version, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("model catalog: prepare template insert: %w", err)
	}
	defer stmt.Close()
	for i := range doc.Templates {
		t := &doc.Templates[i]
		aliases, err := jsonStringArray(t.Aliases)
		if err != nil {
			return fmt.Errorf("model catalog: encode %q aliases: %w", t.ID, err)
		}
		input, err := jsonStringArray(t.Input)
		if err != nil {
			return fmt.Errorf("model catalog: encode %q input: %w", t.ID, err)
		}
		unknownFields, err := jsonStringArray(t.UnknownFields)
		if err != nil {
			return fmt.Errorf("model catalog: encode %q unknownFields: %w", t.ID, err)
		}
		if _, err := stmt.ExecContext(ctx,
			t.ID, t.ProviderFamily, t.ModelFamily, t.Name, aliases,
			nullableInt64(t.ContextWindow), nullableInt64(t.MaxTokens), input,
			nullableBool(t.ToolCalling), nullableJSON(t.Reasoning),
			nullableJSON(t.Sampling), nullableJSON(t.Cost),
			nullableJSON(t.Compat), boolToInt(t.Stale), unknownFields,
			string(t.Provenance), string(t.Source), doc.CatalogVersion,
			now, now,
		); err != nil {
			return fmt.Errorf("model catalog: insert template %q: %w", t.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("model catalog: commit seed: %w", err)
	}
	if s.Log != nil {
		s.Log.Info("model catalog template seed applied",
			"catalog_version", doc.CatalogVersion,
			"catalog_sha256", catalogSHA256,
			"templates", len(doc.Templates),
			"imported_by", actor,
		)
	}
	return nil
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullableStringPtr(value *string) any {
	if value == nil || *value == "" {
		return nil
	}
	return *value
}

func nullableInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableBool(value *bool) any {
	if value == nil {
		return nil
	}
	if *value {
		return 1
	}
	return 0
}

func nullableJSON(raw json.RawMessage) any {
	if !hasJSONValue(raw) {
		return nil
	}
	return string(raw)
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func jsonText(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func jsonStringArray(values []string) (string, error) {
	if values == nil {
		values = []string{}
	}
	return jsonText(values)
}
