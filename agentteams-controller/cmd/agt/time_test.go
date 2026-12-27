package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTimeZoneConversion(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/chat/timezone" || r.URL.Query().Get("sender") != "@a:s" || r.URL.Query().Get("room") != "!r:s" {
			t.Errorf("unexpected URL %s", r.URL)
		}
		w.Write([]byte(`{"effectiveTimezone":"Asia/Shanghai"}`))
	}))
	defer s.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", s.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "agent")
	run := func(args ...string) string {
		cmd := timeCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	got := run("--room", "!r:s", "--sender", "@a:s", "2026-12-25T09:22:50Z", "2026-12-25T17:00:00Z")
	if !strings.Contains(got, "2026-12-25T17:22:50+08:00") || !strings.Contains(got, "2026-12-26T01:00:00+08:00") {
		t.Fatal(got)
	}
	got = run("--zone", "America/New_York", "2026-03-08T06:59:59Z", "2026-03-08T07:00:00Z")
	if !strings.Contains(got, "01:59:59-05:00") || !strings.Contains(got, "03:00:00-04:00") {
		t.Fatal(got)
	}
}
