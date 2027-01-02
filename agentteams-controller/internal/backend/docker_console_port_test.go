package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func consoleCreatePayloads(t *testing.T, createCalls *int, payloads *[]dockerCreatePayload) *http.ServeMux {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /images/", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "sha256-x"})
	})
	mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body dockerCreatePayload
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode create payload: %v", err)
		}
		*payloads = append(*payloads, body)
		*createCalls++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "sha256-console-" + strconv.Itoa(*createCalls)})
	})
	return mux
}

func TestDockerConfigConsoleHostPortRange(t *testing.T) {
	cases := []struct {
		name    string
		cfg     DockerConfig
		wantMin int
		wantMax int
		wantErr string
	}{
		{name: "zero values keep legacy defaults", cfg: DockerConfig{}, wantMin: DefaultConsoleHostPortMin, wantMax: DefaultConsoleHostPortMax},
		{name: "explicit inclusive range", cfg: DockerConfig{ConsoleHostPortMin: 25000, ConsoleHostPortMax: 25010}, wantMin: 25000, wantMax: 25010},
		{name: "single port", cfg: DockerConfig{ConsoleHostPortMin: 23456, ConsoleHostPortMax: 23456}, wantMin: 23456, wantMax: 23456},
		{name: "min only uses default max", cfg: DockerConfig{ConsoleHostPortMin: 15000}, wantMin: 15000, wantMax: DefaultConsoleHostPortMax},
		{name: "max only uses default min", cfg: DockerConfig{ConsoleHostPortMax: 15000}, wantMin: DefaultConsoleHostPortMin, wantMax: 15000},
		{name: "min out of range", cfg: DockerConfig{ConsoleHostPortMin: 65536, ConsoleHostPortMax: 65536}, wantErr: "invalid console host port min"},
		{name: "max out of range", cfg: DockerConfig{ConsoleHostPortMin: 1, ConsoleHostPortMax: 70000}, wantErr: "invalid console host port max"},
		{name: "min greater than max", cfg: DockerConfig{ConsoleHostPortMin: 20001, ConsoleHostPortMax: 20000}, wantErr: "min must be <= max"},
		{name: "min only above default max", cfg: DockerConfig{ConsoleHostPortMin: 30000}, wantErr: "min must be <= max"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotMin, gotMax, err := tc.cfg.consoleHostPortRange()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("consoleHostPortRange() error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("consoleHostPortRange() error = %v", err)
			}
			if gotMin != tc.wantMin || gotMax != tc.wantMax {
				t.Fatalf("consoleHostPortRange() = %d-%d, want %d-%d", gotMin, gotMax, tc.wantMin, tc.wantMax)
			}
		})
	}
}

func TestPickAndNextConsoleHostPort(t *testing.T) {
	for i := 0; i < 200; i++ {
		port := pickConsoleHostPort(31000, 31002)
		if port < 31000 || port > 31002 {
			t.Fatalf("pickConsoleHostPort() = %d, want within 31000-31002", port)
		}
	}
	if got := pickConsoleHostPort(54321, 54321); got != 54321 {
		t.Fatalf("pickConsoleHostPort single port = %d, want 54321", got)
	}

	attempted := map[int]bool{31002: true}
	if next, ok := nextConsoleHostPort(31002, 31000, 31002, attempted); !ok || next != 31000 {
		t.Fatalf("nextConsoleHostPort upper-bound wrap = %d,%v, want 31000,true", next, ok)
	}
	attempted[31000] = true
	if next, ok := nextConsoleHostPort(31000, 31000, 31002, attempted); !ok || next != 31001 {
		t.Fatalf("nextConsoleHostPort = %d,%v, want 31001,true", next, ok)
	}
	attempted[31001] = true
	if next, ok := nextConsoleHostPort(31000, 31000, 31002, attempted); ok || next != 0 {
		t.Fatalf("nextConsoleHostPort exhausted = %d,%v, want 0,false", next, ok)
	}
}

