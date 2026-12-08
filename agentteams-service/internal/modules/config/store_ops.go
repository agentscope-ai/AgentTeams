package config

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrNotFound marks a missing config row.
var ErrNotFound = errors.New("config: not found")

// RuntimeSurface is one per-runtime configuration document.
type RuntimeSurface struct {
	Runtime    string
	Name       string
	Definition json.RawMessage
	Version    int64
}

// UpsertRuntimeSurface creates or updates a runtime surface.
func (s *Store) UpsertRuntimeSurface(ctx context.Context, runtime, name string, definition []byte) (*RuntimeSurface, error) {
	if runtime == "" || name == "" || len(definition) == 0 {
		return nil, errors.New("config: runtime, name and definition are required")
	}
	now := s.now()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO runtime_surfaces (runtime, name, definition_json, version, updated_at) VALUES (?, ?, ?, 1, ?) ON DUPLICATE KEY UPDATE definition_json = VALUES(definition_json), version = version + 1, updated_at = VALUES(updated_at)",
		runtime, name, definition, now); err != nil {
		return nil, fmt.Errorf("config: upsert runtime surface: %w", err)
	}
	return s.GetRuntimeSurface(ctx, runtime, name)
}

// GetRuntimeSurface reads one surface.
func (s *Store) GetRuntimeSurface(ctx context.Context, runtime, name string) (*RuntimeSurface, error) {
	var out RuntimeSurface
	var def []byte
	err := s.DB.QueryRowContext(ctx, "SELECT runtime, name, definition_json, version FROM runtime_surfaces WHERE runtime = ? AND name = ?", runtime, name).
		Scan(&out.Runtime, &out.Name, &def, &out.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("config: get runtime surface: %w", err)
	}
	out.Definition = def
	return &out, nil
}

// ListRuntimeSurfaces lists surfaces (optionally by runtime).
func (s *Store) ListRuntimeSurfaces(ctx context.Context, runtime string) ([]RuntimeSurface, error) {
	q := "SELECT runtime, name, definition_json, version FROM runtime_surfaces"
	args := []any{}
	if runtime != "" {
		q += " WHERE runtime = ?"
		args = append(args, runtime)
	}
	q += " ORDER BY runtime, name"
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("config: list runtime surfaces: %w", err)
	}
	defer rows.Close()
	var out []RuntimeSurface
	for rows.Next() {
		var v RuntimeSurface
		var def []byte
		if err := rows.Scan(&v.Runtime, &v.Name, &def, &v.Version); err != nil {
			return nil, err
		}
		v.Definition = def
		out = append(out, v)
	}
	return out, rows.Err()
}

// RuntimeDefault is one default value.
type RuntimeDefault struct {
	Name    string
	Value   json.RawMessage
	Version int64
}

// UpsertRuntimeDefault creates or updates a default.
func (s *Store) UpsertRuntimeDefault(ctx context.Context, name string, value []byte) (*RuntimeDefault, error) {
	if name == "" || len(value) == 0 {
		return nil, errors.New("config: name and value are required")
	}
	now := s.now()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO runtime_defaults (name, value_json, version, updated_at) VALUES (?, ?, 1, ?) ON DUPLICATE KEY UPDATE value_json = VALUES(value_json), version = version + 1, updated_at = VALUES(updated_at)",
		name, value, now); err != nil {
		return nil, fmt.Errorf("config: upsert runtime default: %w", err)
	}
	var out RuntimeDefault
	var v []byte
	if err := s.DB.QueryRowContext(ctx, "SELECT name, value_json, version FROM runtime_defaults WHERE name = ?", name).Scan(&out.Name, &v, &out.Version); err != nil {
		return nil, err
	}
	out.Value = v
	return &out, nil
}

// ListRuntimeDefaults lists all defaults.
func (s *Store) ListRuntimeDefaults(ctx context.Context) ([]RuntimeDefault, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT name, value_json, version FROM runtime_defaults ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("config: list runtime defaults: %w", err)
	}
	defer rows.Close()
	var out []RuntimeDefault
	for rows.Next() {
		var v RuntimeDefault
		var raw []byte
		if err := rows.Scan(&v.Name, &raw, &v.Version); err != nil {
			return nil, err
		}
		v.Value = raw
		out = append(out, v)
	}
	return out, rows.Err()
}

// Policy is one quota/allowlist/approval policy.
type Policy struct {
	ID         string
	Kind       string
	Scope      string
	Definition json.RawMessage
	Version    int64
}

// UpsertPolicy creates or updates a policy.
func (s *Store) UpsertPolicy(ctx context.Context, id, kind, scope string, definition []byte) (*Policy, error) {
	if id == "" || kind == "" || len(definition) == 0 {
		return nil, errors.New("config: policy id, kind and definition are required")
	}
	now := s.now()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO policies (policy_id, kind, scope, definition_json, version, updated_at) VALUES (?, ?, ?, ?, 1, ?) ON DUPLICATE KEY UPDATE kind = VALUES(kind), scope = VALUES(scope), definition_json = VALUES(definition_json), version = version + 1, updated_at = VALUES(updated_at)",
		id, kind, scope, definition, now); err != nil {
		return nil, fmt.Errorf("config: upsert policy: %w", err)
	}
	var p Policy
	var def []byte
	if err := s.DB.QueryRowContext(ctx, "SELECT policy_id, kind, scope, definition_json, version FROM policies WHERE policy_id = ?", id).Scan(&p.ID, &p.Kind, &p.Scope, &def, &p.Version); err != nil {
		return nil, err
	}
	p.Definition = def
	return &p, nil
}

