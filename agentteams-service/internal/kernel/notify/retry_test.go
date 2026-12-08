package notify

import (
	"testing"
	"time"
)

func TestRetryDelayPolicy(t *testing.T) {
	p := &Publisher{Jitter: func(time.Duration) time.Duration { return 0 }}
	want := map[int]time.Duration{1: 2 * time.Second, 2: 4 * time.Second, 3: 8 * time.Second, 4: 16 * time.Second, 5: 32 * time.Second, 6: 60 * time.Second, 10: 60 * time.Second}
	for attempts, d := range want {
		if got := p.retryDelay(attempts); got != d {
			t.Fatalf("attempt %d delay = %v, want %v", attempts, got, d)
		}
	}
	// full jitter adds a uniform [0, delay] component.
	p = &Publisher{Jitter: func(d time.Duration) time.Duration { return d / 2 }}
	if got := p.retryDelay(1); got != 3*time.Second {
		t.Fatalf("jittered delay = %v, want 3s", got)
	}
}
