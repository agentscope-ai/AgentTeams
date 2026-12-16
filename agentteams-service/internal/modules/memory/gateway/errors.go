package gateway

import (
	"errors"
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// The gateway reuses the service's frozen httputil error codes. Two API
// semantics have no frozen code: 428 Precondition Required and the 409
// current view. They map as documented here so the service code set stays
// frozen:
//
//	400 invalid anchor / bad body / bad Idempotency-Key / unsupported
//	    provenance or Idempotency-Key value             -> invalid_request
//	401 missing or invalid bearer/claims                -> unauthenticated
//	403 actor not allowed for the anchor                 -> forbidden
//	404 unknown anchor or entry                          -> not_found
//	409 revision conflict                                -> already_exists + current
//	409 idempotency-key replay conflict                  -> idempotency_conflict + current
//	428 missing/unparsable If-Match                      -> invalid_request (status 428)
//	503 content backend not wired / upstream unavailable -> upstream_unavailable
//	500 anything else                                    -> internal
type currentView struct {
	Revision uint64 `json:"revision"`
	ETag     string `json:"etag"`
	Text     string `json:"text"`
}

type errorEnvelope struct {
	Code    string       `json:"code"`
	Message string       `json:"message"`
	Current *currentView `json:"current,omitempty"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	httputil.WriteJSON(w, status, errorEnvelope{Code: code, Message: message})
}

func writeBadRequest(w http.ResponseWriter, message string) {
	writeError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, message)
}

// writePreconditionRequired keeps the HTTP 428 status (the API is
// compare-and-swap and the caller must name the current revision) while
// using the frozen invalid_request code: the service code set has no
// precondition_required member.
func writePreconditionRequired(w http.ResponseWriter) {
	writeError(w, http.StatusPreconditionRequired, httputil.CodeInvalidRequest,
		"If-Match header with the current revision is required")
}

// writeStoreError maps gateway/backend errors onto the service envelope. The
// default branch is static on purpose: backend errors can carry request
// material and are never echoed.
func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case memory.IsIdempotencyConflict(err):
		c := memory.IdempotencyConflictOf(err)
		env := errorEnvelope{Code: httputil.CodeIdempotencyConflict,
			Message: "Idempotency-Key already created a different entry"}
		if c != nil {
			env.Current = &currentView{Revision: c.Existing.Revision, ETag: c.Existing.ETag, Text: c.Existing.Text}
		}
		httputil.WriteJSON(w, http.StatusConflict, env)
	case memory.IsConflict(err):
		c := memory.ConflictOf(err)
		env := errorEnvelope{Code: httputil.CodeAlreadyExists, Message: "revision conflict"}
		if c != nil {
			env.Current = &currentView{Revision: c.Current.Revision, ETag: c.Current.ETag, Text: c.Current.Text}
		}
		httputil.WriteJSON(w, http.StatusConflict, env)
	case errors.Is(err, memory.ErrNotFound):
		writeError(w, http.StatusNotFound, httputil.CodeNotFound, "entry not found")
	case errors.Is(err, memory.ErrForbidden):
		writeError(w, http.StatusForbidden, httputil.CodeForbidden, "access to this anchor is forbidden")
	case errors.Is(err, memory.ErrInvalidAnchor):
		writeBadRequest(w, "invalid anchor")
	case errors.Is(err, ErrBackendUnwired):
		writeError(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable,
			"memory content backend is not wired yet")
	case errors.Is(err, ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "memory request rejected by the content backend")
	case errors.Is(err, ErrUpstreamUnavailable):
		writeError(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable,
			"memory content backend is unavailable")
	default:
		writeError(w, http.StatusInternalServerError, httputil.CodeInternal, "internal error")
	}
}
