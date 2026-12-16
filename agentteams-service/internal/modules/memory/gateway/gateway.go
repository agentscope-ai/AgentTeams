package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/anchors"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// Prefix is the kernel-internal memory gateway subtree. The exact PowerContext
// proxy routes (scopes/search/context/work) keep their own paths under the
// same prefix; every gateway pattern below is more specific, so Go's ServeMux
// precedence keeps both faces reachable (see mux_conflict_test.go).
const Prefix = "/internal/v1/mem"

// AnchorStore is the anchor registry seam of the gateway. It reuses the
// anchors module (pc_anchors) as the single registry: reads resolve a scope,
// the first write per anchor registers it idempotently and L1 lists the full
// inventory. *anchors.Store satisfies it.
type AnchorStore interface {
	ScopeFor(ctx context.Context, t anchors.Type, id string) (string, error)
	Get(ctx context.Context, t anchors.Type, id string) (anchors.Anchor, error)
	List(ctx context.Context) ([]anchors.Anchor, error)
	Upsert(ctx context.Context, a anchors.Anchor) (anchors.Anchor, error)
}

// Config wires the gateway. BearerToken and ClaimsSecret are required (the
// gateway fails closed without them).
type Config struct {
	Backend              Backend
	Registry             AnchorStore
	Meta                 OutboxStore
	BearerToken          string
	ClaimsAudience       string
	ClaimsSecret         string
	ClaimsSecretPrevious string
	Now                  func() time.Time
	// EventsRetentionWindow is the number of outbox seqs kept readable by
	// the events cursor (design §4.4: beyond the window -> 410, re-list).
	// <= 0 means DefaultEventsRetentionWindow.
	EventsRetentionWindow int64
	// ExportJobs is the async export-job store seam (design §4.1 L196 +
	// §4.4 L227). Nil disables the export face: POST export answers an
	// honest 503 instead of creating jobs that can never run.
	ExportJobs ExportJobStore
	// Uploader writes export blobs to the object store (see export.go).
	// Nil disables the export face the same way ExportJobs does.
	Uploader ObjectUploader
	// OnWrite is an optional hook invoked after a successful memory write
	// (entry create/replace/forget/restore, contribution, promotion). The
	// service wires it to the knowledge projection's MarkScopeDirty so the
	// derived KB goes stale immediately instead of waiting for its TTL
	// (design 1412-02 §5.5 dirty). Nil is a no-op.
	OnWrite func(anchor memory.Anchor)
}

// Server is the internal memory gateway.
type Server struct {
	cfg      Config
	verifier *task.ClaimsVerifier
}

