// Package mfgraph wires the MFGraph module (MFGraph M1.0a) into the kernel:
// deployment environment, supervised process lifecycle, readiness monitoring
// and the internal proxy prefix. All names/values here come from the module
// contract in the MFGraph M1.0a module memo (§2 deploy/config, §4.7 stalled
// outbox).
package mfgraph

import (
	"fmt"
	"sort"
	"strings"

	mysql "github.com/go-sql-driver/mysql"
)

const (
	// ModuleID is the module's fixed id and kernel directory name.
	ModuleID = "mfgraph"
	// DefaultDataDir is the module's local storage directory (the deployment
	// mounts a persistent volume here).
	DefaultDataDir = "/data/mfgraph"
	// DefaultTenantID is the fixed single-tenant ULID assigned by the
	// platform (MFGraph memo §2.2: fixed per deployment, never per request).
	DefaultTenantID = "01M7MT9K23WZC95EECHGDBSYH7"
	// EnvModuleID..EnvOpsDSN are the deployment env names the module reads
	// (memo §2.2). Secrets are never logged.
	EnvModuleID      = "MODULE_ID"
	EnvModuleSocket  = "MODULE_SOCKET"
	EnvInternalToken = "MODULE_INTERNAL_TOKEN"
	EnvDSN           = "MFGRAPH_DSN"
	EnvOpsDSN        = "MFGRAPH_OPS_DSN"
	EnvDataDir       = "MFGRAPH_DATA_DIR"
	EnvTenantID      = "MFGRAPH_TENANT_ID"
)

// Config is one deployment's MFGraph module configuration. It is built from
// the service config once at boot and shared by the migration command, the
// supervised process and the kernel proxy (so migration and serve cannot
// drift).
type Config struct {
	// DSN is the mfgraph schema DSN (go-sql-driver format). Required.
	DSN string
	// OpsDSN is the connection the module's forwarder writes
	// ops.module_outbox with; empty means "reuse DSN".
	OpsDSN string
	// DataDir is the module's local storage directory. Required.
	DataDir string
	// TenantID is the fixed tenant ULID. Required.
	TenantID string
	// Socket is the absolute UDS path the kernel passes as --socket and
	// MODULE_SOCKET. Required.
	Socket string
	// InternalToken is the per-boot module token the proxy injects as
	// X-Atf-Internal-Token. Required (never logged).
	InternalToken string
	// OutboxTable optionally overrides the module's host outbox table
	// (default: etc/module.env's ops.module_outbox). It exists for isolated
	// test deployments; production uses the bundle's static value.
	OutboxTable string
}

// ProcessEnv returns the deployment env for the supervised "serve" process.
// The MFGraph module reads these (memo §2.2); static values come from the
// bundle's etc/module.env. Secrets are only ever placed here, not logged.
func (c Config) ProcessEnv() []string {
	env := []string{
		EnvModuleID + "=" + ModuleID,
		EnvModuleSocket + "=" + c.Socket,
		EnvInternalToken + "=" + c.InternalToken,
		EnvDSN + "=" + c.DSN,
		EnvDataDir + "=" + c.DataDir,
		EnvTenantID + "=" + c.TenantID,
	}
	if c.OpsDSN != "" {
		env = append(env, EnvOpsDSN+"="+c.OpsDSN)
	}
	if c.OutboxTable != "" {
		env = append(env, "MFGRAPH_OUTBOX_TABLE="+c.OutboxTable)
	}
	return env
}

// MigrationEnv returns the env for the module's migrate subcommand. MFGraph
// needs only MFGRAPH_DSN (mode and trusted headers come from etc/module.env);
// MODULE_ID is included for the module's own id check. It deliberately does
// not carry the internal token, tenant, data dir or socket.
func (c Config) MigrationEnv() []string {
	return []string{
		EnvModuleID + "=" + ModuleID,
		EnvDSN + "=" + c.DSN,
	}
}

