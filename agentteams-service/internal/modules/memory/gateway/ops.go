package gateway

// Ops face (design 1412-02 §4.3): GET /internal/v1/mem/ops/backends
// (version/capabilities/health) and GET /internal/v1/mem/ops/anchors/{anchor}
// (backend_version, last export, stale).
//
// v1 semantics decisions (documented): the design fixes no effect semantics
// for the two POST routes of §4.3, so upgrade-check is implemented as a
// read-only preflight (no writes, no migration: it reports the same
// deployment facts as backends), while backup stays a candidate because a
// write/data-moving effect would need an explicit design decision:
//
//   - L1 ONLY (both routes). The ops face reports deployment facts and
//     per-anchor export state; L2/L3 callers get 403 forbidden even for
//     their own anchor (same treatment as knowledge reindex, L1-only).
//
//   - backends = three-part envelope: "backend" is the existing honest
//     BackendStatus probe (kind/configured/reachable/writable/detail),
//     "module" is the deployment fact set from the PC module manifest.json
//     (version/source commit/artifact sha256; null when unknown), and
//     "capabilities" is the raw PC /v1/capabilities payload (null when the
//     backend cannot answer). module is a file read (no live dependency);
//     capabilities is a live PC probe.
//
//   - anchors/{anchor} = the registered pc_anchors row plus export state:
//     last_export = the NEWEST status=done job for the anchor from
//     memory_export_jobs (failed/pending/running jobs never count as an
//     export; null when the anchor never completed one).
//
//   - stale (v1 definition) = true when last_export is null, or when any
//     ACTIVE entry of the anchor carries a timestamp (updated_at, falling
//     back to created_at) strictly newer than the completion time of the
//     last done export (job updated_at in the done transition). Evaluating
//     stale enumerates the anchor's active entries through the content
//     backend (Backend.Export); a backend failure maps to the honest
//     upstream_unavailable (503) instead of guessing.
//
//   - unknown anchor -> 404 not_found ("memory anchor is not registered"),
//     exactly as resolveAnchor on the business faces; invalid anchor
//     syntax -> 400 invalid_request.
//
//   - The service does not interpret PC capability vocabulary; the
//     capabilities payload is passed through raw (deployment facts such as
//     search_modes are visible to L1 operators, e.g. "auto","fts" proves a
//     deployment without the hybrid/vector channel).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// moduleInfoProvider and pcCapabilitiesProvider are the narrow optional
// seams of the ops face. They are asserted on the content backend so the
// Backend contract (shared with the fakes and the memoryapi surface) stays
// unchanged; backends without the seam answer null parts.
type moduleInfoProvider interface {
	ModuleInfo() (ModuleInfo, bool)
}

type pcCapabilitiesProvider interface {
	PCCapabilities(ctx context.Context) (json.RawMessage, error)
}

// opsBackendsEnvelope is the response of GET /ops/backends.
type opsBackendsEnvelope struct {
	Backend      BackendStatus   `json:"backend"`
	Module       *ModuleInfo     `json:"module"`
	Capabilities json.RawMessage `json:"capabilities"`
}

// lastExport is the newest done export job of the anchor (the job row, not
// the object-store record: the size is reachable through the export faces).
type lastExport struct {
	JobID     int64     `json:"job_id"`
	Format    string    `json:"format"`
	Status    string    `json:"status"`
	ObjectKey string    `json:"object_key,omitempty"`
	SHA256    string    `json:"sha256,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"` // completion time (done transition)
}

// opsAnchorEnvelope is the response of GET /ops/anchors/{anchor}.
type opsAnchorEnvelope struct {
	Anchor         string      `json:"anchor"`
	AnchorType     string      `json:"anchor_type"`
	AnchorID       string      `json:"anchor_id"`
	BackendKind    string      `json:"backend_kind"`
	PCScopeID      string      `json:"pc_scope_id"`
	BackendVersion string      `json:"backend_version,omitempty"`
	RegisteredAt   time.Time   `json:"registered_at"`
	UpdatedAt      time.Time   `json:"updated_at"`
	LastExport     *lastExport `json:"last_export"`
	Stale          bool        `json:"stale"`
}

func (s *Server) handleOpsBackends(w http.ResponseWriter, r *http.Request) {
	actor := ActorFromContext(r.Context())
	if !actor.IsL1() {
		writeError(w, http.StatusForbidden, httputil.CodeForbidden,
			"ops face requires an L1 actor")
		return
	}
	ctx := r.Context()
	env := opsBackendsEnvelope{Backend: s.cfg.Backend.Status(ctx)}
	if p, ok := s.cfg.Backend.(moduleInfoProvider); ok {
		if mi, ok := p.ModuleInfo(); ok {
			env.Module = &mi
		}
	}
	if p, ok := s.cfg.Backend.(pcCapabilitiesProvider); ok {
		if caps, err := p.PCCapabilities(ctx); err == nil {
			env.Capabilities = caps
		}
	}
	httputil.WriteJSON(w, http.StatusOK, env)
}

