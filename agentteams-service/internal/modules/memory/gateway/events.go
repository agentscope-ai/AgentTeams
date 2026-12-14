package gateway

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// Memory outbox cursor endpoint (mirrors the mfgraph events endpoint):
//
//	GET /internal/v1/modules/memory/events?after_seq=N&limit=M
//
// Read-only cursor over memory_outbox.seq ascending. The consumer tracks its
// own cursor; this handler never mutates state (published_at/attempts are
// reported verbatim). Mounted only when the mem pool is wired.
const (
	DefaultEventsLimit = 20
	MaxEventsLimit     = 200
)

// OutboxEventView is one ordered memory outbox row as served on the internal
// face. Payload is the compact change fact written by the gateway.
type OutboxEventView struct {
	Seq           int64           `json:"seq"`
	AggregateType string          `json:"aggregate_type"`
	AggregateID   string          `json:"aggregate_id"`
	AnchorType    string          `json:"anchor_type"`
	AnchorID      string          `json:"anchor_id"`
	EventType     string          `json:"event_type"`
	Payload       json.RawMessage `json:"payload"`
	CreatedAt     time.Time       `json:"created_at"`
	PublishedAt   *time.Time      `json:"published_at"`
	Attempts      int             `json:"attempts"`
	LastError     string          `json:"last_error,omitempty"`
}

// EventsResponse is the cursor page response.
type EventsResponse struct {
	Events       []OutboxEventView `json:"events"`
	NextAfterSeq int64             `json:"next_after_seq"`
}

// EventsHandler serves the memory outbox cursor. DB is the mem-schema pool.
type EventsHandler struct {
	DB *sql.DB
}

func (h *EventsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.DB == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable, "memory outbox is not configured")
		return
	}
	after, ok := parseEventsInt(r.URL.Query().Get("after_seq"), 0)
	if !ok || after < 0 {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "after_seq must be a non-negative integer")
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
	rows, err := h.DB.QueryContext(r.Context(), `SELECT seq, aggregate_type, aggregate_id, anchor_type, anchor_id, event_type, payload, created_at, published_at, attempts, last_error
  FROM memory_outbox WHERE seq > ? ORDER BY seq ASC LIMIT ?`, after, limit)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "query memory events failed")
		return
	}
	defer rows.Close()
	events := make([]OutboxEventView, 0, limit)
	next := after
	for rows.Next() {
		var (
			e         OutboxEventView
			payload   []byte
			published sql.NullTime
			lastErr   sql.NullString
		)
		if err := rows.Scan(&e.Seq, &e.AggregateType, &e.AggregateID, &e.AnchorType, &e.AnchorID,
			&e.EventType, &payload, &e.CreatedAt, &published, &e.Attempts, &lastErr); err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "scan memory event failed")
			return
		}
		e.Payload = json.RawMessage(payload)
		if published.Valid {
			t := published.Time
			e.PublishedAt = &t
		}
		e.LastError = lastErr.String
		events = append(events, e)
		next = e.Seq
	}
	if err := rows.Err(); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "read memory events failed")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, EventsResponse{Events: events, NextAfterSeq: next})
}

// parseEventsInt parses a positive cursor/limit query value. An empty value
// returns def; a malformed value reports ok=false.
func parseEventsInt(raw string, def int64) (int64, bool) {
	if raw == "" {
		return def, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}