// Validate checks the deployment values the kernel can validate before it
// starts the module (the module re-validates everything itself). Error
// messages name variables, never values.
func (c Config) Validate() error {
	var missing []string
	if strings.TrimSpace(c.DSN) == "" {
		missing = append(missing, EnvDSN)
	}
	if strings.TrimSpace(c.DataDir) == "" {
		missing = append(missing, EnvDataDir)
	}
	if strings.TrimSpace(c.TenantID) == "" {
		missing = append(missing, EnvTenantID)
	}
	if strings.TrimSpace(c.Socket) == "" {
		missing = append(missing, EnvModuleSocket)
	}
	if strings.TrimSpace(c.InternalToken) == "" {
		missing = append(missing, EnvInternalToken)
	}
	if len(missing) > 0 {
		return fmt.Errorf("mfgraph: missing module configuration: %s", strings.Join(missing, ", "))
	}
	if !strings.HasPrefix(c.Socket, "/") {
		return fmt.Errorf("mfgraph: %s must be an absolute socket path", EnvModuleSocket)
	}
	if !ValidTenantID(c.TenantID) {
		return fmt.Errorf("mfgraph: %s is not a valid non-zero ULID", EnvTenantID)
	}
	if c.OpsDSN != "" {
		if err := CheckOpsDSNCharset(c.OpsDSN); err != nil {
			return err
		}
	}
	if c.OutboxTable != "" {
		if !validOutboxTable(c.OutboxTable) {
			return fmt.Errorf("mfgraph: outbox table %q must be schema.table", c.OutboxTable)
		}
	}
	return nil
}

// validOutboxTable accepts schema.table identifiers (letters, digits,
// underscore) so the override cannot become an injection or a bare table in
// another schema.
func validOutboxTable(table string) bool {
	parts := strings.Split(table, ".")
	if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, r := range p {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			default:
				return false
			}
		}
	}
	return true
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// ValidTenantID reports whether id is a 26-character Crockford-base32 ULID
// that is not all zeros (the module refuses zero tenants and tenant values
// become storage paths, so a typo must fail here, not orphan data later).
func ValidTenantID(id string) bool {
	if len(id) != 26 {
		return false
	}
	nonZero := false
	for _, r := range id {
		if !strings.ContainsRune(crockford, r) {
			return false
		}
		if r != '0' {
			nonZero = true
		}
	}
	return nonZero
}

// CheckOpsDSNCharset rejects an OPS DSN whose character set is not utf8mb4.
// The module fixes its forwarder connection to utf8mb4 and refuses to start
// when the DSN names another charset/collation (memo §2.2); pre-checking here
// turns that into a clear kernel-side configuration error instead of a child
// process exit. A DSN without charset is valid (the module adds utf8mb4).
func CheckOpsDSNCharset(dsn string) error {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return fmt.Errorf("mfgraph: %s is not a valid DSN", EnvOpsDSN)
	}
	if charset := cfg.Params["charset"]; charset != "" && charset != "utf8mb4" {
		return fmt.Errorf("mfgraph: %s charset must be utf8mb4 (omit it or set utf8mb4)", EnvOpsDSN)
	}
	if cfg.Collation != "" && !strings.HasPrefix(strings.ToLower(cfg.Collation), "utf8mb4") {
		return fmt.Errorf("mfgraph: %s collation must be utf8mb4 (omit it)", EnvOpsDSN)
	}
	keys := make([]string, 0, len(cfg.Params))
	for k := range cfg.Params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "character_set_") || strings.HasPrefix(lk, "collation_") {
			return fmt.Errorf("mfgraph: %s must not set session variable %s", EnvOpsDSN, k)
		}
	}
	return nil
}

// MigrationEnvFunc adapts Config to module.Manager.Env: only MFGraph's own
// migrations get the MFGRAPH_DSN env.
func MigrationEnvFunc(c Config) func(module string) []string {
	return func(id string) []string {
		if id != ModuleID {
			return nil
		}
		return c.MigrationEnv()
	}
}
