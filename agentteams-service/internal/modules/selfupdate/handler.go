// Package selfupdate exposes the kernel module manager over the internal
// HTTP face so the controller can trigger install/activate/rollback
// (24/55: the kernel executes, the controller only triggers).
package selfupdate

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
)

// Handler serves /internal/v1/self/*.
type Handler struct {
	Manager *module.Manager
	// Upgrader runs the 55 §5 activation flow (lease/freeze/backup/migrate/
	// health). When nil, Update falls back to install+activate (tests only).
	Upgrader *module.Upgrader
	Log      *slog.Logger
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code string, err error) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": err.Error()}})
}

// Update serves POST /internal/v1/self/update.
func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	if h.Manager == nil {
		writeErr(w, http.StatusServiceUnavailable, "modules_disabled", errors.New("module manager is not configured"))
		return
	}
	var body struct {
		BundleDir    string `json:"bundle_dir"`
		ManifestPath string `json:"manifest_path"`
		Activate     bool   `json:"activate"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", errors.New("invalid request body"))
		return
	}
	if strings.TrimSpace(body.BundleDir) == "" || strings.TrimSpace(body.ManifestPath) == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request", errors.New("bundle_dir and manifest_path are required"))
		return
	}
	if h.Upgrader != nil {
		res, err := h.Upgrader.Update(r.Context(), body.BundleDir, body.ManifestPath, body.Activate)
		if err != nil {
			if h.Log != nil {
				h.Log.Warn("module update failed", "err", err)
			}
			writeErr(w, http.StatusConflict, "update_failed", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"module": res.Module, "version": res.Version, "path": res.Path,
			"installed": res.Installed, "activated": res.Activated, "migrated": res.Migrated,
		})
		return
	}
	inst, err := h.Manager.Install(r.Context(), body.BundleDir, body.ManifestPath)
	if err != nil {
		if h.Log != nil {
			h.Log.Warn("module update install failed", "err", err)
		}
		writeErr(w, http.StatusBadRequest, "install_failed", err)
		return
	}
	out := map[string]any{"module": inst.Module, "version": inst.Version, "path": inst.Path, "installed_at": inst.InstalledAt}
	if body.Activate {
		if err := h.Manager.Activate(r.Context(), inst.Module, inst.Version, nil); err != nil {
			writeErr(w, http.StatusConflict, "activate_failed", err)
			return
		}
		out["activated"] = true
	}
	writeJSON(w, http.StatusOK, out)
}

// Modules serves GET /internal/v1/self/modules?module=<id>.
func (h *Handler) Modules(w http.ResponseWriter, r *http.Request) {
	if h.Manager == nil {
		writeErr(w, http.StatusServiceUnavailable, "modules_disabled", errors.New("module manager is not configured"))
		return
	}
	moduleID := strings.TrimSpace(r.URL.Query().Get("module"))
	if moduleID == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request", errors.New("module is required"))
		return
	}
	list, err := h.Manager.List(moduleID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err)
		return
	}
	cur, _ := h.Manager.Current(moduleID)
	lock, _ := h.Manager.Lock()
	locked := make([]module.LockEntry, 0, len(lock))
	for _, e := range lock {
		if e.Module == moduleID {
			locked = append(locked, e)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"module": moduleID, "current": cur, "versions": list, "lock": locked})
}

// Rollback serves POST /internal/v1/self/rollback.
func (h *Handler) Rollback(w http.ResponseWriter, r *http.Request) {
	if h.Manager == nil {
		writeErr(w, http.StatusServiceUnavailable, "modules_disabled", errors.New("module manager is not configured"))
		return
	}
	var body struct {
		Module string `json:"module"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil || strings.TrimSpace(body.Module) == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request", errors.New("module is required"))
		return
	}
	version, err := h.Manager.Rollback(r.Context(), body.Module)
	if err != nil {
		writeErr(w, http.StatusConflict, "rollback_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"module": body.Module, "current": version})
}