// opsUpgradeCheckEnvelope is the response of POST /ops/upgrade-check.
type opsUpgradeCheckEnvelope struct {
	OK     bool       `json:"ok"`
	Checks []opsCheck `json:"checks"`
}

// opsCheck is one read-only deployment fact evaluated by upgrade-check.
type opsCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// handleOpsUpgradeCheck serves POST {Prefix}/ops/upgrade-check (design
// 1412-02 §4.3). v1 is a read-only preflight for upgrades: it evaluates the
// deployment facts the ops face already exposes (backend reachability and
// writability, the PC module manifest, live PC capabilities) and never
// writes, so repeated calls are safe. L1 only, like the other ops routes.
func (s *Server) handleOpsUpgradeCheck(w http.ResponseWriter, r *http.Request) {
	actor := ActorFromContext(r.Context())
	if !actor.IsL1() {
		writeError(w, http.StatusForbidden, httputil.CodeForbidden,
			"ops face requires an L1 actor")
		return
	}
	ctx := r.Context()
	status := s.cfg.Backend.Status(ctx)
	env := opsUpgradeCheckEnvelope{}
	add := func(name string, ok bool, detail string) {
		env.Checks = append(env.Checks, opsCheck{Name: name, OK: ok, Detail: detail})
	}
	add("backend_reachable", status.Reachable, status.Kind)
	add("backend_writable", status.Writable, status.Detail)
	moduleOK := false
	if p, ok := s.cfg.Backend.(moduleInfoProvider); ok {
		if mi, ok := p.ModuleInfo(); ok && mi.Version != "" {
			moduleOK = true
			add("module_version", true, mi.Version)
		}
	}
	if !moduleOK {
		add("module_version", false, "module manifest unavailable")
	}
	if p, ok := s.cfg.Backend.(pcCapabilitiesProvider); ok {
		if caps, err := p.PCCapabilities(ctx); err == nil && len(caps) > 0 {
			add("pc_capabilities", true, "")
		} else {
			add("pc_capabilities", false, "PowerContext capabilities unavailable")
		}
	}
	env.OK = len(env.Checks) > 0
	for _, c := range env.Checks {
		if !c.OK {
			env.OK = false
		}
	}
	httputil.WriteJSON(w, http.StatusOK, env)
}

func (s *Server) handleOpsAnchor(w http.ResponseWriter, r *http.Request) {
	actor := ActorFromContext(r.Context())
	if !actor.IsL1() {
		writeError(w, http.StatusForbidden, httputil.CodeForbidden,
			"ops face requires an L1 actor")
		return
	}
	a, err := memory.ParseAnchor(r.PathValue("anchor"))
	if err != nil {
		writeBadRequest(w, "invalid anchor")
		return
	}
	ctx := r.Context()
	reg, err := s.cfg.Registry.Get(ctx, a.Kind, a.ID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, httputil.CodeNotFound,
				"memory anchor is not registered")
			return
		}
		writeError(w, http.StatusInternalServerError, httputil.CodeInternal,
			"anchor lookup failed")
		return
	}
	env := opsAnchorEnvelope{
		Anchor:       a.String(),
		AnchorType:   string(a.Kind),
		AnchorID:     a.ID,
		BackendKind:  reg.BackendKind,
		PCScopeID:    reg.PCScopeID,
		RegisteredAt: reg.CreatedAt,
		UpdatedAt:    reg.UpdatedAt,
	}
	if p, ok := s.cfg.Backend.(moduleInfoProvider); ok {
		if mi, ok := p.ModuleInfo(); ok {
			env.BackendVersion = mi.Version
		}
	}

	// last_export: newest done job for this anchor (null when none).
	var last *lastExport
	if s.cfg.ExportJobs != nil {
		j, err := s.cfg.ExportJobs.LatestDoneExportJob(ctx, a)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				// never exported: stays nil, stale=true below
			} else {
				writeError(w, http.StatusInternalServerError, httputil.CodeInternal,
					"internal error")
				return
			}
		} else {
			last = &lastExport{
				JobID: j.ID, Format: j.Format, Status: j.Status,
				ObjectKey: j.ObjectKey, SHA256: j.SHA256,
				CreatedAt: j.CreatedAt, UpdatedAt: j.UpdatedAt,
			}
		}
	}
	env.LastExport = last
	if last == nil {
		env.Stale = true
	} else {
		entries, err := s.cfg.Backend.Export(ctx, a)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		for _, e := range entries {
			ts := e.UpdatedAt
			if ts.IsZero() {
				ts = e.CreatedAt
			}
			if ts.After(last.UpdatedAt) {
				env.Stale = true
				break
			}
		}
	}
	httputil.WriteJSON(w, http.StatusOK, env)
}
