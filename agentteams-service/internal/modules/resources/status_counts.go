package resources

// StatusCounts is the service-owned counterpart of the controller's
// /api/v1/status totals (R3-2 P1). The controller reads it through
// GET /internal/v1/status/counts instead of Listing Worker/Team/Human
// CRs, so /api/v1/status survives AGENTTEAMS_KINE=off once the
// controller's CR reads are retired (P7). Counts use the same
// visibility rules as the public read paths: soft-deleted workers are
// excluded; teams and humans have no soft-delete column.

import (
	"context"
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// StatusCounts carries the cluster totals reported by /api/v1/status.
type StatusCounts struct {
	TotalWorkers int `json:"totalWorkers"`
	TotalTeams   int `json:"totalTeams"`
	TotalHumans  int `json:"totalHumans"`
}

// StatusCountsStore is the read surface for /internal/v1/status/counts.
type StatusCountsStore interface {
	ResourceCounts(ctx context.Context) (StatusCounts, error)
}

// ResourceCounts returns live Worker/Team/Human row counts.
func (s *SQLStore) ResourceCounts(ctx context.Context) (StatusCounts, error) {
	var counts StatusCounts
	if err := s.DB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM workers WHERE deleted_at IS NULL").Scan(&counts.TotalWorkers); err != nil {
		return StatusCounts{}, err
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM teams").Scan(&counts.TotalTeams); err != nil {
		return StatusCounts{}, err
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM humans").Scan(&counts.TotalHumans); err != nil {
		return StatusCounts{}, err
	}
	return counts, nil
}

// StatusCountsHandler serves GET /internal/v1/status/counts behind the
// shared internal bearer + replay guard, like the other controller ->
// service internal faces.
type StatusCountsHandler struct {
	Store StatusCountsStore
}

// CountsHTTP handles GET /internal/v1/status/counts.
func (h *StatusCountsHandler) CountsHTTP() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.Store == nil {
			httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "status counts store is not configured")
			return
		}
		counts, err := h.Store.ResourceCounts(r.Context())
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "status counts: internal error")
			return
		}
		httputil.WriteJSON(w, http.StatusOK, counts)
	}
}
