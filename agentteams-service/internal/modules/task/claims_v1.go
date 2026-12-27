package task

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ClaimsV1 is the 42-num internal claims contract: audience-scoped, with an
// optional project and a replay cache key (jti).
type ClaimsV1 struct {
	Audience   string
	ActorType  string
	ActorID    string
	OnBehalfOf string
	TeamID     string
	// Teams is the delegated external-worker effective team set (see Claims).
	Teams []string
	// OwnerHuman is the signed owner identity of an assistant external agent
	// (see Claims).
	OwnerHuman string
	// ExternalAgentRole is the canonical worker|secretary role (see Claims).
	ExternalAgentRole string
	// PrincipalUID is the service-issued worker_uid the controller signs for
	// a worker actor (X-Atf-Principal-UID, see Claims). Appended after the
	// ea-role line, matching the controller's canonical order; empty keeps
	// non-worker claims byte-identical.
	PrincipalUID string
	ProjectUID   string
	RequestID    string
	TraceID      string
	TokenJTI     string
	IssuedAt     int64
	// Human mirrors the controller's X-Atf-Human attestation (privileged
	// human caller: Human CR permissionLevel 1). Signed in the v2
	// canonical; false keeps the legacy canonical byte-identical so
	// mixed-version rollouts keep validating.
	Human bool
}

// Canonical is the v1 signed byte string (v2 when the privileged-human
// attestation is present).
func (c ClaimsV1) Canonical() string {
	base := ""
	if c.Human {
		base = fmt.Sprintf("v2\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d\ntrue",
			c.Audience, c.ActorType, c.ActorID, c.OnBehalfOf, c.TeamID, c.ProjectUID,
			c.RequestID, c.TraceID, c.TokenJTI, c.IssuedAt)
	} else {
		base = fmt.Sprintf("v1\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d",
			c.Audience, c.ActorType, c.ActorID, c.OnBehalfOf, c.TeamID, c.ProjectUID,
			c.RequestID, c.TraceID, c.TokenJTI, c.IssuedAt)
	}
	if len(c.Teams) > 0 {
		base += "\n" + strings.Join(c.Teams, ",")
	}
	if c.OwnerHuman != "" {
		base += "\nowner:" + c.OwnerHuman
	}
	if c.ExternalAgentRole != "" {
		base += "\nea-role:" + c.ExternalAgentRole
	}
	if c.PrincipalUID != "" {
		base += "\nprincipal:" + c.PrincipalUID
	}
	return base
}

// SignV1 signs the v1 claims.
func SignV1(secret string, c ClaimsV1) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(c.Canonical()))
	return hex.EncodeToString(mac.Sum(nil))
}

// ErrAudience marks claims for another module.
var ErrAudience = errors.New("task: claims audience mismatch")

// ReplayCache rejects a repeated jti within TTL.
type ReplayCache struct {
	mu   sync.Mutex
	seen map[string]time.Time
	TTL  time.Duration
}

// NewReplayCache returns a cache with a 2x clock-window TTL.
func NewReplayCache() *ReplayCache {
	return &ReplayCache{seen: map[string]time.Time{}, TTL: 2 * time.Minute}
}

// Seen records key and reports whether it was already present. Empty keys are
// not tracked (legacy claims have no jti).
func (c *ReplayCache) Seen(key string, now time.Time) bool {
	if key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, exp := range c.seen {
		if exp.Before(now) {
			delete(c.seen, k)
		}
	}
	if exp, ok := c.seen[key]; ok && exp.After(now) {
		return true
	}
	ttl := c.TTL
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	c.seen[key] = now.Add(ttl)
	return false
}

// ClaimsVerifier verifies v1 (audience-scoped) claims, falling back to the
// legacy v0 format when no audience header is present. Two secrets are
// accepted so a rotation can overlap.
type ClaimsVerifier struct {
	Audience string
	Secret   string
	Previous string
	Now      func() time.Time
	Replay   *ReplayCache
	// V0Disabled rejects the legacy v0 fallback (v0 claims carry no
	// audience binding and no replay check). Default false preserves the
	// fallback until every emitter signs v1.
	V0Disabled bool
	// Deny, when set, records a failed verification (best effort; it must
	// not change the 401 response).
	Deny func(ctx context.Context, r *http.Request, err error)
}

