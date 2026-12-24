package powercontext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// ScopeGuard reports whether a PC scope exists in the anchor registry.
type ScopeGuard interface {
	Exists(ctx context.Context, scopeID string) (bool, error)
}

// ActorScopes resolves the PC scope owned by an actor anchor.
type ActorScopes interface {
	ScopeForString(ctx context.Context, anchorType, anchorID string) (string, error)
}

// Proxy forwards a bounded set of internal paths to the PowerContext UDS.
type Proxy struct {
	Socket       string
	ScopeGuard   ScopeGuard
	ActorScopes  ActorScopes
	RequireActor bool
	Token        string
	Timeout      time.Duration
	MaxBody      int
	MaxResponse  int64
	clientOnce   sync.Once
	client       *http.Client
}

type route struct {
	method  string
	pattern []string // "{name}" segments are parameters
	up      []string
}

// proxyRoutes is the kernel's internal projection of the PC Server surface
// documented in 52 §7: scopes, memory entries, artifacts, candidates,
// context, handoff and capabilities. Every route is exact-method + exact
// segment shape (no prefix or wildcard catch-all); the upstream path is
// rebuilt from the same parameters.
var proxyRoutes = []route{
	{http.MethodGet, seg("/internal/v1/mem/scopes"), seg("/v1/scopes")},
	{http.MethodPost, seg("/internal/v1/mem/scopes"), seg("/v1/scopes")},
	{http.MethodGet, seg("/internal/v1/mem/scopes/{scope_id}"), seg("/v1/scopes/{scope_id}")},
	{http.MethodPost, seg("/internal/v1/mem/scopes/{scope_id}/artifacts"), seg("/v1/scopes/{scope_id}/artifacts")},
	{http.MethodGet, seg("/internal/v1/mem/scopes/{scope_id}/artifacts/{family}"), seg("/v1/scopes/{scope_id}/artifacts/{family}")},
	{http.MethodGet, seg("/internal/v1/mem/scopes/{scope_id}/artifacts/{family}/{artifact_id}"), seg("/v1/scopes/{scope_id}/artifacts/{family}/{artifact_id}")},
	{http.MethodGet, seg("/internal/v1/mem/scopes/{scope_id}/artifacts/{family}/{artifact_id}/state"), seg("/v1/scopes/{scope_id}/artifacts/{family}/{artifact_id}/state")},
	{http.MethodPut, seg("/internal/v1/mem/scopes/{scope_id}/artifacts/{family}/{artifact_id}"), seg("/v1/scopes/{scope_id}/artifacts/{family}/{artifact_id}")},
	{http.MethodPatch, seg("/internal/v1/mem/scopes/{scope_id}/artifacts/{family}/{artifact_id}"), seg("/v1/scopes/{scope_id}/artifacts/{family}/{artifact_id}")},
	{http.MethodDelete, seg("/internal/v1/mem/scopes/{scope_id}/artifacts/{family}/{artifact_id}"), seg("/v1/scopes/{scope_id}/artifacts/{family}/{artifact_id}")},
	{http.MethodGet, seg("/internal/v1/mem/scopes/{scope_id}/artifacts/{family}/{artifact_id}/revisions"), seg("/v1/scopes/{scope_id}/artifacts/{family}/{artifact_id}/revisions")},
	{http.MethodGet, seg("/internal/v1/mem/scopes/{scope_id}/artifacts/{family}/{artifact_id}/tags"), seg("/v1/scopes/{scope_id}/artifacts/{family}/{artifact_id}/tags")},
	// 1412 §5.3 contribution face (memory promotion flow): capture an
	// immutable content source, list a scope's sources, read one source.
	{http.MethodPost, seg("/internal/v1/mem/sources/content"), seg("/v1/sources/content")},
	{http.MethodGet, seg("/internal/v1/mem/scopes/{scope_id}/sources"), seg("/v1/scopes/{scope_id}/sources")},
	{http.MethodGet, seg("/internal/v1/mem/scopes/{scope_id}/sources/{source_type}/{source_id}"), seg("/v1/scopes/{scope_id}/sources/{source_type}/{source_id}")},
	{http.MethodPost, seg("/internal/v1/mem/search"), seg("/v1/atomic-memory/search")},
	{http.MethodPost, seg("/internal/v1/mem/memory/search"), seg("/v1/memory/search")},
	{http.MethodPost, seg("/internal/v1/mem/memory/remember"), seg("/v1/memory/remember")},
	{http.MethodPost, seg("/internal/v1/mem/memory/lifecycle"), seg("/v1/atomic-memory/lifecycle")},
	{http.MethodPost, seg("/internal/v1/mem/memory/restorations"), seg("/v1/atomic-memory/restorations")},
	{http.MethodPost, seg("/internal/v1/mem/memory/list"), seg("/v1/atomic-memory/list")},
	{http.MethodPost, seg("/internal/v1/mem/memory/entries/list"), seg("/v1/memory/entries/list")},
	{http.MethodPost, seg("/internal/v1/mem/memory/entries/get"), seg("/v1/memory/entries/get")},
	{http.MethodPost, seg("/internal/v1/mem/candidates/list"), seg("/v1/candidates/list")},
	{http.MethodPost, seg("/internal/v1/mem/candidates/get"), seg("/v1/candidates/get")},
	{http.MethodPost, seg("/internal/v1/mem/candidates/history"), seg("/v1/candidates/history")},
	{http.MethodPost, seg("/internal/v1/mem/context/prepare"), seg("/v1/context/prepare")},
	{http.MethodPost, seg("/internal/v1/mem/context/bootstrap"), seg("/v1/context/bootstrap")},
	{http.MethodPost, seg("/internal/v1/mem/context/check"), seg("/v1/context/check")},
	{http.MethodGet, seg("/internal/v1/mem/capabilities"), seg("/v1/capabilities")},
	{http.MethodPost, seg("/internal/v1/mem/handoff/prepare"), seg("/v1/handoff/prepare")},
	{http.MethodPost, seg("/internal/v1/mem/handoff/continue"), seg("/v1/handoff/continue")},
	{http.MethodPost, seg("/internal/v1/mem/handoff/commit"), seg("/v1/handoff/commit")},
	{http.MethodPost, seg("/internal/v1/mem/handoff/finalize"), seg("/v1/handoff/finalize")},
	{http.MethodPost, seg("/internal/v1/mem/handoff/hint"), seg("/v1/handoff/hint")},
	{http.MethodPost, seg("/internal/v1/mem/work/handoffs/prepare-current"), seg("/v1/work/handoffs/prepare-current")},
	{http.MethodPost, seg("/internal/v1/mem/work/handoffs/acknowledge"), seg("/v1/work/handoffs/acknowledge")},
	{http.MethodPost, seg("/internal/v1/mem/work/handoffs/continue"), seg("/v1/handoff/continue")},
}

