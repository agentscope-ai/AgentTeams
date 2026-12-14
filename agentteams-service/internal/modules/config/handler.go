package config

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Handler serves the config module internal API (namespaces by prefix).
type Handler struct {
	Store *Store
}

// RegisterAt mounts the config routes under prefix.
func (h *Handler) RegisterAt(m *http.ServeMux, prefix string) {
	m.HandleFunc("GET "+prefix+"/providers", h.listProviders)
	m.HandleFunc("POST "+prefix+"/providers", h.upsertProvider)
	m.HandleFunc("GET "+prefix+"/routes", h.listRoutes)
	m.HandleFunc("POST "+prefix+"/routes", h.upsertRoute)
	m.HandleFunc("GET "+prefix+"/grants", h.listGrants)
	m.HandleFunc("POST "+prefix+"/grants", h.upsertGrant)
	m.HandleFunc("GET "+prefix+"/mcp-servers", h.listMCPServers)
	m.HandleFunc("POST "+prefix+"/mcp-servers", h.upsertMCPServer)
	m.HandleFunc("GET "+prefix+"/module-pins", h.listModulePins)
	m.HandleFunc("GET "+prefix+"/runtime/surfaces", h.listRuntimeSurfaces)
	m.HandleFunc("POST "+prefix+"/runtime/surfaces", h.upsertRuntimeSurface)
	m.HandleFunc("GET "+prefix+"/runtime/defaults", h.listRuntimeDefaults)
	m.HandleFunc("POST "+prefix+"/runtime/defaults", h.upsertRuntimeDefault)
	m.HandleFunc("GET "+prefix+"/policies", h.listPolicies)
	m.HandleFunc("POST "+prefix+"/policies", h.upsertPolicy)
	m.HandleFunc("GET "+prefix+"/channels", h.listChannels)
	m.HandleFunc("POST "+prefix+"/channels", h.upsertChannel)
	m.HandleFunc("GET "+prefix+"/features", h.listFeatures)
	m.HandleFunc("POST "+prefix+"/features", h.upsertFeature)
	m.HandleFunc("POST "+prefix+"/module-pins", h.upsertModulePin)
}

func bodyMap(r *http.Request) (map[string]any, error) {
	var m map[string]any
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(&m); err != nil {
		return nil, errors.New("config: invalid request body")
	}
	return m, nil
}

func strVal(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func boolVal(m map[string]any, key string) bool {
	if v, ok := m[key].(bool); ok {
		return v
	}
	return false
}

func intVal(m map[string]any, key string) int {
	if v, ok := m[key].(float64); ok {
		return int(v)
	}
	return 0
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code string, err error) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": err.Error()}})
}

