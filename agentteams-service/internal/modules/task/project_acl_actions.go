package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ACLTeamMemberRole is one direct-role exception supplied when inviting a
// team. The design uses human_uid; principal_uid is accepted as an alias for
// callers that use the member-row field name.
type ACLTeamMemberRole struct {
	HumanUID     string `json:"human_uid,omitempty"`
	PrincipalUID string `json:"principal_uid,omitempty"`
	Role         string `json:"role"`
}

// ACLInvite is the POST /projects/{uid}/acl request body.
type ACLInvite struct {
	PrincipalType  string              `json:"principal_type"`
	PrincipalUID   string              `json:"principal_uid"`
	Role           string              `json:"role,omitempty"`
	AccessMode     string              `json:"access_mode,omitempty"`
	WorkspaceScope *string             `json:"workspace_scope,omitempty"`
	MemberRoles    []ACLTeamMemberRole `json:"member_roles,omitempty"`
	InviteToRoom   *bool               `json:"invite_to_room,omitempty"`
	IdempotencyKey string              `json:"idempotency_key,omitempty"`
}

// ACLPatch is the PATCH /projects/{uid}/acl/{principal_type}/{principal_uid}
// request body.
type ACLPatch struct {
	Role           string  `json:"role,omitempty"`
	AccessMode     string  `json:"access_mode,omitempty"`
	WorkspaceScope *string `json:"workspace_scope,omitempty"`
}

// ACLTransferOwnerRequest is the transfer-owner request body. principal_uid is
// the canonical field; new_owner_uid, human_uid and owner_uid are accepted as
// aliases.
type ACLTransferOwnerRequest struct {
	PrincipalType string `json:"principal_type,omitempty"`
	PrincipalUID  string `json:"principal_uid,omitempty"`
	NewOwnerUID   string `json:"new_owner_uid,omitempty"`
	HumanUID      string `json:"human_uid,omitempty"`
	OwnerUID      string `json:"owner_uid,omitempty"`
}

type aclMutation struct {
	action    string
	authorize func(role string) error
	mutate    func(before *ProjectACLDetail, role string) (*ACLUpdate, error)
	guard     func(before *ProjectACLDetail, upd ACLUpdate, role string) error
}

func aclUpdateFromDetail(d *ProjectACLDetail) ACLUpdate {
	return ACLUpdate{
		Members: append([]ACLMember{}, d.Members...),
		Teams:   append([]ACLTeam{}, d.Teams...),
	}
}

func findACLMember(members []ACLMember, principalUID string) int {
	for i := range members {
		if members[i].PrincipalUID == principalUID {
			return i
		}
	}
	return -1
}

func findACLTeam(teams []ACLTeam, teamUID string) int {
	for i := range teams {
		if teams[i].TeamUID == teamUID {
			return i
		}
	}
	return -1
}

// mutateProjectACL runs one authorized, transactional ACL mutation. The
// replacement is validated and guarded with the same policy as PUT.
// mutateProjectACL runs one ACL action transaction. An optional If-Match
// expectedETag is checked against the locked ACL version before the mutation;
// stale values fail with ErrACLPreconditionFailed (412) and no audit/write.
func (s *Store) mutateProjectACL(ctx context.Context, projectUID string, a Actor, c Caller, m aclMutation, expectedETag string) (*ProjectACLDetail, error) {
	now := s.now()
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		before, err := loadLockedProjectACL(ctx, tx, projectUID)
		if err != nil {
			return err
		}
		role := aclRoleForDetail(before, c)
		if m.authorize != nil {
			if err := m.authorize(role); err != nil {
				return err
			}
		}
		if strings.TrimSpace(expectedETag) != "" && !aclETagMatches(expectedETag, before.ACLETag()) {
			return ErrACLPreconditionFailed
		}
		upd, err := m.mutate(before, role)
		if err != nil {
			return err
		}
		if upd == nil {
			return fmt.Errorf("%w: empty acl mutation", ErrInvalidACL)
		}
		if err := normalizeACLUpdate(upd); err != nil {
			return err
		}
		if err := s.validateACLOwnerHuman(ctx, *upd); err != nil {
			return err
		}
		guard := m.guard
		if guard == nil {
			guard = guardProjectACLReplacement
		}
		if err := guard(before, *upd, role); err != nil {
			return err
		}
		if aclRequestMatches(before, *upd) {
			return nil
		}
		action := m.action
		if action == "" {
			action = "acl.update"
		}
		return applyProjectACLUpdateTx(ctx, tx, projectUID, *upd, before, a, action, now)
	})
	if err != nil {
		return nil, err
	}
	return s.GetProjectACLDetail(ctx, projectUID)
}

