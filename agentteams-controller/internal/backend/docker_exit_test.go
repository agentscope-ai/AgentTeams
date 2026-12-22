package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMonitoringDockerExit(t *testing.T) {
	for _, tc := range []struct {
		state string
		oom   bool
		want  string
	}{
		{"exited", true, "OOMKilled"}, {"exited", false, ""}, {"running", false, ""},
	} {
		t.Run(fmt.Sprint(tc.state, tc.oom), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/containers/dev/stats" {
					fmt.Fprint(w, `{"read":"2026-01-01T00:01:00Z","memory_stats":{"usage":128}}`)
					return
				}
				fmt.Fprintf(w, `{"State":{"Status":%q,"OOMKilled":%t,"ExitCode":137,"FinishedAt":"2026-01-01T00:00:00Z"},"HostConfig":{"Memory":4096}}`, tc.state, tc.oom)
			}))
			defer srv.Close()
			m, err := newTestDockerBackend(t, srv.URL).ReadContainerMetrics(context.Background(), "dev")
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(m)
			var got struct {
				LastExit *struct {
					Reason, FinishedAt string
					ExitCode           int
					MemoryLimitBytes   *int
				}
			}
			if err != nil || json.Unmarshal(data, &got) != nil {
				t.Fatal(string(data))
			}
			if tc.state == "running" {
				if got.LastExit != nil || m.SampledAt == nil {
					t.Fatal(string(data))
				}
				return
			}
			if got.LastExit == nil || got.LastExit.Reason != tc.want || got.LastExit.ExitCode != 137 || got.LastExit.MemoryLimitBytes != nil || got.LastExit.FinishedAt != "2026-01-01T00:00:00Z" {
				t.Fatal(string(data))
			}
		})
	}
}
