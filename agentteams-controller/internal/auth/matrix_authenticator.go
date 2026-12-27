package auth

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// MatrixWhoami validates a Matrix access token and returns the owning user id
// (e.g. "@alice:matrix.local"). Implemented by the tuwunel client.
type MatrixWhoami interface {
	Whoami(ctx context.Context, accessToken string) (userID string, err error)
}

// MatrixTokenAuthenticator validates Matrix identities and resolves current Human
// permissions: L1 administrator, L2 team scope, and L3 assigned-worker scope.
// Token validation is cached; mutable Human permissions are resolved per request.
//
// Cache bounds (#1706): the whoami cache is capped at defaultCacheMax
// entries. An insert that would exceed the cap first sweeps expired
// entries and, if none were removed, evicts the earliest-expiry entry
// (equivalent to LRU, since every insert uses the same TTL). This keeps
// memory bounded even under adversarial token spraying.
type MatrixTokenAuthenticator struct {
	k8s       client.Client
	namespace string
	whoami    MatrixWhoami

	cacheMu         sync.Mutex
	cache           map[[32]byte]cachedIdentity
	cacheTTL        time.Duration
	cacheMax        int
	cleanupInterval time.Duration
}

type cachedIdentity struct {
	userID string
	expiry time.Time
}

// NewMatrixTokenAuthenticator builds an authenticator backed by Matrix whoami
// and the Human CR.
func NewMatrixTokenAuthenticator(k8s client.Client, namespace string, whoami MatrixWhoami) *MatrixTokenAuthenticator {
	return &MatrixTokenAuthenticator{
		k8s:             k8s,
		namespace:       namespace,
		whoami:          whoami,
		cache:           make(map[[32]byte]cachedIdentity),
		cacheTTL:        defaultCacheTTL,
		cacheMax:        defaultCacheMax,
		cleanupInterval: defaultCleanupInterval,
	}
}

// Authenticate validates the token via whoami and resolves the Human CR.
// InvalidateCache drops every cached whoami result. Called after a password
// reset or rotation so a revoked Matrix token cannot keep authenticating until
// its cache entry expires.
func (a *MatrixTokenAuthenticator) InvalidateCache() {
	a.cacheMu.Lock()
	a.cache = make(map[[32]byte]cachedIdentity)
	a.cacheMu.Unlock()
}

func (a *MatrixTokenAuthenticator) Authenticate(ctx context.Context, token string) (*CallerIdentity, error) {
	if token == "" {
		return nil, fmt.Errorf("empty token")
	}

	key := sha256.Sum256([]byte(token))
	if id := a.getFromCache(key); id != nil {
		// Cache token validation, but resolve mutable permissions on every request.
		return a.resolveHuman(ctx, id.userID)
	}

	userID, err := a.whoami.Whoami(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("matrix whoami: %w", err)
	}
	if localpartFromUserID(userID) == "" {
		return nil, fmt.Errorf("matrix whoami returned invalid user id %q", userID)
	}

	identity, err := a.resolveHuman(ctx, userID)
	if err != nil {
		return nil, err
	}

	a.putToCache(key, userID)
	return identity, nil
}

// resolveHuman looks up the Human CR whose Matrix identity matches the token
// owner and builds the L2 team-leader identity.
//
// Matching is by the authoritative Matrix user id when the Human has been
// reconciled (Status.MatrixUserID — the id derived by the identity source,
// which for external_sso is a deterministic hash of issuer+subject and may
// differ from spec.username). Humans that have not been reconciled yet (no
// Status.MatrixUserID) fall back to the effective-username localpart, which
// matches the legacy_password identity source.
func (a *MatrixTokenAuthenticator) resolveHuman(ctx context.Context, userID string) (*CallerIdentity, error) {
	localpart := localpartFromUserID(userID)
	var humans v1beta1.HumanList
	if err := a.k8s.List(ctx, &humans, client.InNamespace(a.namespace)); err != nil {
		return nil, fmt.Errorf("list humans: %w", err)
	}
	for i := range humans.Items {
		h := &humans.Items[i]
		if h.Status.MatrixUserID != "" {
			if h.Status.MatrixUserID != userID {
				continue
			}
		} else if localpart == "" || h.Spec.EffectiveUsername(h.Name) != localpart {
			continue
		}
		if !h.DeletionTimestamp.IsZero() {
			return nil, fmt.Errorf("human %q is being deleted", h.Name)
		}
		switch h.Spec.PermissionLevel {
		case 1:
			if h.Status.MatrixUserID == "" {
				return nil, fmt.Errorf("L1 human %q has no reconciled Matrix identity", h.Name)
			}
			return &CallerIdentity{Role: RoleAdmin, Username: h.Name, MatrixUserID: userID, HumanPermissionLevel: 1}, nil
		case 2:
			teams := make([]string, len(h.Spec.AccessibleTeams))
			copy(teams, h.Spec.AccessibleTeams)
			var memberships v1beta1.TeamList
			if err := a.k8s.List(ctx, &memberships, client.InNamespace(a.namespace)); err != nil {
				return nil, fmt.Errorf("list human teams: %w", err)
			}
			for _, team := range memberships.Items {
				member := team.Spec.Admin != nil && team.Spec.Admin.Name == h.Name
				for _, human := range team.Spec.HumanMembers {
					if human.MatrixUserID != "" {
						member = member || human.MatrixUserID == userID
					} else {
						member = member || human.Name == h.Name
					}
				}
				if !member {
					continue
				}
				found := false
				for _, name := range teams {
					found = found || name == team.Name
				}
				if !found {
					teams = append(teams, team.Name)
				}
			}
			// Capabilities are granted on the Human CR (#1220 §3). Only L2
			// humans carry them — level-3 humans are rejected to their own
			// branch below, and SA-based identities never pass through here
			// (#1220 §5: team leaders never hold capabilities).
			caps := make([]string, len(h.Spec.Capabilities))
			copy(caps, h.Spec.Capabilities)
			return &CallerIdentity{
				MatrixUserID:         userID,
				HumanPermissionLevel: h.Spec.PermissionLevel,
				Role:                 RoleHuman,
				Username:             h.Name,
				Teams:                teams,
				Capabilities:         caps,
				CanCreateTeams:       h.Spec.CanCreateTeams,
				MaxTeams:             h.Spec.MaxTeams,
				CanCreateWorkers:     h.Spec.CanCreateWorkers,
				MaxWorkers:           h.Spec.MaxWorkers,
			}, nil
		case 3:
			// L3 (worker-scoped, #1220 §2/Q2): read-only access to exactly
			// the assigned workers. Teams and capabilities are L2 fields
			// and stay empty for L3 identities, whatever the CR carries —
			// the level is the discriminator (low-privilege item E: no new
			// Role value, AccessibleWorkers non-empty marks the L3 read
			// leg).
			workers := make([]string, len(h.Spec.AccessibleWorkers))
			copy(workers, h.Spec.AccessibleWorkers)
			return &CallerIdentity{
				MatrixUserID:         userID,
				HumanPermissionLevel: h.Spec.PermissionLevel,
				Role:                 RoleHuman,
				Username:             h.Name,
				AccessibleWorkers:    workers,
			}, nil
		default:
			return nil, fmt.Errorf("human %q has unsupported permissionLevel %d (1=admin, 2=team, 3=worker)", localpart, h.Spec.PermissionLevel)
		}
	}
	return nil, fmt.Errorf("no human with a supported permission level (1=admin, 2=team, 3=worker) matches matrix user %q", userID)
}