// New validates and wires the gateway.
func New(cfg Config) (*Server, error) {
	switch {
	case cfg.Backend == nil:
		return nil, errors.New("memory gateway: content backend is required")
	case cfg.Registry == nil:
		return nil, errors.New("memory gateway: anchor registry is required")
	case cfg.Meta == nil:
		return nil, errors.New("memory gateway: outbox store is required")
	case cfg.BearerToken == "":
		return nil, errors.New("memory gateway: internal bearer token is required")
	case cfg.ClaimsSecret == "":
		return nil, errors.New("memory gateway: claims secret is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Server{
		cfg: cfg,
		verifier: &task.ClaimsVerifier{
			Audience: cfg.ClaimsAudience,
			Secret:   cfg.ClaimsSecret,
			Previous: cfg.ClaimsSecretPrevious,
			Now:      cfg.Now,
			Replay:   task.NewReplayCache(),
		},
	}, nil
}

// Mounter registers one route pattern; httpapi.Server and http.ServeMux both
// satisfy it.
type Mounter interface {
	Mount(pattern string, h http.Handler)
}

// Mount registers the memory gateway routes. Authentication is the kernel
// internal bearer + signed claims; authorization is actor -> anchor. No
// public /api/v1/mem face is registered here.
func (s *Server) Mount(m Mounter) {
	m.Mount("GET "+Prefix+"/anchors", s.guard(http.HandlerFunc(s.handleListAnchors)))
	m.Mount("GET "+Prefix+"/backend", s.guard(http.HandlerFunc(s.handleBackendStatus)))
	m.Mount("POST "+Prefix+"/anchors/{anchor}/entries", s.guard(http.HandlerFunc(s.handleCreate)))
	m.Mount("GET "+Prefix+"/anchors/{anchor}/entries", s.guard(http.HandlerFunc(s.handleSearch)))
	m.Mount("PUT "+Prefix+"/anchors/{anchor}/entries/{id}", s.guard(http.HandlerFunc(s.handleReplace)))
	m.Mount("DELETE "+Prefix+"/anchors/{anchor}/entries/{id}", s.guard(http.HandlerFunc(s.handleForget)))
	m.Mount("POST "+Prefix+"/anchors/{anchor}/entries/{id}/restore", s.guard(http.HandlerFunc(s.handleRestore)))
	// 1412 §4.1 single-entry read + dedicated search face:
	// GET entries/{id} reads one live entry by platform id; GET search is
	// the design's q + mode=keyword|hybrid route (GET entries keeps its
	// list-of-live-entries semantics and stays q-only).
	m.Mount("GET "+Prefix+"/anchors/{anchor}/entries/{id}", s.guard(http.HandlerFunc(s.handleReadEntry)))
	m.Mount("GET "+Prefix+"/anchors/{anchor}/search", s.guard(http.HandlerFunc(s.handleSearchFace)))
	m.Mount("GET "+Prefix+"/anchors/{anchor}/export", s.guard(http.HandlerFunc(s.handleExport)))
	// 1412 §5.3 contribution + promotion face:
	m.Mount("POST "+Prefix+"/anchors/{anchor}/contributions", s.guard(http.HandlerFunc(s.handleContribute)))
	m.Mount("POST "+Prefix+"/anchors/{anchor}/promote", s.guard(http.HandlerFunc(s.handlePromote)))
	// 1412 §4.4 outbox cursor face: actor-scoped event stream.
	m.Mount("GET "+Prefix+"/events", s.guard(http.HandlerFunc(s.handleEvents)))
	// Async export job face (design §4.1 L196 + §4.4 L227/L231): POST
	// creates a pending job (202 + job_id); GET reads the job's state
	// machine (pending|running|done|failed + object_key/sha256).
	m.Mount("POST "+Prefix+"/anchors/{anchor}/export", s.guard(http.HandlerFunc(s.handleCreateExport)))
	m.Mount("GET "+Prefix+"/exports/{job_id}", s.guard(http.HandlerFunc(s.handleGetExportJob)))
	// 1412 §4.3 Ops face: L1-only deployment/status routes.
	// GET backends = backend status + PC module facts + PC capabilities;
	// GET anchors/{anchor} = registered row + last done export + stale.
	// Non-L1 callers get 403 forbidden inside the handlers.
	m.Mount("GET "+Prefix+"/ops/backends", s.guard(http.HandlerFunc(s.handleOpsBackends)))
	m.Mount("GET "+Prefix+"/ops/anchors/{anchor}", s.guard(http.HandlerFunc(s.handleOpsAnchor)))
	m.Mount("POST "+Prefix+"/ops/upgrade-check", s.guard(http.HandlerFunc(s.handleOpsUpgradeCheck)))
}

// --- wire shapes ----------------------------------------------------

type createBody struct {
	ContentType string             `json:"content_type"`
	Text        string             `json:"text"`
	Provenance  *memory.Provenance `json:"provenance"`
}

type replaceBody struct {
	ContentType *string            `json:"content_type"`
	Text        *string            `json:"text"`
	Provenance  *memory.Provenance `json:"provenance"`
}

// provenanceRequested reports whether the caller sent provenance fields. The
// PowerContext content backend does not persist provenance, so the gateway
// rejects the request instead of accepting and silently dropping it.
func provenanceRequested(p *memory.Provenance) bool {
	return p != nil && *p != (memory.Provenance{})
}

type entriesEnvelope struct {
	Entries []memory.Entry `json:"entries"`
}

type anchorsEnvelope struct {
	All     bool     `json:"all"`
	Anchors []string `json:"anchors"`
}

// --- 1412 §5.3 contribution + promotion wire shapes -------------------

// MaxContributionContentBytes mirrors the PC capture limit (content
// ≤ 200000 bytes).
const MaxContributionContentBytes = 200000

// MaxPromotionRationaleBytes bounds the caller-supplied rationale text.
const MaxPromotionRationaleBytes = 4096

type contributeBody struct {
	Content string `json:"content"`
}

type promoteBody struct {
	SourceRef string `json:"source_ref"`
	Rationale string `json:"rationale"`
}

type contributionResponse struct {
	SourceID string `json:"source_id"`
	ScopeID  string `json:"scope_id"`
	Anchor   string `json:"anchor"`
	Author   string `json:"author"`
	Position int    `json:"position,omitempty"`
	// Replayed is true when the capture converged on the already-stored
	// source with this identity (Idempotency-Key replay).
	Replayed bool `json:"replayed"`
}

type promotionResponse struct {
	Entry     memory.Entry `json:"entry"`
	SourceRef string       `json:"source_ref"`
	Actor     string       `json:"actor"`
	Rationale string       `json:"rationale"`
}

type promotionConflictBody struct {
	Code     string         `json:"code"`
	Message  string         `json:"message"`
	Existing meta.Promotion `json:"existing"`
}

// --- plumbing --------------------------------------------------------

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(dst); err != nil {
		writeBadRequest(w, "malformed JSON body")
		return false
	}
	return true
}

