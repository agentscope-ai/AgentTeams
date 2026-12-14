package config

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

var cfgTestNow = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

func newMockCfgStore(t *testing.T) (*Store, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &Store{DB: db, Now: func() time.Time { return cfgTestNow }}, mock
}

func checkNoResidue(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// ---- provider ----

const providerUpsertSQL = "INSERT INTO model_providers (provider_id, name, kind, base_url, api_style, enabled, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?) ON DUPLICATE KEY UPDATE name = VALUES(name), kind = VALUES(kind), base_url = VALUES(base_url), api_style = VALUES(api_style), enabled = VALUES(enabled), version = version + 1, updated_at = VALUES(updated_at)"
const providerGetSQL = "SELECT provider_id, name, kind, COALESCE(base_url, ''), api_style, enabled, version, updated_at FROM model_providers WHERE provider_id = ?"
const providerListSQL = "SELECT provider_id, name, kind, COALESCE(base_url, ''), api_style, enabled, version, updated_at FROM model_providers ORDER BY name"

func providerRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"provider_id", "name", "kind", "base_url", "api_style", "enabled", "version", "updated_at"}).
		AddRow("p1", "P1", "openai", "http://a", "openai", 1, 3, cfgTestNow).
		AddRow("p2", "P2", "anthropic", "", "anthropic", 0, 1, cfgTestNow)
}

func TestProviderValidation(t *testing.T) {
	store, _ := newMockCfgStore(t)
	ctx := context.Background()
	for _, p := range []Provider{{Name: "n", Kind: "k"}, {ID: "id", Kind: "k"}, {ID: "id", Name: "n"}, {}} {
		if _, err := store.UpsertProvider(ctx, p); err == nil {
			t.Fatalf("upsert %v: want validation error, got nil", p)
		}
	}
}

func TestUpsertProviderDefaultsAndRoundTrip(t *testing.T) {
	store, mock := newMockCfgStore(t)
	ctx := context.Background()
	// APIStyle "" -> "openai"; BaseURL "" -> nil column; Enabled -> 1.
	mock.ExpectExec(regexp.QuoteMeta(providerUpsertSQL)).
		WithArgs("p1", "P1", "openai", nil, "openai", 1, cfgTestNow, cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(providerGetSQL)).
		WithArgs("p1").
		WillReturnRows(sqlmock.NewRows([]string{"provider_id", "name", "kind", "base_url", "api_style", "enabled", "version", "updated_at"}).
			AddRow("p1", "P1", "openai", "http://a", "openai", 1, 3, cfgTestNow))
	got, err := store.UpsertProvider(ctx, Provider{ID: "p1", Name: "P1", Kind: "openai", Enabled: true})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if got.Version != 3 || !got.Enabled || got.BaseURL != "http://a" || got.UpdatedAt != cfgTestNow {
		t.Fatalf("round trip: %+v", got)
	}
	checkNoResidue(t, mock)
}

func TestUpsertProviderExecError(t *testing.T) {
	store, mock := newMockCfgStore(t)
	mock.ExpectExec(regexp.QuoteMeta(providerUpsertSQL)).WillReturnError(errors.New("boom"))
	if _, err := store.UpsertProvider(context.Background(), Provider{ID: "p1", Name: "P1", Kind: "k"}); err == nil {
		t.Fatal("want exec error, got nil")
	}
	checkNoResidue(t, mock)
}

func TestGetProviderNoRows(t *testing.T) {
	store, mock := newMockCfgStore(t)
	mock.ExpectQuery(regexp.QuoteMeta(providerGetSQL)).WithArgs("nope").WillReturnError(sql.ErrNoRows)
	if _, err := store.GetProvider(context.Background(), "nope"); err == nil {
		t.Fatal("want error for missing provider")
	}
	checkNoResidue(t, mock)
}

