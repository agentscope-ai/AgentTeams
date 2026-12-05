// The worker package management proxy exposes the Pi worker's own package
// management surface (the bridge-bypass subprocess executor in the pi
// harness image): a read-only stack view (baked-in plus runtime-installed
// packages) and the five write operations install/remove/update/
// enable/disable. install/remove/update run `pi install|remove|update`
// against the worker's own $PI_CODING_AGENT_DIR; enable/disable rewrite
// the package declaration in the worker's personal settings.json (the
// file-level 'present but not loaded' middle state Pi has no native
// toggle for) and take effect at room process restart.
//
// The deployment-level views (the worker CR, the skill catalog) cannot see
// this half — the workbench has no way to show "which packages does this
// Pi worker have, and let me add one". The controller resolves the worker,
// enforces the same read boundary as the worker plugin registry (W8:
// 404, never 403, so worker existence cannot be probed), authenticates
// against the worker's own management surface with the worker gateway key
// it issued (zero new credential surface), and forwards over loopback.
//
// Read side: GET /api/v1/workers/{name}/packages forwards to the worker
// GET /v1/packages and serves the worker's JSON object VERBATIM (the
// worker surface is a pinned contract of our own image — unlike the
// qwenpaw app registry, an open upstream namespace that must be
// whitelisted field by field). Upstream faults stay uniform and
// echo-free, as in the plugin registry proxy: a 200 body over 64 KiB is
// 502; a 200 body that is not a JSON object is 502; ANY other upstream
// status is a uniform 502 (worker packages API error).
//
// Write side: POST .../packages/{install,remove,update,enable,disable}
// forwards the request body (every action requires a non-empty "source")
// to the worker's POST /v1/packages/{action} and passes through BOTH the
// worker status and the worker body verbatim — the worker statuses (400
// source_required, 403 source_not_allowed, 502 command_failed, 503
// management_auth_not_configured, 504 op_timeout) are the pinned
// contract of our own image, so passing them through is lossless and
// informative. A response body over 64 KiB is still refused 502.
//
// Runtime gate is inverted against the plugin registry: this surface is
// pi-only (the package declaration model does not exist for other
// runtimes) — any other runtime answers 400 BEFORE any credential
// access or dial.
//
// Embedded mode only: the proxy targets the per-worker bridge console
// app, which the Kubernetes deployment model does not expose per worker,
// so the route 503s uniformly there (same rationale as the plugin
// registry and channels/checkpoint proxies).
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// workerPackagesReadTimeout bounds the stack-view dial to the worker
	// management surface (no subprocess runs on a read).
	workerPackagesReadTimeout = 10 * time.Second

	// workerPackagesWriteTimeout bounds each forwarded write operation.
	// The worker runs `pi install|remove|update` under its own
	// AGENTTEAMS_PI_PACKAGE_OP_TIMEOUT_SECONDS (default 600s); the
	// controller bound must exceed the worker's so the worker answers
	// its own 504 before the controller gives up.
	workerPackagesWriteTimeout = 660 * time.Second

	// workerPackagesBodyCap bounds request and response bodies — the
	// worker management surface answers small JSON objects; the cap
	// guards against a misbehaving upstream. Reads are LimitReader(cap+1)
	// and a body strictly longer than the cap is refused (never
	// truncated and returned as success).
	workerPackagesBodyCap = 64 << 10
)

// workerPackagesProxy carries the per-deployment state of the worker-level
// package management proxy (the embedded-mode gate, the upstream dial
// client, the address resolution, and the credential lookup). Worker/team
// resolution reuses the ResourceHandler's client and namespace.
type workerPackagesProxy struct {
	rh              *ResourceHandler
	kubeMode        string
	containerPrefix string
	http            *http.Client
	// workerBaseURL resolves a worker name to its management-surface base
	// URL from the effective prefix and the worker's env. Injectable for
	// tests.
	workerBaseURL func(name string, env map[string]string) string
	// gatewayKey returns the worker's persisted gateway key (the same
	// credential the worker container receives as
	// AGENTTEAMS_WORKER_GATEWAY_KEY — the worker management surface
	// authenticates against exactly that key). Injectable for tests.
	gatewayKey func(ctx context.Context, workerName string) (string, error)
	// action is "" (read), "install", "remove", "update", "enable", or
	// "disable" — fixed at handler construction by the route registration.
	action string
}

// WorkerPackages returns the handler for
//
//	GET  /api/v1/workers/{name}/packages          (action "")
//	POST /api/v1/workers/{name}/packages/install  (action "install")
//	POST /api/v1/workers/{name}/packages/remove   (action "remove")
//	POST /api/v1/workers/{name}/packages/update   (action "update")
//	POST /api/v1/workers/{name}/packages/enable   (action "enable")
//	POST /api/v1/workers/{name}/packages/disable  (action "disable")
//
// See the package doc for the contract. kubeMode and containerPrefix
// come from the ServerDeps at route registration time (same closure-bound
// pattern as WorkerPlugins).
func (h *ResourceHandler) WorkerPackages(kubeMode, containerPrefix, action string,
	gatewayKey func(ctx context.Context, workerName string) (string, error)) http.HandlerFunc {
	p := &workerPackagesProxy{
		rh:              h,
		kubeMode:        kubeMode,
		containerPrefix: containerPrefix,
		http:            &http.Client{},
		gatewayKey:      gatewayKey,
		action:          action,
	}
	p.workerBaseURL = p.defaultWorkerBaseURL
	return p.serve
}

