package taskforge

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func u43Claims() Claims {
	return Claims{ActorType: ActorHuman, ActorID: "h-1", IssuedAt: time.Now().Unix()}
}

func TestClientGetProjectMetaReadsServiceRow(t *testing.T) {
	const secret = "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/internal/v1/projects/p1" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"project_uid\":\"p1\",\"name\":\"demo\"}"))
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	body, err := client.GetProjectMeta(context.Background(), u43Claims(), "p1")
	if err != nil {
		t.Fatalf("GetProjectMeta: %v", err)
	}
	if string(body) != "{\"project_uid\":\"p1\",\"name\":\"demo\"}" {
		t.Fatalf("body = %s", body)
	}
}

func TestClientGetProjectMetaNotFoundIsErrNotFound(t *testing.T) {
	const secret = "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetProjectMeta(context.Background(), u43Claims(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestClientGetProjectMetaServerErrorIsNotNotFound(t *testing.T) {
	const secret = "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetProjectMeta(context.Background(), u43Claims(), "p1"); errors.Is(err, ErrNotFound) || err == nil {
		t.Fatalf("err = %v, want non-nil non-ErrNotFound", err)
	}
}

func TestClientListProjectNodesReadsServiceNodes(t *testing.T) {
	const secret = "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/internal/v1/projects/p1/nodes" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"project_id":"p1","nodes":[{"node_id":"n1","node_kind":"phase","name":"Phase 1"}]}`))
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	body, err := client.ListProjectNodes(context.Background(), u43Claims(), "p1")
	if err != nil {
		t.Fatalf("ListProjectNodes: %v", err)
	}
	if string(body) != `{"project_id":"p1","nodes":[{"node_id":"n1","node_kind":"phase","name":"Phase 1"}]}` {
		t.Fatalf("body = %s", body)
	}
}

func TestClientListProjectNodesNotFoundAndACLHidden(t *testing.T) {
	const secret = "0123456789abcdef"
	for _, tc := range []struct {
		name string
		want error
		body string
	}{
		{name: "not found", want: ErrNotFound},
		{name: "acl hidden", want: ErrACLHidden, body: `{"error":"not_found"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.want == ErrACLHidden {
					w.Header().Set("X-Atf-ACL-Hidden", "1")
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			client, err := NewClient(srv.URL, secret)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.ListProjectNodes(context.Background(), u43Claims(), "missing"); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestClientReadPreservesServiceStatus(t *testing.T) {
	const secret = "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetProjectMeta(context.Background(), u43Claims(), "p1")
	if err == nil {
		t.Fatal("expected a forbidden read to fail")
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, forbidden must not be ErrNotFound", err)
	}
	if got := HTTPStatus(err); got != http.StatusForbidden {
		t.Fatalf("HTTPStatus = %d, want 403 (%v)", got, err)
	}
	if got := HTTPStatus(errors.New("plain")); got != 0 {
		t.Fatalf("HTTPStatus(plain) = %d, want 0", got)
	}
}

func TestClientGetTaskMetaRoutesToTaskPath(t *testing.T) {
	const secret = "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/tasks/t-42" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = w.Write([]byte("{\"task_id\":\"t-42\"}"))
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	body, err := client.GetTaskMeta(context.Background(), u43Claims(), "t-42")
	if err != nil {
		t.Fatalf("GetTaskMeta: %v", err)
	}
	if string(body) != "{\"task_id\":\"t-42\"}" {
		t.Fatalf("body = %s", body)
	}
}

func TestClientListProjectTasksSendsProjectFilter(t *testing.T) {
	const secret = "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/tasks" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("project_uid"); got != "p1" {
			t.Errorf("project_uid = %q, want p1", got)
		}
		_, _ = w.Write([]byte("[{\"task_id\":\"t1\"},{\"task_id\":\"t2\"}]"))
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	body, err := client.ListProjectTasks(context.Background(), u43Claims(), "p1")
	if err != nil {
		t.Fatalf("ListProjectTasks: %v", err)
	}
	if string(body) != "[{\"task_id\":\"t1\"},{\"task_id\":\"t2\"}]" {
		t.Fatalf("body = %s", body)
	}
}

func TestClientReadMethodsRejectEmptyID(t *testing.T) {
	client, err := NewClient("http://taskforge:8099", "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetProjectMeta(context.Background(), u43Claims(), " "); err == nil {
		t.Fatal("empty project uid accepted")
	}
	if _, err := client.GetTaskMeta(context.Background(), u43Claims(), ""); err == nil {
		t.Fatal("empty task id accepted")
	}
	if _, err := client.ListProjectTasks(context.Background(), u43Claims(), "  "); err == nil {
		t.Fatal("empty project uid accepted for list")
	}
}

// TestClientACLHiddenMarkerIsDistinctFromNotFound pins the internal marker
// translation: a service 404 with X-Atf-ACL-Hidden is ErrACLHidden, not
// ErrNotFound, so callers cannot mistake an ACL-hidden project for an
// unimported one and fall back to legacy storage.
func TestClientACLHiddenMarkerIsDistinctFromNotFound(t *testing.T) {
	const secret = "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Atf-ACL-Hidden", "1")
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetProjectMeta(context.Background(), u43Claims(), "hidden"); !errors.Is(err, ErrACLHidden) {
		t.Fatalf("err = %v, want ErrACLHidden", err)
	}
	if errors.Is(func() error { _, e := client.GetProjectMeta(context.Background(), u43Claims(), "hidden"); return e }(), ErrNotFound) {
		t.Fatal("ACL-hidden must not be reported as ErrNotFound")
	}
	if _, err := client.GetProjectRooms(context.Background(), u43Claims(), "hidden"); !errors.Is(err, ErrACLHidden) {
		t.Fatalf("rooms err = %v, want ErrACLHidden", err)
	}
}