func TestListProviders(t *testing.T) {
	store, mock := newMockCfgStore(t)
	mock.ExpectQuery(regexp.QuoteMeta(providerListSQL)).WillReturnRows(providerRows())
	list, err := store.ListProviders(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 || list[0].ID != "p1" || !list[0].Enabled || list[1].ID != "p2" || list[1].Enabled {
		t.Fatalf("list: %+v", list)
	}
	checkNoResidue(t, mock)
}

// ---- route ----

const routeUpsertSQL = "INSERT INTO model_routes (route_id, provider_id, model, alias, priority, enabled, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?) ON DUPLICATE KEY UPDATE provider_id = VALUES(provider_id), model = VALUES(model), alias = VALUES(alias), priority = VALUES(priority), enabled = VALUES(enabled), version = version + 1, updated_at = VALUES(updated_at)"
const routeGetSQL = "SELECT route_id, provider_id, model, COALESCE(alias, ''), priority, enabled, version FROM model_routes WHERE route_id = ?"
const routeListAllSQL = "SELECT route_id, provider_id, model, COALESCE(alias, ''), priority, enabled, version FROM model_routes ORDER BY priority, route_id"
const routeListProviderSQL = "SELECT route_id, provider_id, model, COALESCE(alias, ''), priority, enabled, version FROM model_routes WHERE provider_id = ? ORDER BY priority, route_id"

func routeRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"route_id", "provider_id", "model", "alias", "priority", "enabled", "version"}).
		AddRow("r1", "p1", "qwen-max", "", 100, 1, 2)
}

func TestRouteValidation(t *testing.T) {
	store, _ := newMockCfgStore(t)
	for _, r := range []Route{{ProviderID: "p", Model: "m"}, {ID: "r", Model: "m"}, {ID: "r", ProviderID: "p"}, {}} {
		if _, err := store.UpsertRoute(context.Background(), r); err == nil {
			t.Fatalf("upsert %v: want validation error", r)
		}
	}
}

func TestUpsertRouteDefaultsAndRoundTrip(t *testing.T) {
	store, mock := newMockCfgStore(t)
	ctx := context.Background()
	// Priority 0 -> 100; Alias "" -> nil.
	mock.ExpectExec(regexp.QuoteMeta(routeUpsertSQL)).
		WithArgs("r1", "p1", "qwen-max", nil, 100, 0, cfgTestNow, cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(routeGetSQL)).
		WithArgs("r1").
		WillReturnRows(sqlmock.NewRows([]string{"route_id", "provider_id", "model", "alias", "priority", "enabled", "version"}).
			AddRow("r1", "p1", "qwen-max", "", 100, 0, 2))
	got, err := store.UpsertRoute(ctx, Route{ID: "r1", ProviderID: "p1", Model: "qwen-max"})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if got.Priority != 100 || got.Version != 2 || got.Enabled {
		t.Fatalf("round trip: %+v", got)
	}
	checkNoResidue(t, mock)
}

func TestListRoutesFilter(t *testing.T) {
	store, mock := newMockCfgStore(t)
	mock.ExpectQuery(regexp.QuoteMeta(routeListProviderSQL)).WithArgs("p1").WillReturnRows(routeRows())
	if list, err := store.ListRoutes(context.Background(), "p1"); err != nil || len(list) != 1 || list[0].ID != "r1" {
		t.Fatalf("filtered: %v %+v", err, list)
	}
	mock.ExpectQuery(regexp.QuoteMeta(routeListAllSQL)).WillReturnRows(routeRows())
	if list, err := store.ListRoutes(context.Background(), ""); err != nil || len(list) != 1 {
		t.Fatalf("unfiltered: %v %+v", err, list)
	}
	checkNoResidue(t, mock)
}

// ---- grant ----

const grantUpsertSQL = "INSERT INTO model_grants (grant_id, subject_type, subject_id, route_id, enabled, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 1, ?, ?) ON DUPLICATE KEY UPDATE subject_type = VALUES(subject_type), subject_id = VALUES(subject_id), route_id = VALUES(route_id), enabled = VALUES(enabled), version = version + 1, updated_at = VALUES(updated_at)"
const grantGetSQL = "SELECT grant_id, subject_type, subject_id, route_id, enabled, version FROM model_grants WHERE grant_id = ?"
const grantListBaseSQL = "SELECT grant_id, subject_type, subject_id, route_id, enabled, version FROM model_grants WHERE 1=1 ORDER BY grant_id"
const grantListTypeSQL = "SELECT grant_id, subject_type, subject_id, route_id, enabled, version FROM model_grants WHERE 1=1 AND subject_type = ? ORDER BY grant_id"
const grantListIDSQL = "SELECT grant_id, subject_type, subject_id, route_id, enabled, version FROM model_grants WHERE 1=1 AND subject_id = ? ORDER BY grant_id"
const grantListBothSQL = "SELECT grant_id, subject_type, subject_id, route_id, enabled, version FROM model_grants WHERE 1=1 AND subject_type = ? AND subject_id = ? ORDER BY grant_id"

func grantRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"grant_id", "subject_type", "subject_id", "route_id", "enabled", "version"}).
		AddRow("g1", "worker", "w1", "r1", 1, 1)
}

func TestGrantValidation(t *testing.T) {
	store, _ := newMockCfgStore(t)
	for _, g := range []Grant{{SubjectType: "w", SubjectID: "s", RouteID: "r"}, {ID: "g", SubjectID: "s", RouteID: "r"}, {ID: "g", SubjectType: "w", RouteID: "r"}, {ID: "g", SubjectType: "w", SubjectID: "s"}, {}} {
		if _, err := store.UpsertGrant(context.Background(), g); err == nil {
			t.Fatalf("upsert %v: want validation error", g)
		}
	}
}

func TestUpsertGrantRoundTrip(t *testing.T) {
	store, mock := newMockCfgStore(t)
	ctx := context.Background()
	mock.ExpectExec(regexp.QuoteMeta(grantUpsertSQL)).
		WithArgs("g1", "worker", "w1", "r1", 1, cfgTestNow, cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(grantGetSQL)).
		WithArgs("g1").
		WillReturnRows(sqlmock.NewRows([]string{"grant_id", "subject_type", "subject_id", "route_id", "enabled", "version"}).
			AddRow("g1", "worker", "w1", "r1", 1, 1))
	got, err := store.UpsertGrant(ctx, Grant{ID: "g1", SubjectType: "worker", SubjectID: "w1", RouteID: "r1", Enabled: true})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if got.ID != "g1" || !got.Enabled {
		t.Fatalf("round trip: %+v", got)
	}
	checkNoResidue(t, mock)
}

func TestListGrantsFilters(t *testing.T) {
	store, mock := newMockCfgStore(t)
	mock.ExpectQuery(regexp.QuoteMeta(grantListBaseSQL)).WillReturnRows(grantRows())
	mock.ExpectQuery(regexp.QuoteMeta(grantListTypeSQL)).WithArgs("worker").WillReturnRows(grantRows())
	mock.ExpectQuery(regexp.QuoteMeta(grantListIDSQL)).WithArgs("w1").WillReturnRows(grantRows())
	mock.ExpectQuery(regexp.QuoteMeta(grantListBothSQL)).WithArgs("worker", "w1").WillReturnRows(grantRows())
	for _, f := range [][2]string{{"", ""}, {"worker", ""}, {"", "w1"}, {"worker", "w1"}} {
		list, err := store.ListGrants(context.Background(), f[0], f[1])
		if err != nil || len(list) != 1 {
			t.Fatalf("filters %v: %v %+v", f, err, list)
		}
	}
	checkNoResidue(t, mock)
}

// ---- mcp server ----

const mcpUpsertSQL = "INSERT INTO mcp_servers (server_id, name, endpoint, transport, enabled, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 1, ?, ?) ON DUPLICATE KEY UPDATE name = VALUES(name), endpoint = VALUES(endpoint), transport = VALUES(transport), enabled = VALUES(enabled), version = version + 1, updated_at = VALUES(updated_at)"
const mcpGetSQL = "SELECT server_id, name, endpoint, transport, enabled, version FROM mcp_servers WHERE server_id = ?"
const mcpListSQL = "SELECT server_id, name, endpoint, transport, enabled, version FROM mcp_servers ORDER BY name"

