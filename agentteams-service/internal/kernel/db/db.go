// Package db opens the res / ops MySQL pools (MySQL 8 / seekdb 5.7).
//
// res, ops and optional mem are separate schemas with separate DSNs: migration
// SQL uses unqualified table names against the connection's default database,
// so each schema gets its own pool.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Pool and probe parameters (kernel-wide defaults).
const (
	MaxOpenConns    = 32
	MaxIdleConns    = 8
	ConnMaxLifetime = 30 * time.Minute
	PingTimeout     = 5 * time.Second
)

// Pools holds one *sql.DB per schema. Work and Cfg are optional: nil when
// the task/config module is disabled.
type Pools struct {
	Res  *sql.DB
	Ops  *sql.DB
	Work *sql.DB
	Cfg  *sql.DB
	Mem  *sql.DB
	Sess *sql.DB
}

// Open opens one schema pool: validate the DSN, apply pool parameters, then
// PingContext bounded by PingTimeout.
func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	dsn = normalizeDSN(dsn)
	if _, err := mysql.ParseDSN(dsn); err != nil {
		return nil, fmt.Errorf("invalid MySQL DSN: %w", err)
	}
	p, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	p.SetMaxOpenConns(MaxOpenConns)
	p.SetMaxIdleConns(MaxIdleConns)
	p.SetConnMaxLifetime(ConnMaxLifetime)
	pctx, cancel := context.WithTimeout(ctx, PingTimeout)
	defer cancel()
	if err := p.PingContext(pctx); err != nil {
		p.Close()
		return nil, fmt.Errorf("ping mysql: %w", err)
	}
	return p, nil
}

// OpenAll opens the schema pools. Work and Cfg are opened only when their
// DSN is set; a failure closes everything opened so far.
// SchemaOf extracts the schema (database) name from a MySQL/OceanBase DSN
// of the form "user:pass@tcp(host:port)/dbname?params". The query part is
// stripped first so parameterized DSNs parse correctly, and the last "/"
// wins so unix-socket DSNs ("user:pass@unix(/sock)/ops?...") still resolve
// to the schema, not the socket path. It fails on a DSN without a database
// segment so misconfiguration surfaces at boot instead of misdirecting
// ops-schema writes at runtime.
func SchemaOf(dsn string) (string, error) {
	s := dsn
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[:i]
	}
	i := strings.LastIndexByte(s, '/')
	if i < 0 || i == len(s)-1 {
		return "", fmt.Errorf("db: no schema in DSN %q", dsn)
	}
	return s[i+1:], nil
}

func OpenAll(ctx context.Context, resDSN, opsDSN, workDSN, cfgDSN string) (*Pools, error) {
	return OpenAllWithMem(ctx, resDSN, opsDSN, workDSN, cfgDSN, "")
}

// OpenAllWithMem also opens the optional mem schema (PowerContext anchor
// registry) when memDSN is set.
func OpenAllWithMem(ctx context.Context, resDSN, opsDSN, workDSN, cfgDSN, memDSN string) (*Pools, error) {
	return OpenAllWithSess(ctx, resDSN, opsDSN, workDSN, cfgDSN, memDSN, "")
}

// OpenAllWithSess opens every optional schema pool, including the session
// module's sess schema when sessDSN is set.
func OpenAllWithSess(ctx context.Context, resDSN, opsDSN, workDSN, cfgDSN, memDSN, sessDSN string) (*Pools, error) {
	res, err := Open(ctx, resDSN)
	if err != nil {
		return nil, fmt.Errorf("res: %w", err)
	}
	pools := &Pools{Res: res}
	closeAll := func() {
		_ = pools.Close()
	}
	if pools.Ops, err = Open(ctx, opsDSN); err != nil {
		closeAll()
		return nil, fmt.Errorf("ops: %w", err)
	}
	if workDSN != "" {
		if pools.Work, err = Open(ctx, workDSN); err != nil {
			closeAll()
			return nil, fmt.Errorf("work: %w", err)
		}
	}
	if cfgDSN != "" {
		if pools.Cfg, err = Open(ctx, cfgDSN); err != nil {
			closeAll()
			return nil, fmt.Errorf("cfg: %w", err)
		}
	}
	if memDSN != "" {
		if pools.Mem, err = Open(ctx, memDSN); err != nil {
			closeAll()
			return nil, fmt.Errorf("mem: %w", err)
		}
	}
	if sessDSN != "" {
		if pools.Sess, err = Open(ctx, sessDSN); err != nil {
			closeAll()
			return nil, fmt.Errorf("sess: %w", err)
		}
	}
	return pools, nil
}

// Health pings both pools. Any failing pool makes the service unhealthy;
// errors are merged.
func (ps *Pools) Health(ctx context.Context) error {
	var errs []error
	if ps.Res != nil {
		if err := ps.Res.PingContext(ctx); err != nil {
			errs = append(errs, fmt.Errorf("res: %w", err))
		}
	}
	if ps.Ops != nil {
		if err := ps.Ops.PingContext(ctx); err != nil {
			errs = append(errs, fmt.Errorf("ops: %w", err))
		}
	}
	if ps.Work != nil {
		if err := ps.Work.PingContext(ctx); err != nil {
			errs = append(errs, fmt.Errorf("work: %w", err))
		}
	}
	if ps.Cfg != nil {
		if err := ps.Cfg.PingContext(ctx); err != nil {
			errs = append(errs, fmt.Errorf("cfg: %w", err))
		}
	}
	if ps.Sess != nil {
		if err := ps.Sess.PingContext(ctx); err != nil {
			errs = append(errs, fmt.Errorf("sess: %w", err))
		}
	}
	return errors.Join(errs...)
}

// Close closes both pools, merging any errors.
func (ps *Pools) Close() error {
	var errs []error
	if ps.Res != nil {
		errs = append(errs, ps.Res.Close())
	}
	if ps.Ops != nil {
		errs = append(errs, ps.Ops.Close())
	}
	if ps.Work != nil {
		errs = append(errs, ps.Work.Close())
	}
	if ps.Cfg != nil {
		errs = append(errs, ps.Cfg.Close())
	}
	if ps.Sess != nil {
		errs = append(errs, ps.Sess.Close())
	}
	return errors.Join(errs...)
}

// normalizeDSN ensures parseTime=true (DATETIME(6) round-trips as
// time.Time) and loc=UTC; a no-op when the DSN already carries them.
func normalizeDSN(dsn string) string {
	if !strings.Contains(dsn, "parseTime=") {
		if strings.Contains(dsn, "?") {
			dsn += "&parseTime=true"
		} else {
			dsn += "?parseTime=true"
		}
	}
	if !strings.Contains(dsn, "loc=") {
		dsn += "&loc=UTC"
	}
	return dsn
}