// parseAnchorAndAuthorize parses the {anchor} segment and applies the
// actor -> anchor policy. Unauthorized actors get 403; malformed anchors 400.
func parseAnchorAndAuthorize(w http.ResponseWriter, r *http.Request) (memory.Anchor, bool) {
	anchor, err := memory.ParseAnchor(r.PathValue("anchor"))
	if err != nil {
		writeBadRequest(w, "invalid anchor")
		return memory.Anchor{}, false
	}
	actor := ActorFromContext(r.Context())
	if !actor.Allowed(anchor.Kind, anchor.ID) {
		writeError(w, http.StatusForbidden, httputil.CodeForbidden, "access to this anchor is forbidden")
		return memory.Anchor{}, false
	}
	return anchor, true
}

// resolveAnchor verifies the anchor has a registered backend scope. The
// anchors module is the single registry; an unknown anchor is 404, never a
// silent create against some implicit scope.
func (s *Server) resolveAnchor(w http.ResponseWriter, r *http.Request, a memory.Anchor) bool {
	_, err := s.cfg.Registry.ScopeFor(r.Context(), a.Kind, a.ID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, httputil.CodeNotFound, "memory anchor is not registered")
			return false
		}
		writeError(w, http.StatusInternalServerError, httputil.CodeInternal, "anchor lookup failed")
		return false
	}
	return true
}

// ensureAnchor registers the anchor in pc_anchors on its first write:
// when the registry has no scope yet, the content backend creates the PC scope
// with a deterministic scope id and the anchor row is inserted; an existing
// anchor is returned unchanged. The flow is idempotent: concurrent first
// writers converge on one row and one scope (duplicate scope creation is a
// success, and a scope already claimed by the same anchor is not an error).
func (s *Server) ensureAnchor(w http.ResponseWriter, r *http.Request, a memory.Anchor) (string, bool) {
	ctx := r.Context()
	if scope, err := s.cfg.Registry.ScopeFor(ctx, a.Kind, a.ID); err == nil {
		return scope, true
	} else if !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, httputil.CodeInternal, "anchor lookup failed")
		return "", false
	}
	scope, err := s.cfg.Backend.EnsureScope(ctx, a)
	if err != nil {
		writeStoreError(w, err)
		return "", false
	}
	_, err = s.cfg.Registry.Upsert(ctx, anchors.Anchor{
		Type: a.Kind, ID: a.ID, PCScopeID: scope, BackendKind: "powercontext",
	})
	if err != nil {
		if errors.Is(err, anchors.ErrScopeTaken) {
			// A concurrent writer registered the same anchor (or, if the scope
			// id collides with another anchor, re-read and verify).
			if existing, getErr := s.cfg.Registry.ScopeFor(ctx, a.Kind, a.ID); getErr == nil {
				return existing, true
			}
		}
		writeError(w, http.StatusInternalServerError, httputil.CodeInternal, "anchor registration failed")
		return "", false
	}
	return scope, true
}

func requireIfMatch(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	revision, ok := memory.ParseIfMatch(r.Header.Get("If-Match"))
	if !ok {
		writePreconditionRequired(w)
		return 0, false
	}
	return revision, true
}

// --- handlers --------------------------------------------------------

