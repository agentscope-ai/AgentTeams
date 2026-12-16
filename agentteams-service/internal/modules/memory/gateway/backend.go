// Package gateway is the memory gateway: the internal HTTP face of the
// memory domain on the service kernel.
//
// Placement: memory content authority is PowerContext (the powercontext
// module proxy, /internal/v1/mem/*). The gateway owns the actor-facing
// memory contract (create/replace/forget/restore/search/export), the
// actor -> anchor authorization, the anchor first-write registration and the
// same-transaction outbox event; it never persists content itself.
//
// Content mapping (verified against the pinned PowerContext 1.6.3 wheel): one
// platform memory entry is one PowerContext Atomic Memory artifact of family
// "atomic-memory".
//
//	platform ID       = PC artifact_id (server-assigned on create, e.g. art_...)
//	platform revision = PC content revision (ArtifactRevision.revision)
//	platform ETag     = "<revision>" (PC returns "revision:<N>")
//	platform text     = PC content.text (PC NFC-normalizes/trims, <=8192 bytes)
//	platform kind     = PC content.kind
//
// Operations are the real PC routes: POST /v1/scopes/{scope}/artifacts
// (create), GET/PUT /v1/scopes/{scope}/artifacts/atomic-memory/{id}
// (read/If-Match replace), GET .../{id}/state for the (state,state_version)
// pair, POST /v1/atomic-memory/lifecycle (forget), POST
// /v1/atomic-memory/restorations (restore), POST /v1/atomic-memory/search
// and POST /v1/atomic-memory/list (search/export).
//
// Known losses: PC atomic memory has no provenance, creation-time ordering
// for export, or idempotency-key replay on create (the gateway owns that
// contract: PCProxyBackend.Create keeps the (anchor, key) -> first entry
// record in the service ops schema, memory_idempotency); forget keeps the
// content revision (no platform +1 tombstone). The gateway keeps the
// honest-503 discipline and never uses a local fallback store.
package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/anchors"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
)

// ErrBackendUnwired marks a content operation the PowerContext mapping does
// not cover. It is mapped to 503 upstream_unavailable, never to a fabricated
// success or a fake local store.
var ErrBackendUnwired = errors.New("memory: powercontext mapping is not wired yet")

// ErrUpstreamUnavailable marks a reachable seam whose upstream call failed.
var ErrUpstreamUnavailable = errors.New("memory: powercontext upstream unavailable")

// ErrInvalidRequest marks a request PowerContext rejected as invalid (400 or
// 422: kind/text/schema limits). The gateway maps it to 400 invalid_request.
var ErrInvalidRequest = errors.New("memory: powercontext rejected the request")

// BackendStatus is the honest state of the content seam, exposed on the
// internal /backend route and used by tests/ops.
type BackendStatus struct {
	Kind       string `json:"kind"` // powercontext-proxy | unwired
	Configured bool   `json:"configured"`
	Reachable  bool   `json:"reachable"`
	Writable   bool   `json:"writable"`
	Detail     string `json:"detail,omitempty"`
}

// ModuleInfo is the deployment fact set of the PowerContext module, read
// from the module directory's manifest.json (schema 1: id/version/source/
// protocol_version/db_schema/kind/transport/entrypoint/capabilities/
// endpoints). It answers the design §4.3 "version" field of the ops
// backends route: the version of the PC module this service talks to.
// Fields stay raw strings — the service never interprets them.
type ModuleInfo struct {
	ID              string `json:"id"`
	Version         string `json:"version"`
	SourceCommit    string `json:"source_commit"`
	ArtifactSHA256  string `json:"artifact_sha256"`
	ProtocolVersion string `json:"protocol_version"`
	Transport       string `json:"transport"`
	DBSchema        string `json:"db_schema"`
}

type pcModuleManifest struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Source  struct {
		Commit         string `json:"commit"`
		ArtifactSHA256 string `json:"artifact_sha256"`
	} `json:"source"`
	ProtocolVersion string `json:"protocol_version"`
	Transport       string `json:"transport"`
	DBSchema        string `json:"db_schema"`
}

