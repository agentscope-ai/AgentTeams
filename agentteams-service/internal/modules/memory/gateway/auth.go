package gateway

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// Actor is the authenticated caller carried by the kernel-verified internal
// claims (X-Atf-* headers signed by the controller gateway). It mirrors the
// service's existing claims/identity pattern instead of introducing a second
// identity model.
type Actor struct {
	Type       string // system | manager | team_leader | leader | worker | human | external
	ID         string
	OnBehalfOf string
	Team       string
	Teams      []string
	Project    string
	Human      bool // privileged-human attestation (Human CR permissionLevel 1)
	// OwnerHuman is set for an owner-bound external assistant. It grants
	// read-only access to the owner's human anchor and team anchors.
	OwnerHuman string
}

type actorKey struct{}

// ActorFromRequest reads the verified identity headers. It must only be
// called after the claims guard has verified the signature.
func ActorFromRequest(r *http.Request) Actor {
	return Actor{
		Type:       r.Header.Get("X-Atf-Actor-Type"),
		ID:         r.Header.Get("X-Atf-Actor"),
		OnBehalfOf: r.Header.Get("X-Atf-On-Behalf-Of"),
		Team:       r.Header.Get("X-Atf-Team"),
		Teams:      splitActorTeams(r.Header.Get("X-Atf-Teams")),
		Project:    r.Header.Get("X-Atf-Project"),
		Human:      r.Header.Get("X-Atf-Human") == "1",
		OwnerHuman: strings.TrimSpace(r.Header.Get("X-Atf-Owner-Human")),
	}
}

// ActorFromContext returns the actor installed by the claims guard, or the
// zero Actor when the caller is unauthenticated.
func ActorFromContext(ctx context.Context) Actor {
	a, _ := ctx.Value(actorKey{}).(Actor)
	return a
}

// IsL1 reports the service-side L1 roles: the controller system/manager
// actors and a privileged-human attestation. L1 may touch every anchor.
func (a Actor) IsL1() bool {
	return a.Type == "system" || a.Type == "manager" || a.Human
}

// Allowed evaluates the actor -> anchor policy:
//
//   - L1 (system / manager / privileged human): every anchor;
//   - team_leader / leader: its own team anchor (project scope is L1-only
//     until project membership facts are wired: the project claim is derived
//     from the caller-supplied project_uid, so accepting it here would let
//     any caller name a foreign project anchor);
//   - worker: its own agent anchor only;
//   - human: its own human anchor and its team claim (from the Human CR
//     accessibleTeams); project scope is L1-only for the same reason;
//   - anything else: denied.
//
// Unknown kinds and empty ids are denied. The policy is a pure function so
// the allow/deny matrix is unit-testable without HTTP or a database.
func (a Actor) Allowed(kind memory.Kind, id string) bool {
	if a.ID == "" || id == "" {
		return false
	}
	if !kind.Valid() {
		return false
	}
	if a.IsL1() {
		return true
	}
	if a.Type == "external" && a.OwnerHuman != "" {
		switch kind {
		case memory.KindHuman:
			return id == a.OwnerHuman
		case memory.KindTeam:
			if a.Team != "" && id == a.Team {
				return true
			}
			for _, team := range a.Teams {
				if team == id {
					return true
				}
			}
		}
		return false
	}
	switch a.Type {
	case "team_leader", "leader":
		switch kind {
		case memory.KindTeam:
			return a.Team != "" && id == a.Team
		}
		return false
	case "worker":
		return kind == memory.KindAgent && id == a.ID
	case "human":
		switch kind {
		case memory.KindHuman:
			return id == a.ID
		case memory.KindTeam:
			return a.Team != "" && id == a.Team
		}
		return false
	default:
		return false
	}
}

// AuthorizedAnchors lists the anchors this actor may name. L1 callers get the
// empty list with all=true (the full registry inventory is an ops route);
// everyone else gets the anchors their claims identify.
func (a Actor) AuthorizedAnchors() (anchors []memory.Anchor, all bool) {
	if a.IsL1() {
		return nil, true
	}
	add := func(kind memory.Kind, id string) {
		if id == "" {
			return
		}
		for _, existing := range anchors {
			if existing.Kind == kind && existing.ID == id {
				return
			}
		}
		anchors = append(anchors, memory.Anchor{Kind: kind, ID: id})
	}
	if a.Type == "external" && a.OwnerHuman != "" {
		add(memory.KindHuman, a.OwnerHuman)
		add(memory.KindTeam, a.Team)
		for _, team := range a.Teams {
			add(memory.KindTeam, team)
		}
		return anchors, false
	}
	switch a.Type {
	case "team_leader", "leader":
		add(memory.KindTeam, a.Team)
	case "worker":
		add(memory.KindAgent, a.ID)
	case "human":
		add(memory.KindHuman, a.ID)
		add(memory.KindTeam, a.Team)
	}
	return anchors, false
}

func splitActorTeams(raw string) []string {
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "Bearer " + s.cfg.BearerToken
		if s.cfg.BearerToken == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) != 1 {
			httputil.WriteError(w, http.StatusUnauthorized, httputil.CodeUnauthenticated, "internal bearer token required")
			return
		}
		if err := s.verifier.Verify(r); err != nil {
			httputil.WriteError(w, http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid caller claims")
			return
		}
		actor := ActorFromRequest(r)
		if actor.Type == "external" && actor.OwnerHuman != "" &&
			r.Method != http.MethodGet && r.Method != http.MethodHead {
			httputil.WriteError(w, http.StatusForbidden, httputil.CodeForbidden, "external assistant memory access is read-only")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), actorKey{}, actor)))
	})
}
