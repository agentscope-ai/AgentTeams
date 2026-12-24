// F3 store-level tests: template publish lifecycle, visibility-scoped list,
// instantiate pin/no-op, and explicit upgrade guards.
package task

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func TestPublishWorkflowTemplate(t *testing.T) {
	t.Run("draft to published", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT current_version FROM workflow_templates").
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow(1))
		mock.ExpectQuery("SELECT status, published_at FROM workflow_template_versions").
			WithArgs("t1", 1).
			WillReturnRows(sqlmock.NewRows([]string{"status", "published_at"}).AddRow("draft", nil))
		mock.ExpectExec("UPDATE workflow_template_versions SET status = 'published'").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("UPDATE workflow_templates SET status = 'published'").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		mock.ExpectQuery("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates").
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).AddRow("t1", "k", "T", "global", 1))
		mock.ExpectQuery("FROM workflow_template_versions").
			WithArgs("t1", 1).
			WillReturnRows(sqlmock.NewRows([]string{"definition_json"}).AddRow(`{"nodes":[]}`))
		if _, err := s.PublishWorkflowTemplate(context.Background(), "t1", 1, Actor{}); err != nil {
			t.Fatalf("publish: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})

	t.Run("republish current is idempotent", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT current_version FROM workflow_templates").
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow(1))
		mock.ExpectQuery("SELECT status, published_at FROM workflow_template_versions").
			WithArgs("t1", 1).
			WillReturnRows(sqlmock.NewRows([]string{"status", "published_at"}).AddRow("published", time.Now()))
		mock.ExpectCommit()
		mock.ExpectQuery("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates").
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).AddRow("t1", "k", "T", "global", 1))
		mock.ExpectQuery("FROM workflow_template_versions").
			WithArgs("t1", 1).
			WillReturnRows(sqlmock.NewRows([]string{"definition_json"}).AddRow(`{}`))
		if _, err := s.PublishWorkflowTemplate(context.Background(), "t1", 1, Actor{}); err != nil {
			t.Fatalf("publish: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})

	t.Run("missing template is 404", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT current_version FROM workflow_templates").
			WithArgs("nope").
			WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()
		if _, err := s.PublishWorkflowTemplate(context.Background(), "nope", 1, Actor{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})
}

func TestListWorkflowTemplatesVisible(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	s := &Store{DB: db}
	mock.ExpectQuery(regexp.QuoteMeta("owner_team_uid IN (?)")).
		WithArgs("team-a", "p1", "team").
		WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).AddRow("t1", "k", "T", "team", 2))
	list, err := s.ListWorkflowTemplatesVisible(context.Background(), "team", "team-a", "p1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 || list[0].ID != "t1" || list[0].Scope != "team" {
		t.Fatalf("list = %+v", list)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

func TestInstantiateProjectWorkflow(t *testing.T) {
	t.Run("missing project is 404", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT 1 FROM projects WHERE project_uid").
			WithArgs("ghost").
			WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()
		if _, err := s.InstantiateProjectWorkflow(context.Background(), "ghost", "t1", 1, Actor{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})

	t.Run("creates pinned instance with graph", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		def := `{"nodes":[{"node_key":"a","title":"A"},{"node_key":"b"}],"edges":[{"from":"a","to":"b"}]}`
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT 1 FROM projects WHERE project_uid").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
		mock.ExpectQuery("SELECT current_version FROM workflow_templates").
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow(1))
		mock.ExpectQuery("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates").
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).AddRow("t1", "k", "T", "global", 1))
		mock.ExpectQuery("FROM workflow_template_versions").
			WithArgs("t1", 1).
			WillReturnRows(sqlmock.NewRows([]string{"definition_json"}).AddRow(def))
		mock.ExpectQuery("SELECT instance_id, template_id, template_version, version FROM workflow_instances").
			WithArgs("p1").
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec("INSERT INTO workflow_instances").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("DELETE FROM workflow_nodes WHERE instance_id").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("INSERT INTO workflow_nodes").WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectExec("INSERT INTO workflow_nodes").WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectExec("DELETE FROM workflow_edges WHERE instance_id").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec("INSERT INTO workflow_edges").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery("COALESCE\\(MAX\\(seq\\), 0\\) FROM workflow_events").
			WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(int64(0)))
		mock.ExpectExec("INSERT INTO workflow_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery("COUNT\\(\\*\\) FROM workflow_nodes").
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(2))
		mock.ExpectQuery("COUNT\\(\\*\\) FROM workflow_edges").
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
		// the fresh instance is linked onto the projects row
		// in the same transaction (generated instance id → no arg assertion).
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("UPDATE projects SET workflow_instance_id").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		rep, err := s.InstantiateProjectWorkflow(context.Background(), "p1", "t1", 1, Actor{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		if !rep.Changed || rep.InstanceVersion != 1 || rep.TemplateVersion != 1 || rep.Nodes != 2 || rep.Edges != 1 || rep.InstanceID == "" {
			t.Fatalf("report = %+v", rep)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})

	t.Run("same pin same graph is a no-op", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		def := `{"nodes":[{"node_key":"a","title":"A"}],"edges":[]}`
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT 1 FROM projects WHERE project_uid").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
		mock.ExpectQuery("SELECT current_version FROM workflow_templates").
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow(1))
		mock.ExpectQuery("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates").
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).AddRow("t1", "k", "T", "global", 1))
		mock.ExpectQuery("FROM workflow_template_versions").
			WithArgs("t1", 1).
			WillReturnRows(sqlmock.NewRows([]string{"definition_json"}).AddRow(def))
		mock.ExpectQuery("SELECT instance_id, template_id, template_version, version FROM workflow_instances").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id", "template_id", "template_version", "version"}).AddRow("inst-1", "t1", 1, int64(1)))
		mock.ExpectQuery("SELECT node_key, node_type, title, config_json FROM workflow_nodes").
			WillReturnRows(sqlmock.NewRows([]string{"node_key", "node_type", "title", "config_json"}).AddRow("a", "task", "A", "{}"))
		mock.ExpectQuery("SELECT from_node, to_node FROM workflow_edges").
			WillReturnRows(sqlmock.NewRows([]string{"from_node", "to_node"}))
		mock.ExpectQuery("COUNT\\(\\*\\) FROM workflow_nodes").
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
		mock.ExpectQuery("COUNT\\(\\*\\) FROM workflow_edges").
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
		// the no-op path still (re)asserts the projects link.
		mock.ExpectExec("UPDATE projects SET workflow_instance_id").
			WithArgs("inst-1", "p1", "inst-1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		rep, err := s.InstantiateProjectWorkflow(context.Background(), "p1", "t1", 1, Actor{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		if rep.Changed || rep.InstanceVersion != 1 {
			t.Fatalf("report = %+v, want no-op at version 1", rep)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})

	t.Run("config-only template change is detected", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		// Same graph shape, but the approval node's config gained a
		// quorum: the digest must change even though key/type/title/edges
		// are identical (C5: config-only upgrades are not no-ops), and the
		// rewritten node must carry the normalized config.
		def := "{\"nodes\":[{\"node_key\":\"a\",\"title\":\"A\",\"kind\":\"approval\",\"config\":{\"quorum\":2}}],\"edges\":[]}"
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT 1 FROM projects WHERE project_uid").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
		mock.ExpectQuery("SELECT current_version FROM workflow_templates").
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow(1))
		mock.ExpectQuery("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates").
			WithArgs("t1").
			WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).AddRow("t1", "k", "T", "global", 1))
		mock.ExpectQuery("FROM workflow_template_versions").
			WithArgs("t1", 1).
			WillReturnRows(sqlmock.NewRows([]string{"definition_json"}).AddRow(def))
		mock.ExpectQuery("SELECT instance_id, template_id, template_version, version FROM workflow_instances").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id", "template_id", "template_version", "version"}).AddRow("inst-1", "t1", 1, int64(1)))
		mock.ExpectQuery("SELECT node_key, node_type, title, config_json FROM workflow_nodes").
			WillReturnRows(sqlmock.NewRows([]string{"node_key", "node_type", "title", "config_json"}).AddRow("a", "approval", "A", "{}"))
		mock.ExpectQuery("SELECT from_node, to_node FROM workflow_edges").
			WillReturnRows(sqlmock.NewRows([]string{"from_node", "to_node"}))
		mock.ExpectExec("UPDATE workflow_instances SET template_id").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("DELETE FROM workflow_nodes WHERE instance_id").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO workflow_nodes").
			WithArgs(sqlmock.AnyArg(), "a", "approval", "A", []byte("{\"quorum\":2}"), sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("DELETE FROM workflow_edges WHERE instance_id").WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery("COALESCE\\(MAX\\(seq\\), 0\\) FROM workflow_events").
			WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(int64(0)))
		mock.ExpectExec("INSERT INTO workflow_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery("COUNT\\(\\*\\) FROM workflow_nodes").
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
		mock.ExpectQuery("COUNT\\(\\*\\) FROM workflow_edges").
			WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
		// the rewrite path also (re)asserts the projects link.
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("UPDATE projects SET workflow_instance_id").
			WithArgs("inst-1", "p1", "inst-1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		rep, err := s.InstantiateProjectWorkflow(context.Background(), "p1", "t1", 1, Actor{})
		if err != nil {
			t.Fatalf("instantiate: %v", err)
		}
		if !rep.Changed || rep.InstanceVersion != 2 || rep.Nodes != 1 || rep.DefinitionHash == "" {
			t.Fatalf("report = %+v, want changed rewrite at version 2", rep)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})
}