func (h *Handler) listProviders(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListProviders(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, p := range list {
		out = append(out, map[string]any{"provider_id": p.ID, "name": p.Name, "kind": p.Kind, "base_url": p.BaseURL, "api_style": p.APIStyle, "enabled": p.Enabled, "version": p.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": out})
}

func (h *Handler) upsertProvider(w http.ResponseWriter, r *http.Request) {
	m, err := bodyMap(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	p, err := h.Store.UpsertProvider(r.Context(), Provider{
		ID: strVal(m, "provider_id"), Name: strVal(m, "name"), Kind: strVal(m, "kind"),
		BaseURL: strVal(m, "base_url"), APIStyle: strVal(m, "api_style"), Enabled: boolVal(m, "enabled"),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider_id": p.ID, "version": p.Version, "enabled": p.Enabled})
}

func (h *Handler) listRoutes(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListRoutes(r.Context(), r.URL.Query().Get("provider_id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, rt := range list {
		out = append(out, map[string]any{"route_id": rt.ID, "provider_id": rt.ProviderID, "model": rt.Model, "alias": rt.Alias, "priority": rt.Priority, "enabled": rt.Enabled, "version": rt.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{"routes": out})
}

func (h *Handler) upsertRoute(w http.ResponseWriter, r *http.Request) {
	m, err := bodyMap(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	rt, err := h.Store.UpsertRoute(r.Context(), Route{
		ID: strVal(m, "route_id"), ProviderID: strVal(m, "provider_id"), Model: strVal(m, "model"),
		Alias: strVal(m, "alias"), Priority: intVal(m, "priority"), Enabled: boolVal(m, "enabled"),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"route_id": rt.ID, "version": rt.Version})
}

func (h *Handler) listGrants(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListGrants(r.Context(), r.URL.Query().Get("subject_type"), r.URL.Query().Get("subject_id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, g := range list {
		out = append(out, map[string]any{"grant_id": g.ID, "subject_type": g.SubjectType, "subject_id": g.SubjectID, "route_id": g.RouteID, "enabled": g.Enabled, "version": g.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": out})
}

func (h *Handler) upsertGrant(w http.ResponseWriter, r *http.Request) {
	m, err := bodyMap(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	g, err := h.Store.UpsertGrant(r.Context(), Grant{
		ID: strVal(m, "grant_id"), SubjectType: strVal(m, "subject_type"), SubjectID: strVal(m, "subject_id"),
		RouteID: strVal(m, "route_id"), Enabled: boolVal(m, "enabled"),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"grant_id": g.ID, "version": g.Version})
}

func (h *Handler) listMCPServers(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListMCPServers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, m := range list {
		out = append(out, map[string]any{"server_id": m.ID, "name": m.Name, "endpoint": m.Endpoint, "transport": m.Transport, "enabled": m.Enabled, "version": m.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{"mcp_servers": out})
}

func (h *Handler) upsertMCPServer(w http.ResponseWriter, r *http.Request) {
	m, err := bodyMap(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	s, err := h.Store.UpsertMCPServer(r.Context(), MCPServer{
		ID: strVal(m, "server_id"), Name: strVal(m, "name"), Endpoint: strVal(m, "endpoint"),
		Transport: strVal(m, "transport"), Enabled: boolVal(m, "enabled"),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"server_id": s.ID, "version": s.Version})
}

func (h *Handler) listModulePins(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListModulePins(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, p := range list {
		out = append(out, map[string]any{"module": p.Module, "version": p.Version, "channel": p.Channel, "enabled": p.Enabled})
	}
	writeJSON(w, http.StatusOK, map[string]any{"module_pins": out})
}

func (h *Handler) upsertModulePin(w http.ResponseWriter, r *http.Request) {
	m, err := bodyMap(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	p, err := h.Store.UpsertModulePin(r.Context(), ModulePin{
		Module: strVal(m, "module"), Version: strVal(m, "version"), Channel: strVal(m, "channel"), Enabled: boolVal(m, "enabled"),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"module": p.Module, "version": p.Version, "channel": p.Channel})
}

func (h *Handler) listRuntimeSurfaces(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListRuntimeSurfaces(r.Context(), r.URL.Query().Get("runtime"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, v := range list {
		out = append(out, map[string]any{"runtime": v.Runtime, "name": v.Name, "definition": v.Definition, "version": v.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{"surfaces": out})
}

func (h *Handler) upsertRuntimeSurface(w http.ResponseWriter, r *http.Request) {
	m, err := bodyMap(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	if m["definition"] == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", errors.New("config: definition is required"))
		return
	}
	def, _ := json.Marshal(m["definition"])
	v, err := h.Store.UpsertRuntimeSurface(r.Context(), strVal(m, "runtime"), strVal(m, "name"), def)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runtime": v.Runtime, "name": v.Name, "version": v.Version})
}

func (h *Handler) listRuntimeDefaults(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListRuntimeDefaults(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, v := range list {
		out = append(out, map[string]any{"name": v.Name, "value": v.Value, "version": v.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{"defaults": out})
}

func (h *Handler) upsertRuntimeDefault(w http.ResponseWriter, r *http.Request) {
	m, err := bodyMap(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	if m["value"] == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", errors.New("config: value is required"))
		return
	}
	val, _ := json.Marshal(m["value"])
	v, err := h.Store.UpsertRuntimeDefault(r.Context(), strVal(m, "name"), val)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": v.Name, "version": v.Version})
}

func (h *Handler) listPolicies(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListPolicies(r.Context(), r.URL.Query().Get("kind"), r.URL.Query().Get("scope"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, p := range list {
		out = append(out, map[string]any{"policy_id": p.ID, "kind": p.Kind, "scope": p.Scope, "definition": p.Definition, "version": p.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{"policies": out})
}

func (h *Handler) upsertPolicy(w http.ResponseWriter, r *http.Request) {
	m, err := bodyMap(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	if m["definition"] == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", errors.New("config: definition is required"))
		return
	}
	def, _ := json.Marshal(m["definition"])
	p, err := h.Store.UpsertPolicy(r.Context(), strVal(m, "policy_id"), strVal(m, "kind"), strVal(m, "scope"), def)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policy_id": p.ID, "version": p.Version})
}

func (h *Handler) listChannels(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListChannels(r.Context(), r.URL.Query().Get("kind"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, c := range list {
		out = append(out, map[string]any{"channel_id": c.ID, "kind": c.Kind, "name": c.Name, "enabled": c.Enabled, "version": c.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": out})
}

func (h *Handler) upsertChannel(w http.ResponseWriter, r *http.Request) {
	m, err := bodyMap(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	if m["definition"] == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", errors.New("config: definition is required"))
		return
	}
	def, _ := json.Marshal(m["definition"])
	c, err := h.Store.UpsertChannel(r.Context(), strVal(m, "channel_id"), strVal(m, "kind"), strVal(m, "name"), def, boolVal(m, "enabled"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel_id": c.ID, "version": c.Version})
}

func (h *Handler) listFeatures(w http.ResponseWriter, r *http.Request) {
	list, err := h.Store.ListFeatures(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, f := range list {
		out = append(out, map[string]any{"name": f.Name, "enabled": f.Enabled, "version": f.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{"features": out})
}

func (h *Handler) upsertFeature(w http.ResponseWriter, r *http.Request) {
	m, err := bodyMap(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	name := strVal(m, "name")
	value, hasValue := m["value"]
	var raw []byte
	if hasValue {
		raw, _ = json.Marshal(value)
	}
	f, err := h.Store.UpsertFeature(r.Context(), name, boolVal(m, "enabled"), raw, hasValue)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": f.Name, "version": f.Version})
}