func seg(path string) []string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	return parts
}

// matchRoute returns the route and captured parameters, or nil.
func matchRoute(method, path string) (*route, map[string]string) {
	parts := seg(path)
	for i := range proxyRoutes {
		rt := &proxyRoutes[i]
		if rt.method != method || len(rt.pattern) != len(parts) {
			continue
		}
		params := map[string]string{}
		ok := true
		for j, want := range rt.pattern {
			got := parts[j]
			if strings.HasPrefix(want, "{") && strings.HasSuffix(want, "}") {
				if got == "" {
					ok = false
					break
				}
				params[strings.Trim(want, "{}")] = got
				continue
			}
			if want != got {
				ok = false
				break
			}
		}
		if ok {
			return rt, params
		}
	}
	return nil, nil
}

// expandPath rebuilds the upstream path from captured parameters.
func expandPath(up []string, params map[string]string) string {
	parts := make([]string, len(up))
	for i, seg := range up {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			parts[i] = url.PathEscape(params[strings.Trim(seg, "{}")])
			continue
		}
		parts[i] = seg
	}
	return "/" + strings.Join(parts, "/")
}

// upstreamErrorCode maps an upstream non-2xx status into the 11 frozen 58
// error codes so replaced bodies stay contract-stable.
func upstreamErrorCode(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return httputil.CodeUnauthenticated
	case status == http.StatusForbidden:
		return httputil.CodeForbidden
	case status == http.StatusNotFound:
		return httputil.CodeNotFound
	case status == http.StatusConflict:
		return httputil.CodeAlreadyExists
	case status >= 500:
		return httputil.CodeUpstreamUnavailable
	default:
		return httputil.CodeInvalidRequest
	}
}

// httpClient lazily builds the one shared client (Minor 6): a UDS dialer plus
// a total timeout. Connection failures and in-flight timeouts stay
// distinguishable in Do's error, so the handler can answer 503 vs 504.
func (p *Proxy) httpClient() *http.Client {
	p.clientOnce.Do(func() {
		timeout := p.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		p.client = &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					d := net.Dialer{Timeout: 2 * time.Second}
					return d.DialContext(ctx, "unix", p.Socket)
				},
			},
		}
	})
	return p.client
}

func (p *Proxy) Handler() http.Handler {
	return http.HandlerFunc(p.handle)
}