// Backend is the content seam of the gateway. Content authority is the
// PowerContext module; implementations report their honest state through
// Status, register the anchor's PC scope on first write (EnsureScope) and
// serve the memory.Store operations plus the 1412 §5.3 contribution and
// source-read primitives used by the promotion flow.
type Backend interface {
	memory.Store
	Status(ctx context.Context) BackendStatus
	EnsureScope(ctx context.Context, a memory.Anchor) (string, error)
	// Contribute captures one immutable content source in the named PC
	// scope (PC POST /v1/sources/content). SourceID is stable: a replayed
	// capture with the same identity converges on the stored source and
	// reports Replayed=true instead of duplicating it.
	Contribute(ctx context.Context, c memory.Contribution) (memory.SourceFact, error)
	// ReadSource returns one exact source record from the named PC scope.
	// The PC exact route needs the source type, so the seam first tries
	// the built-in "content" type and falls back to a bounded scan of the
	// scope's source listing when the type is not known.
	ReadSource(ctx context.Context, scope, sourceID string) (memory.Source, error)

	// GetEntry reads one live entry named by (anchor, id) — the platform
	// id shared by the replace/forget/restore faces. Only state "active"
	// entries are visible on this path (forgotten entries are
	// ErrNotFound, exactly as on Search/Export); an id that exists under
	// a different anchor is ErrNotFound without leaking its content.
	GetEntry(ctx context.Context, a memory.Anchor, id string) (memory.Entry, error)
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

func (b *UnwiredBackend) Contribute(context.Context, memory.Contribution) (memory.SourceFact, error) {
	return memory.SourceFact{}, ErrBackendUnwired
}

func (b *UnwiredBackend) ReadSource(context.Context, string, string) (memory.Source, error) {
	return memory.Source{}, ErrBackendUnwired
}

func (b *UnwiredBackend) GetEntry(context.Context, memory.Anchor, string) (memory.Entry, error) {
	return memory.Entry{}, ErrBackendUnwired
}

// AnchorScopes resolves an anchor to its PowerContext scope id (the
// pc_anchors registry). *anchors.Store satisfies it.
type AnchorScopes interface {
	ScopeFor(ctx context.Context, t anchors.Type, id string) (string, error)
}

// PCProxyConfig configures the PowerContext module proxy seam. BaseURL is the
// kernel-internal memory proxy base (http://<loopback>/internal/v1/mem),
// Token the service internal bearer the proxy accepts and Scopes the anchor
// registry used to resolve the PC scope. Idem (optional) is the
// memory_idempotency record store that makes Create honor the Store
// contract's Idempotency-Key semantics; nil keeps the plain create.
type PCProxyConfig struct {
	BaseURL string
	Token   string
	Scopes  AnchorScopes
	Client  *http.Client
	Now     func() time.Time
	Idem    meta.Store
	// ModuleDir is the deployed PowerContext module directory (its
	// manifest.json carries the module version/source facts). Empty means
	// the module facts are unknown: the ops face reports module=null.
	ModuleDir string
}

// artifactFamily and atomicMemorySchema are the real PowerContext Atomic
// Memory object identity (artifact.create family must be "atomic-memory";
// lifecycle forget rejects any other family).
const (
	artifactFamily     = "atomic-memory"
	atomicMemorySchema = "powercontext.atomic-memory.v1"
)

// --- real PC wire shapes ---------------------------------------------

type artifactRef struct {
	Family     string `json:"family"`
	ArtifactID string `json:"artifact_id"`
	Revision   uint64 `json:"revision"`
}

type artifactCreated struct {
	ScopeID    string        `json:"scope_id"`
	Family     string        `json:"family"`
	ArtifactID string        `json:"artifact_id"`
	Revision   uint64        `json:"revision"`
	Sources    []any         `json:"sources"`
	Artifacts  []artifactRef `json:"artifacts"`
}

type writeContent struct {
	Schema string `json:"schema,omitempty"`
	Kind   string `json:"kind"`
	Text   string `json:"text"`
}

type persistedContent struct {
	Schema string `json:"schema"`
	Kind   string `json:"kind"`
	Text   string `json:"text"`
}

type artifactRevision struct {
	ScopeID    string           `json:"scope_id"`
	Family     string           `json:"family"`
	ArtifactID string           `json:"artifact_id"`
	Revision   uint64           `json:"revision"`
	Content    persistedContent `json:"content"`
	CreatedAt  *time.Time       `json:"created_at"`
}

type atomicMemoryState struct {
	Artifact     artifactRef `json:"artifact"`
	State        string      `json:"state"`
	StateVersion uint64      `json:"state_version"`
}

type atomicMemoryRecord struct {
	Artifact     artifactRef `json:"artifact"`
	Kind         string      `json:"kind"`
	Text         string      `json:"text"`
	State        string      `json:"state"`
	StateVersion uint64      `json:"state_version"`
}

type atomicMemoryMutation struct {
	Changed bool                 `json:"changed"`
	Records []atomicMemoryRecord `json:"records"`
}

type atomicMemoryRestoration struct {
	Changed  bool          `json:"changed"`
	Restored []artifactRef `json:"restored"`
}

type atomicMemorySearch struct {
	Hits []struct {
		Memory atomicMemoryRecord `json:"memory"`
		Score  float64            `json:"score"`
	} `json:"hits"`
}

type atomicMemoryList struct {
	Items      []atomicMemoryRecord `json:"items"`
	NextCursor *string              `json:"next_cursor"`
}

// platformETag maps a PC content revision to the platform ETag ("<N>").
func platformETag(revision uint64) string { return memory.ETagForRevision(revision) }

// pcETag maps a platform revision to the real PC If-Match value
// ("revision:<N>", quoted; PC artifact create/replace use this form).
func pcETag(revision uint64) string {
	return "\"revision:" + fmt.Sprintf("%d", revision) + "\""
}

// pcETagRevision parses a PC ETag header ("revision:N" or
// "revision:N:state:S") into the content revision.
func pcETagRevision(etag string) (uint64, bool) {
	s := strings.Trim(strings.TrimSpace(etag), "\"")
	if !strings.HasPrefix(s, "revision:") {
		return 0, false
	}
	s = strings.TrimPrefix(s, "revision:")
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	var n uint64
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil || n == 0 {
		return 0, false
	}
	return n, true
}

// PCProxyBackend wires the memory content seam to the PowerContext module
// proxy using the real Atomic Memory artifact contract.
type PCProxyBackend struct{ cfg PCProxyConfig }

// NewPCProxyBackend returns the proxy-backed content seam.
func NewPCProxyBackend(cfg PCProxyConfig) *PCProxyBackend {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 10 * time.Second}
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

func (b *PCProxyBackend) artifactsPath(scope string) string {
	return "/scopes/" + url.PathEscape(scope) + "/artifacts"
}

func (b *PCProxyBackend) artifactPath(scope, id string) string {
	return b.artifactsPath(scope) + "/" + artifactFamily + "/" + url.PathEscape(id)
}

func (b *PCProxyBackend) statePath(scope, id string) string {
	return b.artifactPath(scope, id) + "/state"
}

// anchorScopeKey derives the deterministic PowerContext idempotency key for an
// anchor's scope registration. PC assigns the scope id server-side and
// replays a same-key same-digest create with the existing descriptor, so
// determinism makes first-write registration idempotent across retries and
// concurrent writers.
func anchorScopeKey(a memory.Anchor) string {
	sum := sha256.Sum256([]byte(a.String()))
	return "atf-mem-scope-" + hex.EncodeToString(sum[:8])
}

// EnsureScope registers the anchor's PowerContext scope idempotently against
// the pinned PC contract (verified live): POST /v1/scopes takes
// title/summary/idempotency_key only (additionalProperties=false rejects any
// client-chosen scope id) and answers 201 with the server-assigned
// ScopeDescriptor.scope_id, which the caller stores in the anchor registry.
func (b *PCProxyBackend) EnsureScope(ctx context.Context, a memory.Anchor) (string, error) {
	if b.cfg.BaseURL == "" || b.cfg.Token == "" {
		return "", ErrBackendUnwired
	}
	titl := "AgentTeams memory anchor " + a.String()
	if len(titl) > 256 {
		titl = titl[:256]
	}
	summ := "Registered by the AgentTeams memory gateway for anchor " + a.String()
	if len(summ) > 2000 {
		summ = summ[:2000]
	}
	payload := map[string]string{
		"title": titl, "summary": summ, "idempotency_key": anchorScopeKey(a),
	}
	status, _, raw, err := b.do(ctx, http.MethodPost, "/scopes", payload, nil)
	if err != nil {
		return "", err
	}
	switch {
	case status == http.StatusCreated || status == http.StatusOK:
		var desc struct {
			ScopeID string `json:"scope_id"`
		}
		if err := json.Unmarshal(raw, &desc); err != nil || desc.ScopeID == "" {
			return "", fmt.Errorf("%w: scope registration response missing scope_id", ErrUpstreamUnavailable)
		}
		return desc.ScopeID, nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "", memory.ErrForbidden
	default:
		return "", fmt.Errorf("%w: scope registration returned %d", ErrUpstreamUnavailable, status)
	}
}

// getArtifact reads the current PC artifact head and its PC ETag.
func (b *PCProxyBackend) getArtifact(ctx context.Context, scope, id string) (artifactRevision, string, error) {
	status, hdr, raw, err := b.do(ctx, http.MethodGet, b.artifactPath(scope, id), nil, nil)
	if err != nil {
		return artifactRevision{}, "", err
	}
	switch {
	case status >= 200 && status < 300:
	case status == http.StatusNotFound:
		return artifactRevision{}, "", memory.ErrNotFound
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return artifactRevision{}, "", memory.ErrForbidden
	case status == http.StatusUnprocessableEntity || status == http.StatusBadRequest:
		return artifactRevision{}, "", fmt.Errorf("%w: artifact read returned %d", ErrInvalidRequest, status)
	default:
		return artifactRevision{}, "", fmt.Errorf("%w: artifact read returned %d", ErrUpstreamUnavailable, status)
	}
	var rev artifactRevision
	if err := json.Unmarshal(raw, &rev); err != nil {
		return artifactRevision{}, "", fmt.Errorf("%w: artifact body", ErrUpstreamUnavailable)
	}
	if n, ok := pcETagRevision(hdr.Get("ETag")); ok && rev.Revision == 0 {
		rev.Revision = n
	}
	return rev, hdr.Get("ETag"), nil
}

// getState reads the real PC (state, state_version) pair.
func (b *PCProxyBackend) getState(ctx context.Context, scope, id string) (atomicMemoryState, error) {
	status, _, raw, err := b.do(ctx, http.MethodGet, b.statePath(scope, id), nil, nil)
	if err != nil {
		return atomicMemoryState{}, err
	}
	switch {
	case status >= 200 && status < 300:
	case status == http.StatusNotFound:
		return atomicMemoryState{}, memory.ErrNotFound
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return atomicMemoryState{}, memory.ErrForbidden
	default:
		return atomicMemoryState{}, fmt.Errorf("%w: state read returned %d", ErrUpstreamUnavailable, status)
	}
	var st atomicMemoryState
	if err := json.Unmarshal(raw, &st); err != nil {
		return atomicMemoryState{}, fmt.Errorf("%w: state body", ErrUpstreamUnavailable)
	}
	return st, nil
}

func entryOf(a memory.Anchor, rev artifactRevision) memory.Entry {
	created := time.Time{}
	if rev.CreatedAt != nil {
		created = *rev.CreatedAt
	}
	return memory.Entry{
		ID: rev.ArtifactID, Anchor: a, ContentType: rev.Content.Kind, Text: rev.Content.Text,
		Revision: rev.Revision, ETag: platformETag(rev.Revision), CreatedAt: created, UpdatedAt: created,
	}
}

// GetEntry reads the entry named by (anchor, id) as the PC artifact head
// plus its lifecycle state. The state gate keeps the single-read face
// consistent with the list/search faces: a forgotten, merged or retired
// artifact is ErrNotFound here, not a readable ghost.
func (b *PCProxyBackend) GetEntry(ctx context.Context, a memory.Anchor, id string) (memory.Entry, error) {
	scope, err := b.scope(ctx, a)
	if err != nil {
		return memory.Entry{}, err
	}
	rev, _, err := b.getArtifact(ctx, scope, id)
	if err != nil {
		return memory.Entry{}, err
	}
	st, err := b.getState(ctx, scope, id)
	if err != nil {
		return memory.Entry{}, err
	}
	if st.State != "active" {
		return memory.Entry{}, memory.ErrNotFound
	}
	return entryOf(a, rev), nil
}

// conflictCurrent fetches the head and returns the typed conflict carrying it.
func (b *PCProxyBackend) conflictCurrent(ctx context.Context, a memory.Anchor, scope, id string) error {
	rev, _, err := b.getArtifact(ctx, scope, id)
	if err != nil {
		return err
	}
	return &memory.ErrConflict{Current: entryOf(a, rev)}
}

// statusError maps a non-2xx PC response to the platform error vocabulary.
func (b *PCProxyBackend) statusError(ctx context.Context, a memory.Anchor, scope, id string, status int, op string) error {
	switch {
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %s returned %d", ErrInvalidRequest, op, status)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return memory.ErrForbidden
	case status == http.StatusNotFound:
		return memory.ErrNotFound
	case status == http.StatusConflict || status == http.StatusPreconditionFailed || status == http.StatusPreconditionRequired:
		return b.conflictCurrent(ctx, a, scope, id)
	default:
		return fmt.Errorf("%w: %s returned %d", ErrUpstreamUnavailable, op, status)
	}
}

// --- contribution + source read (1412 §5.3) --------------------------

// pcSourceRecord is the real PC SourceRecord wire shape
// (powercontext/http/_generated/models.py: SourceRecord). Content is the
// persisted canonical JSON: a JSON-encoded string for string captures,
// so the seam unquotes it back to plain text when it decodes as a string.
type pcSourceRecord struct {
	ScopeID       string `json:"scope_id"`
	SourceType    string `json:"source_type"`
	SourceID      string `json:"source_id"`
	Content       any    `json:"content"`
	Position      int    `json:"position"`
	ContentDigest string `json:"content_digest"`
}

func (r pcSourceRecord) toPlatform() memory.Source {
	content := ""
	switch v := r.Content.(type) {
	case string:
		var s string
		if err := json.Unmarshal([]byte(v), &s); err == nil {
			content = s
		} else {
			content = v
		}
	case nil:
	default:
		// Canonical JSON that is not a bare string (structured captures):
		// keep the canonical form, it is still the stored content.
		if raw, err := json.Marshal(v); err == nil {
			content = string(raw)
		}
	}
	return memory.Source{
		ScopeID: r.ScopeID, SourceType: r.SourceType, SourceID: r.SourceID,
		Content: content, Position: r.Position, ContentDigest: r.ContentDigest,
	}
}

type pcCaptureResponse struct {
	Status   string `json:"status"`
	Position int    `json:"position"`
	Source   struct {
		Name     string `json:"name"`
		SourceID string `json:"source_id"`
	} `json:"source"`
}

type pcSourcePage struct {
	Items      []pcSourceRecord `json:"items"`
	NextCursor string           `json:"next_cursor"`
}

// Contribute captures one immutable content source in the named PC scope
// (PC POST /v1/sources/content, success_status 202). The stable source
// identity makes an uncertain or replayed commit converge on one source
// (PC _source_capture: "Stable identities also make an uncertain commit
// replayable"): a 409 conflict from the upstream is treated as the
// existing source and reported with Replayed=true, never as a duplicate.
func (b *PCProxyBackend) Contribute(ctx context.Context, c memory.Contribution) (memory.SourceFact, error) {
	if b.cfg.BaseURL == "" || b.cfg.Token == "" {
		return memory.SourceFact{}, ErrBackendUnwired
	}
	payload := map[string]any{"scope_id": c.ScopeID, "source_id": c.SourceID, "content": c.Content}
	if c.Metadata != nil {
		payload["metadata"] = c.Metadata
	}
	status, _, raw, err := b.do(ctx, http.MethodPost, "/sources/content", payload, nil)
	if err != nil {
		return memory.SourceFact{}, err
	}
	switch {
	case status == http.StatusAccepted || status == http.StatusCreated || status == http.StatusOK:
		var out pcCaptureResponse
		if err := json.Unmarshal(raw, &out); err != nil || out.Source.SourceID == "" {
			return memory.SourceFact{}, fmt.Errorf("%w: capture response missing source identity", ErrUpstreamUnavailable)
		}
		return memory.SourceFact{SourceID: out.Source.SourceID, Position: out.Position}, nil
	case status == http.StatusConflict:
		src, rerr := b.ReadSource(ctx, c.ScopeID, c.SourceID)
		if rerr != nil {
			return memory.SourceFact{}, rerr
		}
		return memory.SourceFact{SourceID: src.SourceID, ContentDigest: src.ContentDigest,
			Position: src.Position, Replayed: true}, nil
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return memory.SourceFact{}, fmt.Errorf("%w: source capture returned %d", ErrInvalidRequest, status)
	default:
		return memory.SourceFact{}, fmt.Errorf("%w: source capture returned %d", ErrUpstreamUnavailable, status)
	}
}

// sourcePageLimit and sourceScanPages bound the listing fallback of
// ReadSource: scope source sets are small (contributions per anchor), so
// five pages of one hundred is far beyond any realistic scope.
const (
	sourcePageLimit = 100
	sourceScanPages = 5
)

// ReadSource returns one exact source record from the named PC scope. It
// first tries the built-in "content" source type on the exact route and
// falls back to a bounded scan of the scope's source listing when the
// source was registered under a different type.
func (b *PCProxyBackend) ReadSource(ctx context.Context, scope, sourceID string) (memory.Source, error) {
	if b.cfg.BaseURL == "" || b.cfg.Token == "" {
		return memory.Source{}, ErrBackendUnwired
	}
	path := "/scopes/" + url.PathEscape(scope) + "/sources/content/" + url.PathEscape(sourceID)
	status, _, raw, err := b.do(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return memory.Source{}, err
	}
	if status >= 200 && status < 300 {
		var rec pcSourceRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return memory.Source{}, fmt.Errorf("%w: source body", ErrUpstreamUnavailable)
		}
		return rec.toPlatform(), nil
	}
	if status != http.StatusNotFound {
		return memory.Source{}, b.mapSourceStatus(status, "source read")
	}
	// The exact route with source_type "content" missed: scan the scope's
	// sources for the id (the capture may have registered another type).
	cursor := ""
	for page := 0; page < sourceScanPages; page++ {
		listPath := "/scopes/" + url.PathEscape(scope) + "/sources?limit=" +
			strconv.Itoa(sourcePageLimit)
		if cursor != "" {
			listPath += "&cursor=" + url.QueryEscape(cursor)
		}
		lstatus, _, lraw, lerr := b.do(ctx, http.MethodGet, listPath, nil, nil)
		if lerr != nil {
			return memory.Source{}, lerr
		}
		if lstatus != http.StatusOK {
			return memory.Source{}, b.mapSourceStatus(lstatus, "source listing")
		}
		var pageOut pcSourcePage
		if err := json.Unmarshal(lraw, &pageOut); err != nil {
			return memory.Source{}, fmt.Errorf("%w: source page body", ErrUpstreamUnavailable)
		}
		for _, rec := range pageOut.Items {
			if rec.SourceID == sourceID {
				return rec.toPlatform(), nil
			}
		}
		if pageOut.NextCursor == "" {
			break
		}
		cursor = pageOut.NextCursor
	}
	return memory.Source{}, memory.ErrNotFound
}

