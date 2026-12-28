package resources

import (
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

// HumanListResponse mirrors the controller HumanListResponse.
type HumanListResponse struct {
	Humans []HumanResponse `json:"humans"`
	Total  int             `json:"total"`
}

type humanListProjection struct {
	Humans []any `json:"humans"`
	Total  int   `json:"total"`
}

// CanReadHumans: full Human detail access (get) and every Human write stay
// admin/manager only, matching the controller authorizer (a Team Leader's
// ActionGet and writes are denied). List reads are scoped separately by
// CanListHumans + the handler.
func CanReadHumans(c *identity.Identity) bool {
	if c == nil {
		return false
	}
	return c.Role == identity.RoleAdmin || c.Role == identity.RoleManager
}

// CanListHumans: admin/manager see the full registry; a Team Leader may
// list only the humans who can open a Leader DM in their own Team (the
// handler scopes rows to L1 humans, Team-scoped humans and the Team's
// admin/humanMembers).
func CanListHumans(c *identity.Identity) bool {
	if CanReadHumans(c) {
		return true
	}
	return c != nil && c.Role == identity.RoleTeamLeader
}

// leaderHumanListAllowed reports whether a Team Leader's scoped GET /humans
// may include this human: L1 admins, humans whose accessibleTeams covers the
// leader's Team (resource slug or display name), and the Team's own
// admin/humanMembers. Roster entries match by name or Matrix user id.
func leaderHumanListAllowed(team *TeamResponse, teamSlug string, human *HumanResponse) bool {
	if human == nil {
		return false
	}
	if human.PermissionLevel == 1 {
		return true
	}
	if team == nil {
		return false
	}
	for _, name := range human.AccessibleTeams {
		if name == teamSlug || name == team.Name || name == team.TeamName {
			return true
		}
	}
	humanID := human.MatrixUserID
	matches := func(name, matrixUserID string) bool {
		if name != "" && name == human.Name {
			return true
		}
		return matrixUserID != "" && humanID != "" && matrixUserID == humanID
	}
	if admin := team.Admin; admin != nil && matches(admin.Name, admin.MatrixUserID) {
		return true
	}
	for _, member := range team.HumanMembers {
		if matches(member.Name, member.MatrixUserID) {
			return true
		}
	}
	return false
}

func (h *Handler) ListHumansHTTP() http.Handler { return http.HandlerFunc(h.listHumans) }
func (h *Handler) GetHumanHTTP() http.Handler   { return http.HandlerFunc(h.getHuman) }

func (h *Handler) listHumans(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "human.list", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanListHumans(caller) {
		h.fail(w, r, caller, "human.list", http.StatusForbidden, httputil.CodeForbidden,
			"authorization denied: only admin/manager and team leaders can list humans")
		return
	}
	views, err := parseSummaryListFields(r.URL.Query().Get("fields"))
	if err != nil {
		h.fail(w, r, caller, "human.list", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	h.refreshHumans(r)
	records, err := h.Humans.ListHumans(r.Context())
	if err != nil {
		h.fail(w, r, caller, "human.list", http.StatusInternalServerError, httputil.CodeInternal, "list humans: internal error")
		return
	}

	// Team leaders only list the humans who can open a Leader DM in their
	// own Team: L1 humans, humans whose accessibleTeams covers the Team, and
	// the Team's admin/humanMembers. The registry is otherwise admin/manager
	// only, so a leader must never enumerate other Teams' people. Fail
	// closed when the caller cannot be tied to a readable Team (empty Team,
	// missing Team store, lookup failure) rather than returning the full
	// registry.
	var leaderTeam *TeamResponse
	var leaderTeamSlug string
	leaderScoped := caller.Role == identity.RoleTeamLeader
	if leaderScoped {
		switch {
		case caller.Team == "":
			h.logger().Warn("list humans: team leader has no team; failing closed")
		case h.Teams == nil:
			h.logger().Warn("list humans: team store unavailable; failing closed", "team", caller.Team)
		default:
			h.refreshTeam(r, caller.Team)
			if teamRec, teamErr := h.Teams.GetTeam(r.Context(), caller.Team); teamErr != nil {
				h.logger().Warn("list humans: leader team lookup failed; failing closed",
					"team", caller.Team, "err", teamErr)
			} else {
				response := teamRec.Response()
				leaderTeam = &response
				leaderTeamSlug = teamRec.Slug
			}
		}
	}

	passwordResetEnabled := r.Header.Get("X-AT-Password-Reset-Enabled") == "true"
	humans := make([]HumanResponse, 0, len(records))
	for _, rec := range records {
		response := rec.ResponseForRead(false, passwordResetEnabled)
		if leaderScoped && (leaderTeam == nil || !leaderHumanListAllowed(leaderTeam, leaderTeamSlug, &response)) {
			continue
		}
		humans = append(humans, response)
	}
	if views == teamFieldsAll {
		httputil.WriteJSON(w, http.StatusOK, HumanListResponse{Humans: humans, Total: len(humans)})
		return
	}
	projected := make([]any, 0, len(humans))
	for _, human := range humans {
		projected = append(projected, human.SummaryView())
	}
	httputil.WriteJSON(w, http.StatusOK, humanListProjection{Humans: projected, Total: len(projected)})
}

func (h *Handler) getHuman(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "human.get", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanReadHumans(caller) {
		h.fail(w, r, caller, "human.get", http.StatusForbidden, httputil.CodeForbidden,
			"authorization denied: only admin/manager can read humans")
		return
	}
	name := r.PathValue("name")
	if name == "" {
		h.fail(w, r, caller, "human.get", http.StatusBadRequest, httputil.CodeInvalidName, "human name is required")
		return
	}
	h.refreshHuman(r, name)
	rec, err := h.Humans.GetHumanByUsername(r.Context(), name)
	if err != nil {
		h.fail(w, r, caller, "human.get", http.StatusNotFound, httputil.CodeNotFound, "get human: not found")
		return
	}
	passwordResetEnabled := r.Header.Get("X-AT-Password-Reset-Enabled") == "true"
	httputil.WriteJSON(w, http.StatusOK, rec.ResponseForRead(true, passwordResetEnabled))
}
