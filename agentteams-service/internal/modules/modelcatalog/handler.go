package modelcatalog

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

// Handler serves GET /api/v1/model-catalog (public face) and
// GET /internal/v1/model-catalog (controller-forwarded face).
//
// The route is a read-only global catalog: every authenticated caller may
// read it (the controller applies its own role gate before forwarding); the
// handler still requires an identity context so an accidentally unmounted
// public auth chain cannot make it anonymous.
type Handler struct {
	Store Reader
	Log   *slog.Logger
}

// Register mounts the public route on mux (tests and hosts with their own
// ServeMux). cmd/agentteams-service mounts ListHTTP under the authed and
// internal faces.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle("GET "+RoutePrefix, h.ListHTTP())
}

// ListHTTP returns the model-catalog read handler with the same strong ETag
// behaviour as other spec projections.
func (h *Handler) ListHTTP() http.Handler {
	return httputil.ETagMiddleware(http.HandlerFunc(h.list))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	if identity.FromContext(r.Context()) == nil {
		httputil.WriteError(w, http.StatusUnauthorized, httputil.CodeUnauthenticated, "a bearer token is required")
		return
	}
	query := Query{
		Provider:   strings.TrimSpace(r.URL.Query().Get("provider")),
		Model:      strings.TrimSpace(r.URL.Query().Get("model")),
		TemplateID: strings.TrimSpace(r.URL.Query().Get("templateId")),
	}
	if msg := validateQuery(query); msg != "" {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, msg)
		return
	}
	if h == nil || h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "model catalog unavailable")
		return
	}
	snapshot, err := h.Store.Snapshot(r.Context(), query)
	if err != nil {
		h.log().Error("model catalog read failed", "err", err, "request_id", httputil.RequestID(r))
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "model catalog unavailable")
		return
	}
	response := ListResponse{
		SchemaVersion: SchemaVersion,
		Kind:          ResponseKind,
		Templates:     []Template{},
		Entries:       []Descriptor{},
	}
	if snapshot != nil {
		response.Catalog = snapshot.Catalog
		if snapshot.Catalog != nil {
			response.Version = snapshot.Catalog.CatalogVersion
		}
		if snapshot.Templates != nil {
			response.Templates = snapshot.Templates
		}
		if snapshot.Entries != nil {
			response.Entries = snapshot.Entries
		}
	}
	httputil.WriteJSON(w, http.StatusOK, response)
}

func validateQuery(q Query) string {
	if message := validateFilter("provider", q.Provider, maxProviderLen); message != "" {
		return message
	}
	if message := validateFilter("model", q.Model, maxModelLen); message != "" {
		return message
	}
	if message := validateFilter("templateId", q.TemplateID, maxTemplateIDLen); message != "" {
		return message
	}
	return ""
}

func validateFilter(name, value string, max int) string {
	if value != "" && utf8.RuneCountInString(value) > max {
		return name + " filter exceeds " + strconv.Itoa(max) + " characters"
	}
	return ""
}

func (h *Handler) log() *slog.Logger {
	if h != nil && h.Log != nil {
		return h.Log
	}
	return slog.Default()
}