func (r ACLInvite) inviteToRoom() bool {
	return r.InviteToRoom != nil && *r.InviteToRoom
}

// InviteProjectACL adds or updates one human or team grant. The design's v1
// invite is an immediate grant; there is no pending invitation state. The
// invite_to_room request is rejected when true because room membership sync is
// not implemented, and idempotency_key is accepted but not persisted.
func (s *Store) InviteProjectACL(ctx context.Context, projectUID string, req ACLInvite, a Actor, c Caller, expectedETag string) (*ProjectACLDetail, error) {
	if req.inviteToRoom() {
		return nil, invalidRequest("task: acl invite: invite_to_room is not supported")
	}
	principalType := strings.ToLower(strings.TrimSpace(req.PrincipalType))
	principalUID := strings.TrimSpace(req.PrincipalUID)
	if principalUID == "" {
		return nil, fmt.Errorf("%w: principal_uid is required", ErrInvalidACL)
	}
	switch principalType {
	case "human":
		role := canonicalRole(req.Role)
		if role == "" {
			return nil, fmt.Errorf("%w: member role %q", ErrInvalidACL, req.Role)
		}
		if req.AccessMode != "" || req.WorkspaceScope != nil || len(req.MemberRoles) > 0 {
			return nil, fmt.Errorf("%w: human invite accepts only role", ErrInvalidACL)
		}
		return s.mutateProjectACL(ctx, projectUID, a, c, aclMutation{
			action:    "acl.invite",
			authorize: authorizeACLManager,
			mutate: func(before *ProjectACLDetail, _ string) (*ACLUpdate, error) {
				upd := aclUpdateFromDetail(before)
				if idx := findACLMember(upd.Members, principalUID); idx >= 0 {
					upd.Members[idx].Role = role
				} else {
					upd.Members = append(upd.Members, ACLMember{PrincipalUID: principalUID, Role: role})
				}
				return &upd, nil
			},
		}, expectedETag)
	case "team":
		if strings.TrimSpace(req.Role) != "" {
			return nil, ErrTeamRoleForbidden
		}
		accessMode := strings.ToLower(strings.TrimSpace(req.AccessMode))
		if accessMode == "" {
			accessMode = "ro"
		}
		if !validAccessMode(accessMode) {
			return nil, fmt.Errorf("%w: team access mode %q", ErrInvalidACL, req.AccessMode)
		}
		workspaceScope := "workstreams/" + principalUID + "/"
		if req.WorkspaceScope != nil {
			workspaceScope = *req.WorkspaceScope
		}
		exceptions := make([]ACLMember, 0, len(req.MemberRoles))
		for _, mr := range req.MemberRoles {
			humanUID := strings.TrimSpace(mr.HumanUID)
			if humanUID == "" {
				humanUID = strings.TrimSpace(mr.PrincipalUID)
			}
			role := canonicalRole(mr.Role)
			if humanUID == "" || role == "" {
				return nil, fmt.Errorf("%w: team member role %q", ErrInvalidACL, mr.Role)
			}
			if role == "owner" {
				return nil, fmt.Errorf("%w: team member exception cannot be owner", ErrInvalidACL)
			}
			exceptions = append(exceptions, ACLMember{PrincipalUID: humanUID, Role: role})
		}
		return s.mutateProjectACL(ctx, projectUID, a, c, aclMutation{
			action:    "acl.invite",
			authorize: authorizeACLManager,
			mutate: func(before *ProjectACLDetail, _ string) (*ACLUpdate, error) {
				upd := aclUpdateFromDetail(before)
				if idx := findACLTeam(upd.Teams, principalUID); idx >= 0 {
					upd.Teams[idx].AccessMode = accessMode
					upd.Teams[idx].WorkspaceScope = workspaceScope
				} else {
					upd.Teams = append(upd.Teams, ACLTeam{TeamUID: principalUID, AccessMode: accessMode, WorkspaceScope: workspaceScope})
				}
				for _, exception := range exceptions {
					if idx := findACLMember(upd.Members, exception.PrincipalUID); idx >= 0 {
						upd.Members[idx].Role = exception.Role
					} else {
						upd.Members = append(upd.Members, exception)
					}
				}
				return &upd, nil
			},
		}, expectedETag)
	default:
		return nil, fmt.Errorf("%w: principal_type %q", ErrInvalidACL, req.PrincipalType)
	}
}

