package mfgraph

import (
	"strings"
	"testing"
)

func validConfig() Config {
	return Config{
		DSN:           "root:@tcp(db:2881)/mfgraph?parseTime=true",
		DataDir:       "/data/mfgraph",
		TenantID:      DefaultTenantID,
		Socket:        "/run/agentteams/modules/mfgraph.sock",
		InternalToken: "test-internal-token",
	}
}

func TestConfigValidate(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	for _, missing := range []string{"dsn", "socket", "tenant", "token", "data"} {
		c := validConfig()
		switch missing {
		case "dsn":
			c.DSN = ""
		case "socket":
			c.Socket = ""
		case "tenant":
			c.TenantID = ""
		case "token":
			c.InternalToken = ""
		case "data":
			c.DataDir = ""
		}
		if err := c.Validate(); err == nil {
			t.Fatalf("missing %s accepted", missing)
		}
	}
	c := validConfig()
	c.Socket = "relative.sock"
	if err := c.Validate(); err == nil {
		t.Fatal("relative socket accepted")
	}
	c = validConfig()
	c.TenantID = "00000000000000000000000000"
	if err := c.Validate(); err == nil {
		t.Fatal("all-zero tenant accepted")
	}
	c = validConfig()
	c.TenantID = "01m7mt9k23wzc95eec hgdbsyh7"
	if err := c.Validate(); err == nil {
		t.Fatal("invalid tenant charset accepted")
	}
}

func TestProcessEnv(t *testing.T) {
	c := validConfig()
	c.OpsDSN = "root:@tcp(db:2881)/ops?parseTime=true"
	env := strings.Join(c.ProcessEnv(), "\n")
	for _, want := range []string{
		"MODULE_ID=mfgraph",
		"MODULE_SOCKET=" + c.Socket,
		"MODULE_INTERNAL_TOKEN=" + c.InternalToken,
		"MFGRAPH_DSN=" + c.DSN,
		"MFGRAPH_OPS_DSN=" + c.OpsDSN,
		"MFGRAPH_DATA_DIR=" + c.DataDir,
		"MFGRAPH_TENANT_ID=" + c.TenantID,
	} {
		if !strings.Contains(env, want) {
			t.Fatalf("process env misses %q:\n%s", want, env)
		}
	}
	mig := strings.Join(c.MigrationEnv(), "\n")
	if !strings.Contains(mig, "MFGRAPH_DSN="+c.DSN) || !strings.Contains(mig, "MODULE_ID=mfgraph") {
		t.Fatalf("migration env = %q", mig)
	}
	for _, forbidden := range []string{"MODULE_INTERNAL_TOKEN", "MFGRAPH_TENANT_ID", "MFGRAPH_DATA_DIR", "MODULE_SOCKET", "MFGRAPH_OPS_DSN"} {
		if strings.Contains(mig, forbidden) {
			t.Fatalf("migration env carries %s: %q", forbidden, mig)
		}
	}
}

func TestEnvFuncOnlyMfgraph(t *testing.T) {
	fn := MigrationEnvFunc(validConfig())
	if got := fn("taskforge"); got != nil {
		t.Fatalf("non-mfgraph env = %v", got)
	}
	if got := fn(ModuleID); len(got) != 2 {
		t.Fatalf("mfgraph env = %v", got)
	}
}

// TestOpsDSNCharset mirrors the module's startup rule (memo §2.2): the
// forwarder connection is fixed to utf8mb4, so another charset/collation is a
// kernel-side configuration error before the child process starts.
func TestOpsDSNCharset(t *testing.T) {
	cases := []struct {
		dsn     string
		wantErr bool
	}{
		{"root:@tcp(db:2881)/ops?parseTime=true", false},
		{"root:@tcp(db:2881)/ops?parseTime=true&charset=utf8mb4", false},
		{"root:@tcp(db:2881)/ops?charset=utf8", true},
		{"root:@tcp(db:2881)/ops?charset=utf8,utf8mb4", true},
		{"root:@tcp(db:2881)/ops?collation=utf8mb4_bin", false},
		{"root:@tcp(db:2881)/ops?collation=latin1_swedish_ci", true},
		{"root:@tcp(db:2881)/ops?character_set_client=utf8", true},
		{"root:@tcp(db:2881)/ops?collation_connection=utf8_general_ci", true},
		{"not-a-dsn", true},
	}
	for _, tc := range cases {
		err := CheckOpsDSNCharset(tc.dsn)
		if (err != nil) != tc.wantErr {
			t.Fatalf("CheckOpsDSNCharset(%q) = %v, wantErr %v", tc.dsn, err, tc.wantErr)
		}
	}
}

func TestValidTenantID(t *testing.T) {
	if !ValidTenantID(DefaultTenantID) {
		t.Fatal("default tenant rejected")
	}
	for _, bad := range []string{"", "01M7MT9K23WZC95EECHGDBSYH", "01M7MT9K23WZC95EECHGDBSYH77", "00000000000000000000000000", "01M7MT9K23WZC95EECHGDBSYI7"} {
		if ValidTenantID(bad) {
			t.Fatalf("tenant %q accepted", bad)
		}
	}
}
