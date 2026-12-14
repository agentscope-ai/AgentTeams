package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// The controller owns the service-side notification route that delivers
// task.submit/task.accept to its internal webhook. Without that row the
// service publisher falls back to its queue channel and a service-side accept
// is never projected into the main Task plan (the live pi-squad4 chain stayed
// in_progress until an operator manually POSTed the webhook).
func TestNotificationRouteRegistrarUpsertsControllerWebhook(t *testing.T) {
	var calls int
	var got taskforge.NotificationRoute
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/internal/v1/notifications/routes" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		calls++
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		_ = json.NewEncoder(w).Encode(got)
	}))
	defer service.Close()
	client, err := taskforge.NewClient(service.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	registrar := &NotificationRouteRegistrar{
		Client:        client,
		Audience:      "agentteams-service",
		ControllerURL: "http://controller.example:8090/",
		Token:         "shared token",
	}
	for attempt := 1; attempt <= 2; attempt++ {
		ok, err := registrar.Register(context.Background())
		if err != nil || !ok {
			t.Fatalf("register %d: ok=%v err=%v", attempt, ok, err)
		}
		if calls != attempt {
			t.Fatalf("calls = %d after attempt %d", calls, attempt)
		}
		if got.RouteID != serviceNotificationRouteID || got.ScopeType != "global" || got.Channel != "webhook" || !got.Enabled {
			t.Fatalf("route = %+v", got)
		}
		if got.Target != "http://controller.example:8090/internal/v1/notify/task-submitted?token=shared+token" {
			t.Fatalf("target = %q", got.Target)
		}
		if kinds := strings.Join(got.EventKinds, ","); kinds != "task.submit,task.accept" {
			t.Fatalf("event kinds = %q", kinds)
		}
	}
}

func TestNotificationRouteRegistrarSkipsUnreachableDeployments(t *testing.T) {
	for _, registrar := range []*NotificationRouteRegistrar{
		nil,
		{},
		{ControllerURL: "http://controller:8090", Token: "t"},
		{ControllerURL: "", Token: "t"},
		{ControllerURL: "http://controller:8090", Token: ""},
		{ControllerURL: "not-a-url", Token: "t"},
	} {
		if _, ok := registrar.Route(); ok {
			t.Fatalf("route should be disabled without wired client/URL/token: %+v", registrar)
		}
	}
}

// Embedded startup can race the service container; a failed registration must
// be retried on the next tick instead of leaving the route absent forever.
func TestNotificationRouteRegistrarRetriesUntilServiceIsReady(t *testing.T) {
	ready := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	attempts := 0
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		first := attempts == 1
		mu.Unlock()
		if first {
			http.Error(w, "service starting", http.StatusServiceUnavailable)
			return
		}
		once.Do(func() { close(ready) })
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer service.Close()
	client, err := taskforge.NewClient(service.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	registrar := &NotificationRouteRegistrar{Client: client, Audience: "agentteams-service",
		ControllerURL: "http://controller:8090", Token: "t", Interval: 10 * time.Millisecond}
	go registrar.Run(ctx)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("route was never registered after the service became ready")
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts < 2 {
		t.Fatalf("attempts = %d, want at least one retry", attempts)
	}
}
