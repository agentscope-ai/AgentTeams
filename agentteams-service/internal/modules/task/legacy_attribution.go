package task

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
)

// Legacy requester vocabulary from 13/28 §4.1. "principal" is an internal
// marker meaning "look the name up in the registry before deciding"; the
// persisted owner_type is always one of the final values below (or NULL when
// the requester is absent).
const (
	legacyRequesterPrincipal = "principal"
	legacyRequesterHuman     = "human"
	legacyRequesterAgent     = "agent"
	legacyRequesterRoom      = "room"
	legacyRequesterChannel   = "channel"
	legacyRequesterUnknown   = "unknown"
)

// legacyRequester is the normalized form of one legacy project requester
// (13/28 §4.1). Raw keeps the original value for metadata_json.
type legacyRequester struct {
	Raw  string
	Type string
	ID   string
}

var legacyRequesterToken = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// normalizeLegacyRequester applies the 13/28 §4.1 shape rules. Names that
// need the human/agent registry stay marked "principal" until
// resolveLegacyRequester consults the resources projection.
func normalizeLegacyRequester(raw string) legacyRequester {
	req := legacyRequester{Raw: raw}
	s := strings.TrimSpace(raw)
	if s == "" {
		return req
	}
	for _, prefix := range []string{"matrix:", "room:"} {
		if strings.HasPrefix(strings.ToLower(s), prefix) {
			s = strings.TrimSpace(s[len(prefix):])
			break
		}
	}
	switch {
	case strings.HasPrefix(s, "@") && strings.Contains(s, ":"):
		local := strings.TrimPrefix(s, "@")
		if i := strings.IndexByte(local, ':'); i >= 0 {
			local = local[:i]
		}
		if local != "" {
			req.Type, req.ID = legacyRequesterPrincipal, clampProjectKey(local)
			return req
		}
	case strings.HasPrefix(s, "!") && strings.Contains(s, ":"):
		req.Type, req.ID = legacyRequesterRoom, s
		return req
	case strings.HasPrefix(strings.ToLower(s), "qq:"):
		req.Type, req.ID = legacyRequesterChannel, s
		return req
	case legacyRequesterToken.MatchString(s):
		// The real corpus has bare names ("manager", "luo"); resolving other
		// bare names through the registry lets a confirmed Human become an
		// owner without ever guessing an agent into that role.
		req.Type, req.ID = legacyRequesterPrincipal, s
		return req
	}
	req.Type, req.ID = legacyRequesterUnknown, s
	return req
}

// resolveLegacyRequester turns a shape-normalized requester into the
// persisted owner_type/owner_id pair. Only a Human present in res.humans
// becomes "human" (D61: an agent/manager/room/channel/unknown string must
// never be fabricated into an owner). The lookup is the service-side
// projection of the Controller Human CR; without it the value stays
// "unknown" and project-acl-migrate reports needs_owner.
func (s *Store) resolveLegacyRequester(ctx context.Context, raw string) legacyRequester {
	req := normalizeLegacyRequester(raw)
	if req.Type != legacyRequesterPrincipal {
		return req
	}
	req.Type = legacyRequesterUnknown
	if s.Res == nil || strings.TrimSpace(req.ID) == "" {
		return req
	}
	var humanUID, username string
	err := s.Res.QueryRowContext(ctx,
		`SELECT h.human_uid, h.username FROM humans h LEFT JOIN human_deletions d ON d.human_uid = h.human_uid
		  WHERE d.human_uid IS NULL AND (h.username = ? OR h.human_uid = ?) LIMIT 1`,
		req.ID, req.ID).Scan(&humanUID, &username)
	if err == nil {
		// project_members.principal_uid is the 26-char Human UID and the ACL
		// backfill copies this value verbatim, so prefer the stable id over
		// the display username (the raw requester stays in metadata).
		req.Type, req.ID = legacyRequesterHuman, clampProjectKey(strings.TrimSpace(humanUID))
		if strings.TrimSpace(humanUID) == "" {
			req.ID = clampProjectKey(strings.TrimSpace(username))
		}
		return req
	}
	if !errors.Is(err, sql.ErrNoRows) {
		// An unavailable registry must not abort an import: leaving the
		// requester unresolved keeps needs_owner truthful.
		return req
	}
	var worker string
	if err := s.Res.QueryRowContext(ctx,
		`SELECT name FROM workers WHERE name = ? OR worker_name = ? LIMIT 1`,
		req.ID, req.ID).Scan(&worker); err == nil {
		req.Type = legacyRequesterAgent
	}
	return req
}

// legacyCreatedBy maps the legacy project `source` to the created_by actor
// (13/28 §4.2/§7.1; default agent/manager). The value is attribution only:
// the Human owner comes from the normalized requester above.
func legacyCreatedBy(raw string) (string, string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "agent", "manager"
	}
	switch lower := strings.ToLower(s); {
	case strings.HasPrefix(lower, "manager"):
		return "agent", "manager"
	case lower == "matrix":
		return "agent", "matrix"
	case lower == "qq":
		return "agent", "qq"
	default:
		return "agent", clampProjectKey(s)
	}
}

// legacyProjectAttribution is the project-row attribution derived from one
// legacy meta document.
type legacyProjectAttribution struct {
	OwnerType     string
	OwnerID       string
	CreatedByType string
	CreatedByID   string
}

func (s *Store) legacyProjectAttribution(ctx context.Context, legacy map[string]any) legacyProjectAttribution {
	var attr legacyProjectAttribution
	if raw := metaString(legacy, "requester"); strings.TrimSpace(raw) != "" {
		req := s.resolveLegacyRequester(ctx, raw)
		attr.OwnerType, attr.OwnerID = req.Type, clampProjectKey(req.ID)
	}
	attr.CreatedByType, attr.CreatedByID = legacyCreatedBy(metaString(legacy, "source"))
	return attr
}
