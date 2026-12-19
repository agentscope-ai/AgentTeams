package resources

// Controller -> service resource projection import.
//
// POST /internal/v1/resources/import is the batch route the controller's
// resource projector uses to mirror Human, Manager, Worker and Team CRs into
// res.humans, res.managers, res.workers, res.teams and their projection tables. The
// handler is a thin adapter over SQLStore.ImportHumans / ImportManagers /
// ImportWorkersForProjection / ImportTeams so the offline importer
// (cmd/agentteams-import) and the controller-driven path share one
// upsert implementation. Authentication is the internal face's shared bearer
// (httpapi.InternalAuth), never a public route.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// ProjectionImportPath is the internal route the controller projector posts
// batches to.
const ProjectionImportPath = "/internal/v1/resources/import"

// maxProjectionImportBytes caps one batch. Team CRs can be large (worker
// membership lists, team-wide LLM knobs), so the route is exempted from the
// kernel's general request-body cap and enforces its own 4 MiB limit.
const maxProjectionImportBytes = 16 << 20

// ProjectionImporter is the subset of SQLStore the import route needs. It is
// an interface so the HTTP adapter can be tested without a database; the
// production store is *SQLStore.
type ProjectionImporter interface {
	ImportHumans(ctx context.Context, docs []json.RawMessage) (HumanImportResult, error)
	ImportManagers(ctx context.Context, docs []json.RawMessage) (ManagerImportResult, error)
	ImportManagersForProjection(ctx context.Context, docs []json.RawMessage) (ManagerImportResult, error)
	ImportWorkersForProjection(ctx context.Context, docs []json.RawMessage) (WorkerImportResult, error)
	ImportTeams(ctx context.Context, docs []json.RawMessage) (TeamImportResult, error)
	MarkHumanDeleted(ctx context.Context, username string) error
	MarkManagerDeleted(ctx context.Context, name string) error
	MarkWorkerDeleted(ctx context.Context, name string) error
	MarkTeamDeleted(ctx context.Context, slug string) error
}

// ProjectionImportHandler serves the controller resource-projection batch.
type ProjectionImportHandler struct {
	Store ProjectionImporter
	Log   *slog.Logger
}

// ImportRequest is the batch body: raw Human, Manager, Worker and Team CR
// documents. Any array may be absent; all present kinds are processed.
type ImportRequest struct {
	Humans          []json.RawMessage `json:"humans"`
	Managers        []json.RawMessage `json:"managers"`
	Workers         []json.RawMessage `json:"workers"`
	Teams           []json.RawMessage `json:"teams"`
	DeletedHumans   []string          `json:"deleted_humans,omitempty"`
	DeletedManagers []string          `json:"deleted_managers,omitempty"`
	DeletedWorkers  []string          `json:"deleted_workers,omitempty"`
	DeletedTeams    []string          `json:"deleted_teams,omitempty"`
}

// KindImportResult is the per-kind outcome of one batch.
type KindImportResult struct {
	Created   int      `json:"created"`
	Updated   int      `json:"updated"`
	Unchanged int      `json:"unchanged"`
	Skipped   int      `json:"skipped,omitempty"`
	Deleted   int      `json:"deleted"`
	Errors    []string `json:"errors"`
}

// ImportResponse is the 200 body. Per-document errors do not abort the rest
// of the batch: the other kind still runs and is reported alongside.
type ImportResponse struct {
	Humans   KindImportResult `json:"humans"`
	Managers KindImportResult `json:"managers"`
	Workers  KindImportResult `json:"workers"`
	Teams    KindImportResult `json:"teams"`
}

// ReceiveHTTP serves POST /internal/v1/resources/import; the kernel wraps it
// with httpapi.InternalAuth.
func (h *ProjectionImportHandler) ReceiveHTTP() http.HandlerFunc { return h.receive }

