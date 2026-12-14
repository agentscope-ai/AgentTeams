package notify

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
)

// Handler serves the internal notification control plane: routes and
// delivery pull/ack for external channel adapters (e.g. the controller's
// Matrix bridge).
type Handler struct {
	Store *Store
	Log   *slog.Logger
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": "invalid_request", "message": msg}})
}

// RegisterAt mounts /notifications/* under prefix.
func (h *Handler) RegisterAt(m *http.ServeMux, prefix string) {
	m.HandleFunc("GET "+prefix+"/notifications/routes", h.listRoutes)
	m.HandleFunc("POST "+prefix+"/notifications/routes", h.upsertRoute)
	m.HandleFunc("GET "+prefix+"/notifications/deliveries", h.listDeliveries)
	m.HandleFunc("POST "+prefix+"/notifications/deliveries/{id}/ack", h.ackDelivery)
}

func (h *Handler) listRoutes(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := h.Store.ListRoutes(r.Context(), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routes": list})
}

func (h *Handler) upsertRoute(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RouteID    string   `json:"route_id"`
		ScopeType  string   `json:"scope_type"`
		ScopeID    string   `json:"scope_id"`
		EventKinds []string `json:"event_kinds"`
		Channel    string   `json:"channel"`
		Target     string   `json:"target"`
		Enabled    *bool    `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	route, err := h.Store.UpsertRoute(r.Context(), Route{
		RouteID: body.RouteID, ScopeType: strings.TrimSpace(body.ScopeType), ScopeID: strings.TrimSpace(body.ScopeID),
		EventKinds: body.EventKinds, Channel: strings.TrimSpace(body.Channel), Target: strings.TrimSpace(body.Target), Enabled: enabled,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, route)
}

func (h *Handler) listDeliveries(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := h.Store.ListDeliveries(r.Context(), r.URL.Query().Get("status"), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deliveries": list})
}

func (h *Handler) ackDelivery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	err := h.Store.AckDelivery(r.Context(), r.PathValue("id"), body.Status)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{"code": "not_found", "message": "delivery not found or already resolved"}})
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": body.Status})
}
