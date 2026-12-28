package app

import (
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/config"
)

func TestBuildExternalAgentStoreModes(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		url     string
		token   string
		wantErr string
	}{
		{name: "default-cr", mode: ""},
		{name: "cr", mode: "cr"},
		{name: "cr-ignores-service", mode: "cr", url: "http://svc", token: "tok"},
		{name: "service", mode: "service", url: "http://svc", token: "tok"},
		{name: "service-missing-url", mode: "service", token: "tok", wantErr: "requires AGENTTEAMS_SERVICE_URL"},
		{name: "service-missing-token", mode: "service", url: "http://svc", wantErr: "AGENTTEAMS_INTERNAL_TOKEN"},
		{name: "auto-cr-without-service", mode: "auto"},
		{name: "auto-service-when-configured", mode: "auto", url: "http://svc", token: "tok"},
		{name: "bad-mode", mode: "kine", wantErr: "unsupported AGENTTEAMS_EXTERNAL_AGENT_BACKEND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{ExternalAgentBackend: tc.mode, ServiceURL: tc.url, InternalToken: tc.token}
			store, err := buildExternalAgentStore(cfg, nil, "default")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if store == nil {
				t.Fatal("nil store")
			}
		})
	}
}
