package credentials

import (
	"fmt"
	"time"
)

// RateLimitError carries the upstream Matrix retry hint so HTTP callers can
// return 429 instead of a generic 502.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	if e == nil {
		return "upstream rate limited"
	}
	return fmt.Sprintf("upstream rate limited; retry after %s", e.RetryAfter)
}
