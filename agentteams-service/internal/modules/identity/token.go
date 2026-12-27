// Package identity implements the R3-2 P3 (0.5b) subject-token face.
//
// Subject tokens are HMAC-SHA256 signed bearer credentials of the form
//
//	at1.<base64url(payloadJSON)>.<base64url(signature)>
//
// where the payload carries {sub, username, role, kind, exp}. The service is
// the only signer/verifier: the controller delegates verification to
// POST /internal/v1/identity/verify behind the shared internal bearer, so
// the signing secret (AGENTTEAMS_SERVICE_AUTH_SECRET) never leaves the
// service. This replaces the K8s SA TokenRequest path for controller
// authentication when AGENTTEAMS_AUTH_BACKEND=service.
package identity

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// TokenPrefix marks subject tokens (distinct from K8s SA tokens and from
// ExternalAgent bt- binding tokens).
const TokenPrefix = "at1"

// Claims is the signed payload of a subject token.
type Claims struct {
	Subject  string `json:"sub"`
	Username string `json:"username"`
	Role     string `json:"role"`
	Kind     string `json:"kind,omitempty"`
	Expires  int64  `json:"exp"`
}

// Codec signs and verifies subject tokens with one shared secret.
type Codec struct {
	secret []byte
	now    func() time.Time
}

// NewCodec builds a Codec. The secret must be non-empty; callers fail
// closed when it is unset.
func NewCodec(secret string) (*Codec, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, errors.New("identity: subject-token secret is empty")
	}
	return &Codec{secret: []byte(secret), now: time.Now}, nil
}

func (c *Codec) sign(data []byte) []byte {
	mac := hmac.New(sha256.New, c.secret)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

// Issue signs claims into a subject token.
func (c *Codec) Issue(claims Claims) (string, error) {
	if claims.Expires <= 0 {
		claims.Expires = c.now().Add(time.Hour).Unix()
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("identity: marshal claims: %w", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	signed := TokenPrefix + "." + payload
	return signed + "." + base64.RawURLEncoding.EncodeToString(c.sign([]byte(signed))), nil
}

// Verify parses and validates a subject token. It rejects malformed
// tokens, bad signatures and expired claims.
func (c *Codec) Verify(token string) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != TokenPrefix {
		return nil, errors.New("identity: malformed subject token")
	}
	signed := parts[0] + "." + parts[1]
	want, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("identity: malformed subject token signature")
	}
	if !hmac.Equal(want, c.sign([]byte(signed))) {
		return nil, errors.New("identity: invalid subject token signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("identity: malformed subject token payload")
	}
	var claims Claims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, errors.New("identity: malformed subject token claims")
	}
	if claims.Subject == "" || claims.Username == "" || claims.Role == "" {
		return nil, errors.New("identity: subject token missing identity claims")
	}
	if claims.Expires <= c.now().Unix() {
		return nil, errors.New("identity: subject token expired")
	}
	return &claims, nil
}

// IsSubjectToken reports whether token carries the at1. prefix.
func IsSubjectToken(token string) bool {
	return strings.HasPrefix(token, TokenPrefix+".")
}
