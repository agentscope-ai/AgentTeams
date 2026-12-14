package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/anchors"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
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
	m.Mount("GET "+Prefix+"/anchors/{anchor}/export", s.guard(http.HandlerFunc(s.handleExport)))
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