// defaultWorkerBaseURL resolves the worker's management-surface base URL via
// the effective container prefix and the system-wins console port —
// identical to the channels/checkpoint proxies. The Pi bridge health
// server (now the management surface) listens on AGENTTEAMS_CONSOLE_PORT
// (system-defined 8088), so the same dial target that reaches the qwenpaw
// app on other runtimes reaches the package surface on pi.
func (p *workerPackagesProxy) defaultWorkerBaseURL(name string, env map[string]string) string {
	port := service.EffectiveWorkerConsolePort(env)
	return fmt.Sprintf("http://%s%s:%s", p.containerPrefix, name, port)
}

// serve performs the shared request pipeline: name validation,
// embedded-mode gate, worker resolution, the pi runtime guard, the W8
// team boundary, the credential lookup, and the upstream dial with the
// action-specific status mapping (see the package doc).
func (p *workerPackagesProxy) serve(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || !workerNamePattern.MatchString(name) {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required and must be a valid DNS label")
		return
	}
	// Kube-mode check runs before any worker lookup: uniform 503 (rather
	// than a per-worker 404 vs 503 split) so worker existence cannot be
	// probed — same discipline as the plugin registry proxy.
	if p.kubeMode != "embedded" {
		httputil.WriteError(w, http.StatusServiceUnavailable, "worker package management requires embedded mode")
		return
	}

	var worker v1beta1.Worker
	if err := p.rh.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: p.rh.namespace}, &worker); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return
		}
		writeK8sError(w, "get worker packages", err)
		return
	}

	// Runtime gate (inverted against the plugin registry): the package
	// declaration model is pi-specific, so anything else is 400 BEFORE
	// any credential access or upstream dial.
	if rt := worker.Spec.Runtime; rt != backend.RuntimePI {
		httputil.WriteError(w, http.StatusBadRequest, "worker package management is only supported for pi workers")
		return
	}

	// Team scope: same boundary as the plugin registry (L3 humans may
	// read exactly their assigned workers; writes are refused at the
	// authorizer on the "module" resource kind, not here).
	teamObj, _, _, err := findTeamMember(r.Context(), p.rh.client, p.rh.namespace, name)
	if err != nil {
		writeK8sError(w, "get worker packages", err)
		return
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
			return
		}
	}

	if p.gatewayKey == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "worker package credential store is not configured")
		return
	}
	key, err := p.gatewayKey(r.Context(), name)
	if err != nil || key == "" {
		// Uniform, echo-free: the caller learns only that the credential
		// is unavailable, never which credential or why.
		httputil.WriteError(w, http.StatusServiceUnavailable, "worker package credential unavailable")
		return
	}

	base := p.workerBaseURL(worker.Spec.EffectiveWorkerName(worker.Name), worker.Spec.Env)
	if p.action == "" {
		p.serveRead(w, r, base, key)
		return
	}
	p.serveWrite(w, r, base, key)
}

// serveRead forwards GET base/v1/packages and serves the worker's JSON
// object verbatim (pinned contract of our own image — no projection).
func (p *workerPackagesProxy) serveRead(w http.ResponseWriter, r *http.Request, base, key string) {
	ctx, cancel := context.WithTimeout(r.Context(), workerPackagesReadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/packages", nil)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "build worker packages request: "+err.Error())
		return
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := p.http.Do(req)
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "worker packages API unreachable")
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, workerPackagesBodyCap+1))
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "read worker packages response: "+err.Error())
		return
	}
	if len(body) > workerPackagesBodyCap {
		httputil.WriteError(w, http.StatusBadGateway, "worker packages response exceeds 64 KiB")
		return
	}
	if resp.StatusCode != http.StatusOK {
		httputil.WriteError(w, http.StatusBadGateway, "worker packages API error")
		return
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "worker packages API returned malformed JSON")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// serveWrite forwards the write operation to the worker and passes
// through the worker status and body verbatim (pinned contract).
func (p *workerPackagesProxy) serveWrite(w http.ResponseWriter, r *http.Request, base, key string) {
	body, err := io.ReadAll(io.LimitReader(r.Body, workerPackagesBodyCap+1))
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "read request body: "+err.Error())
		return
	}
	if len(body) > workerPackagesBodyCap {
		httputil.WriteError(w, http.StatusRequestEntityTooLarge, "request body exceeds 64 KiB")
		return
	}

	// install/remove/enable/disable require a non-empty "source" (the
	// worker pins the same contract; validating controller-side keeps
	// the worker free of request-shape duties). update takes no
	// arguments (the worker runs `pi update --extensions`) and accepts
	// an empty object.
	var decoded struct {
		Source string `json:"source"`
	}
	if len(body) > 0 && string(body) != "{}" {
		if err := json.Unmarshal(body, &decoded); err != nil {
			httputil.WriteError(w, http.StatusBadRequest, "request body must be a JSON object")
			return
		}
	}
	if (p.action == "install" || p.action == "remove" ||
		p.action == "enable" || p.action == "disable") && decoded.Source == "" {
		httputil.WriteError(w, http.StatusBadRequest, "source is required")
		return
	}
	if len(body) == 0 {
		body = []byte("{}")
	}

	ctx, cancel := context.WithTimeout(r.Context(), workerPackagesWriteTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/packages/"+p.action, bytes.NewReader(body))
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "build worker packages request: "+err.Error())
		return
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.http.Do(req)
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "worker packages API unreachable")
		return
	}
	defer resp.Body.Close()

	upstreamBody, err := io.ReadAll(io.LimitReader(resp.Body, workerPackagesBodyCap+1))
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "read worker packages response: "+err.Error())
		return
	}
	if len(upstreamBody) > workerPackagesBodyCap {
		httputil.WriteError(w, http.StatusBadGateway, "worker packages response exceeds 64 KiB")
		return
	}
	// Pass through the worker status + body verbatim (pinned contract of
	// our own image — unlike the open qwenpaw namespace, these statuses
	// are meaningful and lossless).
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(upstreamBody)
}