func (p *Proxy) handle(w http.ResponseWriter, r *http.Request) {
	rt, params := matchRoute(r.Method, r.URL.Path)
	if rt == nil {
		httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "route not found")
		return
	}
	maxBody := p.MaxBody
	if maxBody <= 0 {
		// Align with the kernel limitBody middleware (1 MiB) so this 413
		// branch is reachable; the kernel already caps larger bodies.
		maxBody = 1 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, int64(maxBody)+1))
	if err != nil || len(raw) > maxBody {
		httputil.WriteError(w, http.StatusRequestEntityTooLarge, httputil.CodeInvalidRequest,
			"request body exceeds the 1 MiB limit")
		return
	}
	var reqBody map[string]any
	if len(raw) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		if err := dec.Decode(&reqBody); err != nil {
			httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "body must be a JSON object")
			return
		}
	}
	// Resolve the data scope for this call: path parameter wins (PC style
	// /scopes/{scope_id}/...), otherwise the JSON body scope_id.
	scopeID := params["scope_id"]
	if scopeID == "" {
		scopeID = asString(reqBody["scope_id"])
	}
	if p.ScopeGuard != nil {
		// POST /v1/scopes creates the scope named in the body: there is no
		// pc_anchors row yet (the gateway registers it right after creation
		// returns), so the guard must not run. GET /v1/capabilities has no
		// scope dimension at all.
		needsScope := true
		switch rt.up[1] {
		case "scopes":
			if len(rt.up) == 2 && rt.method == http.MethodPost {
				needsScope = false
			}
		case "capabilities":
			needsScope = false
		}
		if needsScope {
			if scopeID == "" {
				httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "scope_id is required")
				return
			}
			ok, err := p.ScopeGuard.Exists(r.Context(), scopeID)
			if err != nil {
				httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "scope lookup failed")
				return
			}
			if !ok {
				httputil.WriteError(w, http.StatusForbidden, httputil.CodeForbidden, "scope is not anchored")
				return
			}
		}
	}
	if p.RequireActor {
		actorType := r.Header.Get("X-AT-Actor-Type")
		actorID := r.Header.Get("X-AT-Actor-ID")
		if actorType == "" || actorID == "" {
			httputil.WriteError(w, http.StatusUnauthorized, httputil.CodeUnauthenticated, "actor is required")
			return
		}
		if p.ActorScopes == nil {
			httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "actor scopes unavailable")
			return
		}
		actorScope, err := p.ActorScopes.ScopeForString(r.Context(), actorType, actorID)
		if err != nil || actorScope == "" {
			httputil.WriteError(w, http.StatusForbidden, httputil.CodeForbidden, "actor is not anchored")
			return
		}
		want := scopeID
		if want == "" {
			want = actorScope
		}
		if want != actorScope {
			httputil.WriteError(w, http.StatusForbidden, httputil.CodeForbidden, "actor does not own this scope")
			return
		}
	}
	upstreamPath := expandPath(rt.up, params)
	u, err := url.Parse("http://unix" + upstreamPath)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "proxy request failed")
		return
	}
	u.RawQuery = r.URL.RawQuery
	body := raw
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		body = nil
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "proxy request failed")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	// Forward the conditional-write headers verbatim: the CAS contract
	// (If-Match naming the current head) is enforced upstream, so the
	// proxy must not strip them.
	if v := r.Header.Get("If-Match"); v != "" {
		req.Header.Set("If-Match", v)
	}
	if v := r.Header.Get("If-None-Match"); v != "" {
		req.Header.Set("If-None-Match", v)
	}
	if p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}
	resp, err := p.httpClient().Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			httputil.WriteError(w, http.StatusGatewayTimeout, httputil.CodeUpstreamUnavailable, "powercontext timed out")
			return
		}
		// Dial refused / adapter not running: the upstream is absent.
		httputil.WriteError(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable, "powercontext unavailable")
		return
	}
	defer resp.Body.Close()
	maxResponse := p.MaxResponse
	if maxResponse <= 0 {
		maxResponse = 8 << 20
	}
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || int64(len(rawResp)) > maxResponse {
		httputil.WriteError(w, http.StatusBadGateway, httputil.CodeUpstreamUnavailable, "powercontext response too large")
		return
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// 2xx passes through untouched.
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(rawResp)
		return
	}
	// Non-2xx upstream bodies are never echoed verbatim: a PC traceback or
	// internal path must not leak through the service face. Keep the upstream
	// status, replace the body with the unified envelope.
	httputil.WriteError(w, resp.StatusCode, upstreamErrorCode(resp.StatusCode), "powercontext upstream error")
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}