func TestMCPServerValidationAndDefaults(t *testing.T) {
	store, mock := newMockCfgStore(t)
	ctx := context.Background()
	for _, m := range []MCPServer{{Name: "n", Endpoint: "e"}, {ID: "s", Endpoint: "e"}, {ID: "s", Name: "n"}, {}} {
		if _, err := store.UpsertMCPServer(ctx, m); err == nil {
			t.Fatalf("upsert %v: want validation error", m)
		}
	}
	// Transport "" -> "http".
	mock.ExpectExec(regexp.QuoteMeta(mcpUpsertSQL)).
		WithArgs("s1", "S1", "http://e", "http", 1, cfgTestNow, cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(mcpGetSQL)).
		WithArgs("s1").
		WillReturnRows(sqlmock.NewRows([]string{"server_id", "name", "endpoint", "transport", "enabled", "version"}).
			AddRow("s1", "S1", "http://e", "http", 1, 1))
	got, err := store.UpsertMCPServer(ctx, MCPServer{ID: "s1", Name: "S1", Endpoint: "http://e", Enabled: true})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if got.Transport != "http" {
		t.Fatalf("transport default: %+v", got)
	}
	mock.ExpectQuery(regexp.QuoteMeta(mcpListSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"server_id", "name", "endpoint", "transport", "enabled", "version"}).
			AddRow("s1", "S1", "http://e", "http", 1, 1))
	list, err := store.ListMCPServers(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %+v", err, list)
	}
	checkNoResidue(t, mock)
}

// ---- module pin ----

const pinUpsertSQL = "INSERT INTO module_pins (module, version, channel, enabled, updated_at) VALUES (?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE version = VALUES(version), channel = VALUES(channel), enabled = VALUES(enabled), updated_at = VALUES(updated_at)"
const pinListSQL = "SELECT module, version, channel, enabled FROM module_pins ORDER BY module"

func TestModulePinValidationAndDefaults(t *testing.T) {
	store, mock := newMockCfgStore(t)
	ctx := context.Background()
	if _, err := store.UpsertModulePin(ctx, ModulePin{Version: "1.0"}); err == nil {
		t.Fatal("missing module: want validation error")
	}
	if _, err := store.UpsertModulePin(ctx, ModulePin{Module: "mf"}); err == nil {
		t.Fatal("missing version: want validation error")
	}
	// Channel "" -> "stable"; no read-back query.
	mock.ExpectExec(regexp.QuoteMeta(pinUpsertSQL)).
		WithArgs("mf", "1.0", "stable", 1, cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	got, err := store.UpsertModulePin(ctx, ModulePin{Module: "mf", Version: "1.0", Enabled: true})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if got.Channel != "stable" {
		t.Fatalf("channel default: %+v", got)
	}
	mock.ExpectQuery(regexp.QuoteMeta(pinListSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"module", "version", "channel", "enabled"}).
			AddRow("mf", "1.0", "stable", 1))
	list, err := store.ListModulePins(ctx)
	if err != nil || len(list) != 1 || list[0].Channel != "stable" {
		t.Fatalf("list: %v %+v", err, list)
	}
	checkNoResidue(t, mock)
}

// ---- runtime surface ----

const surfaceUpsertSQL = "INSERT INTO runtime_surfaces (runtime, name, definition_json, version, updated_at) VALUES (?, ?, ?, 1, ?) ON DUPLICATE KEY UPDATE definition_json = VALUES(definition_json), version = version + 1, updated_at = VALUES(updated_at)"
const surfaceGetSQL = "SELECT runtime, name, definition_json, version FROM runtime_surfaces WHERE runtime = ? AND name = ?"
const surfaceListAllSQL = "SELECT runtime, name, definition_json, version FROM runtime_surfaces ORDER BY runtime, name"
const surfaceListRuntimeSQL = "SELECT runtime, name, definition_json, version FROM runtime_surfaces WHERE runtime = ? ORDER BY runtime, name"

func TestRuntimeSurfaceValidationAndRoundTrip(t *testing.T) {
	store, mock := newMockCfgStore(t)
	ctx := context.Background()
	if _, err := store.UpsertRuntimeSurface(ctx, "", "n", []byte("{}")); err == nil {
		t.Fatal("missing runtime: want error")
	}
	if _, err := store.UpsertRuntimeSurface(ctx, "rt", "", []byte("{}")); err == nil {
		t.Fatal("missing name: want error")
	}
	if _, err := store.UpsertRuntimeSurface(ctx, "rt", "n", nil); err == nil {
		t.Fatal("missing definition: want error")
	}
	mock.ExpectExec(regexp.QuoteMeta(surfaceUpsertSQL)).
		WithArgs("rt", "n", []byte("{\"a\":1}"), cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(surfaceGetSQL)).
		WithArgs("rt", "n").
		WillReturnRows(sqlmock.NewRows([]string{"runtime", "name", "definition_json", "version"}).
			AddRow("rt", "n", []byte("{\"a\":1}"), 2))
	got, err := store.UpsertRuntimeSurface(ctx, "rt", "n", []byte("{\"a\":1}"))
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if string(got.Definition) != "{\"a\":1}" || got.Version != 2 {
		t.Fatalf("round trip: %+v", got)
	}
	checkNoResidue(t, mock)
}

