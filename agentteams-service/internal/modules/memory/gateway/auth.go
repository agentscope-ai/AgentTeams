package gateway

import (
	"context"
	"crypto/subtle"
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// Actor is the authenticated caller carried by the kernel-verified internal
// claims (X-Atf-* headers signed by the controller gateway). It mirrors the
// service's existing claims/identity pattern instead of introducing a second
// identity model.
type Actor struct {
	Type       string // system | manager | team_leader | leader | worker | human
	ID         string
	OnBehalfOf string
	Team       string
	Project    string
	Human      bool // privileged-human attestation (Human CR permissionLevel 1)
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
		Project:    r.Header.Get("X-Atf-Project"),
		Human:      r.Header.Get("X-Atf-Human") == "1",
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

// Allowed evaluates the W1 actor -> anchor policy:
//
//   - L1 (system / manager / privileged human): every anchor;
//   - team_leader / leader: its own team anchor and its project claim;
//   - worker: its own agent anchor only;
//   - human: its own human anchor, and team/project anchors named by its
//     claims (deeper team/project membership ACL stays W2);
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
	switch a.Type {
	case "team_leader", "leader":
		switch kind {
		case memory.KindTeam:
			return a.Team != "" && id == a.Team
		case memory.KindProject:
			return a.Project != "" && id == a.Project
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
		case memory.KindProject:
			return a.Project != "" && id == a.Project
		}
		return false
	default:
		return false
	}
}

// AuthorizedAnchors lists the anchors this actor may name. L1 callers get the
// empty list with all=true (a full registry inventory is an ops/W2 route);
// everyone else gets the anchors their claims identify.
func (a Actor) AuthorizedAnchors() (anchors []memory.Anchor, all bool) {
	if a.IsL1() {
		return nil, true
	}
	add := func(kind memory.Kind, id string) {
		if id != "" {
			anchors = append(anchors, memory.Anchor{Kind: kind, ID: id})
		}
	}
	switch a.Type {
	case "team_leader", "leader":
		add(memory.KindTeam, a.Team)
		add(memory.KindProject, a.Project)
	case "worker":
		add(memory.KindAgent, a.ID)
	case "human":
		add(memory.KindHuman, a.ID)
		add(memory.KindTeam, a.Team)
		add(memory.KindProject, a.Project)
	}
	return anchors, false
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
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), actorKey{}, actor)))
	})
}
