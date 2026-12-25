package resources

// Internal ExternalAgent face (controller -> service).
//
// These routes are mounted on the service's /internal/v1 surface and guarded
// by httpapi.InternalAuth (shared bearer + replay timestamp + request id),
// exactly like /internal/v1/workers/status and /internal/v1/resources/import.
// They are never exposed publicly: the controller keeps the public
// /api/v1/agents surface (authz, Matrix registration/rooms, join-code
// minting) and persists EA state here when
// AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service.
//
// Routes:
//
//	GET    /internal/v1/external-agents
//	POST   /internal/v1/external-agents
//	GET    /internal/v1/external-agent-bindings/{hash}
//	GET    /internal/v1/external-agents/{name}
//	PUT    /internal/v1/external-agents/{name}
//	DELETE /internal/v1/external-agents/{name}
//	GET    /internal/v1/external-agents/{name}/scope
//	POST   /internal/v1/teams/{name}/external-agents
//	DELETE /internal/v1/teams/{name}/external-agents/{agent}

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

const externalAgentRequestBodyLimit = 1 << 20

// ExternalAgentStore is the persistence surface the internal handler needs.
// *SQLStore implements it; tests may substitute a fake.
type ExternalAgentStore interface {
	ListExternalAgents(ctx context.Context) ([]*ExternalAgentRecord, error)
	GetExternalAgent(ctx context.Context, name string) (*ExternalAgentRecord, error)
	FindExternalAgentByBindingToken(ctx context.Context, hash string) (*ExternalAgentRecord, error)
	CreateExternalAgent(ctx context.Context, rec *ExternalAgentRecord) (*ExternalAgentRecord, error)
	UpdateExternalAgent(ctx context.Context, rec *ExternalAgentRecord) (*ExternalAgentRecord, error)
	DeleteExternalAgent(ctx context.Context, name string) error
	ExternalAgentTeamScope(ctx context.Context, name string) ([]string, error)
	AddExternalAgentToTeamRoster(ctx context.Context, teamName, agentName string) error
	RemoveExternalAgentFromTeamRoster(ctx context.Context, teamName, agentName string) error
}

// ExternalAgentHandler serves the internal ExternalAgent routes.
type ExternalAgentHandler struct {
	Store ExternalAgentStore
	Log   *slog.Logger
}

// ExternalAgentRoute is one declared internal route, kept next to the
// handlers so main.go mounts (and tests exercise) the same list.
type ExternalAgentRoute struct {
	Method  string
	Pattern string
}

// ExternalAgentRoutes is the internal route table. The binding-token lookup
// lives at the sibling /external-agent-bindings/{hash} path (not under
// /external-agents/) so its literal segment cannot collide with the {name} /
// {name}/scope patterns under Go 1.22 ServeMux's conflict rules.
var ExternalAgentRoutes = []ExternalAgentRoute{
	{Method: "GET", Pattern: "/internal/v1/external-agents"},
	{Method: "POST", Pattern: "/internal/v1/external-agents"},
	{Method: "GET", Pattern: "/internal/v1/external-agent-bindings/{hash}"},
	{Method: "GET", Pattern: "/internal/v1/external-agents/{name}"},
	{Method: "PUT", Pattern: "/internal/v1/external-agents/{name}"},
	{Method: "DELETE", Pattern: "/internal/v1/external-agents/{name}"},
	{Method: "GET", Pattern: "/internal/v1/external-agents/{name}/scope"},
	{Method: "POST", Pattern: "/internal/v1/teams/{name}/external-agents"},
	{Method: "DELETE", Pattern: "/internal/v1/teams/{name}/external-agents/{agent}"},
}

// Register mounts every internal EA route on mux.
func (h *ExternalAgentHandler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /internal/v1/external-agents", h.list)
	mux.HandleFunc("POST /internal/v1/external-agents", h.create)
	mux.HandleFunc("GET /internal/v1/external-agent-bindings/{hash}", h.findByBindingToken)
	mux.HandleFunc("GET /internal/v1/external-agents/{name}", h.get)
	mux.HandleFunc("PUT /internal/v1/external-agents/{name}", h.update)
	mux.HandleFunc("DELETE /internal/v1/external-agents/{name}", h.delete)
	mux.HandleFunc("GET /internal/v1/external-agents/{name}/scope", h.scope)
	mux.HandleFunc("POST /internal/v1/teams/{name}/external-agents", h.addRoster)
	mux.HandleFunc("DELETE /internal/v1/teams/{name}/external-agents/{agent}", h.removeRoster)
}

func (h *ExternalAgentHandler) logger() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

// fail maps the store sentinels to the frozen envelope and logs anything
// unexpected as a 500.
func (h *ExternalAgentHandler) fail(w http.ResponseWriter, r *http.Request, op string, err error) {
	switch {
	case errors.Is(err, ErrExternalAgentNotFound):
		httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "external agent not found")
	case errors.Is(err, ErrExternalAgentTeamNotFound):
		httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "team not found")
	case errors.Is(err, ErrExternalAgentAlreadyExists):
		httputil.WriteError(w, http.StatusConflict, httputil.CodeAlreadyExists, "external agent already exists")
	case errors.Is(err, ErrExternalAgentConflict):
		httputil.WriteError(w, http.StatusConflict, httputil.CodeIdempotencyConflict, "external agent version conflict")
	case errors.Is(err, ErrExternalAgentInvalid):
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
	default:
		h.logger().Error("external agent store failed", "op", op, "err", err, "request_id", httputil.RequestID(r))
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "external agent "+op+": internal error")
	}
}

