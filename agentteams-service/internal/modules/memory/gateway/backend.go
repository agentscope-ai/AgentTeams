// Package gateway is the memory gateway: the internal HTTP face of the
// memory domain on the service kernel.
//
// Placement: memory content authority is PowerContext (the powercontext
// module proxy, /internal/v1/mem/*). The gateway owns the actor-facing
// memory contract (create/replace/forget/restore/search/export), the
// actor -> anchor authorization and the anchor first-write registration; it
// never persists content itself.
//
// Content mapping (W2): one memory entry maps onto one PowerContext artifact
// of the fixed family "memory" in the anchor's PC scope. The platform
// revision is the artifact version; the platform ETag is the PC ETag when
// present, otherwise "<version>" (memory.ETagForRevision). Writes use
// PUT /v1/scopes/{scope}/artifacts/memory/{id} with If-Match for CAS and
// POST /v1/atomic-memory/lifecycle for forget/restore, all reached through
// the kernel module proxy (modules/powercontext/proxy.go).
//
// Honesty rule: when the proxy is disabled the fail-closed backend answers
// ErrBackendUnwired (503). Search/export stay unwired in W2 and answer the
// same honest 503. There is no in-memory/fake persistence path in production
// wiring.
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/anchors"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// ErrBackendUnwired marks a content operation the PowerContext mapping does
// not cover yet. It is mapped to 503 upstream_unavailable, never to a
// fabricated success or a fake local store.
var ErrBackendUnwired = errors.New("memory: powercontext mapping is not wired yet")

// ErrUpstreamUnavailable marks a reachable seam whose upstream call failed.
// It maps to the same honest 503 upstream_unavailable.
var ErrUpstreamUnavailable = errors.New("memory: powercontext upstream unavailable")

// BackendStatus is the honest state of the content seam, exposed on the
// internal /backend route and used by tests/ops.
type BackendStatus struct {
	Kind       string `json:"kind"` // powercontext-proxy | unwired
	Configured bool   `json:"configured"`
	Reachable  bool   `json:"reachable"`
	Writable   bool   `json:"writable"` // true only for the wired PC proxy seam
	Detail     string `json:"detail,omitempty"`
}

// Backend is the content seam of the gateway. Content authority is the
// PowerContext module; implementations report their honest state through
// Status, register the anchor's PC scope on first write (EnsureScope) and
// serve the memory.Store operations.
type Backend interface {
	memory.Store
	Status(ctx context.Context) BackendStatus
	EnsureScope(ctx context.Context, a memory.Anchor) (string, error)
}

// UnwiredBackend is the fail-closed backend used when the PowerContext proxy
// is not configured in this process: every operation is an honest 503 and no
// local fallback exists.
type UnwiredBackend struct{ reason string }

// NewUnwiredBackend returns a fail-closed backend with a static reason.
func NewUnwiredBackend(reason string) *UnwiredBackend { return &UnwiredBackend{reason: reason} }

func (b *UnwiredBackend) Status(context.Context) BackendStatus {
	return BackendStatus{Kind: "unwired", Configured: false, Detail: b.reason}
}

