package task

import (
	"context"
	"database/sql"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// U4-3 S1: the workflow instance view must expose the version counter so
// service-backed readers can anchor consistency checks (the service-side
// equivalent of the legacy meta ETag anchor).
func TestGetProjectWorkflowExposesVersion(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	s := &Store{DB: db}

	mock.ExpectQuery("SELECT instance_id, status, version FROM workflow_instances").
		WithArgs("p1").
		WillReturnRows(sqlmock.NewRows([]string{"instance_id", "status", "version"}).AddRow("inst-1", "active", int64(7)))
	mock.ExpectQuery("FROM workflow_nodes").
		WithArgs("inst-1").
		WillReturnRows(sqlmock.NewRows([]string{"node_key", "title", "status", "task_id", "config_json", "node_type", "child_instance_id"}).
			AddRow("n1", "node one", "in_progress", "t1", `{"legacy_status":"in_progress","position":0}`, "task", ""))
	mock.ExpectQuery("FROM workflow_edges").
		WithArgs("inst-1").
		WillReturnRows(sqlmock.NewRows([]string{"from_node", "to_node"}))
	mock.ExpectQuery("FROM projects WHERE project_uid").
		WithArgs("p1").
		WillReturnRows(sqlmock.NewRows([]string{"project_key", "name", "status", "metadata_json"}).
			AddRow("proj-1", "Project One", "active", `{"team_id":"team-a","plan_type":"task","mode":"standard"}`))
	mock.ExpectQuery("FROM loops WHERE project_uid").
		WithArgs("p1").
		WillReturnError(sql.ErrNoRows)

	view, err := s.GetProjectWorkflow(context.Background(), "p1")
	if err != nil {
		t.Fatalf("GetProjectWorkflow: %v", err)
	}
	if view.Version != 7 {
		t.Fatalf("version = %d, want 7", view.Version)
	}
	if view.InstanceID != "inst-1" || view.Status != "active" {
		t.Fatalf("view = %+v, want inst-1/active", view)
	}
	if len(view.Nodes) != 1 || view.Nodes[0].NodeKey != "n1" || view.Nodes[0].TaskID != "t1" {
		t.Fatalf("nodes = %+v", view.Nodes)
	}
	// F1: the five-tuple is computed from the same facts; an in-progress
	// legacy node is not a next candidate, values count by normalized status.
	if len(view.Next) != 0 {
		t.Fatalf("next = %v, want empty", view.Next)
	}
	if view.Values == nil || view.Values.TaskCount["in-progress"] != 1 {
		t.Fatalf("values = %+v, want one in-progress", view.Values)
	}
	if view.ProjectID != "proj-1" || view.TeamID != "team-a" || view.PlanType != "task" || view.Mode != "standard" {
		t.Fatalf("project fields = %+v", view)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// A missing project instance is still ErrNotFound (the 404 fallback
// contract the controller reader relies on).
func TestGetProjectWorkflowNotFound(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	s := &Store{DB: db}
	mock.ExpectQuery("SELECT instance_id, status, version FROM workflow_instances").
		WithArgs("nope").
		WillReturnError(sql.ErrNoRows)
	if _, err := s.GetProjectWorkflow(context.Background(), "nope"); err != ErrNotFound {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