// UpdateProjectACLPrincipal changes one human role or one team grant.
func (s *Store) UpdateProjectACLPrincipal(ctx context.Context, projectUID, principalType, principalUID string, req ACLPatch, a Actor, c Caller, expectedETag string) (*ProjectACLDetail, error) {
	principalType = strings.ToLower(strings.TrimSpace(principalType))
	principalUID = strings.TrimSpace(principalUID)
	if principalUID == "" {
		return nil, fmt.Errorf("%w: principal_uid is required", ErrInvalidACL)
	}
	switch principalType {
	case "human":
		role := canonicalRole(req.Role)
		if role == "" {
			return nil, fmt.Errorf("%w: member role %q", ErrInvalidACL, req.Role)
		}
		if req.AccessMode != "" || req.WorkspaceScope != nil {
			return nil, fmt.Errorf("%w: human patch accepts only role", ErrInvalidACL)
		}
		return s.mutateProjectACL(ctx, projectUID, a, c, aclMutation{
			action:    "acl.update",
			authorize: authorizeACLManager,
			mutate: func(before *ProjectACLDetail, _ string) (*ACLUpdate, error) {
				upd := aclUpdateFromDetail(before)
				idx := findACLMember(upd.Members, principalUID)
				if idx < 0 {
					return nil, ErrNotFound
				}
				upd.Members[idx].Role = role
				return &upd, nil
			},
		}, expectedETag)
	case "team":
		if strings.TrimSpace(req.Role) != "" {
			return nil, ErrTeamRoleForbidden
		}
		accessMode := strings.ToLower(strings.TrimSpace(req.AccessMode))
		if accessMode == "" && req.WorkspaceScope == nil {
			return nil, fmt.Errorf("%w: team patch requires access_mode or workspace_scope", ErrInvalidACL)
		}
		if accessMode != "" && !validAccessMode(accessMode) {
			return nil, fmt.Errorf("%w: team access mode %q", ErrInvalidACL, req.AccessMode)
		}
		return s.mutateProjectACL(ctx, projectUID, a, c, aclMutation{
			action:    "acl.update",
			authorize: authorizeACLManager,
			mutate: func(before *ProjectACLDetail, _ string) (*ACLUpdate, error) {
				upd := aclUpdateFromDetail(before)
				idx := findACLTeam(upd.Teams, principalUID)
				if idx < 0 {
					return nil, ErrNotFound
				}
				if accessMode != "" {
					upd.Teams[idx].AccessMode = accessMode
				}
				if req.WorkspaceScope != nil {
					upd.Teams[idx].WorkspaceScope = *req.WorkspaceScope
				}
				return &upd, nil
			},
		}, expectedETag)
	default:
		return nil, fmt.Errorf("%w: principal_type %q", ErrInvalidACL, principalType)
	}
}

// RemoveProjectACLPrincipal removes one human or team grant.
func (s *Store) RemoveProjectACLPrincipal(ctx context.Context, projectUID, principalType, principalUID string, a Actor, c Caller, expectedETag string) (*ProjectACLDetail, error) {
	principalType = strings.ToLower(strings.TrimSpace(principalType))
	principalUID = strings.TrimSpace(principalUID)
	if principalUID == "" {
		return nil, fmt.Errorf("%w: principal_uid is required", ErrInvalidACL)
	}
	switch principalType {
	case "human":
		return s.mutateProjectACL(ctx, projectUID, a, c, aclMutation{
			action:    "acl.remove",
			authorize: authorizeACLManager,
			mutate: func(before *ProjectACLDetail, _ string) (*ACLUpdate, error) {
				upd := aclUpdateFromDetail(before)
				idx := findACLMember(upd.Members, principalUID)
				if idx < 0 {
					return nil, ErrNotFound
				}
				upd.Members = append(upd.Members[:idx], upd.Members[idx+1:]...)
				return &upd, nil
			},
		}, expectedETag)
	case "team":
		return s.mutateProjectACL(ctx, projectUID, a, c, aclMutation{
			action:    "acl.remove",
			authorize: authorizeACLManager,
			mutate: func(before *ProjectACLDetail, _ string) (*ACLUpdate, error) {
				upd := aclUpdateFromDetail(before)
				idx := findACLTeam(upd.Teams, principalUID)
				if idx < 0 {
					return nil, ErrNotFound
				}
				upd.Teams = append(upd.Teams[:idx], upd.Teams[idx+1:]...)
				return &upd, nil
			},
		}, expectedETag)
	default:
		return nil, fmt.Errorf("%w: principal_type %q", ErrInvalidACL, principalType)
	}
}