func (s *Server) handleListAnchors(w http.ResponseWriter, r *http.Request) {
	actor := ActorFromContext(r.Context())
	if actor.IsL1() {
		// L1 gets the full pc_anchors inventory, not just its own.
		rows, err := s.cfg.Registry.List(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, httputil.CodeInternal, "anchor list failed")
			return
		}
		out := make([]string, 0, len(rows))
		for _, a := range rows {
			out = append(out, string(a.Type)+":"+a.ID)
		}
		httputil.WriteJSON(w, http.StatusOK, anchorsEnvelope{All: true, Anchors: out})
		return
	}
	list, _ := actor.AuthorizedAnchors()
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, a.String())
	}
	httputil.WriteJSON(w, http.StatusOK, anchorsEnvelope{All: false, Anchors: out})
}

func (s *Server) handleBackendStatus(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusOK, s.cfg.Backend.Status(r.Context()))
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	var body createBody
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.ContentType == "" || body.Text == "" {
		writeBadRequest(w, "content_type and text are required")
		return
	}
	key, err := memory.ParseIdempotencyKey(r.Header.Get("Idempotency-Key"))
	if err != nil {
		writeBadRequest(w, "invalid Idempotency-Key")
		return
	}
	// The PowerContext content backend has no create-idempotency replay.
	// Reject a non-empty key instead of creating duplicates on retry.
	if key.IsSet() {
		writeBadRequest(w, "Idempotency-Key is not supported by the content backend")
		return
	}
	if provenanceRequested(body.Provenance) {
		writeBadRequest(w, "provenance is not supported by the content backend")
		return
	}
	scope, ok := s.ensureAnchor(w, r, anchor)
	if !ok {
		return
	}
	var entry memory.Entry
	err = s.writeWithEvent(r.Context(), anchor, scope, EventEntryCreated, func() error {
		var createErr error
		entry, createErr = s.cfg.Backend.Create(r.Context(), memory.NewEntry{
			Anchor: anchor, ContentType: body.ContentType, Text: body.Text,
		})
		return createErr
	}, func() entryFact {
		return entryFact{id: entry.ID, revision: entry.Revision, etag: entry.ETag}
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	w.Header().Set("ETag", entry.ETag)
	httputil.WriteJSON(w, http.StatusCreated, entry)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	if !s.resolveAnchor(w, r, anchor) {
		return
	}
	entries, err := s.cfg.Backend.Search(r.Context(), memory.SearchQuery{Anchor: anchor, Query: r.URL.Query().Get("q")})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if entries == nil {
		entries = []memory.Entry{}
	}
	httputil.WriteJSON(w, http.StatusOK, entriesEnvelope{Entries: entries})
}

// handleReadEntry is GET /anchors/{anchor}/entries/{id}: one live entry by
// its platform id (1412-02 §4.1 single-entry read face). The id is the same
// identifier the replace/forget/restore faces use; only state "active"
// entries are readable here — forgotten entries are 404 on every face
// except restore.
func (s *Server) handleReadEntry(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	if !s.resolveAnchor(w, r, anchor) {
		return
	}
	entry, err := s.cfg.Backend.GetEntry(r.Context(), anchor, r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, entry)
}

// handleSearchFace is GET /anchors/{anchor}/search?q=&mode=keyword|hybrid:
// the dedicated search route of 1412-02 §4.1. GET entries keeps its
// list-of-live-entries semantics (q optional, no mode); this route exists
// so the design contract's search face is addressable with an explicit
// mode. Unknown modes are rejected with 400 before any backend call.
func (s *Server) handleSearchFace(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	if !s.resolveAnchor(w, r, anchor) {
		return
	}
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	switch mode {
	case "", "keyword", "hybrid":
	default:
		writeError(w, http.StatusBadRequest, httputil.CodeInvalidRequest,
			"mode must be one of: keyword, hybrid")
		return
	}
	entries, err := s.cfg.Backend.Search(r.Context(), memory.SearchQuery{
		Anchor: anchor, Query: r.URL.Query().Get("q"), Mode: mode,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if entries == nil {
		entries = []memory.Entry{}
	}
	httputil.WriteJSON(w, http.StatusOK, entriesEnvelope{Entries: entries})
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	if !s.resolveAnchor(w, r, anchor) {
		return
	}
	entries, err := s.cfg.Backend.Export(r.Context(), anchor)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if entries == nil {
		entries = []memory.Entry{}
	}
	httputil.WriteJSON(w, http.StatusOK, entriesEnvelope{Entries: entries})
}

func (s *Server) handleReplace(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	revision, ok := requireIfMatch(w, r)
	if !ok {
		return
	}
	var body replaceBody
	if !decodeJSON(w, r, &body) {
		return
	}
	if provenanceRequested(body.Provenance) {
		writeBadRequest(w, "provenance is not supported by the content backend")
		return
	}
	if body.ContentType == nil && body.Text == nil {
		writeBadRequest(w, "patch must set content_type or text")
		return
	}
	scope, ok := s.ensureAnchor(w, r, anchor)
	if !ok {
		return
	}
	var entry memory.Entry
	err := s.writeWithEvent(r.Context(), anchor, scope, EventEntryUpdated, func() error {
		var replaceErr error
		entry, replaceErr = s.cfg.Backend.Replace(r.Context(), anchor, r.PathValue("id"), revision, memory.Patch{
			ContentType: body.ContentType, Text: body.Text,
		})
		return replaceErr
	}, func() entryFact {
		return entryFact{id: entry.ID, revision: entry.Revision, etag: entry.ETag}
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	w.Header().Set("ETag", entry.ETag)
	httputil.WriteJSON(w, http.StatusOK, entry)
}

func (s *Server) handleForget(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	revision, ok := requireIfMatch(w, r)
	if !ok {
		return
	}
	scope, ok := s.ensureAnchor(w, r, anchor)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := s.writeWithEvent(r.Context(), anchor, scope, EventEntryDeleted, func() error {
		return s.cfg.Backend.Forget(r.Context(), anchor, id, revision)
	}, func() entryFact {
		return entryFact{id: id, revision: revision + 1, etag: memory.ETagForRevision(revision + 1)}
	}); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	revision, ok := requireIfMatch(w, r)
	if !ok {
		return
	}
	scope, ok := s.ensureAnchor(w, r, anchor)
	if !ok {
		return
	}
	var entry memory.Entry
	err := s.writeWithEvent(r.Context(), anchor, scope, EventEntryUpdated, func() error {
		var restoreErr error
		entry, restoreErr = s.cfg.Backend.Restore(r.Context(), anchor, r.PathValue("id"), revision)
		return restoreErr
	}, func() entryFact {
		return entryFact{id: entry.ID, revision: entry.Revision, etag: entry.ETag}
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	w.Header().Set("ETag", entry.ETag)
	httputil.WriteJSON(w, http.StatusOK, entry)
}

// noteWrite runs the optional OnWrite hook after a successful write so the
// derived knowledge projection can mark the anchor's scope dirty.
func (s *Server) noteWrite(a memory.Anchor) {
	if s.cfg.OnWrite != nil {
		s.cfg.OnWrite(a)
	}
}

// actorString renders the signed-claims actor in the form used by the
// promotion audit record and the source metadata.
func actorString(a Actor) string {
	return a.Type + ":" + a.ID
}

// contributionSourceID derives the stable PC source identity. With an
// Idempotency-Key the id is deterministic per (anchor, key) — replaying
// the same key converges on the one PC source (stable-identity replay).
// Without a key the service assigns a fresh identity.
func contributionSourceID(a memory.Anchor, key memory.IdempotencyKey) string {
	var seed string
	if key.IsSet() {
		seed = a.String() + "\x00" + string(key)
	} else {
		seed = a.String() + "\x00" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	sum := sha256.Sum256([]byte(seed))
	return "contrib-" + hex.EncodeToString(sum[:6])
}

// handleContribute captures one immutable content source in the anchor's
// PowerContext scope (1412 §5.3 step 1: "POST /contributions → PC Source
// (immutable), with author/source_ref/content hash"). The actor -> anchor
// policy applies exactly as on entry create; author and anchor are
// service-set from the signed claims, never from the body. Contributions
// emit NO outbox event (the design event list has no contribution type).
func (s *Server) handleContribute(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	var body contributeBody
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Content == "" {
		writeBadRequest(w, "content is required")
		return
	}
	if len(body.Content) > MaxContributionContentBytes {
		writeBadRequest(w, "content exceeds the 200000-byte limit")
		return
	}
	scope, ok := s.ensureAnchor(w, r, anchor)
	if !ok {
		return
	}
	actor := ActorFromContext(r.Context())
	key, err := memory.ParseIdempotencyKey(r.Header.Get("Idempotency-Key"))
	if err != nil {
		writeBadRequest(w, "invalid Idempotency-Key")
		return
	}
	sourceID := contributionSourceID(anchor, key)
	fact, err := s.cfg.Backend.Contribute(r.Context(), memory.Contribution{
		ScopeID:  scope,
		SourceID: sourceID,
		Content:  body.Content,
		Metadata: map[string]any{"anchor": anchor.String(), "author": actorString(actor)},
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.noteWrite(anchor)
	httputil.WriteJSON(w, http.StatusAccepted, contributionResponse{
		SourceID: fact.SourceID, ScopeID: scope, Anchor: anchor.String(),
		Author: actorString(actor), Position: fact.Position, Replayed: fact.Replayed,
	})
}

// promotedFactText renders the team-fact entry created by a promotion.
// The fact carries the audit pointer, never a content copy (1412 §5.3
// step 3: "读者沿 fact→source→原始消息/文件；不复制内容"): readers follow
// fact → source → original message/file through the memory_promotions
// row, so the source stays the single content authority.
func promotedFactText(src memory.Source, actor, rationale string) string {
	const maxTotal = 8192 // PC atomic-memory text limit
	prefix := fmt.Sprintf("Promoted fact — source %s (content_digest %s, position %d), promoted by %s.",
		src.SourceID, src.ContentDigest, src.Position, actor)
	if rationale == "" {
		if len(prefix) <= maxTotal {
			return prefix
		}
		return prefix[:maxTotal]
	}
	budget := maxTotal - len(prefix) - len("Rationale: ")
	if budget > MaxPromotionRationaleBytes {
		budget = MaxPromotionRationaleBytes
	}
	if len(rationale) > budget {
		rationale = rationale[:budget]
	}
	return prefix + " Rationale: " + rationale
}

// handlePromote performs the 1412 §5.3 explicit promotion act: read the
// Source, create the team fact (with source_refs), write memory_promotions
// (actor/rationale) and emit memory.promotion.created — the promotion row
// and the outbox event commit in one meta transaction.
//
// v1 scope rule: the source must live in the TARGET anchor's own PC scope
// (same-anchor promotion). Cross-anchor promotion is a documented
// follow-up, not a silent capability. Conflict rule (2026-10-30 contract
// "never silently overwrite a conflicting target"): a source promotes
// once per anchor — re-promoting the same (anchor, source_ref) is a 409
// naming the existing promotion, never a silent overwrite.
func (s *Server) handlePromote(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	var body promoteBody
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.SourceRef == "" {
		writeBadRequest(w, "source_ref is required")
		return
	}
	if len(body.Rationale) > MaxPromotionRationaleBytes {
		writeBadRequest(w, "rationale exceeds the 4096-byte limit")
		return
	}
	scope, ok := s.ensureAnchor(w, r, anchor)
	if !ok {
		return
	}
	actor := ActorFromContext(r.Context())

	// Step 1: read the Source from this anchor's own scope.
	src, err := s.cfg.Backend.ReadSource(r.Context(), scope, body.SourceRef)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	// Step 2: "promoted once" business rule on (anchor, source_ref).
	if existing, found, perr := s.cfg.Meta.PromotionBySource(r.Context(), anchor, body.SourceRef); perr != nil {
		writeError(w, http.StatusInternalServerError, httputil.CodeInternal, "promotion lookup failed")
		return
	} else if found {
		httputil.WriteJSON(w, http.StatusConflict, promotionConflictBody{
			Code:     httputil.CodeAlreadyExists,
			Message:  fmt.Sprintf("source %s was already promoted to this anchor", body.SourceRef),
			Existing: existing,
		})
		return
	}

	// Steps 3-5: team fact + promotion row + outbox event, one meta Tx.
	now := s.cfg.Now().UTC()
	var entry memory.Entry
	err = s.cfg.Meta.Tx(r.Context(), func(tx OutboxTx) error {
		var createErr error
		entry, createErr = s.cfg.Backend.Create(r.Context(), memory.NewEntry{
			Anchor:      anchor,
			ContentType: "fact",
			Text:        promotedFactText(src, actorString(actor), body.Rationale),
			Provenance: memory.Provenance{
				Actor:   actorString(actor),
				EventID: src.SourceID,
				Tool:    "memory.promote",
			},
		})
		if createErr != nil {
			return createErr
		}
		if _, recErr := tx.RecordPromotion(r.Context(), meta.Promotion{
			Anchor: anchor, SourceRef: src.SourceID, EntryRef: entry.ID,
			Actor: actorString(actor), Rationale: body.Rationale, CreatedAt: now,
		}); recErr != nil {
			return recErr
		}
		payload, jerr := json.Marshal(promotionEventPayload{
			EventType: EventPromotionCreated, Anchor: anchor.String(),
			SourceRef: src.SourceID, EntryID: entry.ID,
			Revision: entry.Revision, ETag: entry.ETag,
			Actor: actorString(actor), Timestamp: now, ScopeID: scope,
		})
		if jerr != nil {
			return jerr
		}
		_, evErr := tx.EnqueueEvent(r.Context(), meta.Event{
			AggregateType: "promotion", AggregateID: entry.ID, Anchor: anchor,
			EventType: EventPromotionCreated, Payload: string(payload), CreatedAt: now,
		})
		return evErr
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.noteWrite(anchor)
	w.Header().Set("ETag", entry.ETag)
	httputil.WriteJSON(w, http.StatusCreated, promotionResponse{
		Entry: entry, SourceRef: src.SourceID,
		Actor: actorString(actor), Rationale: body.Rationale,
	})
}

// DefaultEventsRetentionWindow is the v1 outbox cursor retention: seqs more
// than this many below max_seq answer 410 (design §4.4 "超出保留窗口返回
// 410，重列"). The design fixes no value.
const DefaultEventsRetentionWindow = 10000

// handleEvents serves the design §4.4 outbox cursor face (SSE/轮询共用):
//
//	GET {Prefix}/events?since=<seq>&limit=<n>
//
// The caller resumes from its last consumed seq ("消费者从 since 恢复读取").
// L1 callers read every row; L2 callers read only rows whose anchor their
// claims authorize (W1 isolation: rows carry anchor_type/anchor_id, so an
// unscoped stream would leak who wrote what). Payloads stay change facts —
// ids/versions/summaries, never full text or credentials. A cursor that has
// fallen out of the retention window returns 410 with a re-list hint.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	since, ok := parseEventsInt(r.URL.Query().Get("since"), 0)
	if !ok || since < 0 {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "since must be a non-negative integer")
		return
	}
	limit, ok := parseEventsInt(r.URL.Query().Get("limit"), DefaultEventsLimit)
	if !ok || limit < 1 {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "limit must be a positive integer")
		return
	}
	if limit > MaxEventsLimit {
		limit = MaxEventsLimit
	}
	window := s.cfg.EventsRetentionWindow
	if window <= 0 {
		window = DefaultEventsRetentionWindow
	}
	maxSeq, err := s.cfg.Meta.MaxSeq(ctx)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if maxSeq-since > window {
		httputil.WriteError(w, http.StatusGone, httputil.CodeGone,
			fmt.Sprintf("since=%d is beyond the retention window (max_seq=%d, window=%d); re-list from seq=%d",
				since, maxSeq, window, maxSeq-window))
		return
	}
	actor := ActorFromContext(ctx)
	_, all := actor.AuthorizedAnchors()
	var filter []memory.Anchor
	if !all {
		filter, _ = actor.AuthorizedAnchors()
	}
	// limit is capped at MaxEventsLimit (200), so the int narrowing is exact.
	events, err := s.cfg.Meta.EventsSince(ctx, since, int(limit), filter)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	views := make([]OutboxEventView, 0, len(events))
	next := since
	for _, e := range events {
		var published *time.Time
		if e.PublishedAt != nil {
			t := *e.PublishedAt
			published = &t
		}
		views = append(views, OutboxEventView{
			Seq:           e.Seq,
			AggregateType: e.AggregateType,
			AggregateID:   e.AggregateID,
			AnchorType:    string(e.Anchor.Kind),
			AnchorID:      e.Anchor.ID,
			EventType:     e.EventType,
			Payload:       json.RawMessage(e.Payload),
			CreatedAt:     e.CreatedAt,
			PublishedAt:   published,
			Attempts:      e.Attempts,
			LastError:     e.LastError,
		})
		next = e.Seq
	}
	httputil.WriteJSON(w, http.StatusOK, EventsResponse{Events: views, NextAfterSeq: next})
}
