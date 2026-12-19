package server

import (
	"context"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// serviceNotificationRouteID is the stable ops.notification_routes primary key
// of the controller-owned webhook route. It sits next to the service's seeded
// default queue route (00000000000000000000000001) and is upserted by id, so
// every controller restart rewrites the same row instead of piling up routes.
const serviceNotificationRouteID = "00000000000000000000000002"

// serviceNotificationKinds are the task signals the controller must receive
// from the service: task.submit pings the room Leader to review a candidate,
// task.accept projects a service-side acceptance into the main Task plan and
// dispatches dependent nodes. Other signal kinds keep their queue delivery.
var serviceNotificationKinds = []string{"task.submit", "task.accept"}

// NotificationRouteRegistrar owns the service-side notification route that
// delivers the signals above to the controller's internal webhook. The TaskForge
// service publisher routes an event kind with no matching route to its queue
// channel, where an external adapter must pull it; without a route the R1
// gateway's direct-to-service accept never reaches the controller, so the main
// plan node stays in_progress and dependents are never dispatched (the live
// pi-squad4 chain needed a manual POST to /internal/v1/notify/task-submitted).
type NotificationRouteRegistrar struct {
	Client *taskforge.Client
	// Audience scopes controller->service HMAC claims (v1).
	Audience string
	// ControllerURL is the service-reachable controller base URL
	// (AGENTTEAMS_CONTROLLER_URL); empty disables registration.
	ControllerURL string
	// Token is the shared internal token the webhook authenticates with.
	Token string
	Log   *slog.Logger
	Now   func() time.Time

	Interval time.Duration
}

func (r *NotificationRouteRegistrar) enabled() bool {
	return r != nil && r.Client != nil && strings.HasPrefix(strings.TrimSpace(r.ControllerURL), "http") && r.Token != ""
}

// Route is the exact route row the controller requires. It returns false when
// the deployment does not expose a service-reachable controller URL, in which
// case registration is skipped and the service keeps its queue fallback.
func (r *NotificationRouteRegistrar) Route() (taskforge.NotificationRoute, bool) {
	if !r.enabled() {
		return taskforge.NotificationRoute{}, false
	}
	target := strings.TrimRight(strings.TrimSpace(r.ControllerURL), "/") +
		"/internal/v1/notify/task-submitted?token=" + url.QueryEscape(r.Token)
	return taskforge.NotificationRoute{
		RouteID:    serviceNotificationRouteID,
		ScopeType:  "global",
		EventKinds: append([]string(nil), serviceNotificationKinds...),
		Channel:    "webhook",
		Target:     target,
		Enabled:    true,
	}, true
}

func (r *NotificationRouteRegistrar) claims() taskforge.Claims {
	issued := time.Now().Unix()
	if r.Now != nil {
		issued = r.Now().Unix()
	}
	return taskforge.Claims{ActorType: taskforge.ActorSystem, ActorID: "controller-notify-route", Audience: r.Audience, IssuedAt: issued}
}

// Register upserts the route once. It returns false (and no error) when the
// deployment has no service-reachable controller URL or no shared token.
func (r *NotificationRouteRegistrar) Register(ctx context.Context) (bool, error) {
	route, ok := r.Route()
	if !ok {
		return false, nil
	}
	if err := r.Client.UpsertNotificationRoute(ctx, r.claims(), route); err != nil {
		return false, err
	}
	return true, nil
}

// Run keeps the route in place for the lifetime of the controller: the service
// route table is deployment state (a service DB reset or a late service start
// drops it), so a periodic idempotent upsert is cheaper than a startup-only
// registration that can race the service.
func (r *NotificationRouteRegistrar) Run(ctx context.Context) {
	if !r.enabled() {
		return
	}
	interval := r.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	logger := r.Log
	if logger == nil {
		logger = slog.Default()
	}
	registered := false
	for {
		ok, err := r.Register(ctx)
		switch {
		case err != nil:
			// The service may not be up yet (embedded startup order); retry on the
			// next tick without turning a deploy race into a controller failure.
			logger.Warn("service notification route registration failed", "err", err)
			registered = false
		case ok && !registered:
			logger.Info("service notification route registered", "route", serviceNotificationRouteID, "event_kinds", serviceNotificationKinds)
			registered = true
		case ok:
			registered = true
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
