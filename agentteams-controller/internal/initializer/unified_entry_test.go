package initializer

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
)

type recordedSource struct {
	name, address string
	port          int
	protocol      string
	static        bool
}

type recordedRoute struct {
	name    string
	service string
	port    int
	path    string
}

type recordingGateway struct {
	gateway.Client
	sources []recordedSource
	routes  []recordedRoute
	deleted []string
}

func (g *recordingGateway) EnsureStaticServiceSource(_ context.Context, name, address string, port int, protocol string) error {
	g.sources = append(g.sources, recordedSource{name: name, address: address, port: port, protocol: protocol, static: true})
	return nil
}

func (g *recordingGateway) EnsureServiceSource(_ context.Context, name, domain string, port int, protocol string) error {
	g.sources = append(g.sources, recordedSource{name: name, address: domain, port: port, protocol: protocol})
	return nil
}

func (g *recordingGateway) EnsureManagedRoute(_ context.Context, name, serviceName string, port int, pathPrefix string) error {
	g.routes = append(g.routes, recordedRoute{name: name, service: serviceName, port: port, path: pathPrefix})
	return nil
}

func (g *recordingGateway) DeleteRoute(_ context.Context, name string) error {
	g.deleted = append(g.deleted, name)
	return nil
}

func newUnifiedEntryInitializer(cfg Config) (*Initializer, *recordingGateway) {
	g := &recordingGateway{}
	return &Initializer{Gateway: g, Config: cfg}, g
}

func runUnifiedEntryPass(i *Initializer) error {
	var failures []error
	for _, route := range i.desiredUnifiedEntryRoutes() {
		failures = append(failures, i.reconcileUnifiedEntryRoute(context.Background(), &route))
	}
	return errors.Join(failures...)
}

func TestUnifiedEntryDisabledRemovesManagedRoutes(t *testing.T) {
	i, g := newUnifiedEntryInitializer(Config{IsEmbedded: true})
	if err := runUnifiedEntryPass(i); err != nil {
		t.Fatalf("disabled unified entry returned error: %v", err)
	}
	if len(g.sources) != 0 || len(g.routes) != 0 {
		t.Fatalf("disabled unified entry must not register routes or sources: sources=%v routes=%v", g.sources, g.routes)
	}
	if !slices.Equal(g.deleted, []string{unifiedAPIRoute, unifiedDashboardRoute, "unified-entry-root"}) {
		t.Fatalf("expected only unified entry routes to be removed, got %v", g.deleted)
	}
}

func TestUnifiedEntryAPIRoutesController(t *testing.T) {
	i, g := newUnifiedEntryInitializer(Config{
		UnifiedEntryEnabled: true,
		IsEmbedded:          true,
		ControllerURL:       "http://127.0.0.1:8090",
		DashboardURL:        "http://127.0.0.1:3000",
	})
	if err := runUnifiedEntryPass(i); err != nil {
		t.Fatalf("unified entry: %v", err)
	}
	if len(g.sources) != 3 {
		t.Fatalf("want 3 service sources (controller, dashboard, root), got %v", g.sources)
	}
	api := g.sources[0]
	if api.name != "unified-entry-api" || !api.static || api.address != "127.0.0.1" || api.port != 8090 {
		t.Fatalf("unexpected /api source: %+v", api)
	}
	dash := g.sources[1]
	if dash.name != "unified-entry-dashboard" || !dash.static || dash.port != 3000 {
		t.Fatalf("unexpected /dashboard source: %+v", dash)
	}
	if len(g.routes) != 3 {
		t.Fatalf("want 3 routes, got %v", g.routes)
	}
	if root := g.routes[2]; root.name != "unified-entry-root" || root.path != "/" || root.port != 8090 || root.service != "unified-entry-root.static" {
		t.Fatalf("expected the root to go to the controller, got %+v", root)
	}
	if g.routes[0].name != "unified-entry-api" || g.routes[0].path != "/api" ||
		g.routes[0].service != "unified-entry-api.static" || g.routes[0].port != 8090 {
		t.Fatalf("unexpected /api route: %+v", g.routes[0])
	}
	if g.routes[1].name != "unified-entry-dashboard" || g.routes[1].path != "/dashboard" ||
		g.routes[1].service != "unified-entry-dashboard.static" {
		t.Fatalf("unexpected /dashboard route: %+v", g.routes[1])
	}
}

