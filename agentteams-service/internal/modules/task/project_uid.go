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
// work.project_aliases for the target (owner_scope, owner_team_key) namespace.
// An explicit non-ULID uid that already resolves through the alias table is
// accepted on create for legacy callers; anything else is rejected with a
// typed 400. The lookup is pinned to the target scope: a legacy key owned by
// another scope must not authorize a create in this one.
func (s *Store) projectAliasExists(ctx context.Context, aliasKey, ownerScope, ownerTeamKey string) (bool, error) {
	// The target namespace is an explicit scope: pin the alias lookup there
	// so a legacy key from another scope can never authorize this create.
	scope := s.resolveProjectScopeFilter(ctx, ProjectRefScope{Exact: &ProjectScope{OwnerScope: ownerScope, TeamUID: ownerTeamKey}})
	uids, err := s.projectRefUIDs(ctx, "project_aliases", "alias_key", aliasKey, scope)
	if err != nil {
		return false, err
	}
	return len(uids) > 0, nil
}

// ResolveProjectUID resolves a project reference to the canonical project_uid.
// The accepted forms are the uid itself, the project key (legacy addressing of
// projects created before the ULID contract), and a work.project_aliases alias
// (old id -> new uid, written by the legacy corpus importer / future re-key).
//
// Resolution order is uid, then key, then alias. The uid is a global identity;
// key and alias are owner-scoped namespaces, so those two lookups are limited
// to the caller/target scope (see ProjectRefScope). A key or alias that matches
// more than one project in that scope returns ErrProjectAmbiguous instead of
// silently resolving to the first row. An unknown reference returns
// ErrProjectNotFound.
func (s *Store) ResolveProjectUID(ctx context.Context, ref string, scope ProjectRefScope) (string, error) {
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
	f := s.resolveProjectScopeFilter(ctx, scope)
	keyUIDs, kerr := s.projectRefUIDs(ctx, "projects", "project_key", ref, f)
	if kerr != nil {
		return "", fmt.Errorf("task: resolve project ref %q: %w", ref, kerr)
	}
	if len(keyUIDs) > 1 {
		return "", projectAmbiguousError(ref, len(keyUIDs))
	}
	if len(keyUIDs) == 1 {
		return keyUIDs[0], nil
	}
	aliasUIDs, aerr := s.projectRefUIDs(ctx, "project_aliases", "alias_key", ref, f)
	if aerr != nil {
		return "", fmt.Errorf("task: resolve project ref %q: %w", ref, aerr)
	}
	aliasUIDs = dedupeProjectUIDs(aliasUIDs)
	if len(aliasUIDs) > 1 {
		return "", projectAmbiguousError(ref, len(aliasUIDs))
	}
	if len(aliasUIDs) == 1 {
		// The alias row was matched in scope; the target project row must
		// still belong to that namespace (a legacy/manual alias row may
		// point across scopes, which would let a key address another
		// team's project). Validate, fail closed.
		targetScope, serr := s.projectScopeOf(ctx, aliasUIDs[0])
		if serr != nil {
			if errors.Is(serr, ErrProjectNotFound) {
				return "", ErrProjectNotFound
			}
			return "", fmt.Errorf("task: resolve project ref %q (alias target): %w", ref, serr)
		}
		if !f.allows(targetScope.OwnerScope, targetScope.TeamUID) {
			return "", ErrProjectNotFound
		}
		return aliasUIDs[0], nil
	}
	return "", ErrProjectNotFound
}
