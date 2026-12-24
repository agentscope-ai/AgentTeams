package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Project identities are 26-character Crockford base32 ULIDs (the same
// format NewID generates and MFGraph's ValidTenantID accepts). The projects
// and every project_uid reference column are already CHAR(26); issuing a
// non-ULID new id created rows that could never be used as an MFGraph
// project_id and could not be re-keyed without a full reference sweep.
const projectULIDLength = 26

// IsProjectULID reports whether s is a 26-character Crockford base32 ULID
// that is not all zeros. New projects must use this format.
func IsProjectULID(s string) bool {
	if len(s) != projectULIDLength {
		return false
	}
	nonZero := false
	for _, r := range s {
		if !strings.ContainsRune(crockford, r) {
			return false
		}
		if r != '0' {
			nonZero = true
		}
	}
	return nonZero
}

// allowLegacyProjectUID reports whether the transition window permits an
// explicit non-ULID project_uid on create. It is false by default: set
// AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID=true only while a legacy controller or
// importer still mints its own project ids. New builds and the TeamHarness
// path must not rely on it.
func allowLegacyProjectUID() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// projectAliasExists reports whether aliasKey is already registered in
// work.project_aliases. An explicit non-ULID uid that already resolves through
// the alias table is accepted on create for legacy callers; anything else is
// rejected with a typed 400.
func (s *Store) projectAliasExists(ctx context.Context, aliasKey string) (bool, error) {
	var uid string
	err := s.DB.QueryRowContext(ctx, "SELECT project_uid FROM project_aliases WHERE alias_key = ?", aliasKey).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ResolveProjectUID resolves a project reference to the canonical project_uid.
// The accepted forms are the uid itself, the project key (legacy addressing of
// projects created before the ULID contract), and a work.project_aliases alias
// (old id -> new uid, written by the legacy corpus importer / future re-key).
//
// Resolution order is uid, then key, then alias: the first two are the
// pre-existing addressing forms and keep every current caller working; the
// alias lookup is the additive path for refs that no longer match a row.
// An unknown reference returns ErrProjectNotFound.
func (s *Store) ResolveProjectUID(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ErrProjectNotFound
	}
	var uid string
	err := s.DB.QueryRowContext(ctx, "SELECT project_uid FROM projects WHERE project_uid = ?", ref).Scan(&uid)
	if err == nil {
		return uid, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("task: resolve project ref %q: %w", ref, err)
	}
	err = s.DB.QueryRowContext(ctx, "SELECT project_uid FROM projects WHERE project_key = ? LIMIT 1", ref).Scan(&uid)
	if err == nil {
		return uid, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("task: resolve project ref %q: %w", ref, err)
	}
	err = s.DB.QueryRowContext(ctx, "SELECT project_uid FROM project_aliases WHERE alias_key = ?", ref).Scan(&uid)
	if err == nil {
		return uid, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("task: resolve project ref %q: %w", ref, err)
	}
	return "", ErrProjectNotFound
}