func TestUnifiedEntryUsesEmbeddedControllerDefault(t *testing.T) {
	i, g := newUnifiedEntryInitializer(Config{UnifiedEntryEnabled: true, IsEmbedded: true})
	if err := runUnifiedEntryPass(i); err != nil {
		t.Fatalf("unified entry: %v", err)
	}
	if len(g.sources) != 1 || g.sources[0].name != "unified-entry-api" || g.sources[0].port != 8090 {
		t.Fatalf("want embedded controller default source, got %v", g.sources)
	}
	if len(g.routes) != 1 || g.routes[0].service != "unified-entry-api.static" || g.routes[0].path != "/api" {
		t.Fatalf("want controller /api route, got %v", g.routes)
	}
}

func TestUnifiedEntryInclusterUsesDNSSources(t *testing.T) {
	i, g := newUnifiedEntryInitializer(Config{
		UnifiedEntryEnabled: true,
		ControllerURL:       "http://agentteams-controller.agentteams.svc:8090",
	})
	if err := runUnifiedEntryPass(i); err != nil {
		t.Fatalf("unified entry: %v", err)
	}
	if len(g.sources) != 1 || g.sources[0].static || g.sources[0].address != "agentteams-controller.agentteams.svc" {
		t.Fatalf("want DNS source for incluster controller, got %v", g.sources)
	}
	if len(g.routes) != 1 || g.routes[0].service != "unified-entry-api.dns" {
		t.Fatalf("want DNS route suffix, got %v", g.routes)
	}
	if !slices.Equal(g.deleted, []string{unifiedDashboardRoute, "unified-entry-root"}) {
		t.Fatalf("expected unset Dashboard route to be removed, got %v", g.deleted)
	}
}

func TestUnifiedEntryEmbeddedUsesDNSForFQDN(t *testing.T) {
	i, g := newUnifiedEntryInitializer(Config{
		UnifiedEntryEnabled: true,
		IsEmbedded:          true,
		DashboardURL:        "http://dashboard.agentteams.io:3000",
	})
	if err := runUnifiedEntryPass(i); err != nil {
		t.Fatal(err)
	}
	if len(g.sources) != 3 || g.sources[1].static || g.sources[1].address != "dashboard.agentteams.io" {
		t.Fatalf("expected Dashboard DNS source, got %v", g.sources)
	}
	if len(g.routes) != 3 || g.routes[1].service != "unified-entry-dashboard.dns" {
		t.Fatalf("expected matching Dashboard DNS route, got %v", g.routes)
	}
}

func TestUnifiedEntryResolvesSingleLabelHost(t *testing.T) {
	old := entryLookupHost
	entryLookupHost = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
	defer func() { entryLookupHost = old }()

	i, g := newUnifiedEntryInitializer(Config{
		UnifiedEntryEnabled: true,
		ControllerURL:       "http://d41-e2e-controller:8090",
	})
	if err := runUnifiedEntryPass(i); err != nil {
		t.Fatalf("unified entry: %v", err)
	}
	if len(g.sources) != 1 || !g.sources[0].static || g.sources[0].address != "127.0.0.1" || g.sources[0].port != 8090 {
		t.Fatalf("want resolved static source, got %v", g.sources)
	}
	if len(g.routes) != 1 || g.routes[0].service != "unified-entry-api.static" {
		t.Fatalf("want static route for resolved host, got %v", g.routes)
	}
}