func (b *UnwiredBackend) EnsureScope(context.Context, memory.Anchor) (string, error) {
	return "", ErrBackendUnwired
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

// AnchorScopes resolves an anchor to its PowerContext scope id (the
// pc_anchors registry). *anchors.Store satisfies it.
type AnchorScopes interface {
	ScopeFor(ctx context.Context, t anchors.Type, id string) (string, error)
}

// PCProxyConfig configures the PowerContext module proxy seam. BaseURL is the
// kernel-internal memory proxy base (http://<loopback>/internal/v1/mem),
// Token the service internal bearer the proxy accepts and Scopes the anchor
// registry used to resolve the PC scope.
type PCProxyConfig struct {
	BaseURL string
	Token   string
	Scopes  AnchorScopes
	Client  *http.Client
	Now     func() time.Time
}

// artifactFamily is the fixed PC artifact family a platform memory entry maps
// onto: the artifact id is the platform entry id, the artifact version is the
// platform revision.
const artifactFamily = "memory"

// ScopeIDForAnchor derives the deterministic PowerContext scope id for an
// anchor. Determinism makes first-write registration idempotent across retries
// and concurrent writers: the same anchor always asks for the same scope id,
// and a duplicate create is treated as success.
func ScopeIDForAnchor(a memory.Anchor) string {
	sum := sha256.Sum256([]byte(a.String()))
	return "scp_" + string(a.Kind) + "_" + hex.EncodeToString(sum[:8])
}

// newEntryID returns a random platform entry id (also the PC artifact id).
func newEntryID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("mem-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

// artifactWire is the documented platform <-> PC artifact mapping:
//
//	artifact_id = platform entry id
//	family      = "memory"
//	version     = platform revision
//	content     = {content_type, text, provenance}
//
// Responses may carry the version as version or revision; the ETag header
// (when present) is the platform ETag, otherwise "<version>".
type artifactWire struct {
	ArtifactID  string             `json:"artifact_id,omitempty"`
	ID          string             `json:"id,omitempty"`
	Family      string             `json:"family,omitempty"`
	Version     uint64             `json:"version,omitempty"`
	Revision    uint64             `json:"revision,omitempty"`
	ContentType string             `json:"content_type,omitempty"`
	Text        string             `json:"text,omitempty"`
	Provenance  *memory.Provenance `json:"provenance,omitempty"`
	CreatedAt   *time.Time         `json:"created_at,omitempty"`
	UpdatedAt   *time.Time         `json:"updated_at,omitempty"`
}

func (w artifactWire) entryVersion() uint64 {
	if w.Version > 0 {
		return w.Version
	}
	if w.Revision > 0 {
		return w.Revision
	}
	return 1
}

// PCProxyBackend wires the memory content seam to the PowerContext module
// proxy: scope creation plus artifact entry mapping. Search/export stay
// ErrBackendUnwired (W3).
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

func (b *PCProxyBackend) scope(ctx context.Context, a memory.Anchor) (string, error) {
	if b.cfg.Scopes == nil {
		return "", ErrBackendUnwired
	}
	return b.cfg.Scopes.ScopeFor(ctx, a.Kind, a.ID)
}

func (b *PCProxyBackend) authHeaders(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+b.cfg.Token)
	req.Header.Set("X-AT-Timestamp", b.now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", fmt.Sprintf("memory-gateway-%d", b.now().UnixNano()))
}

// do performs one proxy call. Transport failures are ErrUpstreamUnavailable;
// status handling is left to the caller.
func (b *PCProxyBackend) do(ctx context.Context, method, path string, payload any, headers map[string]string) (int, http.Header, []byte, error) {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, nil, fmt.Errorf("%w: encode body", ErrUpstreamUnavailable)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(b.cfg.BaseURL, "/")+path, body)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%w: build request", ErrUpstreamUnavailable)
	}
	b.authHeaders(req)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := b.cfg.Client.Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%w: %v", ErrUpstreamUnavailable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%w: read body", ErrUpstreamUnavailable)
	}
	return resp.StatusCode, resp.Header, raw, nil
}

func artifactPath(scope, id string) string {
	return "/scopes/" + url.PathEscape(scope) + "/artifacts/" + artifactFamily + "/" + url.PathEscape(id)
}

// EnsureScope registers the anchor's PC scope idempotently. The deterministic
// scope id makes a duplicate create (409) success, so retries and concurrent
// first writers converge on one scope.
func (b *PCProxyBackend) EnsureScope(ctx context.Context, a memory.Anchor) (string, error) {
	if b.cfg.BaseURL == "" || b.cfg.Token == "" {
		return "", ErrBackendUnwired
	}
	scope := ScopeIDForAnchor(a)
	status, _, _, err := b.do(ctx, http.MethodPost, "/scopes", map[string]string{
		"scope_id": scope, "anchor_type": string(a.Kind), "anchor_id": a.ID,
	}, nil)
	if err != nil {
		return "", err
	}
	switch {
	case status >= 200 && status < 300, status == http.StatusConflict:
		return scope, nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "", memory.ErrForbidden
	default:
		return "", fmt.Errorf("%w: scope registration returned %d", ErrUpstreamUnavailable, status)
	}
}

