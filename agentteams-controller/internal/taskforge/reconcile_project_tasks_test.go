package taskforge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReconcileProjectTasksReportsMissingAndParentMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/internal/v1/tasks" {
			_, _ = w.Write([]byte(`{"tasks":[
				{"id":"main","parent_task_id":""},
				{"id":"sub","parent_task_id":"other"},
				{"id":"extra","parent_task_id":""}
			]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	c.Token = "t"
	c.HTTP = srv.Client()
	cl := Claims{ActorType: ActorSystem, ActorID: "controller-dualwrite", Audience: "a", IssuedAt: 1}
	report, err := c.ReconcileProjectTasks(context.Background(), cl, ProjectSnapshot{
		ProjectUID: "p1",
		Tasks: []TaskSnapshot{
			{TaskID: "main"},
			{TaskID: "sub", ParentTaskID: "main"},
			{TaskID: "missing", ParentTaskID: ""},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Expected != 3 || report.Mirrored != 2 {
		t.Fatalf("counts = expected %d mirrored %d", report.Expected, report.Mirrored)
	}
	if report.InSync {
		t.Fatal("report should not be in sync")
	}
	if len(report.MissingTasks) != 1 || report.MissingTasks[0] != "missing" {
		t.Fatalf("missing = %v", report.MissingTasks)
	}
	if len(report.ParentMismatches) != 1 || report.ParentMismatches[0].TaskID != "sub" ||
		report.ParentMismatches[0].MetaParent != "main" || report.ParentMismatches[0].ServiceParent != "other" {
		t.Fatalf("mismatches = %#v", report.ParentMismatches)
	}
	if len(report.ExtraTasks) != 1 || report.ExtraTasks[0] != "extra" {
		t.Fatalf("extra = %v", report.ExtraTasks)
	}
}

func TestReconcileProjectTasksInSync(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tasks":[{"id":"main","parent_task_id":""},{"id":"sub","parent_task_id":"main"}]}`))
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	c.Token = "t"
	c.HTTP = srv.Client()
	cl := Claims{ActorType: ActorSystem, ActorID: "controller-dualwrite", Audience: "a", IssuedAt: 1}
	report, err := c.ReconcileProjectTasks(context.Background(), cl, ProjectSnapshot{
		ProjectUID: "p1",
		Tasks:      []TaskSnapshot{{TaskID: "main"}, {TaskID: "sub", ParentTaskID: "main"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !report.InSync || report.Expected != 2 || report.Mirrored != 2 || len(report.MissingTasks) != 0 || len(report.ParentMismatches) != 0 {
		t.Fatalf("report = %#v", report)
	}
}