// mapSourceStatus maps a non-2xx source-route response onto the platform
// error vocabulary (static: the upstream body never leaks).
func (b *PCProxyBackend) mapSourceStatus(status int, op string) error {
	switch {
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %s returned %d", ErrInvalidRequest, op, status)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return memory.ErrForbidden
	case status == http.StatusNotFound:
		return memory.ErrNotFound
	case status >= 500:
		return fmt.Errorf("%w: %s returned %d", ErrUpstreamUnavailable, op, status)
	default:
		return fmt.Errorf("%w: %s returned %d", ErrUpstreamUnavailable, op, status)
	}
}

func (b *PCProxyBackend) Create(ctx context.Context, in memory.NewEntry) (memory.Entry, error) {
	scope, err := b.scope(ctx, in.Anchor)
	if err != nil {
		return memory.Entry{}, err
	}
	// W1 idempotency (Store contract): the (anchor, key) record lives in
	// the service mem schema, not in PC (PC has no entry-level idempotency
	// on create). Same key + same payload returns the first created
	// entry; same key + different payload is an idempotency conflict;
	// an unset key (or an unwired record store) keeps the plain create.
	scopedKey := in.ScopedKey()
	if scopedKey != "" && b.cfg.Idem != nil {
		rec, ok, lerr := b.cfg.Idem.LookupIdempotency(ctx, scopedKey)
		switch {
		case lerr != nil:
			return memory.Entry{}, fmt.Errorf("%w: idempotency lookup: %v", ErrUpstreamUnavailable, lerr)
		case ok && rec.PayloadHash == memory.PayloadHash(in):
			rev, _, gerr := b.getArtifact(ctx, scope, rec.EntryID)
			if gerr != nil {
				if errors.Is(gerr, memory.ErrNotFound) {
					// The first entry was forgotten: the key is unknown
					// again (Store contract). Drop the stale record and
					// fall through to a fresh create.
					_ = b.cfg.Idem.DeleteIdempotency(ctx, in.Anchor, rec.EntryID)
					break
				}
				return memory.Entry{}, gerr
			}
			return entryOf(in.Anchor, rev), nil
		case ok:
			rev, _, gerr := b.getArtifact(ctx, scope, rec.EntryID)
			if gerr != nil && !errors.Is(gerr, memory.ErrNotFound) {
				return memory.Entry{}, gerr
			}
			return memory.Entry{}, &memory.ErrIdempotencyConflict{Existing: entryOf(in.Anchor, rev)}
		}
	}
	payload := map[string]any{
		"family":  artifactFamily,
		"content": writeContent{Schema: atomicMemorySchema, Kind: in.ContentType, Text: in.Text},
	}
	status, _, raw, err := b.do(ctx, http.MethodPost, b.artifactsPath(scope), payload, nil)
	if err != nil {
		return memory.Entry{}, err
	}
	if status < 200 || status >= 300 {
		return memory.Entry{}, b.statusError(ctx, in.Anchor, scope, "", status, "artifact create")
	}
	var created artifactCreated
	if err := json.Unmarshal(raw, &created); err != nil || created.ArtifactID == "" {
		return memory.Entry{}, fmt.Errorf("%w: artifact create body", ErrUpstreamUnavailable)
	}
	if scopedKey != "" && b.cfg.Idem != nil {
		if rerr := b.cfg.Idem.RecordIdempotency(ctx, scopedKey, in.Anchor, created.ArtifactID, memory.PayloadHash(in)); rerr != nil {
			if errors.Is(rerr, meta.ErrIdempotencyExists) {
				// Lost the concurrent-create race: another writer won
				// the record. Resolve against the winner, then discard
				// our extra artifact so the replay converges on one entry.
				wrec, wok, _ := b.cfg.Idem.LookupIdempotency(ctx, scopedKey)
				_ = b.Forget(ctx, in.Anchor, created.ArtifactID, 1)
				if wok && wrec.PayloadHash == memory.PayloadHash(in) {
					if rev, _, gerr := b.getArtifact(ctx, scope, wrec.EntryID); gerr == nil {
						return entryOf(in.Anchor, rev), nil
					}
				}
				if wok {
					if rev, _, gerr := b.getArtifact(ctx, scope, wrec.EntryID); gerr == nil {
						return memory.Entry{}, &memory.ErrIdempotencyConflict{Existing: entryOf(in.Anchor, rev)}
					}
				}
				return memory.Entry{}, fmt.Errorf("%w: idempotency race: %v", ErrUpstreamUnavailable, rerr)
			}
			return memory.Entry{}, fmt.Errorf("%w: idempotency record: %v", ErrUpstreamUnavailable, rerr)
		}
	}
	rev, _, err := b.getArtifact(ctx, scope, created.ArtifactID)
	if err != nil {
		return memory.Entry{}, err
	}
	return entryOf(in.Anchor, rev), nil
}

