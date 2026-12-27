package resources

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

// TeamListResponse mirrors the controller TeamListResponse.
type TeamListResponse struct {
	Teams []TeamResponse `json:"teams"`
	Total int            `json:"total"`
}

type teamListFields int

const (
	teamFieldsAll teamListFields = iota
	teamFieldsSummary
)

// parseSummaryListFields is shared by teams and humans: empty or "all" is
// the full response, "summary" is the list-card projection, and unknown
// tokens or "all" combined with a subset are a 400.
func parseSummaryListFields(raw string) (teamListFields, error) {
	const valid = "summary, all"
	summary, all := false, false
	for _, token := range strings.Split(raw, ",") {
		token = strings.TrimSpace(token)
		switch token {
		case "":
		case "summary":
			summary = true
		case "all":
			all = true
		default:
			return 0, fmt.Errorf("invalid fields value %q: valid values are %s", token, valid)
		}
	}
	if all && summary {
		return 0, fmt.Errorf("invalid fields value: %q cannot be combined with other values; valid values are %s", "all", valid)
	}
	if summary {
		return teamFieldsSummary, nil
	}
	return teamFieldsAll, nil
}

// CanListTeams mirrors the controller team list/get authorization: admin and
// manager see everything, human and team-leader are scoped, worker is denied.
func CanListTeams(c *identity.Identity) bool {
	if c == nil {
		return false
	}
	switch c.Role {
	case identity.RoleAdmin, identity.RoleManager, identity.RoleHuman, identity.RoleTeamLeader:
		return true
	default:
		return false
	}
}

func teamScoped(c *identity.Identity) bool {
	return c != nil && (c.Role == identity.RoleHuman || c.Role == identity.RoleTeamLeader)
}

// ListTeamsHTTP is the exported mount point used by cmd wiring (the R1
// handler exposes CreateHTTP/ListHTTP/GetHTTP the same way).
func (h *Handler) ListTeamsHTTP() http.Handler { return http.HandlerFunc(h.listTeams) }

// GetTeamHTTP is the exported mount point for GET /api/v1/teams/{name}.
func (h *Handler) GetTeamHTTP() http.Handler { return http.HandlerFunc(h.getTeam) }

func (h *Handler) listTeams(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "team.list", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanListTeams(caller) {
		h.fail(w, r, caller, "team.list", http.StatusForbidden, httputil.CodeForbidden,
			"authorization denied: "+string(caller.Role)+" cannot list teams")
		return
	}
	views, err := parseSummaryListFields(r.URL.Query().Get("fields"))
	if err != nil {
		h.fail(w, r, caller, "team.list", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	h.refreshTeams(r)
	records, err := h.Teams.ListTeams(r.Context())
	if err != nil {
		h.fail(w, r, caller, "team.list", http.StatusInternalServerError, httputil.CodeInternal, "list teams: internal error")
		return
	}
	teams := make([]TeamResponse, 0, len(records))
	for _, rec := range records {
		if teamScoped(caller) && !caller.TeamMatches(rec.Slug) {
			continue
		}
		teams = append(teams, rec.Response())
	}
	if views == teamFieldsAll {
		httputil.WriteJSON(w, http.StatusOK, TeamListResponse{Teams: teams, Total: len(teams)})
		return
	}
	projected := make([]any, 0, len(teams))
	for _, t := range teams {
		projected = append(projected, t.SummaryView())
	}
	httputil.WriteJSON(w, http.StatusOK, teamListProjection{Teams: projected, Total: len(projected)})
}

func (h *Handler) getTeam(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "team.get", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanListTeams(caller) {
		h.fail(w, r, caller, "team.get", http.StatusForbidden, httputil.CodeForbidden,
			"authorization denied: "+string(caller.Role)+" cannot read teams")
		return
	}
	name := r.PathValue("name")
	if name == "" {
		h.fail(w, r, caller, "team.get", http.StatusBadRequest, httputil.CodeInvalidName, "team name is required")
		return
	}
	h.refreshTeam(r, name)
	rec, err := h.Teams.GetTeam(r.Context(), name)
	if err != nil {
		h.fail(w, r, caller, "team.get", http.StatusNotFound, httputil.CodeNotFound, "get team: not found")
		return
	}
	// -style hiding: a scoped caller cannot probe other teams by name.
	if teamScoped(caller) && !caller.TeamMatches(name) {
		h.fail(w, r, caller, "team.get", http.StatusNotFound, httputil.CodeNotFound, "get team: not found")
		return
	}
	response := rec.Response()
	response.Members = h.teamMemberViews(r.Context(), response.WorkerMembers)
	httputil.WriteJSON(w, http.StatusOK, response)
}

// workerBatchReader is the optional batch read face used by Team detail
// member views. Keeping it optional preserves small test stores that only
// implement Store.
type workerBatchReader interface {
	GetWorkersByNames(ctx context.Context, names []string) (map[string]*WorkerMemberSummary, error)
}

func (h *Handler) teamMemberViews(ctx context.Context, refs []TeamWorkerRef) []TeamMemberView {
	if len(refs) == 0 {
		return nil
	}
	workers := make(map[string]*WorkerMemberSummary, len(refs))
	if h.Store != nil {
		if batch, ok := h.Store.(workerBatchReader); ok {
			names := make([]string, 0, len(refs))
			for _, ref := range refs {
				names = append(names, ref.Name)
			}
			if got, err := batch.GetWorkersByNames(ctx, names); err == nil {
				workers = got
			} else {
				h.logger().Warn("load team members failed", "err", err)
			}
		} else {
			for _, ref := range refs {
				if w, err := h.Store.Get(ctx, ref.Name); err == nil {
					workers[ref.Name] = &WorkerMemberSummary{
						Name: w.Name, MatrixUserID: w.MatrixUserID, Runtime: w.Runtime,
						ObservedPhase: w.ObservedPhase, DesiredState: w.DesiredState, Skills: w.Skills,
					}
				}
			}
		}
	}
	out := make([]TeamMemberView, 0, len(refs))
	for _, ref := range refs {
		view := TeamMemberView{Name: ref.Name, Role: ref.Role, Phase: "Missing"}
		if w := workers[ref.Name]; w != nil {
			phase := w.ObservedPhase
			if phase == "" {
				phase = "Pending"
			}
			state := w.DesiredState
			if state == "" {
				state = "Running"
			}
			view.MatrixUserID = w.MatrixUserID
			view.Runtime, view.Phase, view.State = w.Runtime, phase, state
			view.Skills = w.Skills
			view.NativeCoordinationSupported = nativeCoordinationSupported(w.Runtime)
		}
		out = append(out, view)
	}
	return out
}
