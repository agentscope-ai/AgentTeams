package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// ServiceAuthenticator verifies at1. subject tokens against the service
// /internal/v1/identity/verify face (R3-2 P3 / 0.5b). It is used when
// AGENTTEAMS_AUTH_BACKEND selects the service backend, so authentication
// survives KINE=off: no K8s TokenReview, no SA, no CR reads. The signing
// secret stays in the service; the controller only presents the token.
//
// Fail-closed: any transport error, non-200 response, or malformed reply
// rejects the request (the middleware then returns 401). The
// authenticator never falls back to an unauthenticated caller.
type ServiceAuthenticator struct {
	baseURL string
	token   string
	client  *http.Client
	seq     atomic.Uint64
	now     func() time.Time
}

// NewServiceAuthenticator builds the authenticator. Callers must supply
// a non-empty service URL and the shared internal token; initAuth
// validates both for AGENTTEAMS_AUTH_BACKEND=service.
func NewServiceAuthenticator(serviceURL, token string) *ServiceAuthenticator {
	return &ServiceAuthenticator{
		baseURL: strings.TrimRight(strings.TrimSpace(serviceURL), "/"),
		token:   strings.TrimSpace(token),
		client:  &http.Client{Timeout: 10 * time.Second},
		now:     time.Now,
	}
}

func (a *ServiceAuthenticator) requestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("auth-%d-%s", a.seq.Add(1), hex.EncodeToString(b[:]))
}

func (a *ServiceAuthenticator) do(ctx context.Context, path string, body any) (int, []byte, error) {
	if a.baseURL == "" || a.token == "" {
		return 0, nil, fmt.Errorf("service auth backend is not configured (service URL and internal token are required)")
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, fmt.Errorf("marshal identity request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, fmt.Errorf("build identity request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("X-AT-Timestamp", a.now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", a.requestID())
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("identity service request: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("read identity service response: %w", err)
	}
	return resp.StatusCode, data, nil
}

type identityVerifyResponse struct {
	Subject  string `json:"subject"`
	Username string `json:"username"`
	Role     string `json:"role"`
	Kind     string `json:"kind"`
}

// Authenticate verifies a subject token via the service identity face.
// Non-at1. tokens are rejected: the service backend is the only authority
// when selected, so K8s SA tokens must not authenticate here.
func (a *ServiceAuthenticator) Authenticate(ctx context.Context, token string) (*CallerIdentity, error) {
	if !strings.HasPrefix(token, "at1.") {
		return nil, fmt.Errorf("service auth backend accepts at1. subject tokens only")
	}
	status, raw, err := a.do(ctx, "/internal/v1/identity/verify", map[string]string{"token": token})
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("identity verify rejected: HTTP %d", status)
	}
	var vr identityVerifyResponse
	if err := json.Unmarshal(raw, &vr); err != nil {
		return nil, fmt.Errorf("decode identity verify response: %w", err)
	}
	if vr.Username == "" || vr.Role == "" {
		return nil, fmt.Errorf("identity verify response missing identity claims")
	}
	return &CallerIdentity{
		Subject:  vr.Subject,
		Username: vr.Username,
		Role:     vr.Role,
	}, nil
}

// IssueSubjectToken asks the service to issue an at1. subject token for
// the named identity (bootstrap replacement for the K8s SA
// TokenRequest path; R3-2 P3).
func (a *ServiceAuthenticator) IssueSubjectToken(ctx context.Context, username, role, kind string, ttlSeconds int64) (string, int64, error) {
	status, raw, err := a.do(ctx, "/internal/v1/identity/token", map[string]any{
		"username":    username,
		"role":        role,
		"kind":        kind,
		"ttl_seconds": ttlSeconds,
	})
	if err != nil {
		return "", 0, err
	}
	if status != http.StatusOK {
		return "", 0, fmt.Errorf("identity issue rejected: HTTP %d", status)
	}
	var ir struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &ir); err != nil {
		return "", 0, fmt.Errorf("decode identity issue response: %w", err)
	}
	if ir.Token == "" {
		return "", 0, fmt.Errorf("identity issue response missing token")
	}
	return ir.Token, ir.ExpiresAt, nil
}
