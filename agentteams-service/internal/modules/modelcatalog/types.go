// Package modelcatalog implements the ATHP-MODEL model catalog read face:
// the platform-owned, runtime-neutral template library seeded from the
// embedded QwenPaw-derived snapshot plus platform model descriptors keyed by
// (gateway provider, model).
package modelcatalog

import (
	"context"
	"encoding/json"
)

const (
	// SchemaVersion is the platform template-library schema version. The
	// embedded seed and the response both carry it.
	SchemaVersion = 1
	// TemplateCatalogKind identifies the embedded neutral template catalog.
	TemplateCatalogKind = "agentteams.model-template-catalog"
	// ResponseKind identifies the read API envelope.
	ResponseKind = "agentteams.model-catalog"
	// PlatformCatalogID is the single current template catalog row.
	PlatformCatalogID = "platform"
	// RoutePrefix is the public model-catalog route (controller-proxied to
	// InternalRoutePrefix with signed internal claims).
	RoutePrefix = "/api/v1/model-catalog"
	// InternalRoutePrefix is the controller→service forwarding route.
	InternalRoutePrefix = "/internal/v1/model-catalog"
	// SeedActor is recorded as imported_by/updated_by for the embedded seed.
	SeedActor = "agentteams-service/seed"
)

// Column width guards mirrored by the migration (ops.0039-model-catalog.sql).
const (
	maxProviderLen   = 64
	maxModelLen      = 191
	maxTemplateIDLen = 191
)

// SeedCatalog is the embedded template-library JSON document
// (agentteams.model-template-catalog schema v1). Source and ProviderFamilies
// are retained as raw JSON so the database stores the source provenance
// verbatim.
type SeedCatalog struct {
	SchemaVersion    int             `json:"schemaVersion"`
	Kind             string          `json:"kind"`
	CatalogVersion   string          `json:"catalogVersion"`
	Source           json.RawMessage `json:"source"`
	ProviderFamilies json.RawMessage `json:"providerFamilies,omitempty"`
	Templates        []Template      `json:"templates"`
}

// Template is one runtime-neutral ModelTemplate card. Fields mirror the
// template-library schema (camelCase JSON names are the contract). Structured
// capability fields stay raw JSON so the original provenance/unknown detail is
// not reshaped by the service.
type Template struct {
	ID             string          `json:"id"`
	ProviderFamily string          `json:"providerFamily"`
	ModelFamily    string          `json:"modelFamily"`
	Name           string          `json:"name"`
	Aliases        []string        `json:"aliases"`
	ContextWindow  *int64          `json:"contextWindow"`
	MaxTokens      *int64          `json:"maxTokens"`
	Input          []string        `json:"input"`
	ToolCalling    *bool           `json:"toolCalling"`
	Reasoning      json.RawMessage `json:"reasoning"`
	Sampling       json.RawMessage `json:"sampling,omitempty"`
	Cost           json.RawMessage `json:"cost"`
	Compat         json.RawMessage `json:"compat,omitempty"`
	Stale          bool            `json:"stale"`
	UnknownFields  []string        `json:"unknownFields"`
	Provenance     json.RawMessage `json:"provenance"`
	Source         json.RawMessage `json:"source"`
}

// Descriptor is one platform model-catalog entry (ATHP-MODEL ModelDescriptor).
// Fields owned by the catalog entry are stored on the row; unset capability
// fields may be inherited from TemplateID when the entry is read.
type Descriptor struct {
	Provider      string          `json:"provider"`
	Model         string          `json:"model"`
	Wire          *string         `json:"wire"`
	ContextWindow *int64          `json:"contextWindow"`
	MaxTokens     *int64          `json:"maxTokens"`
	Input         []string        `json:"input"`
	ToolCalling   *bool           `json:"toolCalling"`
	Reasoning     json.RawMessage `json:"reasoning"`
	Sampling      json.RawMessage `json:"sampling"`
	Cost          json.RawMessage `json:"cost"`
	Compat        json.RawMessage `json:"compat"`
	TemplateID    *string         `json:"templateId"`
	Provenance    json.RawMessage `json:"provenance"`
	Stale         bool            `json:"stale"`
	Source        json.RawMessage `json:"source"`
	UpdatedAt     string          `json:"updatedAt"`
	UpdatedBy     string          `json:"updatedBy"`
}

// CatalogMeta is the current template-catalog snapshot metadata returned with
// the catalog. Source keeps the library's source/license/provenance JSON.
type CatalogMeta struct {
	CatalogID        string          `json:"catalogId"`
	CatalogVersion   string          `json:"catalogVersion"`
	SchemaVersion    int             `json:"schemaVersion"`
	CatalogSHA256    string          `json:"catalogSha256"`
	TemplateCount    int             `json:"templateCount"`
	ImportedAt       string          `json:"importedAt"`
	ImportedBy       string          `json:"importedBy"`
	Source           json.RawMessage `json:"source"`
	ProviderFamilies json.RawMessage `json:"providerFamilies"`
}

// Query optionally narrows the list response. Provider/Model filter catalog
// entries; TemplateID filters templates. Filters are independent.
type Query struct {
	Provider   string
	Model      string
	TemplateID string
}

// Snapshot is one read of the template library and registered entries.
type Snapshot struct {
	Catalog   *CatalogMeta
	Templates []Template
	Entries   []Descriptor
}

// Reader is the read seam for the HTTP handler; *Store implements it.
type Reader interface {
	Snapshot(ctx context.Context, q Query) (*Snapshot, error)
}

// ListResponse is GET /api/v1/model-catalog and the internal controller face.
type ListResponse struct {
	SchemaVersion int          `json:"schemaVersion"`
	Kind          string       `json:"kind"`
	Version       string       `json:"version"`
	Catalog       *CatalogMeta `json:"catalog"`
	Templates     []Template   `json:"templates"`
	Entries       []Descriptor `json:"entries"`
}
