package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// ExternalAgentBindingTokenPrefix is the opaque binding-token prefix
	// minted at join-code exchange. Binding tokens are platform API bearers
	// for the external agent identity.
	ExternalAgentBindingTokenPrefix = "bt-"

	// ExternalAgentBindingTokenField indexes status.bindingTokenHash for the
	// authenticator's reverse lookup. Registered by app.initFieldIndexers.
	ExternalAgentBindingTokenField = "status.bindingTokenHash"
)

// ExternalAgentTokenAuthenticator resolves an ExternalAgent binding token
// (bt-…) to a RoleExternalAgent identity. The token is only ever supplied in
// the Authorization header; it is hashed before lookup and never logged.
//
// The identity is re-resolved on every request: owner Human scope, binding
// state and binding expiry are all checked live so unbind/revoke and owner
// scope changes take effect immediately (no token cache). Persistence and
// scope come from the configured ExternalAgentLookup: the CR-backed lookup by
// default, or the service-backed lookup when
// AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service. A service failure fails the
// request closed; it never falls back to CRs.
type ExternalAgentTokenAuthenticator struct {
	lookup ExternalAgentLookup
	now    func() time.Time
}

// NewExternalAgentTokenAuthenticator builds the CR-backed binding-token
// authenticator.
func NewExternalAgentTokenAuthenticator(c client.Client, namespace string) *ExternalAgentTokenAuthenticator {
	return &ExternalAgentTokenAuthenticator{
		lookup: NewCRExternalAgentLookup(c, namespace),
		now:    time.Now,
	}
}

// NewExternalAgentTokenAuthenticatorWithLookup builds the authenticator over
// an explicit EA lookup (the service-backed store in R3, or the shared CR
// store). The lookup owns the persistence authority and namespace.
func NewExternalAgentTokenAuthenticatorWithLookup(lookup ExternalAgentLookup) *ExternalAgentTokenAuthenticator {
	if lookup == nil {
		panic("auth: nil ExternalAgentLookup")
	}
	return &ExternalAgentTokenAuthenticator{lookup: lookup, now: time.Now}
}

// Authenticate validates an ExternalAgent binding token and resolves the
// identity with its effective team scope. An assistant (secretary) is
// owner-bound (ownerHuman required) and inherits a narrowed subset of the
// owner's teams; a worker is team-bound (spec.team required) and its scope
// comes from that Team's authoritative roster, never from ownerHuman.
func (a *ExternalAgentTokenAuthenticator) Authenticate(ctx context.Context, token string) (*CallerIdentity, error) {
	if token == "" || !strings.HasPrefix(token, ExternalAgentBindingTokenPrefix) {
		return nil, fmt.Errorf("not an external-agent binding token")
	}
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])

	agent, err := a.findAgentByBindingToken(ctx, hash)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		return nil, fmt.Errorf("external-agent binding token invalid")
	}
	if !agent.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("external agent %q is being deleted", agent.Name)
	}
	if agent.Status.Status != v1beta1.ExternalAgentStatusBound || agent.Status.BindingTokenHash == "" {
		return nil, fmt.Errorf("external agent %q is not bound", agent.Name)
	}
	if agent.Status.BindingTokenHash != hash {
		return nil, fmt.Errorf("external-agent binding token invalid")
	}
	if agent.Status.BindingExpiresAt != "" {
		expires, perr := time.Parse(time.RFC3339, agent.Status.BindingExpiresAt)
		if perr != nil || !a.now().Before(expires) {
			return nil, fmt.Errorf("external agent %q binding expired", agent.Name)
		}
	}

	role := agent.Spec.EffectiveRole()
	identity := &CallerIdentity{
		Role:              RoleExternalAgent,
		Username:          agent.Name,
		WorkerName:        agent.Name,
		MatrixUserID:      agent.Status.MatrixUserID,
		ExternalAgentRole: role,
	}
	if role == v1beta1.ExternalAgentRoleWorker {
		teams, err := a.lookup.ExternalAgentTeamScope(ctx, agent)
		if err != nil {
			return nil, err
		}
		identity.Teams = teams
		// ownerHuman is registrant/audit metadata for a worker and never a
		// permission source. Audit attribution names the owning team.
		identity.OnBehalfOf = strings.TrimSpace(agent.Spec.Team)
		return identity, nil
	}
	ownerName, err := a.lookup.ResolveExternalAgentOwner(ctx, agent)
	if err != nil {
		return nil, err
	}
	teams, err := a.lookup.ExternalAgentTeamScope(ctx, agent)
	if err != nil {
		return nil, err
	}
	identity.Teams = teams
	identity.OwnerHuman = ownerName
	identity.OnBehalfOf = ownerName
	return identity, nil
}

func (a *ExternalAgentTokenAuthenticator) findAgentByBindingToken(ctx context.Context, hash string) (*v1beta1.ExternalAgent, error) {
	return a.lookup.FindExternalAgentByBindingToken(ctx, hash)
}
