package taskforge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestHealthCacheTTL(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	h := &HealthCache{Client: client, TTL: 5 * time.Second, Now: func() time.Time { return now }}
	cl := Claims{ActorType: ActorSystem, ActorID: "system", IssuedAt: now.Unix()}
	if _, err := h.Check(context.Background(), cl); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Check(context.Background(), cl); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	now = now.Add(6 * time.Second)
	if _, err := h.Check(context.Background(), cl); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestHealthCacheNegativeTTL(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	h := &HealthCache{Client: client, TTL: 5 * time.Second, Now: func() time.Time { return now }}
	cl := Claims{ActorType: ActorSystem, ActorID: "system", IssuedAt: now.Unix()}
	for i := 0; i < 2; i++ {
		if _, err := h.Check(context.Background(), cl); err == nil {
			t.Fatal("expected an error from the failed probe")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (failure cached for the TTL)", calls.Load())
	}
	now = now.Add(6 * time.Second)
	if _, err := h.Check(context.Background(), cl); err == nil {
		t.Fatal("expected an error from the failed probe")
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 after the TTL", calls.Load())
	}
}