func (b *PCProxyBackend) Replace(ctx context.Context, a memory.Anchor, id string, ifRevision uint64, patch memory.Patch) (memory.Entry, error) {
	scope, err := b.scope(ctx, a)
	if err != nil {
		return memory.Entry{}, err
	}
	// PowerContext 1.6.3 allows a raw PUT on a forgotten artifact and
	// documents 409 invalid_memory_state for merged/retired ones. The platform
	// contract says forgotten entries do not exist for Replace, and the state
	// read is the only way to distinguish a forgotten tombstone (platform
	// revision N+1, PC content revision N) from a stale content revision:
	// return ErrNotFound before the revision check rather than leaking a CAS
	// conflict.
	st, err := b.getState(ctx, scope, id)
	if err != nil {
		return memory.Entry{}, err
	}
	if st.State != "active" {
		return memory.Entry{}, memory.ErrNotFound
	}
	head, _, err := b.getArtifact(ctx, scope, id)
	if err != nil {
		return memory.Entry{}, err
	}
	if head.Revision != ifRevision {
		return memory.Entry{}, &memory.ErrConflict{Current: entryOf(a, head)}
	}
	kind := head.Content.Kind
	if patch.ContentType != nil && *patch.ContentType != "" {
		kind = *patch.ContentType
	}
	text := head.Content.Text
	if patch.Text != nil {
		text = *patch.Text
	}
	body := map[string]any{"content": writeContent{Schema: atomicMemorySchema, Kind: kind, Text: text}}
	status, _, raw, err := b.do(ctx, http.MethodPut, b.artifactPath(scope, id), body, map[string]string{"If-Match": pcETag(ifRevision)})
	if err != nil {
		return memory.Entry{}, err
	}
	if status < 200 || status >= 300 {
		return memory.Entry{}, b.statusError(ctx, a, scope, id, status, "artifact replace")
	}
	var rev artifactRevision
	if err := json.Unmarshal(raw, &rev); err != nil {
		return memory.Entry{}, fmt.Errorf("%w: artifact replace body", ErrUpstreamUnavailable)
	}
	if rev.Revision == 0 {
		return memory.Entry{}, fmt.Errorf("%w: artifact replace revision missing", ErrUpstreamUnavailable)
	}
	return entryOf(a, rev), nil
}