func (r ACLTransferOwnerRequest) newOwnerUID() string {
	for _, v := range []string{r.PrincipalUID, r.NewOwnerUID, r.HumanUID, r.OwnerUID} {
		if uid := strings.TrimSpace(v); uid != "" {
			return uid
		}
	}
	return ""
}

// TransferProjectOwner transfers the ACL owner to an existing direct member,
// demoting the previous owner to admin (design 16 §10).
func (s *Store) TransferProjectOwner(ctx context.Context, projectUID string, req ACLTransferOwnerRequest, a Actor, c Caller, expectedETag string) (*ProjectACLDetail, error) {
	if pt := strings.ToLower(strings.TrimSpace(req.PrincipalType)); pt != "" && pt != "human" {
		return nil, fmt.Errorf("%w: principal_type %q", ErrInvalidACL, req.PrincipalType)
	}
	newOwnerUID := req.newOwnerUID()
	if newOwnerUID == "" {
		return nil, fmt.Errorf("%w: new owner is required", ErrInvalidACL)
	}
	return s.mutateProjectACL(ctx, projectUID, a, c, aclMutation{
		action: "acl.transfer",
		authorize: func(role string) error {
			switch role {
			case "owner":
				return nil
			case "none":
				return ErrACLHidden
			default:
				return ErrACLNotAdmin
			}
		},
		mutate: func(before *ProjectACLDetail, _ string) (*ACLUpdate, error) {
			upd := aclUpdateFromDetail(before)
			currentOwner := aclOwnerUID(before.Members)
			if currentOwner == "" {
				return nil, fmt.Errorf("%w: project has no owner to transfer", ErrInvalidACL)
			}
			if findACLMember(upd.Members, newOwnerUID) < 0 {
				return nil, fmt.Errorf("%w: new owner must be an existing direct member", ErrInvalidACL)
			}
			if newOwnerUID == currentOwner {
				return &upd, nil
			}
			for i := range upd.Members {
				switch upd.Members[i].PrincipalUID {
				case currentOwner:
					upd.Members[i].Role = "admin"
				case newOwnerUID:
					upd.Members[i].Role = "owner"
				}
			}
			return &upd, nil
		},
	}, expectedETag)
}

// LeaveProjectACL removes the caller's direct project role. An owner must
// transfer first; a team-derived caller with no direct row gets a successful
// no-op because the team grant (not a direct member row) is the source of
// access and cannot be removed by this endpoint.
func (s *Store) LeaveProjectACL(ctx context.Context, projectUID string, a Actor, c Caller, expectedETag string) (*ProjectACLDetail, error) {
	return s.mutateProjectACL(ctx, projectUID, a, c, aclMutation{
		action: "acl.leave",
		authorize: func(role string) error {
			switch role {
			case "owner":
				return ErrOwnerTransferRequired
			case "admin", "reviewer", "contributor", "reader":
				return nil
			case "none":
				return ErrACLHidden
			default:
				return ErrACLNotAdmin
			}
		},
		mutate: func(before *ProjectACLDetail, _ string) (*ACLUpdate, error) {
			upd := aclUpdateFromDetail(before)
			idx := findACLMember(upd.Members, c.ActorID)
			if idx < 0 {
				return &upd, nil
			}
			if canonicalRole(upd.Members[idx].Role) == "owner" {
				return nil, ErrOwnerTransferRequired
			}
			upd.Members = append(upd.Members[:idx], upd.Members[idx+1:]...)
			return &upd, nil
		},
		guard: func(before *ProjectACLDetail, upd ACLUpdate, role string) error {
			return guardProjectACLReplacementWithSelfLeave(before, upd, role, c.ActorID)
		},
	}, expectedETag)
}

