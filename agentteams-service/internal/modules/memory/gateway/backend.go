// Package gateway is the W1 memory gateway: the internal HTTP face of the
// memory domain on the service kernel.
//
// Placement: memory content authority is PowerContext (the powercontext
// module proxy, /internal/v1/mem/*). The gateway owns the actor-facing
// memory contract (create/replace/forget/restore/search/export) and the
// actor -> anchor authorization; it never persists content itself.
//
// W1 honesty rule: the PC content mapping (memory entries -> PC
// scopes/artifacts) is not defined yet, so the proxy-backed content backend
// answers ErrBackendUnwired for content operations and the gateway maps it
// to 503 upstream_unavailable. There is deliberately no in-memory/fake
// persistence path in production wiring.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// ErrBackendUnwired marks a content operation whose PowerContext mapping is
// not implemented yet. It is mapped to 503 upstream_unavailable, never to a
// fabricated success or a fake local store.
var ErrBackendUnwired = errors.New("memory: powercontext memory entry mapping is not wired yet")

// BackendStatus is the honest state of the content seam, exposed on the
// internal /backend route and used by tests/ops.
type BackendStatus struct {
	Kind       string `json:"kind"` // powercontext-proxy | unwired
	Configured bool   `json:"configured"`
	Reachable  bool   `json:"reachable"`
	Writable   bool   `json:"writable"` // always false in W1
	Detail     string `json:"detail,omitempty"`
}

// Backend is the content seam of the gateway. Content authority is the
// PowerContext module; implementations report their honest state through
// Status and return ErrBackendUnwired for operations they cannot serve.
type Backend interface {
	memory.Store
	Status(ctx context.Context) BackendStatus
}

// UnwiredBackend is the fail-closed backend used when the PowerContext proxy
// is not configured in this process: every content operation is an honest
// 503 and no local fallback exists.
type UnwiredBackend struct{ reason string }

// NewUnwiredBackend returns a fail-closed backend with a static reason.
func NewUnwiredBackend(reason string) *UnwiredBackend { return &UnwiredBackend{reason: reason} }

func (b *UnwiredBackend) Status(context.Context) BackendStatus {
	return BackendStatus{Kind: "unwired", Configured: false, Detail: b.reason}
}

func (b *UnwiredBackend) Create(context.Context, memory.NewEntry) (memory.Entry, error) {
	return memory.Entry{}, ErrBackendUnwired
}

func (b *UnwiredBackend) Replace(context.Context, memory.Anchor, string, uint64, memory.Patch) (memory.Entry, error) {
	return memory.Entry{}, ErrBackendUnwired
}

func (b *UnwiredBackend) Forget(context.Context, memory.Anchor, string, uint64) error {
	return ErrBackendUnwired
}

func (b *UnwiredBackend) Restore(context.Context, memory.Anchor, string, uint64) (memory.Entry, error) {
	return memory.Entry{}, ErrBackendUnwired
}

func (b *UnwiredBackend) Search(context.Context, memory.SearchQuery) ([]memory.Entry, error) {
	return nil, ErrBackendUnwired
}

func (b *UnwiredBackend) Export(context.Context, memory.Anchor) ([]memory.Entry, error) {
	return nil, ErrBackendUnwired
}

// PCProxyConfig configures the PowerContext module proxy seam. BaseURL is the
// kernel-internal memory proxy base (http://<loopback>/internal/v1/mem);
// Token is the service internal bearer the proxy accepts.
type PCProxyConfig struct {
	BaseURL string
	Token   string
	Client  *http.Client
	Now     func() time.Time
}

// PCProxyBackend wires the memory gateway's content seam to the PowerContext
// module proxy. W1 wires the seam (health/status probing through the kernel
// proxy) but the PC entry mapping itself is W2: content operations stay
// ErrBackendUnwired, so the route is honest instead of faking persistence.
type PCProxyBackend struct{ cfg PCProxyConfig }

// NewPCProxyBackend returns the proxy-backed content seam.
func NewPCProxyBackend(cfg PCProxyConfig) *PCProxyBackend {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &PCProxyBackend{cfg: cfg}
}

func (b *PCProxyBackend) now() time.Time {
	if b.cfg.Now != nil {
		return b.cfg.Now()
	}
	return time.Now()
}

// Status probes GET {BaseURL}/scopes through the same internal auth the
// controller gateway uses (bearer + X-AT-Timestamp + X-AT-Request-Id).
func (b *PCProxyBackend) Status(ctx context.Context) BackendStatus {
	st := BackendStatus{Kind: "powercontext-proxy", Configured: b.cfg.BaseURL != "" && b.cfg.Token != "", Writable: false}
	if !st.Configured {
		st.Detail = "powercontext proxy is not configured"
		return st
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(b.cfg.BaseURL, "/")+"/scopes", nil)
	if err != nil {
		st.Detail = "proxy probe request failed"
		return st
	}
	req.Header.Set("Authorization", "Bearer "+b.cfg.Token)
	req.Header.Set("X-AT-Timestamp", b.now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", fmt.Sprintf("memory-gateway-probe-%d", b.now().UnixNano()))
	resp, err := b.cfg.Client.Do(req)
	if err != nil {
		st.Detail = "powercontext proxy unreachable"
		return st
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		st.Detail = "powercontext proxy probe returned an error"
		return st
	}
	st.Reachable = true
	st.Detail = "entry mapping not wired yet (W2); read-only probe route"
	return st
}

func (b *PCProxyBackend) Create(context.Context, memory.NewEntry) (memory.Entry, error) {
	return memory.Entry{}, ErrBackendUnwired
}

func (b *PCProxyBackend) Replace(context.Context, memory.Anchor, string, uint64, memory.Patch) (memory.Entry, error) {
	return memory.Entry{}, ErrBackendUnwired
}

func (b *PCProxyBackend) Forget(context.Context, memory.Anchor, string, uint64) error {
	return ErrBackendUnwired
}

func (b *PCProxyBackend) Restore(context.Context, memory.Anchor, string, uint64) (memory.Entry, error) {
	return memory.Entry{}, ErrBackendUnwired
}

func (b *PCProxyBackend) Search(context.Context, memory.SearchQuery) ([]memory.Entry, error) {
	return nil, ErrBackendUnwired
}

func (b *PCProxyBackend) Export(context.Context, memory.Anchor) ([]memory.Entry, error) {
	return nil, ErrBackendUnwired
}

// LoopbackBaseURL turns a listen address into the in-process kernel base URL
// the gateway uses to reach its own internal face (the PowerContext proxy is
// mounted on that face). Wildcard hosts (:8080, 0.0.0.0:8080, [::]:8080) map
// to 127.0.0.1; explicit hosts are kept.
func LoopbackBaseURL(listenAddr, path string) (string, error) {
	addr := strings.TrimSpace(listenAddr)
	if addr == "" {
		return "", errors.New("memory gateway: listen address is empty")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("memory gateway: listen address %q is not host:port", addr)
	}
	if port == "" {
		return "", fmt.Errorf("memory gateway: listen address %q has no port", addr)
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + strings.TrimRight(path, "/"), nil
}
