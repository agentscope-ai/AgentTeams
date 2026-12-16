package modelcatalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Store is the ops-schema persistence for the template library, catalog
// metadata and model entries. Reads resolve template inheritance but never
// write resolved values back.
type Store struct {
	DB  *sql.DB
	Now func() time.Time
	Log *slog.Logger
}

// NewStore returns a Store backed by the ops pool.
func NewStore(db *sql.DB) *Store { return &Store{DB: db} }

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

const catalogSelectSQL = `
SELECT catalog_id, catalog_version, schema_version, catalog_sha256,
       template_count, imported_at, imported_by, source_json,
       provider_families_json
FROM model_template_catalog
WHERE catalog_id = ?`

func (s *Store) currentCatalog(ctx context.Context) (*CatalogMeta, error) {
	var meta CatalogMeta
	var importedAt time.Time
	var source, families string
	err := s.DB.QueryRowContext(ctx, catalogSelectSQL, PlatformCatalogID).Scan(
		&meta.CatalogID, &meta.CatalogVersion, &meta.SchemaVersion,
		&meta.CatalogSHA256, &meta.TemplateCount, &importedAt,
		&meta.ImportedBy, &source, &families,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("model catalog: read current catalog: %w", err)
	}
	meta.ImportedAt = importedAt.UTC().Format(time.RFC3339)
	meta.Source = json.RawMessage(source)
	meta.ProviderFamilies = json.RawMessage(families)
	if !hasJSONValue(meta.ProviderFamilies) {
		meta.ProviderFamilies = json.RawMessage("{}")
	}
	return &meta, nil
}

const templateSelectSQL = `
SELECT id, provider_family, model_family, name, aliases_json,
       context_window, max_tokens, input_json, tool_calling, reasoning_json,
       sampling_json, cost_json, compat_json, stale, unknown_fields_json,
       provenance_json, source_json
FROM model_template
ORDER BY id`

func (s *Store) listTemplates(ctx context.Context) ([]Template, error) {
	rows, err := s.DB.QueryContext(ctx, templateSelectSQL)
	if err != nil {
		return nil, fmt.Errorf("model catalog: list templates: %w", err)
	}
	defer rows.Close()
	out := make([]Template, 0)
	for rows.Next() {
		var (
			t                         Template
			aliases, input, unknown   string
			prov, source              string
			contextWindow, maxTokens  sql.NullInt64
			toolCalling               sql.NullInt64
			reasoning, sampling, cost sql.NullString
			compat                    sql.NullString
			stale                     int
		)
		if err := rows.Scan(
			&t.ID, &t.ProviderFamily, &t.ModelFamily, &t.Name, &aliases,
			&contextWindow, &maxTokens, &input, &toolCalling, &reasoning,
			&sampling, &cost, &compat, &stale, &unknown, &prov, &source,
		); err != nil {
			return nil, fmt.Errorf("model catalog: scan template: %w", err)
		}
		if t.Aliases, err = decodeStringArray(aliases); err != nil {
			return nil, fmt.Errorf("model catalog: decode template %q aliases: %w", t.ID, err)
		}
		if t.Input, err = decodeStringArray(input); err != nil {
			return nil, fmt.Errorf("model catalog: decode template %q input: %w", t.ID, err)
		}
		if t.UnknownFields, err = decodeStringArray(unknown); err != nil {
			return nil, fmt.Errorf("model catalog: decode template %q unknownFields: %w", t.ID, err)
		}
		t.ContextWindow = nullInt64Ptr(contextWindow)
		t.MaxTokens = nullInt64Ptr(maxTokens)
		t.ToolCalling = nullBoolPtr(toolCalling)
		t.Reasoning = rawFromNull(reasoning)
		t.Sampling = rawFromNull(sampling)
		t.Cost = rawFromNull(cost)
		t.Compat = rawFromNull(compat)
		t.Stale = stale != 0
		t.Provenance = json.RawMessage(prov)
		t.Source = json.RawMessage(source)
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("model catalog: iterate templates: %w", err)
	}
	return out, nil
}

