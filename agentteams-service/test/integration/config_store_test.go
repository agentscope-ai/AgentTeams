//go:build integration

package integration

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
	cfgmod "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/config"
)

func newConfigStore(t *testing.T) *cfgmod.Store {
	t.Helper()
	resDSN, opsDSN := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if resDSN == "" || opsDSN == "" {
		t.Skip("integration: AGENTTEAMS_TEST_RES_DSN / AGENTTEAMS_TEST_OPS_DSN not set")
	}
	ctx := context.Background()
	lg, err := klog.New("error", io.Discard)
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	cfgDSN := os.Getenv("AGENTTEAMS_TEST_CFG_DSN")
	if cfgDSN == "" {
		c, err := gomysql.ParseDSN(opsDSN)
		if err != nil {
			t.Fatalf("parse ops dsn: %v", err)
		}
		c.DBName = "cfg"
		cfgDSN = c.FormatDSN()
	}
	// Recreate + migrate the cfg schema ONCE per test binary: repeated DDL
	// is expensive on seekdb/OceanBase. Each test still starts clean via
	// the table deletes below.
	cfgSchemaOnce.Do(func() {
		res, err := db.Open(ctx, resDSN)
		if err != nil {
			cfgSchemaErr = fmt.Errorf("open res: %w", err)
			return
		}
		defer res.Close()
		if _, err := res.ExecContext(ctx, "DROP DATABASE IF EXISTS cfg"); err != nil {
			cfgSchemaErr = fmt.Errorf("drop cfg: %w", err)
			return
		}
		if _, err := res.ExecContext(ctx, "CREATE DATABASE cfg"); err != nil {
			cfgSchemaErr = fmt.Errorf("create cfg: %w", err)
			return
		}
		if err := db.MigrateAll(ctx, resDSN, opsDSN, "", cfgDSN, "it-cfg", lg); err != nil {
			cfgSchemaErr = fmt.Errorf("migrate cfg: %w", err)
		}
	})
	if cfgSchemaErr != nil {
		t.Fatalf("cfg schema setup: %v", cfgSchemaErr)
	}
	cfgDB, err := db.Open(ctx, cfgDSN)
	if err != nil {
		t.Fatalf("open cfg: %v", err)
	}
	t.Cleanup(func() { cfgDB.Close() })
	for _, tbl := range []string{"model_providers", "model_routes", "model_credentials", "model_grants", "model_tables", "mcp_servers", "module_pins", "runtime_surfaces", "runtime_defaults", "policies", "channels", "features"} {
		if _, err := cfgDB.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			t.Fatalf("clean %s: %v", tbl, err)
		}
	}
	s := cfgmod.NewStore(cfgDB)
	s.Now = func() time.Time { return time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC) }
	return s
}

func TestConfigStoreModels(t *testing.T) {
	ctx := context.Background()
	s := newConfigStore(t)

	p, err := s.UpsertProvider(ctx, cfgmod.Provider{ID: "p1", Name: "local", Kind: "openai", BaseURL: "http://x", Enabled: true})
	if err != nil || p.Version != 1 {
		t.Fatalf("provider v1 = %+v %v", p, err)
	}
	p, err = s.UpsertProvider(ctx, cfgmod.Provider{ID: "p1", Name: "local2", Kind: "openai", Enabled: false})
	if err != nil || p.Version != 2 || p.Name != "local2" || p.Enabled {
		t.Fatalf("provider v2 = %+v %v", p, err)
	}
	providers, err := s.ListProviders(ctx)
	if err != nil || len(providers) != 1 {
		t.Fatalf("providers = %+v %v", providers, err)
	}

	r, err := s.UpsertRoute(ctx, cfgmod.Route{ID: "r1", ProviderID: "p1", Model: "m1", Enabled: true})
	if err != nil || r.Version != 1 {
		t.Fatalf("route = %+v %v", r, err)
	}
	routes, err := s.ListRoutes(ctx, "p1")
	if err != nil || len(routes) != 1 {
		t.Fatalf("routes = %+v %v", routes, err)
	}

	g, err := s.UpsertGrant(ctx, cfgmod.Grant{ID: "g1", SubjectType: "team", SubjectID: "team-a", RouteID: "r1", Enabled: true})
	if err != nil || g.Version != 1 {
		t.Fatalf("grant = %+v %v", g, err)
	}
	grants, err := s.ListGrants(ctx, "team", "team-a")
	if err != nil || len(grants) != 1 {
		t.Fatalf("grants = %+v %v", grants, err)
	}
}

func TestConfigStoreIntegrations(t *testing.T) {
	ctx := context.Background()
	s := newConfigStore(t)

	m, err := s.UpsertMCPServer(ctx, cfgmod.MCPServer{ID: "m1", Name: "search", Endpoint: "http://mcp", Enabled: true})
	if err != nil || m.Version != 1 {
		t.Fatalf("mcp v1 = %+v %v", m, err)
	}
	m, err = s.UpsertMCPServer(ctx, cfgmod.MCPServer{ID: "m1", Name: "search", Endpoint: "http://mcp2", Enabled: false})
	if err != nil || m.Version != 2 || m.Endpoint != "http://mcp2" || m.Enabled {
		t.Fatalf("mcp v2 = %+v %v", m, err)
	}
	list, err := s.ListMCPServers(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("mcp list = %+v %v", list, err)
	}

	pin, err := s.UpsertModulePin(ctx, cfgmod.ModulePin{Module: "taskforge", Version: "1.0.0", Channel: "alpha", Enabled: true})
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	pin, err = s.UpsertModulePin(ctx, cfgmod.ModulePin{Module: "taskforge", Version: "1.0.1", Channel: "beta", Enabled: true})
	if err != nil || pin.Version != "1.0.1" || pin.Channel != "beta" {
		t.Fatalf("pin v2 = %+v %v", pin, err)
	}
	pins, err := s.ListModulePins(ctx)
	if err != nil || len(pins) != 1 {
		t.Fatalf("pins = %+v %v", pins, err)
	}
}

var (
	cfgSchemaOnce sync.Once
	cfgSchemaErr  error
)
