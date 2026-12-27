package identity

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Handler serves the controller-facing identity face:
//
//	POST /internal/v1/identity/verify  {token} -> {subject, username, role, kind}
//	POST /internal/v1/identity/token   {username, role, kind, ttl_seconds} -> {token, expires_at}
//
// Both routes are mounted behind httpapi.InternalAuth by main.go; the
// handler itself only deals with subject-token semantics.
type Handler struct {
	Codec *Codec
}

// VerifyRequest is the verify body.
type VerifyRequest struct {
	Token string `json:"token"`
}

// VerifyResponse is the verify result.
type VerifyResponse struct {
	Subject  string `json:"subject"`
	Username string `json:"username"`
	Role     string `json:"role"`
	Kind     string `json:"kind,omitempty"`
}

// IssueRequest is the token-issue body.
type IssueRequest struct {
	Username   string `json:"username"`
	Role       string `json:"role"`
	Kind       string `json:"kind,omitempty"`
	TTLSeconds int64  `json:"ttl_seconds,omitempty"`
}

// IssueResponse is the token-issue result.
type IssueResponse struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
}

var errIdentityUnavailable = errors.New("identity: codec not configured")

func (h *Handler) codec() (*Codec, error) {
	if h == nil || h.Codec == nil {
		return nil, errIdentityUnavailable
	}
	return h.Codec, nil
}

// VerifyHTTP handles POST /internal/v1/identity/verify.
func (h *Handler) VerifyHTTP() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req VerifyRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.Token) == "" {
			http.Error(w, "token required", http.StatusBadRequest)
			return
		}
		codec, err := h.codec()
		if err != nil {
			http.Error(w, "identity backend unavailable", http.StatusServiceUnavailable)
			return
		}
		claims, err := codec.Verify(req.Token)
		if err != nil {
			http.Error(w, "invalid subject token", http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusOK, VerifyResponse{
			Subject:  claims.Subject,
			Username: claims.Username,
			Role:     claims.Role,
			Kind:     claims.Kind,
		})
	}
}

// IssueHTTP handles POST /internal/v1/identity/token. Issuance is
// internal-auth only; the caller (controller bootstrap) must already be
// authenticated with the shared internal bearer.
func (h *Handler) IssueHTTP() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req IssueRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.Username) == "" || strings.TrimSpace(req.Role) == "" {
			http.Error(w, "username and role required", http.StatusBadRequest)
			return
		}
		codec, err := h.codec()
		if err != nil {
			http.Error(w, "identity backend unavailable", http.StatusServiceUnavailable)
			return
		}
		ttl := req.TTLSeconds
		if ttl <= 0 {
			ttl = 3600
		}
		claims := Claims{
			Subject:  "subject:" + req.Username,
			Username: req.Username,
			Role:     req.Role,
			Kind:     req.Kind,
			Expires:  time.Now().Add(time.Duration(ttl) * time.Second).Unix(),
		}
		token, err := codec.Issue(claims)
		if err != nil {
			http.Error(w, "issue failed", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, IssueResponse{Token: token, ExpiresAt: claims.Expires})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
