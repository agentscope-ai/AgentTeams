// Package config is the config module domain layer. One module with several
// namespaces (models, integrations, runtime, policy, channels, features),
// isolated by table prefix inside the cfg schema.
package config

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Provider is one model provider row.
type Provider struct {
	ID        string
	Name      string
	Kind      string
	BaseURL   string
	APIStyle  string
	Enabled   bool
	Version   int64
	UpdatedAt time.Time
}

// Route is one model route row.
type Route struct {
	ID         string
	ProviderID string
	Model      string
	Alias      string
	Priority   int
	Enabled    bool
	Version    int64
}

// Grant is one model grant row.
type Grant struct {
	ID          string
	SubjectType string
	SubjectID   string
	RouteID     string
	Enabled     bool
	Version     int64
}

// MCPServer is one MCP server registry row.
type MCPServer struct {
	ID        string
	Name      string
	Endpoint  string
	Transport string
	Enabled   bool
	Version   int64
}

// ModulePin is the enabled version/channel of one module.
type ModulePin struct {
	Module  string
	Version string
	Channel string
	Enabled bool
}

// Store is the cfg-schema config store.
type Store struct {
	DB  *sql.DB
	Now func() time.Time
}

// NewStore returns a Store backed by db (the cfg pool).
func NewStore(db *sql.DB) *Store { return &Store{DB: db} }

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// UpsertProvider creates or updates a provider, bumping its version.
func (s *Store) UpsertProvider(ctx context.Context, p Provider) (*Provider, error) {
	if p.ID == "" || p.Name == "" || p.Kind == "" {
		return nil, fmt.Errorf("config: provider id, name and kind are required")
	}
	if p.APIStyle == "" {
		p.APIStyle = "openai"
	}
	now := s.now()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO model_providers (provider_id, name, kind, base_url, api_style, enabled, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?) ON DUPLICATE KEY UPDATE name = VALUES(name), kind = VALUES(kind), base_url = VALUES(base_url), api_style = VALUES(api_style), enabled = VALUES(enabled), version = version + 1, updated_at = VALUES(updated_at)",
		p.ID, p.Name, p.Kind, nullStr(p.BaseURL), p.APIStyle, boolInt(p.Enabled), now, now); err != nil {
		return nil, fmt.Errorf("config: upsert provider %q: %w", p.ID, err)
	}
	return s.GetProvider(ctx, p.ID)
}

// GetProvider reads one provider.
func (s *Store) GetProvider(ctx context.Context, id string) (*Provider, error) {
	var p Provider
	var enabled int
	err := s.DB.QueryRowContext(ctx, "SELECT provider_id, name, kind, COALESCE(base_url, ''), api_style, enabled, version, updated_at FROM model_providers WHERE provider_id = ?", id).
		Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.APIStyle, &enabled, &p.Version, &p.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("config: get provider %q: %w", id, err)
	}
	p.Enabled = enabled == 1
	return &p, nil
}

// ListProviders lists providers ordered by name.
func (s *Store) ListProviders(ctx context.Context) ([]Provider, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT provider_id, name, kind, COALESCE(base_url, ''), api_style, enabled, version, updated_at FROM model_providers ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("config: list providers: %w", err)
	}
	defer rows.Close()
	var out []Provider
	for rows.Next() {
		var p Provider
		var enabled int
		if err := rows.Scan(&p.ID, &p.Name, &p.Kind, &p.BaseURL, &p.APIStyle, &enabled, &p.Version, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.Enabled = enabled == 1
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpsertRoute creates or updates a model route.
func (s *Store) UpsertRoute(ctx context.Context, r Route) (*Route, error) {
	if r.ID == "" || r.ProviderID == "" || r.Model == "" {
		return nil, fmt.Errorf("config: route id, provider_id and model are required")
	}
	if r.Priority == 0 {
		r.Priority = 100
	}
	now := s.now()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO model_routes (route_id, provider_id, model, alias, priority, enabled, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?) ON DUPLICATE KEY UPDATE provider_id = VALUES(provider_id), model = VALUES(model), alias = VALUES(alias), priority = VALUES(priority), enabled = VALUES(enabled), version = version + 1, updated_at = VALUES(updated_at)",
		r.ID, r.ProviderID, r.Model, nullStr(r.Alias), r.Priority, boolInt(r.Enabled), now, now); err != nil {
		return nil, fmt.Errorf("config: upsert route %q: %w", r.ID, err)
	}
	var enabled int
	if err := s.DB.QueryRowContext(ctx, "SELECT route_id, provider_id, model, COALESCE(alias, ''), priority, enabled, version FROM model_routes WHERE route_id = ?", r.ID).
		Scan(&r.ID, &r.ProviderID, &r.Model, &r.Alias, &r.Priority, &enabled, &r.Version); err != nil {
		return nil, fmt.Errorf("config: get route %q: %w", r.ID, err)
	}
	r.Enabled = enabled == 1
	return &r, nil
}

// ListRoutes lists routes for one provider (empty = all), ordered by priority.
func (s *Store) ListRoutes(ctx context.Context, providerID string) ([]Route, error) {
	q := "SELECT route_id, provider_id, model, COALESCE(alias, ''), priority, enabled, version FROM model_routes"
	args := []any{}
	if providerID != "" {
		q += " WHERE provider_id = ?"
		args = append(args, providerID)
	}
	q += " ORDER BY priority, route_id"
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("config: list routes: %w", err)
	}
	defer rows.Close()
	var out []Route
	for rows.Next() {
		var r Route
		var enabled int
		if err := rows.Scan(&r.ID, &r.ProviderID, &r.Model, &r.Alias, &r.Priority, &enabled, &r.Version); err != nil {
			return nil, err
		}
		r.Enabled = enabled == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpsertGrant creates or updates a grant (subject + route).
func (s *Store) UpsertGrant(ctx context.Context, g Grant) (*Grant, error) {
	if g.ID == "" || g.SubjectType == "" || g.SubjectID == "" || g.RouteID == "" {
		return nil, fmt.Errorf("config: grant id, subject and route are required")
	}
	now := s.now()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO model_grants (grant_id, subject_type, subject_id, route_id, enabled, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 1, ?, ?) ON DUPLICATE KEY UPDATE subject_type = VALUES(subject_type), subject_id = VALUES(subject_id), route_id = VALUES(route_id), enabled = VALUES(enabled), version = version + 1, updated_at = VALUES(updated_at)",
		g.ID, g.SubjectType, g.SubjectID, g.RouteID, boolInt(g.Enabled), now, now); err != nil {
		return nil, fmt.Errorf("config: upsert grant %q: %w", g.ID, err)
	}
	var enabled int
	if err := s.DB.QueryRowContext(ctx, "SELECT grant_id, subject_type, subject_id, route_id, enabled, version FROM model_grants WHERE grant_id = ?", g.ID).
		Scan(&g.ID, &g.SubjectType, &g.SubjectID, &g.RouteID, &enabled, &g.Version); err != nil {
		return nil, fmt.Errorf("config: get grant %q: %w", g.ID, err)
	}
	g.Enabled = enabled == 1
	return &g, nil
}

// ListGrants lists grants, optionally filtered by subject.
func (s *Store) ListGrants(ctx context.Context, subjectType, subjectID string) ([]Grant, error) {
	q := "SELECT grant_id, subject_type, subject_id, route_id, enabled, version FROM model_grants WHERE 1=1"
	args := []any{}
	if subjectType != "" {
		q += " AND subject_type = ?"
		args = append(args, subjectType)
	}
	if subjectID != "" {
		q += " AND subject_id = ?"
		args = append(args, subjectID)
	}
	q += " ORDER BY grant_id"
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("config: list grants: %w", err)
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var enabled int
		if err := rows.Scan(&g.ID, &g.SubjectType, &g.SubjectID, &g.RouteID, &enabled, &g.Version); err != nil {
			return nil, err
		}
		g.Enabled = enabled == 1
		out = append(out, g)
	}
	return out, rows.Err()
}