// decodeBody reads one bounded JSON body; trailing data is rejected.
func decodeExternalAgentBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, externalAgentRequestBodyLimit)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httputil.WriteError(w, http.StatusRequestEntityTooLarge, httputil.CodeInvalidRequest, "request body exceeds the size limit")
			return nil, false
		}
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "read request body: "+err.Error())
		return nil, false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "request body is required")
		return nil, false
	}
	return raw, true
}

func writeExternalAgentDocument(w http.ResponseWriter, status int, rec *ExternalAgentRecord) {
	raw, err := rec.Document()
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "encode external agent: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(raw, '\n'))
}

func (h *ExternalAgentHandler) list(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "external agent store is not configured")
		return
	}
	records, err := h.Store.ListExternalAgents(r.Context())
	if err != nil {
		h.fail(w, r, "list", err)
		return
	}
	items := make([]json.RawMessage, 0, len(records))
	for _, rec := range records {
		raw, derr := rec.Document()
		if derr != nil {
			h.fail(w, r, "list", derr)
			return
		}
		items = append(items, raw)
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"apiVersion": "agentteams.io/v1beta1",
		"kind":       "ExternalAgentList",
		"count":      len(items),
		"items":      items,
	})
}

func (h *ExternalAgentHandler) get(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "external agent store is not configured")
		return
	}
	rec, err := h.Store.GetExternalAgent(r.Context(), r.PathValue("name"))
	if err != nil {
		h.fail(w, r, "get", err)
		return
	}
	writeExternalAgentDocument(w, http.StatusOK, rec)
}

func (h *ExternalAgentHandler) findByBindingToken(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "external agent store is not configured")
		return
	}
	rec, err := h.Store.FindExternalAgentByBindingToken(r.Context(), r.PathValue("hash"))
	if err != nil {
		h.fail(w, r, "find-by-binding-token", err)
		return
	}
	writeExternalAgentDocument(w, http.StatusOK, rec)
}

func (h *ExternalAgentHandler) create(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "external agent store is not configured")
		return
	}
	raw, ok := decodeExternalAgentBody(w, r)
	if !ok {
		return
	}
	rec, err := RecordFromDocument(raw, "")
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	if rec.Name == "" || len(rec.Name) > 64 || !isValidExternalAgentName(rec.Name) {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidName, "name must be 1-64 chars of [a-z0-9-]")
		return
	}
	created, err := h.Store.CreateExternalAgent(r.Context(), rec)
	if err != nil {
		h.fail(w, r, "create", err)
		return
	}
	writeExternalAgentDocument(w, http.StatusCreated, created)
}

func (h *ExternalAgentHandler) update(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "external agent store is not configured")
		return
	}
	name := r.PathValue("name")
	raw, ok := decodeExternalAgentBody(w, r)
	if !ok {
		return
	}
	rec, err := RecordFromDocument(raw, name)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	updated, err := h.Store.UpdateExternalAgent(r.Context(), rec)
	if err != nil {
		h.fail(w, r, "update", err)
		return
	}
	writeExternalAgentDocument(w, http.StatusOK, updated)
}

func (h *ExternalAgentHandler) delete(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "external agent store is not configured")
		return
	}
	if err := h.Store.DeleteExternalAgent(r.Context(), r.PathValue("name")); err != nil {
		h.fail(w, r, "delete", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *ExternalAgentHandler) scope(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "external agent store is not configured")
		return
	}
	name := r.PathValue("name")
	rec, err := h.Store.GetExternalAgent(r.Context(), name)
	if err != nil {
		h.fail(w, r, "scope", err)
		return
	}
	teams, err := h.Store.ExternalAgentTeamScope(r.Context(), name)
	if err != nil {
		h.logger().Info("external agent scope unavailable", "agent", name, "err", err, "request_id", httputil.RequestID(r))
		httputil.WriteError(w, http.StatusUnprocessableEntity, httputil.CodeInvalidRequest, err.Error())
		return
	}
	if teams == nil {
		teams = []string{}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"agent": name, "role": rec.Role, "ownerHuman": rec.OwnerHuman, "teams": teams})
}

func (h *ExternalAgentHandler) addRoster(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "external agent store is not configured")
		return
	}
	team := r.PathValue("name")
	var body struct {
		Agent string `json:"agent"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, externalAgentRequestBodyLimit)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON body")
		return
	}
	agent := strings.TrimSpace(body.Agent)
	if agent == "" {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "agent is required")
		return
	}
	if err := h.Store.AddExternalAgentToTeamRoster(r.Context(), team, agent); err != nil {
		h.fail(w, r, "add-roster", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"team": team, "agent": agent, "state": "in_roster"})
}

func (h *ExternalAgentHandler) removeRoster(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "external agent store is not configured")
		return
	}
	if err := h.Store.RemoveExternalAgentFromTeamRoster(r.Context(), r.PathValue("name"), r.PathValue("agent")); err != nil {
		h.fail(w, r, "remove-roster", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// isValidExternalAgentName mirrors the controller's validation: 1-32 chars
// of [a-z0-9-], not starting/ending with a dash. The service stores up to 64
// to stay forward-compatible but rejects anything the public API could not
// create.
func isValidExternalAgentName(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	if name[0] == '-' || name[len(name)-1] == '-' {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return false
	}
	return true
}