func (b *PCProxyBackend) Forget(ctx context.Context, a memory.Anchor, id string, ifRevision uint64) error {
	scope, err := b.scope(ctx, a)
	if err != nil {
		return err
	}
	st, err := b.getState(ctx, scope, id)
	if err != nil {
		return err
	}
	if st.State != "active" {
		return memory.ErrNotFound
	}
	status, _, _, err := b.do(ctx, http.MethodPost, "/memory/lifecycle", map[string]any{
		"scope_id": scope,
		"target": map[string]any{
			"artifact":      artifactRef{Family: artifactFamily, ArtifactID: id, Revision: st.Artifact.Revision},
			"state_version": st.StateVersion,
		},
		"state": "forgotten",
	}, nil)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return b.statusError(ctx, a, scope, id, status, "forget")
	}
	// Store contract: a key whose entry was forgotten is unknown again.
	// Best-effort: if the record survives, the next replay heals it by
	// dropping the stale row when the recorded entry is not found.
	if b.cfg.Idem != nil {
		_ = b.cfg.Idem.DeleteIdempotency(ctx, a, id)
	}
	return nil
}

func (b *PCProxyBackend) Restore(ctx context.Context, a memory.Anchor, id string, ifRevision uint64) (memory.Entry, error) {
	scope, err := b.scope(ctx, a)
	if err != nil {
		return memory.Entry{}, err
	}
	st, err := b.getState(ctx, scope, id)
	if err != nil {
		return memory.Entry{}, err
	}
	if st.State != "forgotten" {
		return memory.Entry{}, memory.ErrNotFound
	}
	// Platform semantics (frozen in TestSearchExportAndWriteHeaders): every
	// CAS operation consumes If-Match = current platform revision and bumps
	// it. Forget records a tombstone at revision+1 without changing PC's
	// content revision, so a forgotten artifact's current platform revision
	// sits one above the PC content revision. PC restore then commits a new
	// content revision from the target (live-verified: rev 2 -> rev 3).
	expected := st.Artifact.Revision
	if st.State == "forgotten" {
		expected = st.Artifact.Revision + 1
	}
	if ifRevision != expected {
		head, _, err := b.getArtifact(ctx, scope, id)
		if err != nil {
			return memory.Entry{}, err
		}
		return memory.Entry{}, &memory.ErrConflict{Current: entryOf(a, head)}
	}
	status, _, raw, err := b.do(ctx, http.MethodPost, "/memory/restorations", map[string]any{
		"scope_id":  scope,
		"target":    map[string]any{"artifact_id": id, "revision": st.Artifact.Revision},
		"operation": "restore",
	}, nil)
	if err != nil {
		return memory.Entry{}, err
	}
	if status < 200 || status >= 300 {
		return memory.Entry{}, b.statusError(ctx, a, scope, id, status, "restore")
	}
	var resp atomicMemoryRestoration
	if err := json.Unmarshal(raw, &resp); err != nil {
		return memory.Entry{}, fmt.Errorf("%w: restoration body", ErrUpstreamUnavailable)
	}
	rev, _, err := b.getArtifact(ctx, scope, id)
	if err != nil {
		return memory.Entry{}, err
	}
	return entryOf(a, rev), nil
}

