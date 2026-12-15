package task

import (
	"context"
	"strings"
)

// normalizeTemplateScope keeps the workflow template scope vocabulary aligned
// with the design: global, team, project. An empty scope is global.
func normalizeTemplateScope(scope string) string {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", "global":
		return "global"
	case "team":
		return "team"
	case "project":
		return "project"
	default:
		return ""
	}
}

// templateTeamReadable reports whether the caller's verified team claim names
// ownerTeamUID (uid or slug alias). Team templates are readable by that
// team's members.
func (h *Handler) templateTeamReadable(ctx context.Context, c Caller, ownerTeamUID string) bool {
	if c.IsAdmin() {
		return true
	}
	ownerTeamUID = strings.TrimSpace(ownerTeamUID)
	if ownerTeamUID == "" {
		return false
	}
	for _, ref := range c.teamRefs() {
		if h.Store.TeamRefsEquivalent(ctx, ref, ownerTeamUID) {
			return true
		}
	}
	return false
}

// templateProjectReadable applies the project ACL read check for a
// project-scoped template. A missing evaluator fails closed for non-system
// callers.
func (h *Handler) templateProjectReadable(ctx context.Context, c Caller, ownerProjectUID string) bool {
	if c.IsAdmin() {
		return true
	}
	ownerProjectUID = strings.TrimSpace(ownerProjectUID)
	if ownerProjectUID == "" || h.ACL == nil {
		return false
	}
	return h.ACL.Authorize(ctx, ownerProjectUID, c, false) == nil
}

// authorizeTemplateRead enforces the template read matrix: global templates
// are visible to all, team templates only to that team, project templates
// only to project ACL readers.
func (h *Handler) authorizeTemplateRead(ctx context.Context, c Caller, scope, ownerTeamUID, ownerProjectUID string) error {
	if c.IsAdmin() {
		return nil
	}
	switch normalizeTemplateScope(scope) {
	case "global":
		return nil
	case "team":
		if h.templateTeamReadable(ctx, c, ownerTeamUID) {
			return nil
		}
		return ErrNotFound
	case "project":
		if strings.TrimSpace(ownerProjectUID) == "" {
			return ErrNotFound
		}
		if h.ACL == nil {
			return ErrACLHidden
		}
		return h.ACL.Authorize(ctx, ownerProjectUID, c, false)
	default:
		return ErrNotFound
	}
}

// authorizeTemplateWrite enforces the template write matrix: global templates
// are platform-admin (system) only, team templates are written by the owning
// team's leader/admin, and project templates by the project owner/admin.
func (h *Handler) authorizeTemplateWrite(ctx context.Context, c Caller, scope, ownerTeamUID, ownerProjectUID string) error {
	if c.IsAdmin() {
		return nil
	}
	switch normalizeTemplateScope(scope) {
	case "global":
		return ErrForbidden
	case "team":
		if strings.TrimSpace(ownerTeamUID) == "" {
			return ErrForbidden
		}
		switch c.ActorType {
		case "leader", "team-leader", "team_leader":
			for _, ref := range c.teamRefs() {
				if h.Store.TeamRefsEquivalent(ctx, ref, ownerTeamUID) {
					return nil
				}
			}
		}
		return ErrForbidden
	case "project":
		if strings.TrimSpace(ownerProjectUID) == "" {
			return ErrForbidden
		}
		if h.ACL == nil {
			return ErrForbidden
		}
		return h.authorizeProjectAdmin(ctx, ownerProjectUID, c)
	default:
		return ErrForbidden
	}
}
