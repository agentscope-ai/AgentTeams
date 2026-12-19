package resources

import "net/http"

// The kernel wiring builds the public /api/v1/workers face by wrapping each
// native route with the identity middleware. These accessors expose the
// handler funcs without making the unexported methods part of the package
// API; Register (used by tests) stays the unwrapped form.
//
// PUT is served by Proxy (transparent controller proxy); DELETE is served by
// the native handler.

// CreateHTTP serves POST /api/v1/workers.
func (h *Handler) CreateHTTP() http.HandlerFunc { return h.createWorker }

// ListHTTP serves GET /api/v1/workers.
func (h *Handler) ListHTTP() http.HandlerFunc { return h.listWorkers }

// GetHTTP serves GET /api/v1/workers/{name}.
func (h *Handler) GetHTTP() http.HandlerFunc { return h.getWorker }

// DeleteHTTP serves DELETE /api/v1/workers/{name} (R2-5 native tombstone).
func (h *Handler) DeleteHTTP() http.HandlerFunc { return h.deleteWorker }

// UpdateHTTP serves PUT /api/v1/workers/{name} through the transparent
// proxy.
func (p *Proxy) UpdateHTTP() http.HandlerFunc { return p.handleUpdate }

// DeleteHTTP serves DELETE /api/v1/workers/{name} through the transparent
// proxy.
func (p *Proxy) DeleteHTTP() http.HandlerFunc { return p.handleDelete }

// ReceiveHTTP serves POST /internal/v1/workers/status (controller → service
// observation writeback); the kernel wraps it with httpapi.InternalAuth.
func (h *StatusHandler) ReceiveHTTP() http.HandlerFunc { return h.receive }

// ListManagersHTTP serves GET /api/v1/managers.
func (h *Handler) ListManagersHTTP() http.HandlerFunc { return h.listManagers }

// GetManagerHTTP serves GET /api/v1/managers/{name}.
func (h *Handler) GetManagerHTTP() http.HandlerFunc { return h.getManager }

// DeleteManagersHTTP serves DELETE /api/v1/managers/{name} (R2-5 native
// tombstone + manager deprovision outbox).
func (h *Handler) DeleteManagersHTTP() http.HandlerFunc { return h.deleteManager }

// ListModelAccessTablesHTTP serves GET /api/v1/model-access-tables.
func (h *Handler) ListModelAccessTablesHTTP() http.HandlerFunc { return h.listModelAccessTables }

// GetModelAccessTableHTTP serves GET /api/v1/model-access-tables/{name}.
func (h *Handler) GetModelAccessTableHTTP() http.HandlerFunc { return h.getModelAccessTable }

// CreateModelAccessTableHTTP serves POST /api/v1/model-access-tables.
func (h *Handler) CreateModelAccessTableHTTP() http.HandlerFunc { return h.createModelAccessTable }

// UpdateModelAccessTableHTTP serves PUT /api/v1/model-access-tables/{name}.
func (h *Handler) UpdateModelAccessTableHTTP() http.HandlerFunc { return h.updateModelAccessTable }

// DeleteModelAccessTableHTTP serves DELETE /api/v1/model-access-tables/{name}.
func (h *Handler) DeleteModelAccessTableHTTP() http.HandlerFunc { return h.deleteModelAccessTable }

// CreateHumanHTTP serves POST /api/v1/humans through the native write path.
func (h *Handler) CreateHumanHTTP() http.HandlerFunc { return h.createHuman }

// UpdateHumanHTTP serves PUT /api/v1/humans/{name} through the native write path.
func (h *Handler) UpdateHumanHTTP() http.HandlerFunc { return h.updateHuman }

// DeleteHumanHTTP serves DELETE /api/v1/humans/{name} through the native write path.
func (h *Handler) DeleteHumanHTTP() http.HandlerFunc { return h.deleteHuman }

// CreateTeamHTTP serves POST /api/v1/teams through the native write path.
func (h *Handler) CreateTeamHTTP() http.HandlerFunc { return h.createTeam }

// UpdateTeamHTTP serves PUT /api/v1/teams/{name} through the native write path.
func (h *Handler) UpdateTeamHTTP() http.HandlerFunc { return h.updateTeam }

// DeleteTeamHTTP serves DELETE /api/v1/teams/{name} through the native write path.
func (h *Handler) DeleteTeamHTTP() http.HandlerFunc { return h.deleteTeam }

// CreateManagerHTTP serves POST /api/v1/managers through the native write
// path (service row + manager_provision outbox).
func (h *Handler) CreateManagerHTTP() http.HandlerFunc { return h.createManager }

// UpdateManagerHTTP serves PUT /api/v1/managers/{name} through the native
// write path.
func (h *Handler) UpdateManagerHTTP() http.HandlerFunc { return h.updateManager }

// UpdateHumanQuotaHTTP serves PUT /api/v1/humans/{name}/quota.
func (h *Handler) UpdateHumanQuotaHTTP() http.HandlerFunc { return h.updateHumanQuota }