func (b *PCProxyBackend) getEntry(ctx context.Context, a memory.Anchor, scope, id string) (memory.Entry, error) {
	status, hdr, raw, err := b.do(ctx, http.MethodGet, artifactPath(scope, id), nil, nil)
	if err != nil {
		return memory.Entry{}, err
	}
	switch {
	case status == http.StatusNotFound:
		return memory.Entry{}, memory.ErrNotFound
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return memory.Entry{}, memory.ErrForbidden
	case status < 200 || status >= 300:
		return memory.Entry{}, fmt.Errorf("%w: artifact get returned %d", ErrUpstreamUnavailable, status)
	}
	var w artifactWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return memory.Entry{}, fmt.Errorf("%w: artifact body", ErrUpstreamUnavailable)
	}
	return b.entryOf(a, w, id, hdr.Get("ETag")), nil
}

func (b *PCProxyBackend) entryOf(a memory.Anchor, w artifactWire, id, etag string) memory.Entry {
	rev := w.entryVersion()
	if w.ArtifactID != "" {
		id = w.ArtifactID
	} else if w.ID != "" {
		id = w.ID
	}
	if etag == "" {
		etag = memory.ETagForRevision(rev)
	}
	e := memory.Entry{ID: id, Anchor: a, Revision: rev, ETag: etag, ContentType: w.ContentType, Text: w.Text}
	if w.Provenance != nil {
		e.Provenance = *w.Provenance
	}
	if w.CreatedAt != nil {
		e.CreatedAt = *w.CreatedAt
	}
	if w.UpdatedAt != nil {
		e.UpdatedAt = *w.UpdatedAt
	}
	return e
}

// conflictError maps a PC CAS failure (412/428/409) onto the platform typed
// conflict carrying the current entry. A missing current entry is a plain
// ErrNotFound, never a partial trust of the upstream body.
func (b *PCProxyBackend) conflictError(ctx context.Context, a memory.Anchor, scope, id string) error {
	current, err := b.getEntry(ctx, a, scope, id)
	if err != nil {
		return err
	}
	return &memory.ErrConflict{Current: current}
}

func (b *PCProxyBackend) Create(ctx context.Context, in memory.NewEntry) (memory.Entry, error) {
	scope, err := b.scope(ctx, in.Anchor)
	if err != nil {
		return memory.Entry{}, err
	}
	id := newEntryID()
	payload := artifactWire{ArtifactID: id, ContentType: in.ContentType, Text: in.Text, Provenance: &in.Provenance}
	status, hdr, raw, err := b.do(ctx, http.MethodPut, artifactPath(scope, id), payload, nil)
	if err != nil {
		return memory.Entry{}, err
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return memory.Entry{}, memory.ErrForbidden
	case status != http.StatusOK && status != http.StatusCreated:
		return memory.Entry{}, fmt.Errorf("%w: artifact create returned %d", ErrUpstreamUnavailable, status)
	}
	var w artifactWire
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &w)
	}
	if w.Text == "" {
		w = artifactWire{ArtifactID: id, Version: 1, ContentType: in.ContentType, Text: in.Text, Provenance: &in.Provenance}
	}
	return b.entryOf(in.Anchor, w, id, hdr.Get("ETag")), nil
}