func TestDockerConsoleHostPortUsesConfiguredRange(t *testing.T) {
	createCalls := 0
	var payloads []dockerCreatePayload
	mux := consoleCreatePayloads(t, &createCalls, &payloads)
	mux.HandleFunc("POST /containers/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)
	b.config.ConsoleHostPortMin = 23456
	b.config.ConsoleHostPortMax = 23456

	result, err := b.Create(context.Background(), CreateRequest{
		Name:  "console-worker",
		Image: "img:latest",
		Env:   map[string]string{"AGENTTEAMS_CONSOLE_PORT": "8088"},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if got, want := result.ConsoleHostPort, "23456"; got != want {
		t.Fatalf("ConsoleHostPort = %q, want %q", got, want)
	}
	if len(payloads) != 1 {
		t.Fatalf("create payloads = %d, want 1", len(payloads))
	}
	binding := payloads[0].HostConfig.PortBindings["8088/tcp"]
	if len(binding) != 1 || binding[0].HostPort != "23456" || binding[0].HostIP != "127.0.0.1" {
		t.Fatalf("console binding = %+v, want 127.0.0.1:23456", binding)
	}
}

func TestDockerConsoleHostPortDefaultRange(t *testing.T) {
	createCalls := 0
	var payloads []dockerCreatePayload
	mux := consoleCreatePayloads(t, &createCalls, &payloads)
	mux.HandleFunc("POST /containers/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	result, err := b.Create(context.Background(), CreateRequest{
		Name:  "console-worker",
		Image: "img:latest",
		Env:   map[string]string{"AGENTTEAMS_CONSOLE_PORT": "8088"},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	port, err := strconv.Atoi(result.ConsoleHostPort)
	if err != nil || port < DefaultConsoleHostPortMin || port > DefaultConsoleHostPortMax {
		t.Fatalf("ConsoleHostPort = %q, want %d..%d", result.ConsoleHostPort, DefaultConsoleHostPortMin, DefaultConsoleHostPortMax)
	}
	if len(payloads) != 1 {
		t.Fatalf("create payloads = %d, want 1", len(payloads))
	}
}

func TestDockerConsoleHostPortConflictRetriesWithinRange(t *testing.T) {
	createCalls := 0
	var payloads []dockerCreatePayload
	mux := consoleCreatePayloads(t, &createCalls, &payloads)
	startCalls := 0
	mux.HandleFunc("POST /containers/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		startCalls++
		if startCalls == 1 {
			http.Error(w, "port is already allocated", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /containers/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /volumes/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)
	b.config.ConsoleHostPortMin = 32000
	b.config.ConsoleHostPortMax = 32002

	result, err := b.Create(context.Background(), CreateRequest{
		Name:  "console-worker",
		Image: "img:latest",
		Env:   map[string]string{"AGENTTEAMS_CONSOLE_PORT": "8088"},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if len(payloads) != 2 {
		t.Fatalf("create payloads = %d, want 2 (initial + retry)", len(payloads))
	}
	first := payloads[0].HostConfig.PortBindings["8088/tcp"][0].HostPort
	second := payloads[1].HostConfig.PortBindings["8088/tcp"][0].HostPort
	for _, port := range []string{first, second, result.ConsoleHostPort} {
		n, err := strconv.Atoi(port)
		if err != nil || n < 32000 || n > 32002 {
			t.Fatalf("console host port %q is outside 32000-32002", port)
		}
	}
	if first == second {
		t.Fatalf("retry reused port %q instead of picking a different port in range", first)
	}
	if result.ConsoleHostPort != second {
		t.Fatalf("result ConsoleHostPort = %q, want retry port %q", result.ConsoleHostPort, second)
	}
}

func TestDockerConsoleHostPortRangeExhausted(t *testing.T) {
	createCalls := 0
	var payloads []dockerCreatePayload
	mux := consoleCreatePayloads(t, &createCalls, &payloads)
	mux.HandleFunc("POST /containers/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "port is already allocated", http.StatusInternalServerError)
	})
	mux.HandleFunc("DELETE /containers/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /volumes/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)
	b.config.ConsoleHostPortMin = 33000
	b.config.ConsoleHostPortMax = 33000

	_, err := b.Create(context.Background(), CreateRequest{
		Name:  "console-worker",
		Image: "img:latest",
		Env:   map[string]string{"AGENTTEAMS_CONSOLE_PORT": "8088"},
	})
	if err == nil {
		t.Fatal("Create succeeded with a single-port range in conflict")
	}
	if !strings.Contains(err.Error(), "exhausted") || !strings.Contains(err.Error(), "33000-33000") {
		t.Fatalf("error = %v, want clear range-exhausted message", err)
	}
	if len(payloads) != 1 {
		t.Fatalf("create payloads = %d, want 1 before exhaustion", len(payloads))
	}
}

func TestDockerConsoleHostPortInvalidRangeFailsCreate(t *testing.T) {
	createCalls := 0
	var payloads []dockerCreatePayload
	mux := consoleCreatePayloads(t, &createCalls, &payloads)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)
	b.config.ConsoleHostPortMin = 40000
	b.config.ConsoleHostPortMax = 30000

	_, err := b.Create(context.Background(), CreateRequest{
		Name:  "console-worker",
		Image: "img:latest",
		Env:   map[string]string{"AGENTTEAMS_CONSOLE_PORT": "8088"},
	})
	if err == nil || !strings.Contains(err.Error(), "invalid console host port range") {
		t.Fatalf("error = %v, want invalid console host port range", err)
	}
	if len(payloads) != 0 {
		t.Fatalf("create payloads = %d, want 0 for invalid range", len(payloads))
	}
}