func (h *ProjectionImportHandler) receive(w http.ResponseWriter, r *http.Request) {
	if h.Store == nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "resource import: store not configured")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxProjectionImportBytes)
	var req ImportRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httputil.WriteError(w, http.StatusRequestEntityTooLarge, httputil.CodeInvalidRequest,
				"resource import: request body exceeds the size limit")
			return
		}
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: trailing data after request body")
		return
	}

	out := ImportResponse{
		Humans:   KindImportResult{Errors: []string{}},
		Managers: KindImportResult{Errors: []string{}},
		Workers:  KindImportResult{Errors: []string{}},
		Teams:    KindImportResult{Errors: []string{}},
	}
	fatal := false
	if len(req.Humans) > 0 {
		result, err := h.Store.ImportHumans(r.Context(), req.Humans)
		if err != nil {
			h.logger().Error("human projection import failed", "err", err, "request_id", httputil.RequestID(r))
			fatal = true
		} else {
			out.Humans = KindImportResult{
				Created: result.Created, Updated: result.Updated, Unchanged: result.Unchanged,
				Errors: appendNonNil(result.Errors),
			}
		}
	}
	if len(req.Managers) > 0 {
		result, err := h.Store.ImportManagersForProjection(r.Context(), req.Managers)
		if err != nil {
			h.logger().Error("manager projection import failed", "err", err, "request_id", httputil.RequestID(r))
			fatal = true
		} else {
			out.Managers = KindImportResult{
				Created: result.Created, Updated: result.Updated, Unchanged: result.Unchanged,
				Errors: appendNonNil(result.Errors),
			}
		}
	}
	if len(req.Workers) > 0 {
		result, err := h.Store.ImportWorkersForProjection(r.Context(), req.Workers)
		if err != nil {
			h.logger().Error("worker projection import failed", "err", err, "request_id", httputil.RequestID(r))
			fatal = true
		} else {
			out.Workers = KindImportResult{
				Created: result.Created, Updated: result.Updated, Skipped: result.Skipped,
				Errors: appendNonNil(result.Errors),
			}
		}
	}
	if len(req.Teams) > 0 {
		result, err := h.Store.ImportTeams(r.Context(), req.Teams)
		if err != nil {
			h.logger().Error("team projection import failed", "err", err, "request_id", httputil.RequestID(r))
			fatal = true
		} else {
			out.Teams = KindImportResult{
				Created: result.Created, Updated: result.Updated, Unchanged: result.Unchanged,
				Errors: appendNonNil(result.Errors),
			}
		}
	}
	for _, username := range req.DeletedHumans {
		if username = strings.TrimSpace(username); username == "" {
			continue
		}
		if err := h.Store.MarkHumanDeleted(r.Context(), username); err != nil {
			out.Humans.Errors = append(out.Humans.Errors, "delete human "+username+": "+err.Error())
			continue
		}
		out.Humans.Deleted++
	}
	for _, name := range req.DeletedManagers {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if err := h.Store.MarkManagerDeleted(r.Context(), name); err != nil {
			out.Managers.Errors = append(out.Managers.Errors, "delete manager "+name+": "+err.Error())
			continue
		}
		out.Managers.Deleted++
	}
	for _, name := range req.DeletedWorkers {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if err := h.Store.MarkWorkerDeleted(r.Context(), name); err != nil {
			out.Workers.Errors = append(out.Workers.Errors, "delete worker "+name+": "+err.Error())
			continue
		}
		out.Workers.Deleted++
	}
	for _, slug := range req.DeletedTeams {
		if slug = strings.TrimSpace(slug); slug == "" {
			continue
		}
		if err := h.Store.MarkTeamDeleted(r.Context(), slug); err != nil {
			out.Teams.Errors = append(out.Teams.Errors, "delete team "+slug+": "+err.Error())
			continue
		}
		out.Teams.Deleted++
	}
	if fatal {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "resource import: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, out)
}

// appendNonNil keeps the JSON contract stable: errors is always an array,
// never null.
func appendNonNil(errs []string) []string {
	if errs == nil {
		return []string{}
	}
	return append([]string{}, errs...)
}

func (h *ProjectionImportHandler) logger() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}