// atomicEntry maps one PC record (search/list) to the platform entry.
func atomicEntry(a memory.Anchor, rec atomicMemoryRecord) memory.Entry {
	return memory.Entry{
		ID: rec.Artifact.ArtifactID, Anchor: a, ContentType: rec.Kind, Text: rec.Text,
		Revision: rec.Artifact.Revision, ETag: platformETag(rec.Artifact.Revision),
	}
}

// listActive returns active atomic-memory records of the scope, following the
// real cursor up to maxPages. It is the Export primitive and the empty-query
// Search fallback.
func (b *PCProxyBackend) listActive(ctx context.Context, a memory.Anchor, scope string, maxPages int) ([]memory.Entry, bool, error) {
	out := make([]memory.Entry, 0, 100)
	cursor := ""
	for page := 0; page < maxPages; page++ {
		body := map[string]any{"scope_id": scope, "states": []string{"active"}, "limit": 100}
		if cursor != "" {
			body["cursor"] = cursor
		}
		status, _, raw, err := b.do(ctx, http.MethodPost, "/memory/list", body, nil)
		if err != nil {
			return nil, false, err
		}
		if status < 200 || status >= 300 {
			return nil, false, b.statusError(ctx, a, scope, "", status, "list")
		}
		var page atomicMemoryList
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, false, fmt.Errorf("%w: list body", ErrUpstreamUnavailable)
		}
		for _, rec := range page.Items {
			out = append(out, atomicEntry(a, rec))
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return out, false, nil
		}
		cursor = *page.NextCursor
	}
	return out, true, nil
}