func TestUnifiedEntryRetriesLateDashboardDNS(t *testing.T) {
	old := entryLookupHost
	defer func() { entryLookupHost = old }()
	i, g := newUnifiedEntryInitializer(Config{
		UnifiedEntryEnabled: true,
		IsEmbedded:          true,
		DashboardURL:        "http://dashboard:3000",
	})
	lookups := 0
	entryLookupHost = func(context.Context, string) ([]string, error) {
		lookups++
		if lookups == 1 {
			if len(g.routes) != 1 || g.routes[0].name != unifiedAPIRoute {
				t.Fatalf("expected /api before Dashboard resolves, got %v", g.routes)
			}
			return nil, errors.New("Dashboard not yet on the network")
		}
		return []string{"192.0.2.10"}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	i.reconcileUnifiedEntryRoutes(ctx, time.Millisecond)
	if lookups < 2 || len(g.routes) != 3 || g.routes[2].service != "unified-entry-dashboard.static" {
		t.Fatalf("want late Dashboard route after retry: lookups=%d routes=%v", lookups, g.routes)
	}
}

func TestUnifiedEntryRefreshesRecreatedDashboardAddress(t *testing.T) {
	old := entryLookupHost
	defer func() { entryLookupHost = old }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	lookups := 0
	entryLookupHost = func(context.Context, string) ([]string, error) {
		lookups++
		if lookups == 1 {
			return []string{"192.0.2.10"}, nil
		}
		cancel()
		return []string{"192.0.2.11"}, nil
	}
	i, g := newUnifiedEntryInitializer(Config{UnifiedEntryEnabled: true, DashboardURL: "http://dashboard:3000"})
	i.reconcileUnifiedEntryRoutes(ctx, time.Millisecond)
	if len(g.sources) != 2 || g.sources[1].address != "192.0.2.11" {
		t.Fatalf("expected the recreated Dashboard address to replace the old upstream, got %v", g.sources)
	}
}

func TestParseEntryURLRejectsUnsupportedScheme(t *testing.T) {
	if _, _, _, err := parseEntryURL("ftp://127.0.0.1:21"); err == nil {
		t.Fatal("expected non-http(s) scheme to be rejected")
	}
	if _, _, _, err := parseEntryURL("not-a-url"); err == nil {
		t.Fatal("expected malformed URL to be rejected")
	}
}

// The int line adds agentteams-service: /api must prefer it when configured,
// fall back to the controller when it is not, and use DNS sources for
// FQDN service names (in-cluster).
func TestUnifiedEntryAPIPrefersService(t *testing.T) {
	i, g := newUnifiedEntryInitializer(Config{
		UnifiedEntryEnabled: true,
		IsEmbedded:          true,
		ServiceURL:          "http://127.0.0.1:8092",
		ControllerURL:       "http://127.0.0.1:8090",
		DashboardURL:        "http://127.0.0.1:3000",
	})
	if err := runUnifiedEntryPass(i); err != nil {
		t.Fatalf("unified entry: %v", err)
	}
	if len(g.sources) != 3 {
		t.Fatalf("want 3 service sources (service, dashboard, root), got %v", g.sources)
	}
	api := g.sources[0]
	if api.name != unifiedAPIRoute || !api.static || api.address != "127.0.0.1" || api.port != 8092 {
		t.Fatalf("/api must prefer the service source, got %+v", api)
	}
	dash := g.sources[1]
	if dash.name != unifiedDashboardRoute || !dash.static || dash.port != 3000 {
		t.Fatalf("unexpected /dashboard source: %+v", dash)
	}
	root := g.sources[2]
	if root.name != unifiedRootRoute || !root.static || root.port != 8092 {
		t.Fatalf("unexpected / source: %+v", root)
	}
	if len(g.routes) != 3 || g.routes[0].name != unifiedAPIRoute || g.routes[0].path != "/api" || g.routes[0].service != "unified-entry-api.static" || g.routes[0].port != 8092 {
		t.Fatalf("unexpected /api route: %+v", g.routes)
	}
	if g.routes[2].name != unifiedRootRoute || g.routes[2].path != "/" || g.routes[2].service != "unified-entry-root.static" || g.routes[2].port != 8092 {
		t.Fatalf("unexpected / route: %+v", g.routes)
	}
}

func TestUnifiedEntryFallsBackToControllerWhenServiceDisabled(t *testing.T) {
	i, g := newUnifiedEntryInitializer(Config{UnifiedEntryEnabled: true, IsEmbedded: true})
	if err := runUnifiedEntryPass(i); err != nil {
		t.Fatalf("unified entry: %v", err)
	}
	if len(g.sources) != 1 || g.sources[0].name != unifiedAPIRoute || g.sources[0].port != 8090 {
		t.Fatalf("want controller fallback source, got %v", g.sources)
	}
	if len(g.routes) != 1 || g.routes[0].service != "unified-entry-api.static" || g.routes[0].path != "/api" {
		t.Fatalf("want controller fallback /api route, got %v", g.routes)
	}
}

func TestUnifiedEntryServiceFQDNUsesDNSSource(t *testing.T) {
	i, g := newUnifiedEntryInitializer(Config{
		UnifiedEntryEnabled: true,
		ServiceURL:          "http://agentteams-service.agentteams.svc:8092",
	})
	if err := runUnifiedEntryPass(i); err != nil {
		t.Fatalf("unified entry: %v", err)
	}
	if len(g.sources) != 1 || g.sources[0].static || g.sources[0].address != "agentteams-service.agentteams.svc" {
		t.Fatalf("want DNS source for FQDN service, got %v", g.sources)
	}
	if len(g.routes) != 1 || g.routes[0].service != "unified-entry-api.dns" {
		t.Fatalf("want DNS /api route, got %v", g.routes)
	}
}