func TestGetRuntimeSurfaceNotFound(t *testing.T) {
	store, mock := newMockCfgStore(t)
	mock.ExpectQuery(regexp.QuoteMeta(surfaceGetSQL)).WithArgs("rt", "n").WillReturnError(sql.ErrNoRows)
	if _, err := store.GetRuntimeSurface(context.Background(), "rt", "n"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	checkNoResidue(t, mock)
}

func TestListRuntimeSurfacesFilter(t *testing.T) {
	store, mock := newMockCfgStore(t)
	rows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"runtime", "name", "definition_json", "version"}).
			AddRow("rt", "n", []byte("{}"), 1)
	}
	mock.ExpectQuery(regexp.QuoteMeta(surfaceListAllSQL)).WillReturnRows(rows())
	mock.ExpectQuery(regexp.QuoteMeta(surfaceListRuntimeSQL)).WithArgs("rt").WillReturnRows(rows())
	for _, rt := range []string{"", "rt"} {
		list, err := store.ListRuntimeSurfaces(context.Background(), rt)
		if err != nil || len(list) != 1 {
			t.Fatalf("filter %q: %v %+v", rt, err, list)
		}
	}
	checkNoResidue(t, mock)
}

// ---- runtime default ----

const defaultUpsertSQL = "INSERT INTO runtime_defaults (name, value_json, version, updated_at) VALUES (?, ?, 1, ?) ON DUPLICATE KEY UPDATE value_json = VALUES(value_json), version = version + 1, updated_at = VALUES(updated_at)"
const defaultGetSQL = "SELECT name, value_json, version FROM runtime_defaults WHERE name = ?"
const defaultListSQL = "SELECT name, value_json, version FROM runtime_defaults ORDER BY name"

func TestRuntimeDefaultValidationAndRoundTrip(t *testing.T) {
	store, mock := newMockCfgStore(t)
	ctx := context.Background()
	if _, err := store.UpsertRuntimeDefault(ctx, "", []byte("1")); err == nil {
		t.Fatal("missing name: want error")
	}
	if _, err := store.UpsertRuntimeDefault(ctx, "n", nil); err == nil {
		t.Fatal("missing value: want error")
	}
	mock.ExpectExec(regexp.QuoteMeta(defaultUpsertSQL)).
		WithArgs("n", []byte("7"), cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(defaultGetSQL)).
		WithArgs("n").
		WillReturnRows(sqlmock.NewRows([]string{"name", "value_json", "version"}).
			AddRow("n", []byte("7"), 1))
	got, err := store.UpsertRuntimeDefault(ctx, "n", []byte("7"))
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if string(got.Value) != "7" {
		t.Fatalf("round trip: %+v", got)
	}
	mock.ExpectQuery(regexp.QuoteMeta(defaultListSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"name", "value_json", "version"}).AddRow("n", []byte("7"), 1))
	if list, err := store.ListRuntimeDefaults(ctx); err != nil || len(list) != 1 {
		t.Fatalf("list: %v %+v", err, list)
	}
	checkNoResidue(t, mock)
}

// ---- policy ----

const policyUpsertSQL = "INSERT INTO policies (policy_id, kind, scope, definition_json, version, updated_at) VALUES (?, ?, ?, ?, 1, ?) ON DUPLICATE KEY UPDATE kind = VALUES(kind), scope = VALUES(scope), definition_json = VALUES(definition_json), version = version + 1, updated_at = VALUES(updated_at)"
const policyGetSQL = "SELECT policy_id, kind, scope, definition_json, version FROM policies WHERE policy_id = ?"
const policyListBaseSQL = "SELECT policy_id, kind, scope, definition_json, version FROM policies WHERE 1=1 ORDER BY policy_id"
const policyListKindSQL = "SELECT policy_id, kind, scope, definition_json, version FROM policies WHERE 1=1 AND kind = ? ORDER BY policy_id"
const policyListScopeSQL = "SELECT policy_id, kind, scope, definition_json, version FROM policies WHERE 1=1 AND scope = ? ORDER BY policy_id"
const policyListBothSQL = "SELECT policy_id, kind, scope, definition_json, version FROM policies WHERE 1=1 AND kind = ? AND scope = ? ORDER BY policy_id"

func policyRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"policy_id", "kind", "scope", "definition_json", "version"}).
		AddRow("pol1", "quota", "team", []byte("{}"), 1)
}

func TestPolicyValidationAndRoundTrip(t *testing.T) {
	store, mock := newMockCfgStore(t)
	ctx := context.Background()
	if _, err := store.UpsertPolicy(ctx, "", "k", "s", []byte("{}")); err == nil {
		t.Fatal("missing id: want error")
	}
	if _, err := store.UpsertPolicy(ctx, "id", "", "s", []byte("{}")); err == nil {
		t.Fatal("missing kind: want error")
	}
	if _, err := store.UpsertPolicy(ctx, "id", "k", "s", nil); err == nil {
		t.Fatal("missing definition: want error")
	}
	mock.ExpectExec(regexp.QuoteMeta(policyUpsertSQL)).
		WithArgs("pol1", "quota", "team", []byte("{}"), cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(policyGetSQL)).
		WithArgs("pol1").
		WillReturnRows(sqlmock.NewRows([]string{"policy_id", "kind", "scope", "definition_json", "version"}).
			AddRow("pol1", "quota", "team", []byte("{}"), 1))
	got, err := store.UpsertPolicy(ctx, "pol1", "quota", "team", []byte("{}"))
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if got.Kind != "quota" || got.Scope != "team" {
		t.Fatalf("round trip: %+v", got)
	}
	mock.ExpectQuery(regexp.QuoteMeta(policyListBaseSQL)).WillReturnRows(policyRows())
	mock.ExpectQuery(regexp.QuoteMeta(policyListKindSQL)).WithArgs("quota").WillReturnRows(policyRows())
	mock.ExpectQuery(regexp.QuoteMeta(policyListScopeSQL)).WithArgs("team").WillReturnRows(policyRows())
	mock.ExpectQuery(regexp.QuoteMeta(policyListBothSQL)).WithArgs("quota", "team").WillReturnRows(policyRows())
	for _, f := range [][2]string{{"", ""}, {"quota", ""}, {"", "team"}, {"quota", "team"}} {
		if list, err := store.ListPolicies(ctx, f[0], f[1]); err != nil || len(list) != 1 {
			t.Fatalf("filters %v: %v %+v", f, err, list)
		}
	}
	checkNoResidue(t, mock)
}

// ---- channel ----

const channelUpsertSQL = "INSERT INTO channels (channel_id, kind, name, definition_json, enabled, version, updated_at) VALUES (?, ?, ?, ?, ?, 1, ?) ON DUPLICATE KEY UPDATE kind = VALUES(kind), name = VALUES(name), definition_json = VALUES(definition_json), enabled = VALUES(enabled), version = version + 1, updated_at = VALUES(updated_at)"
const channelGetSQL = "SELECT channel_id, kind, name, definition_json, enabled, version FROM channels WHERE channel_id = ?"
const channelListBaseSQL = "SELECT channel_id, kind, name, definition_json, enabled, version FROM channels ORDER BY kind, name"
const channelListKindSQL = "SELECT channel_id, kind, name, definition_json, enabled, version FROM channels WHERE kind = ? ORDER BY kind, name"

func channelRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"channel_id", "kind", "name", "definition_json", "enabled", "version"}).
		AddRow("c1", "im", "Im", []byte("{}"), 1, 1)
}