// Middleware verifies bearer + claims and then serves next.
func (v *ClaimsVerifier) Middleware(next http.Handler) http.Handler {
	if v.Now == nil {
		v.Now = time.Now
	}
	if v.Replay == nil {
		v.Replay = NewReplayCache()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := v.Verify(r); err != nil {
			if v.Deny != nil {
				v.Deny(r.Context(), r, err)
			}
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"code": "unauthenticated", "message": "invalid caller claims"}})
			return
		}
		next.ServeHTTP(w, withVerifiedHeaders(r))
	})
}

// Verify checks the claims on r.
func (v *ClaimsVerifier) Verify(r *http.Request) error {
	now := v.Now()
	secrets := []string{v.Secret}
	if v.Previous != "" {
		secrets = append(secrets, v.Previous)
	}
	got := r.Header.Get("X-Atf-Signature")
	audience := r.Header.Get("X-Atf-Audience")
	if audience != "" {
		if v.Audience != "" && audience != v.Audience {
			return ErrAudience
		}
		issued, err := strconv.ParseInt(r.Header.Get("X-Atf-Issued-At"), 10, 64)
		if err != nil {
			return ErrClaims
		}
		c := ClaimsV1{
			Audience: audience, ActorType: r.Header.Get("X-Atf-Actor-Type"), ActorID: r.Header.Get("X-Atf-Actor"),
			OnBehalfOf: r.Header.Get("X-Atf-On-Behalf-Of"), TeamID: r.Header.Get("X-Atf-Team"),
			Teams:             splitTeamsHeader(r.Header.Get("X-Atf-Teams")),
			OwnerHuman:        r.Header.Get("X-Atf-Owner-Human"),
			ExternalAgentRole: r.Header.Get("X-Atf-External-Agent-Role"),
			PrincipalUID:      r.Header.Get("X-Atf-Principal-UID"),
			ProjectUID:        r.Header.Get("X-Atf-Project"), RequestID: r.Header.Get("X-Request-Id"),
			TraceID: r.Header.Get("X-Trace-Id"), TokenJTI: r.Header.Get("X-Atf-Token-Jti"), IssuedAt: issued,
			Human: r.Header.Get("X-Atf-Human") == "1",
		}
		if c.ActorID == "" {
			return ErrClaims
		}
		if err := validateExternalAgentRoleClaims(c.ExternalAgentRole, c.OwnerHuman); err != nil {
			return err
		}
		ok := false
		for _, s := range secrets {
			if hmac.Equal([]byte(SignV1(s, c)), []byte(got)) {
				ok = true
				break
			}
		}
		if !ok {
			return ErrClaims
		}
		if d := now.Unix() - c.IssuedAt; d > 60 || d < -60 {
			return ErrClaimsExpired
		}
		if v.Replay != nil && v.Replay.Seen(c.TokenJTI, now) {
			return ErrClaims
		}
		return nil
	}
	// Legacy v0 claims (no audience binding, no replay check).
	if v.V0Disabled {
		return ErrClaims
	}
	for _, s := range secrets {
		if _, err := ClaimsFromHeader(s, now, r.Header); err == nil {
			return nil
		}
	}
	return ErrClaims
}

// verifiedHeadersKey carries the canonical identity headers of a verified
// caller to the module proxy, which re-injects them after stripping any
// client-supplied identity headers.
type verifiedHeadersKey struct{}

var canonicalIdentityHeaders = []string{
	"X-Atf-Audience", "X-Atf-Actor-Type", "X-Atf-Actor", "X-Atf-On-Behalf-Of",
	"X-Atf-Team", "X-Atf-Teams", "X-Atf-Project", "X-Request-Id", "X-Trace-Id", "X-Atf-Token-Jti", "X-Atf-Issued-At",
	"X-Atf-Human", "X-Atf-Owner-Human", "X-Atf-External-Agent-Role", "X-Atf-Principal-UID",
}

func withVerifiedHeaders(r *http.Request) *http.Request {
	h := make(http.Header, len(canonicalIdentityHeaders))
	for _, k := range canonicalIdentityHeaders {
		if v := r.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	return r.WithContext(context.WithValue(r.Context(), verifiedHeadersKey{}, h))
}

// InjectVerifiedHeaders copies the kernel-verified identity headers onto the
// outbound module request. It is a no-op outside the verified middleware.
func InjectVerifiedHeaders(out *http.Request) {
	h, ok := out.Context().Value(verifiedHeadersKey{}).(http.Header)
	if !ok {
		return
	}
	for k, vs := range h {
		for _, v := range vs {
			out.Header.Set(k, v)
		}
	}
}