func (b *PCProxyBackend) Replace(ctx context.Context, a memory.Anchor, id string, ifRevision uint64, patch memory.Patch) (memory.Entry, error) {
	scope, err := b.scope(ctx, a)
	if err != nil {
		return memory.Entry{}, err
	}
	current, err := b.getEntry(ctx, a, scope, id)
	if err != nil {
		return memory.Entry{}, err
	}
	next := current
	if patch.ContentType != nil {
		next.ContentType = *patch.ContentType
	}
	if patch.Text != nil {
		next.Text = *patch.Text
	}
	if patch.Provenance != nil {
		next.Provenance = *patch.Provenance
	}
	payload := artifactWire{ArtifactID: id, ContentType: next.ContentType, Text: next.Text, Provenance: &next.Provenance}
	headers := map[string]string{"If-Match": memory.ETagForRevision(ifRevision)}
	status, hdr, raw, err := b.do(ctx, http.MethodPut, artifactPath(scope, id), payload, headers)
	if err != nil {
		return memory.Entry{}, err
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return memory.Entry{}, memory.ErrForbidden
	case status == http.StatusPreconditionFailed || status == http.StatusConflict || status == http.StatusPreconditionRequired:
		return memory.Entry{}, b.conflictError(ctx, a, scope, id)
	case status == http.StatusNotFound:
		return memory.Entry{}, memory.ErrNotFound
	case status != http.StatusOK:
		return memory.Entry{}, fmt.Errorf("%w: artifact update returned %d", ErrUpstreamUnavailable, status)
	}
	var w artifactWire
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &w)
	}
	if w.Text == "" {
		w = artifactWire{ArtifactID: id, Version: ifRevision + 1, ContentType: next.ContentType, Text: next.Text, Provenance: &next.Provenance}
	}
	return b.entryOf(a, w, id, hdr.Get("ETag")), nil
}

func (b *PCProxyBackend) lifecycle(ctx context.Context, a memory.Anchor, id string, ifRevision uint64, action string) error {
	scope, err := b.scope(ctx, a)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"scope_id": scope, "family": artifactFamily, "artifact_id": id,
		"action": action, "if_version": ifRevision,
	}
	status, _, _, err := b.do(ctx, http.MethodPost, "/memory/lifecycle", payload, nil)
	if err != nil {
		return err
	}
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return memory.ErrForbidden
	case status == http.StatusNotFound:
		return memory.ErrNotFound
	case status == http.StatusPreconditionFailed || status == http.StatusConflict || status == http.StatusPreconditionRequired:
		return b.conflictError(ctx, a, scope, id)
	default:
		return fmt.Errorf("%w: lifecycle %s returned %d", ErrUpstreamUnavailable, action, status)
	}
}

func (b *PCProxyBackend) Forget(ctx context.Context, a memory.Anchor, id string, ifRevision uint64) error {
	return b.lifecycle(ctx, a, id, ifRevision, "forget")
}

func (b *PCProxyBackend) Restore(ctx context.Context, a memory.Anchor, id string, ifRevision uint64) (memory.Entry, error) {
	if err := b.lifecycle(ctx, a, id, ifRevision, "restore"); err != nil {
		return memory.Entry{}, err
	}
	return memory.Entry{ID: id, Anchor: a, Revision: ifRevision + 1, ETag: memory.ETagForRevision(ifRevision + 1)}, nil
}

// Search and Export are not mapped in W2: they stay honest 503 until the PC
// search/export projection is wired (W3).
func (b *PCProxyBackend) Search(context.Context, memory.SearchQuery) ([]memory.Entry, error) {
	return nil, ErrBackendUnwired
}

func (b *PCProxyBackend) Export(context.Context, memory.Anchor) ([]memory.Entry, error) {
	return nil, ErrBackendUnwired
}

// Status probes GET {BaseURL}/scopes through the same internal auth the
// controller gateway uses (bearer + X-AT-Timestamp + X-AT-Request-Id).
func (b *PCProxyBackend) Status(ctx context.Context) BackendStatus {
	st := BackendStatus{Kind: "powercontext-proxy", Configured: b.cfg.BaseURL != "" && b.cfg.Token != ""}
	if !st.Configured {
		st.Detail = "powercontext proxy is not configured"
		return st
	}
	status, _, _, err := b.do(ctx, http.MethodGet, "/scopes", nil, nil)
	if err != nil || status < 200 || status >= 300 {
		st.Detail = "powercontext proxy unreachable"
		return st
	}
	st.Reachable = true
	st.Writable = true
	st.Detail = "artifact entry mapping enabled"
	return st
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