func TestChannelValidationAndRoundTrip(t *testing.T) {
	store, mock := newMockCfgStore(t)
	ctx := context.Background()
	if _, err := store.UpsertChannel(ctx, "", "k", "n", []byte("{}"), true); err == nil {
		t.Fatal("missing id: want error")
	}
	if _, err := store.UpsertChannel(ctx, "c", "", "n", []byte("{}"), true); err == nil {
		t.Fatal("missing kind: want error")
	}
	if _, err := store.UpsertChannel(ctx, "c", "k", "", []byte("{}"), true); err == nil {
		t.Fatal("missing name: want error")
	}
	if _, err := store.UpsertChannel(ctx, "c", "k", "n", nil, true); err == nil {
		t.Fatal("missing definition: want error")
	}
	mock.ExpectExec(regexp.QuoteMeta(channelUpsertSQL)).
		WithArgs("c1", "im", "Im", []byte("{}"), 1, cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(channelGetSQL)).
		WithArgs("c1").
		WillReturnRows(sqlmock.NewRows([]string{"channel_id", "kind", "name", "definition_json", "enabled", "version"}).
			AddRow("c1", "im", "Im", []byte("{}"), 1, 1))
	got, err := store.UpsertChannel(ctx, "c1", "im", "Im", []byte("{}"), true)
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if !got.Enabled {
		t.Fatalf("round trip: %+v", got)
	}
	mock.ExpectQuery(regexp.QuoteMeta(channelListBaseSQL)).WillReturnRows(channelRows())
	mock.ExpectQuery(regexp.QuoteMeta(channelListKindSQL)).WithArgs("im").WillReturnRows(channelRows())
	if list, err := store.ListChannels(ctx, ""); err != nil || len(list) != 1 {
		t.Fatalf("unfiltered: %v %+v", err, list)
	}
	if list, err := store.ListChannels(ctx, "im"); err != nil || len(list) != 1 {
		t.Fatalf("filtered: %v %+v", err, list)
	}
	checkNoResidue(t, mock)
}

// ---- feature ----

const featureUpsertSQL = "INSERT INTO features (name, enabled, value_json, version, updated_at) VALUES (?, ?, ?, 1, ?) ON DUPLICATE KEY UPDATE enabled = VALUES(enabled), value_json = VALUES(value_json), version = version + 1, updated_at = VALUES(updated_at)"
const featureGetSQL = "SELECT name, enabled, value_json, version FROM features WHERE name = ?"
const featureListSQL = "SELECT name, enabled, value_json, version FROM features ORDER BY name"

func TestFeatureNameRequired(t *testing.T) {
	store, _ := newMockCfgStore(t)
	if _, err := store.UpsertFeature(context.Background(), "", true, nil, false); err == nil {
		t.Fatal("missing name: want error")
	}
}

func TestUpsertFeatureWithValueAndNil(t *testing.T) {
	store, mock := newMockCfgStore(t)
	ctx := context.Background()
	// hasValue=true stores the raw string; hasValue=false stores NULL.
	mock.ExpectExec(regexp.QuoteMeta(featureUpsertSQL)).
		WithArgs("f1", 1, string("{\"on\":true}"), cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(featureGetSQL)).
		WithArgs("f1").
		WillReturnRows(sqlmock.NewRows([]string{"name", "enabled", "value_json", "version"}).
			AddRow("f1", 1, []byte("{\"on\":true}"), 1))
	got, err := store.UpsertFeature(ctx, "f1", true, []byte("{\"on\":true}"), true)
	if err != nil {
		t.Fatalf("upsert with value: %v", err)
	}
	if !got.Enabled || string(got.Value) != "{\"on\":true}" {
		t.Fatalf("round trip: %+v", got)
	}
	mock.ExpectExec(regexp.QuoteMeta(featureUpsertSQL)).
		WithArgs("f2", 0, nil, cfgTestNow).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta(featureGetSQL)).
		WithArgs("f2").
		WillReturnRows(sqlmock.NewRows([]string{"name", "enabled", "value_json", "version"}).
			AddRow("f2", 0, nil, 1))
	got2, err := store.UpsertFeature(ctx, "f2", false, nil, false)
	if err != nil {
		t.Fatalf("upsert without value: %v", err)
	}
	if got2.Enabled || got2.Value != nil {
		t.Fatalf("nil value round trip: %+v", got2)
	}
	mock.ExpectQuery(regexp.QuoteMeta(featureListSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"name", "enabled", "value_json", "version"}).
			AddRow("f1", 1, []byte("1"), 1).AddRow("f2", 0, nil, 1))
	list, err := store.ListFeatures(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v %+v", err, list)
	}
	checkNoResidue(t, mock)
}
