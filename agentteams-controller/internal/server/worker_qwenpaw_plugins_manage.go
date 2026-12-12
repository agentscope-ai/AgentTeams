// Package server — qwenpaw worker plugin management verbs (uninstall / status).
//
// The plugin registry proxy (worker_plugins.go) exposes the qwenpaw app's
// plugin list through a pinned projection. The app also supports unloading a
// plugin (DELETE /api/plugins/{id}) and reporting one plugin's runtime status
// (GET /api/plugins/{id}/status); this file forwards those two verbs so
// callers do not need container access. Both routes are embedded-mode only and
// qwenpaw-runtime only, and reuse the install handler's team/worker scope
// discipline (module_install.go).
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	qwenpawPluginManageTimeout = 30 * time.Second
	// qwenpawPluginStatusBodyCap bounds the forwarded status body; the app
	// answers a small JSON object per plugin.
	qwenpawPluginStatusBodyCap = 64 << 10
)

// qwenpawPluginIDPattern matches the plugin ids the qwenpaw app assigns
// (directory names such as qwenpaw-hub, teamharness, or namespaced ids).
var qwenpawPluginIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// qwenpawPluginTarget resolves and authorizes one qwenpaw worker for a plugin
// management verb. It writes the error response itself when ok is false, so
// callers return immediately.
func (h *ResourceHandler) qwenpawPluginTarget(w http.ResponseWriter, r *http.Request, kubeMode string) (*v1beta1.Worker, bool) {
	name := r.PathValue("name")
	if name == "" || !workerNamePattern.MatchString(name) {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required and must be a valid DNS label")
		return nil, false
	}
	if kubeMode != "embedded" {
		httputil.WriteError(w, http.StatusServiceUnavailable, "worker plugin management requires embedded mode")
		return nil, false
	}
	var worker v1beta1.Worker
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return nil, false
		}
		writeK8sError(w, "get worker plugin", err)
		return nil, false
	}
	teamObj, _, _, err := findTeamMember(r.Context(), h.client, h.namespace, name)
	if err != nil {
		writeK8sError(w, "get worker plugin", err)
		return nil, false
	}
	teamName := ""
	if teamObj != nil {
		teamName = teamObj.Name
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil &&
		(caller.Role == authpkg.RoleTeamLeader || caller.Role == authpkg.RoleHuman) {
		allowed := caller.TeamMatches(teamName)
		if !allowed {
			allowed = caller.WorkerReadable(teamName, name)
		}
		if !allowed {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return nil, false
		}
	}
	if rt := worker.Spec.Runtime; rt != "" && rt != "qwenpaw" {
		httputil.WriteError(w, http.StatusBadRequest, "worker plugin management is only supported for qwenpaw workers")
		return nil, false
	}
	return &worker, true
}

// qwenpawPluginBase resolves the worker's qwenpaw app base URL with the same
// prefix+console-port rule as the registry proxy.
func (h *ResourceHandler) qwenpawPluginBase(worker *v1beta1.Worker, containerPrefix string) string {
	m := newModuleInstaller(h, "embedded", containerPrefix, "")
	return m.workerBaseURL(worker.Spec.EffectiveWorkerName(worker.Name), worker.Spec.Env)
}

// UninstallWorkerPlugin handles DELETE /api/v1/workers/{name}/plugins/{plugin_id}.
func (h *ResourceHandler) UninstallWorkerPlugin(kubeMode, containerPrefix string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		worker, ok := h.qwenpawPluginTarget(w, r, kubeMode)
		if !ok {
			return
		}
		pluginID := strings.TrimSpace(r.PathValue("plugin_id"))
		if !qwenpawPluginIDPattern.MatchString(pluginID) {
			httputil.WriteError(w, http.StatusBadRequest, "plugin_id is required and must be a valid plugin id")
			return
		}
		base := h.qwenpawPluginBase(worker, containerPrefix)
		ctx, cancel := context.WithTimeout(r.Context(), qwenpawPluginManageTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, base+"/api/plugins/"+pluginID, nil)
		if err != nil {
			httputil.WriteError(w, http.StatusBadGateway, "build qwenpaw uninstall request: "+err.Error())
			return
		}
		resp, err := (&http.Client{Timeout: qwenpawPluginManageTimeout}).Do(req)
		if err != nil {
			httputil.WriteError(w, http.StatusBadGateway, "qwenpaw uninstall failed: "+err.Error())
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			httputil.WriteError(w, http.StatusBadGateway, fmt.Sprintf("qwenpaw uninstall returned HTTP %d", resp.StatusCode))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"uninstalled": true, "plugin_id": pluginID})
	}
}

// WorkerPluginStatus handles GET /api/v1/workers/{name}/plugins/{plugin_id}/status.
func (h *ResourceHandler) WorkerPluginStatus(kubeMode, containerPrefix string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		worker, ok := h.qwenpawPluginTarget(w, r, kubeMode)
		if !ok {
			return
		}
		pluginID := strings.TrimSpace(r.PathValue("plugin_id"))
		if !qwenpawPluginIDPattern.MatchString(pluginID) {
			httputil.WriteError(w, http.StatusBadRequest, "plugin_id is required and must be a valid plugin id")
			return
		}
		base := h.qwenpawPluginBase(worker, containerPrefix)
		ctx, cancel := context.WithTimeout(r.Context(), qwenpawPluginManageTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/plugins/"+pluginID+"/status", nil)
		if err != nil {
			httputil.WriteError(w, http.StatusBadGateway, "build qwenpaw plugin status request: "+err.Error())
			return
		}
		resp, err := (&http.Client{Timeout: qwenpawPluginManageTimeout}).Do(req)
		if err != nil {
			httputil.WriteError(w, http.StatusBadGateway, "qwenpaw plugin status failed: "+err.Error())
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, qwenpawPluginStatusBodyCap+1))
		if err != nil {
			httputil.WriteError(w, http.StatusBadGateway, "read qwenpaw plugin status: "+err.Error())
			return
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			httputil.WriteError(w, http.StatusBadGateway, fmt.Sprintf("qwenpaw plugin status returned HTTP %d", resp.StatusCode))
			return
		}
		if len(body) > qwenpawPluginStatusBodyCap {
			httputil.WriteError(w, http.StatusBadGateway, "qwenpaw plugin status response exceeds 64 KiB")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
}
