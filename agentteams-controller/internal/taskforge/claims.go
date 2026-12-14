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
	ProjectUID string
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
	if c.IsV1() {
		if c.Human {
			return fmt.Sprintf("v2\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d\ntrue",
				c.Audience, c.ActorType, c.ActorID, c.OnBehalfOf, c.TeamID, c.ProjectUID, c.RequestID, c.TraceID, c.TokenJTI, c.IssuedAt)
		}
		return fmt.Sprintf("v1\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d",
			c.Audience, c.ActorType, c.ActorID, c.OnBehalfOf, c.TeamID, c.ProjectUID, c.RequestID, c.TraceID, c.TokenJTI, c.IssuedAt)
	}
	if c.Human {
		return fmt.Sprintf("v2\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d\ntrue",
			c.ActorType, c.ActorID, c.OnBehalfOf, c.TeamID, c.RequestID, c.TraceID, c.TokenJTI, c.IssuedAt)
	}
	return fmt.Sprintf("v1\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d",
		c.ActorType, c.ActorID, c.OnBehalfOf, c.TeamID, c.RequestID, c.TraceID, c.TokenJTI, c.IssuedAt)
}

func (c Claims) Validate() error {
	for _, field := range []string{string(c.ActorType), c.ActorID, c.OnBehalfOf, c.TeamID, c.ProjectUID, c.Audience, c.RequestID, c.TraceID, c.TokenJTI} {
		if strings.ContainsAny(field, "\r\n") {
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
