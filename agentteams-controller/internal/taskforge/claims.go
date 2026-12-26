package taskforge

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

type ActorType string

const (
	ActorHuman   ActorType = "human"
	ActorWorker  ActorType = "worker"
	ActorManager ActorType = "manager"
	ActorLeader  ActorType = "leader"
	// ActorExternal is an externally managed, owner-bound assistant agent
	// (RoleExternalAgent). Its OnBehalfOf carries the human owner for audit;
	// Human stays false so human-only approval gates remain closed.
	ActorExternal ActorType = "external"
	ActorSystem   ActorType = "system"
)

type Claims struct {
	ActorType  ActorType
	ActorID    string
	OnBehalfOf string
	TeamID     string
	// Teams is the full effective team set of a delegated external worker
	// identity (owner Human teams intersected with delegatedTeams). It is
	// appended to the signed canonical only when non-empty, so every
	// existing claim stays byte-identical. Service-side project ACLs consult
	// every entry (never on_behalf_of) to grant the owner's team scope.
	Teams []string
	// OwnerHuman is the signed owner identity of an assistant (secretary)
	// external agent. It is separate from OnBehalfOf (audit attribution) and
	// is used only by the service's external project ACL inheritance: an
	// assistant's effective project access is max(its own, the owner's),
	// capped at write. Worker external agents never carry it. Appended to the
	// canonical only when non-empty so existing claims stay byte-identical.
	OwnerHuman string
	// ExternalAgentRole is the canonical worker|secretary role of a
	// RoleExternalAgent caller. It distinguishes the two external permission
	// models server-side (secretary: per-owner scope, project cap write;
	// worker: team rules) without inferring from OwnerHuman. Appended to the
	// canonical only when non-empty so existing claims stay byte-identical.
	ExternalAgentRole string
	// PrincipalUID is the service-issued worker_uid for a worker actor
	// (R4b grants G1 / B+). Appended to the canonical only when
	// non-empty so existing claims stay byte-identical.
	PrincipalUID string
	ProjectUID   string
	// Audience scopes v1 claims to one module (e.g. agentteams-service).
	// Empty keeps the legacy v0 canonical for rollout compatibility.
	Audience  string
	RequestID string
	TraceID   string
	TokenJTI  string
	IssuedAt  int64
	// Human marks a privileged human caller (Human CR permissionLevel 1,
	// surfaced to the controller as RoleAdmin). Signed in the v2 canonical
	// so downstream human-gated writes (attention resolve) can trust the
	// controller's human-identity attestation. False keeps the legacy
	// canonical byte-identical, so mixed-version rollouts keep validating.
	Human bool
}

var (
	ErrClaimsExpired     = errors.New("taskforge: claims expired")
	ErrInvalidSignature  = errors.New("taskforge: invalid claims signature")
	ErrClaimsClockWindow = errors.New("taskforge: claims issued outside the clock window")
	ErrInvalidClaims     = errors.New("taskforge: invalid claims")
)

// IsV1 reports whether the claims carry the v1 audience segment.
func (c Claims) IsV1() bool { return c.Audience != "" }

func (c Claims) Canonical() string {
	base := ""
	if c.IsV1() {
		if c.Human {
			base = fmt.Sprintf("v2\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d\ntrue",
				c.Audience, c.ActorType, c.ActorID, c.OnBehalfOf, c.TeamID, c.ProjectUID, c.RequestID, c.TraceID, c.TokenJTI, c.IssuedAt)
		} else {
			base = fmt.Sprintf("v1\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d",
				c.Audience, c.ActorType, c.ActorID, c.OnBehalfOf, c.TeamID, c.ProjectUID, c.RequestID, c.TraceID, c.TokenJTI, c.IssuedAt)
		}
	} else if c.Human {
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

func (c Claims) Validate() error {
	for _, field := range append([]string{string(c.ActorType), c.ActorID, c.OnBehalfOf, c.TeamID, c.ProjectUID, c.Audience, c.RequestID, c.TraceID, c.TokenJTI, c.OwnerHuman, c.PrincipalUID, c.ExternalAgentRole}, c.Teams...) {
		if strings.ContainsAny(field, "\r\n,") {
			return ErrInvalidClaims
		}
	}
	if c.ActorID == "" {
		return fmt.Errorf("%w: actor id is required", ErrInvalidClaims)
	}
	return nil
}

func Sign(secret string, c Claims) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(c.Canonical()))
	return hex.EncodeToString(mac.Sum(nil))
}

func Verify(secret string, c Claims, sig string, now time.Time) error {
	if err := c.Validate(); err != nil {
		return err
	}
	expected := Sign(secret, c)
	if !hmac.Equal([]byte(expected), []byte(sig)) {
		return ErrInvalidSignature
	}
	delta := now.Unix() - c.IssuedAt
	if delta > 60 || delta < -60 {
		return ErrClaimsExpired
	}
	return nil
}