// ListPolicies lists policies (optional kind/scope filter).
func (s *Store) ListPolicies(ctx context.Context, kind, scope string) ([]Policy, error) {
	q := "SELECT policy_id, kind, scope, definition_json, version FROM policies WHERE 1=1"
	args := []any{}
	if kind != "" {
		q += " AND kind = ?"
		args = append(args, kind)
	}
	if scope != "" {
		q += " AND scope = ?"
		args = append(args, scope)
	}
	q += " ORDER BY policy_id"
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("config: list policies: %w", err)
	}
	defer rows.Close()
	var out []Policy
	for rows.Next() {
		var p Policy
		var def []byte
		if err := rows.Scan(&p.ID, &p.Kind, &p.Scope, &def, &p.Version); err != nil {
			return nil, err
		}
		p.Definition = def
		out = append(out, p)
	}
	return out, rows.Err()
}

// Channel is one channel policy.
type Channel struct {
	ID         string
	Kind       string
	Name       string
	Definition json.RawMessage
	Enabled    bool
	Version    int64
}

// UpsertChannel creates or updates a channel.
func (s *Store) UpsertChannel(ctx context.Context, id, kind, name string, definition []byte, enabled bool) (*Channel, error) {
	if id == "" || kind == "" || name == "" || len(definition) == 0 {
		return nil, errors.New("config: channel id, kind, name and definition are required")
	}
	now := s.now()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO channels (channel_id, kind, name, definition_json, enabled, version, updated_at) VALUES (?, ?, ?, ?, ?, 1, ?) ON DUPLICATE KEY UPDATE kind = VALUES(kind), name = VALUES(name), definition_json = VALUES(definition_json), enabled = VALUES(enabled), version = version + 1, updated_at = VALUES(updated_at)",
		id, kind, name, definition, boolInt(enabled), now); err != nil {
		return nil, fmt.Errorf("config: upsert channel: %w", err)
	}
	var c Channel
	var def []byte
	var en int
	if err := s.DB.QueryRowContext(ctx, "SELECT channel_id, kind, name, definition_json, enabled, version FROM channels WHERE channel_id = ?", id).Scan(&c.ID, &c.Kind, &c.Name, &def, &en, &c.Version); err != nil {
		return nil, err
	}
	c.Definition, c.Enabled = def, en == 1
	return &c, nil
}

// ListChannels lists channels.
func (s *Store) ListChannels(ctx context.Context, kind string) ([]Channel, error) {
	q := "SELECT channel_id, kind, name, definition_json, enabled, version FROM channels"
	args := []any{}
	if kind != "" {
		q += " WHERE kind = ?"
		args = append(args, kind)
	}
	q += " ORDER BY kind, name"
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("config: list channels: %w", err)
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		var c Channel
		var def []byte
		var en int
		if err := rows.Scan(&c.ID, &c.Kind, &c.Name, &def, &en, &c.Version); err != nil {
			return nil, err
		}
		c.Definition, c.Enabled = def, en == 1
		out = append(out, c)
	}
	return out, rows.Err()
}

// Feature is one feature flag.
type Feature struct {
	Name    string
	Enabled bool
	Value   json.RawMessage
	Version int64
}

// UpsertFeature creates or updates a feature flag.
func (s *Store) UpsertFeature(ctx context.Context, name string, enabled bool, value []byte, hasValue bool) (*Feature, error) {
	if name == "" {
		return nil, errors.New("config: feature name is required")
	}
	var v any
	if hasValue {
		v = string(value)
	} else {
		v = nil
	}
	now := s.now()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO features (name, enabled, value_json, version, updated_at) VALUES (?, ?, ?, 1, ?) ON DUPLICATE KEY UPDATE enabled = VALUES(enabled), value_json = VALUES(value_json), version = version + 1, updated_at = VALUES(updated_at)",
		name, boolInt(enabled), v, now); err != nil {
		return nil, fmt.Errorf("config: upsert feature: %w", err)
	}
	var f Feature
	var raw []byte
	var en int
	if err := s.DB.QueryRowContext(ctx, "SELECT name, enabled, value_json, version FROM features WHERE name = ?", name).Scan(&f.Name, &en, &raw, &f.Version); err != nil {
		return nil, err
	}
	f.Enabled, f.Value = en == 1, raw
	return &f, nil
}

// ListFeatures lists feature flags.
func (s *Store) ListFeatures(ctx context.Context) ([]Feature, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT name, enabled, value_json, version FROM features ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("config: list features: %w", err)
	}
	defer rows.Close()
	var out []Feature
	for rows.Next() {
		var f Feature
		var raw []byte
		var en int
		if err := rows.Scan(&f.Name, &en, &raw, &f.Version); err != nil {
			return nil, err
		}
		f.Enabled, f.Value = en == 1, raw
		out = append(out, f)
	}
	return out, rows.Err()
}
