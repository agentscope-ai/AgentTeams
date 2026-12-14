package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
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
// The identity is re-resolved from CRs on every request: owner Human scope,
// binding state and binding expiry are all checked live so unbind/revoke and
// owner scope changes take effect immediately (no token cache).
type ExternalAgentTokenAuthenticator struct {
	k8s       client.Client
	namespace string
	now       func() time.Time
}

// NewExternalAgentTokenAuthenticator builds the binding-token authenticator.
func NewExternalAgentTokenAuthenticator(c client.Client, namespace string) *ExternalAgentTokenAuthenticator {
	return &ExternalAgentTokenAuthenticator{
		k8s:       c,
		namespace: namespace,
		now:       time.Now,
	}
}

// Authenticate validates an ExternalAgent binding token and resolves the
// owner-bound identity with its effective delegated team scope.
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

	owner, err := a.resolveOwner(ctx, agent.Spec.OwnerHuman)
	if err != nil {
		return nil, err
	}
	ownerTeams, err := HumanAccessibleTeams(ctx, a.k8s, a.namespace, owner)
	if err != nil {
		return nil, err
	}
	teams := delegatedTeamScope(ownerTeams, agent.Spec.DelegatedTeams)
	return &CallerIdentity{
		Role:         RoleExternalAgent,
		Username:     agent.Name,
		WorkerName:   agent.Name,
		MatrixUserID: agent.Status.MatrixUserID,
		Teams:        teams,
		OwnerHuman:   owner.Name,
		OnBehalfOf:   owner.Name,
	}, nil
}

func (a *ExternalAgentTokenAuthenticator) findAgentByBindingToken(ctx context.Context, hash string) (*v1beta1.ExternalAgent, error) {
	var list v1beta1.ExternalAgentList
	err := a.k8s.List(ctx, &list, client.InNamespace(a.namespace),
		client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector(ExternalAgentBindingTokenField, hash)})
	if err != nil {
		// The fake client and any deployment without the index fall back to a
		// namespace list. The index is an optimization, not a correctness
		// requirement.
		if listErr := a.k8s.List(ctx, &list, client.InNamespace(a.namespace)); listErr != nil {
			return nil, fmt.Errorf("list external agents: %w", listErr)
		}
	}
	for i := range list.Items {
		if list.Items[i].Status.BindingTokenHash == hash {
			return &list.Items[i], nil
		}
	}
	return nil, nil
}

func (a *ExternalAgentTokenAuthenticator) resolveOwner(ctx context.Context, name string) (*v1beta1.Human, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("external agent has no ownerHuman binding")
	}
	var owner v1beta1.Human
	if err := a.k8s.Get(ctx, types.NamespacedName{Namespace: a.namespace, Name: name}, &owner); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("external agent owner human %q not found", name)
		}
		return nil, fmt.Errorf("get external agent owner human %q: %w", name, err)
	}
	if !owner.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("external agent owner human %q is being deleted", name)
	}
	if owner.Spec.PermissionLevel != 1 && owner.Spec.PermissionLevel != 2 {
		return nil, fmt.Errorf("external agent owner human %q has unsupported permissionLevel %d (1=admin, 2=team)", name, owner.Spec.PermissionLevel)
	}
	return &owner, nil
}

// delegatedTeamScope intersects the owner's current teams with the optional
// explicit delegation. Empty delegation inherits the owner's full set; an
// explicit list can only narrow it (never expand beyond the owner).
func delegatedTeamScope(ownerTeams, delegated []string) []string {
	if len(delegated) == 0 {
		out := make([]string, len(ownerTeams))
		copy(out, ownerTeams)
		sort.Strings(out)
		return out
	}
	allowed := make(map[string]struct{}, len(ownerTeams))
	for _, team := range ownerTeams {
		allowed[team] = struct{}{}
	}
	seen := make(map[string]struct{}, len(delegated))
	out := make([]string, 0, len(delegated))
	for _, team := range delegated {
		team = strings.TrimSpace(team)
		if team == "" {
			continue
		}
		if _, ok := allowed[team]; !ok {
			continue
		}
		if _, ok := seen[team]; ok {
			continue
		}
		seen[team] = struct{}{}
		out = append(out, team)
	}
	sort.Strings(out)
	return out
}