func TestUpgradeProjectWorkflowTemplate(t *testing.T) {
	t.Run("not pinned to template fails", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT instance_id, template_id, version FROM workflow_instances").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id", "template_id", "version"}).AddRow("inst-1", "other", int64(1)))
		mock.ExpectRollback()
		if _, err := s.UpgradeProjectWorkflowTemplate(context.Background(), "p1", "t1", 2, Actor{}); err == nil {
			t.Fatalf("expected error for template mismatch")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})
}

// C5 : node config is part of the graph digest. Empty/null
// configs normalize to {}, formatting jitter (whitespace, key order,
// MySQL JSON re-rendering) must not change the digest, but a semantic
// config change must.
func TestNormalizeNodeConfigAndDigest(t *testing.T) {
	t.Run("empty-ish configs normalize to {}", func(t *testing.T) {
		for _, in := range [][]byte{nil, {}, []byte(""), []byte("  \n\t"), []byte("null")} {
			if got := normalizeNodeConfig(in); string(got) != "{}" {
				t.Fatalf("normalizeNodeConfig(%q) = %s, want {}", in, got)
			}
		}
	})

	t.Run("format jitter ignored, semantics kept", func(t *testing.T) {
		equal := [][2][]byte{
			{[]byte("{\"quorum\":2}"), []byte("{\"quorum\": 2}")},
			{[]byte("{\"b\":2,\"a\":1}"), []byte("{\"a\":1,\"b\":2}")},
			{[]byte("{\"roles\":[\"owner\",\"admin\"]}"), []byte("  { \"roles\" : [ \"owner\" , \"admin\" ] }  ")},
			{[]byte("{\"quorum\":1,\"roles\":[\"owner\"]}"), []byte("{\"roles\":[\"owner\"],\"quorum\":1}")},
		}
		for _, p := range equal {
			if !bytes.Equal(normalizeNodeConfig(p[0]), normalizeNodeConfig(p[1])) {
				t.Fatalf("normalize(%s) != normalize(%s)", p[0], p[1])
			}
		}
		if bytes.Equal(normalizeNodeConfig([]byte("{\"quorum\":2}")), normalizeNodeConfig([]byte("{\"quorum\":3}"))) {
			t.Fatalf("different quorums must not normalize equal")
		}
	})

	t.Run("digest: format jitter stable, config change detected", func(t *testing.T) {
		mk := func(cfg json.RawMessage) string {
			return graphDigest([]nodeFact{{Key: "a", Type: "approval", Title: "A", Config: normalizeNodeConfig(cfg)}}, nil)
		}
		if mk([]byte("{\"quorum\":2}")) != mk([]byte("{\"quorum\": 2}")) {
			t.Fatalf("format jitter changed the digest")
		}
		if mk(nil) != mk([]byte("{}")) {
			t.Fatalf("absent config must digest like empty object")
		}
		if mk([]byte("{\"quorum\":2}")) == mk([]byte("{\"quorum\":3}")) {
			t.Fatalf("config-only change was not detected by the digest")
		}
	})
}