const entrySelectSQL = `
SELECT provider, model, wire, context_window, max_tokens, input_json,
       tool_calling, reasoning_json, sampling_json, cost_json, compat_json,
       template_id, provenance_json, stale, source_json, updated_at, updated_by
FROM model_catalog`

func (s *Store) listEntries(ctx context.Context, q Query) ([]Descriptor, error) {
	query := entrySelectSQL
	var args []any
	var where []string
	if q.Provider != "" {
		where = append(where, "provider = ?")
		args = append(args, q.Provider)
	}
	if q.Model != "" {
		where = append(where, "model = ?")
		args = append(args, q.Model)
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY provider, model"
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("model catalog: list entries: %w", err)
	}
	defer rows.Close()
	out := make([]Descriptor, 0)
	for rows.Next() {
		var (
			d                         Descriptor
			wire, input, templateID   sql.NullString
			reasoning, sampling, cost sql.NullString
			compat, source            sql.NullString
			contextWindow, maxTokens  sql.NullInt64
			toolCalling               sql.NullInt64
			provenance                string
			stale                     int
			updatedAt                 time.Time
		)
		if err := rows.Scan(
			&d.Provider, &d.Model, &wire, &contextWindow, &maxTokens, &input,
			&toolCalling, &reasoning, &sampling, &cost, &compat, &templateID,
			&provenance, &stale, &source, &updatedAt, &d.UpdatedBy,
		); err != nil {
			return nil, fmt.Errorf("model catalog: scan entry: %w", err)
		}
		if wire.Valid {
			value := wire.String
			d.Wire = &value
		}
		d.ContextWindow = nullInt64Ptr(contextWindow)
		d.MaxTokens = nullInt64Ptr(maxTokens)
		if input.Valid {
			if d.Input, err = decodeStringArray(input.String); err != nil {
				return nil, fmt.Errorf("model catalog: decode entry %s/%s input: %w", d.Provider, d.Model, err)
			}
		}
		d.ToolCalling = nullBoolPtr(toolCalling)
		d.Reasoning = rawFromNull(reasoning)
		d.Sampling = rawFromNull(sampling)
		d.Cost = rawFromNull(cost)
		d.Compat = rawFromNull(compat)
		if templateID.Valid {
			value := templateID.String
			d.TemplateID = &value
		}
		d.Provenance = json.RawMessage(provenance)
		d.Stale = stale != 0
		d.Source = rawFromNull(source)
		d.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("model catalog: iterate entries: %w", err)
	}
	return out, nil
}

// Snapshot reads the current template catalog and registered entries and
// resolves each entry against its referenced template. An empty catalog
// (fresh migration, before seed) is a valid empty snapshot, not an error.
func (s *Store) Snapshot(ctx context.Context, q Query) (*Snapshot, error) {
	if s == nil || s.DB == nil {
		return nil, fmt.Errorf("model catalog: store has no database")
	}
	catalog, err := s.currentCatalog(ctx)
	if err != nil {
		return nil, err
	}
	allTemplates, err := s.listTemplates(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := s.listEntries(ctx, q)
	if err != nil {
		return nil, err
	}
	entries = resolveDescriptors(entries, allTemplates, catalog)

	templates := allTemplates
	if q.TemplateID != "" {
		filtered := make([]Template, 0, 1)
		for i := range allTemplates {
			if allTemplates[i].ID == q.TemplateID {
				filtered = append(filtered, allTemplates[i])
			}
		}
		templates = filtered
	}
	if templates == nil {
		templates = []Template{}
	}
	if entries == nil {
		entries = []Descriptor{}
	}
	return &Snapshot{Catalog: catalog, Templates: templates, Entries: entries}, nil
}

func decodeStringArray(raw string) ([]string, error) {
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func rawFromNull(value sql.NullString) json.RawMessage {
	if !value.Valid || !hasJSONValue(json.RawMessage(value.String)) {
		return nil
	}
	return json.RawMessage(value.String)
}

func nullInt64Ptr(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	out := value.Int64
	return &out
}

func nullBoolPtr(value sql.NullInt64) *bool {
	if !value.Valid {
		return nil
	}
	out := value.Int64 != 0
	return &out
}
