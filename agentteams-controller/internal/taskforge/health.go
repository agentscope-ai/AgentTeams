package taskforge

import (
	"context"
	"sync"
	"time"
)

// HealthCache bounds gateway health checks to one upstream call per TTL.
// The mutex also serialises concurrent callers (single-flight is enough for
// the controller's low request volume; no extra dependency).
type HealthCache struct {
	Client *Client
	TTL    time.Duration
	Now    func() time.Time

	mu      sync.Mutex
	checked time.Time
	status  HealthStatus
	err     error
}

func (h *HealthCache) Check(ctx context.Context, cl Claims) (HealthStatus, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}
	ttl := h.TTL
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	if !h.checked.IsZero() && now.Sub(h.checked) < ttl {
		return h.status, h.err
	}
	h.status, h.err = h.Client.Health(ctx, cl)
	h.checked = now
	return h.status, h.err
}
