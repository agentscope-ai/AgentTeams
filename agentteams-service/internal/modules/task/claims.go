package task

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Claims is the controller -> service caller identity carried on the wire.
// The header names and canonical string match the controller taskforge
// client so both sides sign the same bytes.
type Claims struct {
	ActorType  string
	ActorID    string
	OnBehalfOf string
	TeamID     string
	// Teams is the delegated external-worker effective team set (signed as
	// an extra canonical line only when present). Empty for every other
	// identity; on_behalf_of is never used as an ACL grant.
	Teams []string
	// OwnerHuman is the controller-signed owner identity of an assistant
	// (secretary) external agent. It is distinct from OnBehalfOf (audit only)
	// and drives the service's owner project-access inheritance, capped at
	// write. Worker external agents never carry it. Signed as an extra
	// canonical line only when present.
	OwnerHuman string
	// ExternalAgentRole is the canonical worker|secretary role of an
	// external actor (signed as an extra canonical line only when present).
	// Secretary claims must carry OwnerHuman; worker claims must not.
	ExternalAgentRole string
	// PrincipalUID is the service-issued worker_uid the controller signs for
	// a worker actor (X-Atf-Principal-UID, T-55 R4b G1 B+). The controller
	// appends "\nprincipal:<uid>" to its canonical for worker actors, so the
	// verifier must mirror that suffix: without it every RoleWorker service
	// call fails HMAC verification (401 invalid caller claims). Appended only
	// when non-empty, so non-worker claims stay byte-identical.
	PrincipalUID string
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

// Canonical is the signed byte string (v1 line format; v2 when the
// privileged-human attestation is present).
func (c Claims) Canonical() string {
	base := ""
	if c.Human {
		base = fmt.Sprintf("v2\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d\ntrue",
			c.ActorType, c.ActorID, c.OnBehalfOf, c.TeamID, c.RequestID, c.TraceID, c.TokenJTI, c.IssuedAt)
	} else {
		base = fmt.Sprintf("v1\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d",
			c.ActorType, c.ActorID, c.OnBehalfOf, c.TeamID, c.RequestID, c.TraceID, c.TokenJTI, c.IssuedAt)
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

// Sign returns the lowercase hex HMAC-SHA256 of the canonical claims.
func Sign(secret string, c Claims) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(c.Canonical()))
	return hex.EncodeToString(mac.Sum(nil))
}

var (
	// ErrClaims marks a missing or invalid claims header set.
	ErrClaims = errors.New("task: invalid caller claims")
	// ErrClaimsExpired marks claims outside the clock window.
	ErrClaimsExpired = errors.New("task: claims expired")
)

// ClaimsFromHeader parses and verifies the X-Atf-* headers.
func ClaimsFromHeader(secret string, now time.Time, h http.Header) (Claims, error) {
	issued, err := strconv.ParseInt(h.Get("X-Atf-Issued-At"), 10, 64)
	if err != nil {
		return Claims{}, fmt.Errorf("%w: bad issued-at", ErrClaims)
	}
	c := Claims{
		ActorType:         h.Get("X-Atf-Actor-Type"),
		ActorID:           h.Get("X-Atf-Actor"),
		OnBehalfOf:        h.Get("X-Atf-On-Behalf-Of"),
		TeamID:            h.Get("X-Atf-Team"),
		Teams:             splitTeamsHeader(h.Get("X-Atf-Teams")),
		OwnerHuman:        h.Get("X-Atf-Owner-Human"),
		ExternalAgentRole: h.Get("X-Atf-External-Agent-Role"),
		PrincipalUID:      h.Get("X-Atf-Principal-UID"),
		RequestID:         h.Get("X-Request-Id"),
		TraceID:           h.Get("X-Trace-Id"),
		TokenJTI:          h.Get("X-Atf-Token-Jti"),
		IssuedAt:          issued,
		Human:             h.Get("X-Atf-Human") == "1",
	}
	if strings.ContainsAny(c.ActorType+c.ActorID+c.OnBehalfOf+c.TeamID+c.RequestID+c.TraceID+c.TokenJTI+c.OwnerHuman+c.ExternalAgentRole+c.PrincipalUID, "\r\n") {
		return Claims{}, fmt.Errorf("%w: newline in claims", ErrClaims)
	}
	if c.ActorID == "" {
		return Claims{}, fmt.Errorf("%w: missing actor", ErrClaims)
	}
	if err := validateExternalAgentRoleClaims(c.ExternalAgentRole, c.OwnerHuman); err != nil {
		return Claims{}, err
	}
	got := h.Get("X-Atf-Signature")
	if !hmac.Equal([]byte(Sign(secret, c)), []byte(got)) {
		return Claims{}, fmt.Errorf("%w: bad signature", ErrClaims)
	}
	delta := now.Unix() - c.IssuedAt
	if delta > 60 || delta < -60 {
		return Claims{}, ErrClaimsExpired
	}
	return c, nil
}

// BearerGuard requires the shared bearer token (constant time), the auth
// shape the controller gateway uses when it forwards task calls.
func BearerGuard(token string, next http.Handler) http.Handler {
	want := "Bearer " + token
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) != 1 {
			writeTaskError(w, errUnauthenticated)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// errUnauthenticated maps to 401 in writeTaskError.
var errUnauthenticated = errors.New("task: unauthenticated")

// ClaimsGuard verifies the caller claims and then serves next. A nil now
// uses time.Now.
func ClaimsGuard(secret string, now func() time.Time, next http.Handler) http.Handler {
	if now == nil {
		now = time.Now
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := ClaimsFromHeader(secret, now(), r.Header); err != nil {
			status := http.StatusUnauthorized
			if errors.Is(err, ErrClaimsExpired) {
				status = http.StatusUnauthorized
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthenticated","message":"invalid caller claims"}}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// splitTeamsHeader parses the signed comma-separated team set. Empty entries
// are dropped; order is preserved so the canonical signature matches the
// controller's signer byte-for-byte.
func splitTeamsHeader(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// validateExternalAgentRoleClaims enforces the external role/ownership
// consistency server-side: a secretary claim must carry its owner Human
// (project access follows the owner, capped at write), a worker claim must
// not (ownerHuman never grants a worker anything); unknown roles are rejected.
// Empty role keeps legacy (pre-R3) claims valid.
func validateExternalAgentRoleClaims(role, ownerHuman string) error {
	switch role {
	case "":
		return nil
	case "worker":
		if ownerHuman != "" {
			return fmt.Errorf("%w: worker external claims must not carry ownerHuman", ErrClaims)
		}
	case "secretary":
		if ownerHuman == "" {
			return fmt.Errorf("%w: secretary external claims require ownerHuman", ErrClaims)
		}
	default:
		return fmt.Errorf("%w: unsupported external agent role %q", ErrClaims, role)
	}
	return nil
}