// AuthorizeOwner requires the caller to be the project ACL owner. The system
// actor is an internal override, not an ACL owner, so it is refused here.
func (e *ACLEvaluator) AuthorizeOwner(ctx context.Context, projectUID string, c Caller) error {
	if c.IsAdmin() {
		return ErrACLNotAdmin
	}
	acl, err := e.Store.LoadProjectACL(ctx, projectUID)
	if err != nil {
		if errors.Is(err, ErrProjectNotFound) {
			return ErrProjectNotFound
		}
		return err
	}
	switch EffectiveRole(acl, c) {
	case "owner":
		return nil
	case "none":
		return ErrACLHidden
	default:
		return ErrACLNotAdmin
	}
}

func writeProjectACLDetail(w http.ResponseWriter, d *ProjectACLDetail) {
	w.Header().Set("ETag", d.ACLETag())
	writeJSON(w, http.StatusOK, d)
}

func (h *Handler) postProjectACL(w http.ResponseWriter, r *http.Request) {
	uid, rerr := h.resolveProjectRef(r.Context(), r, r.PathValue("uid"))
	if rerr != nil {
		writeTaskError(w, rerr)
		return
	}
	if h.ACL != nil {
		if err := h.ACL.AuthorizeAdmin(r.Context(), uid, CallerFromRequest(r)); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	var body ACLInvite
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	d, err := h.Store.InviteProjectACL(r.Context(), uid, body, actorOf(r), CallerFromRequest(r), strings.TrimSpace(r.Header.Get("If-Match")))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeProjectACLDetail(w, d)
}

func (h *Handler) patchProjectACL(w http.ResponseWriter, r *http.Request) {
	uid, rerr := h.resolveProjectRef(r.Context(), r, r.PathValue("uid"))
	if rerr != nil {
		writeTaskError(w, rerr)
		return
	}
	if h.ACL != nil {
		if err := h.ACL.AuthorizeAdmin(r.Context(), uid, CallerFromRequest(r)); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	var body ACLPatch
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	d, err := h.Store.UpdateProjectACLPrincipal(r.Context(), uid, r.PathValue("principal_type"), r.PathValue("principal_uid"), body, actorOf(r), CallerFromRequest(r), strings.TrimSpace(r.Header.Get("If-Match")))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeProjectACLDetail(w, d)
}

func (h *Handler) deleteProjectACL(w http.ResponseWriter, r *http.Request) {
	uid, rerr := h.resolveProjectRef(r.Context(), r, r.PathValue("uid"))
	if rerr != nil {
		writeTaskError(w, rerr)
		return
	}
	if h.ACL != nil {
		if err := h.ACL.AuthorizeAdmin(r.Context(), uid, CallerFromRequest(r)); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	d, err := h.Store.RemoveProjectACLPrincipal(r.Context(), uid, r.PathValue("principal_type"), r.PathValue("principal_uid"), actorOf(r), CallerFromRequest(r), strings.TrimSpace(r.Header.Get("If-Match")))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeProjectACLDetail(w, d)
}

func (h *Handler) postTransferProjectOwner(w http.ResponseWriter, r *http.Request) {
	uid, rerr := h.resolveProjectRef(r.Context(), r, r.PathValue("uid"))
	if rerr != nil {
		writeTaskError(w, rerr)
		return
	}
	if h.ACL != nil {
		if err := h.ACL.AuthorizeOwner(r.Context(), uid, CallerFromRequest(r)); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	var body ACLTransferOwnerRequest
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	d, err := h.Store.TransferProjectOwner(r.Context(), uid, body, actorOf(r), CallerFromRequest(r), strings.TrimSpace(r.Header.Get("If-Match")))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeProjectACLDetail(w, d)
}

func (h *Handler) postLeaveProjectACL(w http.ResponseWriter, r *http.Request) {
	uid, rerr := h.resolveProjectRef(r.Context(), r, r.PathValue("uid"))
	if rerr != nil {
		writeTaskError(w, rerr)
		return
	}
	d, err := h.Store.LeaveProjectACL(r.Context(), uid, actorOf(r), CallerFromRequest(r), strings.TrimSpace(r.Header.Get("If-Match")))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeProjectACLDetail(w, d)
}
