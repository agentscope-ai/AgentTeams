package app

import (
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/config"
)

func TestResourceProjectionTarget(t *testing.T) {
	cases := []struct {
		name      string
		cfg       *config.Config
		wantURL   string
		wantToken string
	}{
		{
			name:      "service URL with taskforge service token",
			cfg:       &config.Config{ServiceURL: " http://service:8080 ", InternalToken: "controller-inbound", TaskForgeURL: "http://taskforge:8099", TaskForgeToken: "service-internal"},
			wantURL:   "http://service:8080",
			wantToken: "service-internal",
		},
		{
			name:      "dedicated service fallback uses inbound token",
			cfg:       &config.Config{ServiceURL: "http://service:8080", InternalToken: "controller-inbound"},
			wantURL:   "http://service:8080",
			wantToken: "controller-inbound",
		},
		{
			name:      "taskforge fallback when service pair unset",
			cfg:       &config.Config{TaskForgeURL: "http://service:18080", TaskForgeToken: "shared"},
			wantURL:   "http://service:18080",
			wantToken: "shared",
		},
		{
			name:      "url and token resolve independently",
			cfg:       &config.Config{ServiceURL: "http://service:8080", TaskForgeToken: "shared"},
			wantURL:   "http://service:8080",
			wantToken: "shared",
		},
		{
			name:    "one-sided configuration stays disabled",
			cfg:     &config.Config{TaskForgeURL: "http://service:18080"},
			wantURL: "http://service:18080",
		},
		{
			name: "nil config",
			cfg:  nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url, token := resourceProjectionTarget(tc.cfg)
			if url != tc.wantURL || token != tc.wantToken {
				t.Fatalf("target = (%q, %q), want (%q, %q)", url, token, tc.wantURL, tc.wantToken)
			}
		})
	}
}
