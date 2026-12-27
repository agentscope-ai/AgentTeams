package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMATService is the minimal controller->service internal read face used to
// pin the request contract (path, shared internal token, replay-window
// headers) and the response decoding/failure mapping.
type fakeMATService struct {
	mu      sync.Mutex
	paths   []string
	headers []http.Header
	status  int
	body    string
}

func (f *fakeMATService) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.EscapedPath())
		f.headers = append(f.headers, r.Header.Clone())
		status, body := f.status, f.body
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
}

func TestServiceModelAccessTableLookupContract(t *testing.T) {
	f := &fakeMATService{body: `{"name":"shared","main":{"entries":[{"provider":"openai","model":"gpt-x"}],"inherit":true},"spawn":{"entries":[{"provider":"openai","model":"gpt-s"}]},"codingCli":[{"cli":"qwen-code","entries":[{"provider":"openai","model":"gpt-cli"}]}]}`}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	lookup := NewServiceModelAccessTableLookup(srv.URL, "internal-token")
	spec, err := lookup.GetModelAccessTableSpec(context.Background(), "shared")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if spec.Main == nil || len(spec.Main.Entries) != 1 || spec.Main.Entries[0].Model != "gpt-x" {
		t.Fatalf("main = %+v", spec.Main)
	}
	if spec.Main.Inherit == nil || !*spec.Main.Inherit {
		t.Fatalf("main.inherit not decoded: %+v", spec.Main)
	}
	if spec.Spawn == nil || len(spec.Spawn.Entries) != 1 || spec.Spawn.Entries[0].Model != "gpt-s" {
		t.Fatalf("spawn = %+v", spec.Spawn)
	}
	if len(spec.CodingCli) != 1 || spec.CodingCli[0].CLI != "qwen-code" {
		t.Fatalf("codingCli = %+v", spec.CodingCli)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paths) != 1 || f.paths[0] != "/internal/v1/model-access-tables/shared" {
		t.Fatalf("paths = %v", f.paths)
	}
	h := f.headers[0]
	if h.Get("Authorization") != "Bearer internal-token" {
		t.Fatalf("Authorization = %q", h.Get("Authorization"))
	}
	if h.Get("X-AT-Request-Id") == "" {
		t.Fatal("X-AT-Request-Id missing")
	}
	ts, err := time.Parse(time.RFC3339, h.Get("X-AT-Timestamp"))
	if err != nil {
		t.Fatalf("X-AT-Timestamp = %q: %v", h.Get("X-AT-Timestamp"), err)
	}
	if d := time.Since(ts); d < -2*time.Minute || d > 2*time.Minute {
		t.Fatalf("timestamp outside replay window: %v", d)
	}
}

func TestServiceModelAccessTableLookupErrors(t *testing.T) {
	t.Run("404 is ErrModelAccessTableNotFound", func(t *testing.T) {
		f := &fakeMATService{status: http.StatusNotFound, body: `{"code":"not_found"}`}
		srv := httptest.NewServer(f.handler())
		defer srv.Close()
		_, err := NewServiceModelAccessTableLookup(srv.URL, "tok").GetModelAccessTableSpec(context.Background(), "gone")
		if !errors.Is(err, ErrModelAccessTableNotFound) {
			t.Fatalf("err = %v, want ErrModelAccessTableNotFound", err)
		}
	})

	t.Run("5xx is a backend error, not not-found", func(t *testing.T) {
		f := &fakeMATService{status: http.StatusInternalServerError, body: `{"code":"internal"}`}
		srv := httptest.NewServer(f.handler())
		defer srv.Close()
		_, err := NewServiceModelAccessTableLookup(srv.URL, "tok").GetModelAccessTableSpec(context.Background(), "shared")
		if err == nil || errors.Is(err, ErrModelAccessTableNotFound) {
			t.Fatalf("err = %v, want a non-not-found error", err)
		}
	})

	t.Run("malformed 200 payload is an error", func(t *testing.T) {
		f := &fakeMATService{body: `{not-json`}
		srv := httptest.NewServer(f.handler())
		defer srv.Close()
		if _, err := NewServiceModelAccessTableLookup(srv.URL, "tok").GetModelAccessTableSpec(context.Background(), "shared"); err == nil {
			t.Fatal("expected decode error")
		}
	})

	t.Run("unconfigured lookup fails closed", func(t *testing.T) {
		_, err := NewServiceModelAccessTableLookup("", "").GetModelAccessTableSpec(context.Background(), "shared")
		if err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestServiceModelAccessTableLookupNameEscaped(t *testing.T) {
	f := &fakeMATService{body: `{"name":"x"}`}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	_, err := NewServiceModelAccessTableLookup(srv.URL, "tok").GetModelAccessTableSpec(context.Background(), "weird/name")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// The slash must not create a nested segment (it would address a
	// different internal route).
	if got := f.paths[0]; got != "/internal/v1/model-access-tables/weird%2Fname" {
		t.Fatalf("path = %q", got)
	}
}

func TestServiceModelAccessTableLookupList(t *testing.T) {
	f := &fakeMATService{body: `{"tables":[{"name":"a","main":{"entries":[]}},{"name":"b","codingCli":[]}],"total":2}`}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()

	lookup := NewServiceModelAccessTableLookup(srv.URL, "internal-token")
	got, err := lookup.ListModelAccessTableSummaries(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 2 || got[0].Name != "a" || got[1].Name != "b" {
		t.Fatalf("summaries = %+v", got)
	}
	if len(f.paths) != 1 || f.paths[0] != "/internal/v1/model-access-tables" {
		t.Fatalf("paths = %v", f.paths)
	}
}