// Search maps the platform query onto real PC atomic-memory search. An empty
// platform query means "all live entries", which PC expresses as list(active).
func (b *PCProxyBackend) Search(ctx context.Context, q memory.SearchQuery) ([]memory.Entry, error) {
	scope, err := b.scope(ctx, q.Anchor)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(q.Query) == "" {
		entries, truncated, err := b.listActive(ctx, q.Anchor, scope, 10)
		if err != nil {
			return nil, err
		}
		if truncated {
			return nil, fmt.Errorf("%w: search result exceeds the supported page budget", ErrUpstreamUnavailable)
		}
		return entries, nil
	}
	body := map[string]any{"scope_id": scope, "query": q.Query, "limit": 100}
	// 1412-02 §4.1 dedicated search route: the platform mode
	// keyword|hybrid maps onto PC AtomicSearchMode text|hybrid (PC 1.5.2
	// artifact search; "text" is the FTS channel, i.e. the design's
	// keyword face). The gateway validates the mode before calling.
	mode := "text"
	if strings.TrimSpace(q.Mode) == "hybrid" {
		mode = "hybrid"
	}
	body["mode"] = mode
	status, _, raw, err := b.do(ctx, http.MethodPost, "/search", body, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, b.statusError(ctx, q.Anchor, scope, "", status, "search")
	}
	var resp atomicMemorySearch
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("%w: search body", ErrUpstreamUnavailable)
	}
	out := make([]memory.Entry, 0, len(resp.Hits))
	for _, hit := range resp.Hits {
		out = append(out, atomicEntry(q.Anchor, hit.Memory))
	}
	return out, nil
}