// UpsertMCPServer creates or updates an MCP server registration.
func (s *Store) UpsertMCPServer(ctx context.Context, m MCPServer) (*MCPServer, error) {
	if m.ID == "" || m.Name == "" || m.Endpoint == "" {
		return nil, fmt.Errorf("config: mcp server id, name and endpoint are required")
	}
	if m.Transport == "" {
		m.Transport = "http"
	}
	now := s.now()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO mcp_servers (server_id, name, endpoint, transport, enabled, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 1, ?, ?) ON DUPLICATE KEY UPDATE name = VALUES(name), endpoint = VALUES(endpoint), transport = VALUES(transport), enabled = VALUES(enabled), version = version + 1, updated_at = VALUES(updated_at)",
		m.ID, m.Name, m.Endpoint, m.Transport, boolInt(m.Enabled), now, now); err != nil {
		return nil, fmt.Errorf("config: upsert mcp server %q: %w", m.ID, err)
	}
	var enabled int
	if err := s.DB.QueryRowContext(ctx, "SELECT server_id, name, endpoint, transport, enabled, version FROM mcp_servers WHERE server_id = ?", m.ID).
		Scan(&m.ID, &m.Name, &m.Endpoint, &m.Transport, &enabled, &m.Version); err != nil {
		return nil, fmt.Errorf("config: get mcp server %q: %w", m.ID, err)
	}
	m.Enabled = enabled == 1
	return &m, nil
}

// ListMCPServers lists MCP servers ordered by name.
func (s *Store) ListMCPServers(ctx context.Context) ([]MCPServer, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT server_id, name, endpoint, transport, enabled, version FROM mcp_servers ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("config: list mcp servers: %w", err)
	}
	defer rows.Close()
	var out []MCPServer
	for rows.Next() {
		var m MCPServer
		var enabled int
		if err := rows.Scan(&m.ID, &m.Name, &m.Endpoint, &m.Transport, &enabled, &m.Version); err != nil {
			return nil, err
		}
		m.Enabled = enabled == 1
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpsertModulePin sets the enabled version/channel for one module.
func (s *Store) UpsertModulePin(ctx context.Context, p ModulePin) (*ModulePin, error) {
	if p.Module == "" || p.Version == "" {
		return nil, fmt.Errorf("config: module and version are required")
	}
	if p.Channel == "" {
		p.Channel = "stable"
	}
	now := s.now()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO module_pins (module, version, channel, enabled, updated_at) VALUES (?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE version = VALUES(version), channel = VALUES(channel), enabled = VALUES(enabled), updated_at = VALUES(updated_at)",
		p.Module, p.Version, p.Channel, boolInt(p.Enabled), now); err != nil {
		return nil, fmt.Errorf("config: upsert module pin %q: %w", p.Module, err)
	}
	return &p, nil
}

// ListModulePins lists all module pins.
func (s *Store) ListModulePins(ctx context.Context) ([]ModulePin, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT module, version, channel, enabled FROM module_pins ORDER BY module")
	if err != nil {
		return nil, fmt.Errorf("config: list module pins: %w", err)
	}
	defer rows.Close()
	var out []ModulePin
	for rows.Next() {
		var p ModulePin
		var enabled int
		if err := rows.Scan(&p.Module, &p.Version, &p.Channel, &enabled); err != nil {
			return nil, err
		}
		p.Enabled = enabled == 1
		out = append(out, p)
	}
	return out, rows.Err()
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