func (a *MatrixTokenAuthenticator) getFromCache(key [32]byte) *cachedIdentity {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	now := time.Now()
	// Keep the hot lookup constant-time. Inserts sweep at capacity.
	if v, ok := a.cache[key]; ok && now.Before(v.expiry) {
		return &v
	}
	return nil
}

func (a *MatrixTokenAuthenticator) putToCache(key [32]byte, userID string) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if a.cacheMax > 0 && len(a.cache) >= a.cacheMax {
		if a.sweepExpiredLocked(time.Now()) == 0 {
			a.evictOldestLocked()
		}
	}
	a.cache[key] = cachedIdentity{userID: userID, expiry: time.Now().Add(a.cacheTTL)}
}

// sweepExpiredLocked deletes entries whose expiry is at or before now. Caller
// must hold a.cacheMu for write.
func (a *MatrixTokenAuthenticator) sweepExpiredLocked(now time.Time) int {
	n := 0
	for k, v := range a.cache {
		if !now.Before(v.expiry) {
			delete(a.cache, k)
			n++
		}
	}
	return n
}

// evictOldestLocked deletes the entry with the earliest expiry — equivalent to
// LRU here because every insert uses the same TTL, so insertion order matches
// expiry order. Caller must hold a.cacheMu for write.
func (a *MatrixTokenAuthenticator) evictOldestLocked() {
	var oldestKey [32]byte
	var oldestExp time.Time
	found := false
	for k, v := range a.cache {
		if !found || v.expiry.Before(oldestExp) {
			oldestKey = k
			oldestExp = v.expiry
			found = true
		}
	}
	if found {
		delete(a.cache, oldestKey)
	}
}

// localpartFromUserID extracts the localpart from a Matrix user id
// ("@alice:matrix.local" → "alice").
func localpartFromUserID(userID string) string {
	if !strings.HasPrefix(userID, "@") {
		return ""
	}
	rest := userID[1:]
	if idx := strings.IndexByte(rest, ':'); idx >= 0 {
		return rest[:idx]
	}
	return rest
}

// CompositeAuthenticator tries a chain of authenticators in order and returns
// the first successful identity. This is how A2 coexists with the existing SA
// token path: SA TokenReview first, then Matrix whoami → Human.
type CompositeAuthenticator struct {
	authenticators []Authenticator
}

// NewCompositeAuthenticator builds a fallback authenticator chain.
func NewCompositeAuthenticator(authenticators ...Authenticator) *CompositeAuthenticator {
	return &CompositeAuthenticator{authenticators: authenticators}
}

// InvalidateCache clears every underlying cache that supports it.
func (c *CompositeAuthenticator) InvalidateCache() {
	for _, a := range c.authenticators {
		if invalidator, ok := a.(interface{ InvalidateCache() }); ok {
			invalidator.InvalidateCache()
		}
	}
}

// Authenticate tries each underlying authenticator until one succeeds.
func (c *CompositeAuthenticator) Authenticate(ctx context.Context, token string) (*CallerIdentity, error) {
	// Only a previously verified Matrix identity can skip the SA probe.
	// Resolve current permissions even on a cache hit.
	if len(c.authenticators) == 2 {
		_, sa := c.authenticators[0].(*TokenReviewAuthenticator)
		if matrix, ok := c.authenticators[1].(*MatrixTokenAuthenticator); sa && ok {
			if cached := matrix.getFromCache(sha256.Sum256([]byte(token))); cached != nil {
				return matrix.resolveHuman(ctx, cached.userID)
			}
		}
	}
	var lastErr error
	for _, a := range c.authenticators {
		if a == nil {
			continue
		}
		id, err := a.Authenticate(ctx, token)
		if err == nil {
			return id, nil
		}
		lastErr = err
		log.Printf("[AUTH] authenticator %T failed: %v", a, err)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no authenticators configured")
	}
	return nil, fmt.Errorf("token not authenticated: %w", lastErr)
}