// Export maps the platform export (all live entries) onto paginated PC
// list(active). PC has no creation-time ordering, so entries are sorted by
// artifact id for determinism (documented deviation).
func (b *PCProxyBackend) Export(ctx context.Context, a memory.Anchor) ([]memory.Entry, error) {
	scope, err := b.scope(ctx, a)
	if err != nil {
		return nil, err
	}
	entries, truncated, err := b.listActive(ctx, a, scope, 100)
	if err != nil {
		return nil, err
	}
	if truncated {
		return nil, fmt.Errorf("%w: export exceeds 10000 entries", ErrUpstreamUnavailable)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries, nil
}

// Status probes the unscoped capabilities route through the same internal
// auth the controller gateway uses (bearer + X-AT-Timestamp + X-AT-Request-Id).
// GET /scopes requires a scope_id on the current PC and is not a health probe.
func (b *PCProxyBackend) Status(ctx context.Context) BackendStatus {
	st := BackendStatus{Kind: "powercontext-proxy", Configured: b.cfg.BaseURL != "" && b.cfg.Token != ""}
	if !st.Configured {
		st.Detail = "powercontext proxy is not configured"
		return st
	}
	status, _, _, err := b.do(ctx, http.MethodGet, "/capabilities", nil, nil)
	if err != nil || status < 200 || status >= 300 {
		st.Detail = "powercontext proxy unreachable"
		return st
	}
	st.Reachable = true
	st.Writable = true
	st.Detail = "atomic-memory artifact mapping enabled"
	return st
}

// ModuleInfo reads the deployed PowerContext module's manifest.json from
// the module directory. ok=false means the facts are unknown (no module
// dir configured, no manifest, or a malformed one) — an honest absence,
// never an error: the ops face is allowed to report module=null.
func (b *PCProxyBackend) ModuleInfo() (ModuleInfo, bool) {
	if b.cfg.ModuleDir == "" {
		return ModuleInfo{}, false
	}
	raw, err := os.ReadFile(filepath.Join(b.cfg.ModuleDir, "manifest.json"))
	if err != nil {
		return ModuleInfo{}, false
	}
	var m pcModuleManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return ModuleInfo{}, false
	}
	return ModuleInfo{
		ID:              m.ID,
		Version:         m.Version,
		SourceCommit:    m.Source.Commit,
		ArtifactSHA256:  m.Source.ArtifactSHA256,
		ProtocolVersion: m.ProtocolVersion,
		Transport:       m.Transport,
		DBSchema:        m.DBSchema,
	}, true
}

// PCCapabilities returns the live payload of PC's /v1/capabilities route
// (search modes, artifact families, prompt statuses, ...). The payload is
// passed through raw: the service never interprets PC vocabulary.
func (b *PCProxyBackend) PCCapabilities(ctx context.Context) (json.RawMessage, error) {
	status, _, raw, err := b.do(ctx, http.MethodGet, "/capabilities", nil, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("%w: capabilities probe status %d", ErrUpstreamUnavailable, status)
	}
	var v json.RawMessage
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("%w: capabilities body", ErrUpstreamUnavailable)
	}
	return v, nil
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
