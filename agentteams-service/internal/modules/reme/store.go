// Package reme is the platform-side per-agent ReMe service manager
// (1412-02: agent-private memory = ReMe workspace; human/team = PowerContext).
//
// One ReMe process per agent is supervised inside the service (ReMe serves
// plain TCP HTTP, not the kernel supervisor's UDS-only module protocol, so
// the process loop here mirrors supervisor semantics: spawn, HTTP health
// probe, bounded crash restart, graceful stop).
//
// The ops-schema reme_agent_config table (migrations/ops 0039) is the durable
// source of the per-agent endpoint/token wiring; the controller replays it on
// worker (re)creation so a rebuilt worker regains its ReMe wiring without
// manual re-injection.
package reme

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Status values persisted in reme_agent_config.status.
const (
	StatusProvisioned = "provisioned" // row exists, process not started
	StatusRunning     = "running"     // ReMe process supervised and healthy
	StatusStopped     = "stopped"     // process stopped cleanly, workspace kept
	StatusReclaimed   = "reclaimed"   // idle-reclaimed, workspace kept on volume
	StatusDegraded    = "degraded"    // process failed (crash loop / probe)
)

// AgentConfig is one reme_agent_config row: the durable per-agent ReMe wiring.
type AgentConfig struct {
	AgentID      string
	WorkspaceDir string
	Endpoint     string // worker-visible endpoint (service proxy form)
	ReMePort     int    // container-internal 127.0.0.1 port
	APIToken     string // per-agent REME_API_TOKEN; never logged
	Status       string
	LastActiveAt *time.Time
	S3Generation int64
	S3PullGen    int64
	Version      int64
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Store is the reme_agent_config contract.
type Store interface {
	Get(ctx context.Context, agentID string) (*AgentConfig, error)
	Put(ctx context.Context, cfg *AgentConfig) error
	List(ctx context.Context) ([]*AgentConfig, error)

	// MarkActive records the last observed request time (idle-reclaim input).
	// It bumps nothing else and is safe to call per request.
	MarkActive(ctx context.Context, agentID string, at time.Time) error

	// SetStatus is a CAS update on status: expectedVersion must match the
	// current row version, otherwise ErrCAS is returned and no write happens.
	SetStatus(ctx context.Context, agentID, status string, expectedVersion int64) (int64, error)

	// BumpGeneration records one successful workspace→object-store sync round
	// (s3_generation += 1). It leaves status/version untouched.
	BumpGeneration(ctx context.Context, agentID string) error

	// SetPullGeneration records the s3_generation a workspace hydration
	// restored from (s3_pull_gen). It leaves status/version untouched.
	SetPullGeneration(ctx context.Context, agentID string, generation int64) error
}

// ErrNotFound reports a missing reme_agent_config row.
var ErrNotFound = errors.New("reme: agent not provisioned")

// ErrCAS reports a compare-and-swap status update on a stale version.
var ErrCAS = errors.New("reme: stale version (cas conflict)")

// MySQL implements Store on the service ops pool (unqualified table names
// against the connection's default schema); migrations/ops 0039 owns the DDL.
type MySQL struct {
	DB  *sql.DB
	Now func() time.Time
}

// NewMySQL returns a Store over the ops schema pool.
func NewMySQL(db *sql.DB) *MySQL { return &MySQL{DB: db} }

var _ Store = (*MySQL)(nil)

func (s *MySQL) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

const configColumns = `agent_id, workspace_dir, endpoint, reme_port, api_token, status, last_active_at, s3_generation, s3_pull_gen, version, created_at, updated_at`

func (s *MySQL) Get(ctx context.Context, agentID string) (*AgentConfig, error) {
	row := s.DB.QueryRowContext(ctx,
		`SELECT `+configColumns+` FROM reme_agent_config WHERE agent_id = ?`, agentID)
	cfg := &AgentConfig{}
	err := row.Scan(&cfg.AgentID, &cfg.WorkspaceDir, &cfg.Endpoint, &cfg.ReMePort,
		&cfg.APIToken, &cfg.Status, &cfg.LastActiveAt, &cfg.S3Generation,
		&cfg.S3PullGen, &cfg.Version, &cfg.CreatedAt, &cfg.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reme: get %s: %w", agentID, err)
	}
	return cfg, nil
}

func (s *MySQL) Put(ctx context.Context, cfg *AgentConfig) error {
	now := s.now()
	if cfg.CreatedAt.IsZero() {
		cfg.CreatedAt = now
	}
	cfg.UpdatedAt = now
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	_, err := s.DB.ExecContext(ctx,
		`INSERT INTO reme_agent_config (`+configColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
		 ON DUPLICATE KEY UPDATE
			workspace_dir = VALUES(workspace_dir),
			endpoint = VALUES(endpoint),
			reme_port = VALUES(reme_port),
			api_token = VALUES(api_token),
			status = VALUES(status),
			s3_generation = VALUES(s3_generation),
			s3_pull_gen = VALUES(s3_pull_gen),
			version = version + 1,
			updated_at = VALUES(updated_at)`,
		cfg.AgentID, cfg.WorkspaceDir, cfg.Endpoint, cfg.ReMePort, cfg.APIToken,
		cfg.Status, cfg.LastActiveAt, cfg.S3Generation, cfg.S3PullGen,
		cfg.Version, cfg.CreatedAt, cfg.UpdatedAt)
	if err != nil {
		return fmt.Errorf("reme: put %s: %w", cfg.AgentID, err)
	}
	return nil
}

func (s *MySQL) List(ctx context.Context) ([]*AgentConfig, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+configColumns+` FROM reme_agent_config ORDER BY agent_id`)
	if err != nil {
		return nil, fmt.Errorf("reme: list: %w", err)
	}
	defer rows.Close()
	out := make([]*AgentConfig, 0, 8)
	for rows.Next() {
		cfg := &AgentConfig{}
		if err := rows.Scan(&cfg.AgentID, &cfg.WorkspaceDir, &cfg.Endpoint,
			&cfg.ReMePort, &cfg.APIToken, &cfg.Status, &cfg.LastActiveAt,
			&cfg.S3Generation, &cfg.S3PullGen, &cfg.Version, &cfg.CreatedAt,
			&cfg.UpdatedAt); err != nil {
			return nil, fmt.Errorf("reme: list scan: %w", err)
		}
		out = append(out, cfg)
	}
	return out, rows.Err()
}

func (s *MySQL) MarkActive(ctx context.Context, agentID string, at time.Time) error {
	if at.IsZero() {
		at = s.now()
	}
	_, err := s.DB.ExecContext(ctx,
		`UPDATE reme_agent_config SET last_active_at = ?, updated_at = ? WHERE agent_id = ?`,
		at, s.now(), agentID)
	if err != nil {
		return fmt.Errorf("reme: mark active %s: %w", agentID, err)
	}
	return nil
}

func (s *MySQL) BumpGeneration(ctx context.Context, agentID string) error {
	_, err := s.DB.ExecContext(ctx,
		`UPDATE reme_agent_config SET s3_generation = s3_generation + 1, updated_at = ? WHERE agent_id = ?`,
		s.now(), agentID)
	if err != nil {
		return fmt.Errorf("reme: bump generation %s: %w", agentID, err)
	}
	return nil
}

func (s *MySQL) SetPullGeneration(ctx context.Context, agentID string, generation int64) error {
	_, err := s.DB.ExecContext(ctx,
		`UPDATE reme_agent_config SET s3_pull_gen = ?, updated_at = ? WHERE agent_id = ?`,
		generation, s.now(), agentID)
	if err != nil {
		return fmt.Errorf("reme: set pull generation %s: %w", agentID, err)
	}
	return nil
}

func (s *MySQL) SetStatus(ctx context.Context, agentID, status string, expectedVersion int64) (int64, error) {
	res, err := s.DB.ExecContext(ctx,
		`UPDATE reme_agent_config SET status = ?, version = version + 1, updated_at = ?
		 WHERE agent_id = ? AND version = ?`,
		status, s.now(), agentID, expectedVersion)
	if err != nil {
		return 0, fmt.Errorf("reme: set status %s: %w", agentID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, ErrCAS
	}
	return expectedVersion + 1, nil
}
