package server

import (
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/grants"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	_ "modernc.org/sqlite"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Exercise both existing storage formats. The reference table lives only
// in this test, and never participates in a live authorization decision.
func TestAuthorizationMigrationOneTable(t *testing.T) {
	ctx := t.Context()
	worker := mcpTestWorker("a", "")
	worker.UID = "uid-a"
	worker.Spec.WorkerName = "alias"
	subject := grants.Worker(string(worker.UID))
	dir := t.TempDir()
	file := grants.NewFile(dir)
	send := grants.CredentialSend(subject, "TOKEN", "docs.example")
	initial, err := file.List(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Set(ctx, send, "@owner:test", initial.Version, true); err != nil {
		t.Fatal(err)
	}

	objects := ossfake.NewMemory()
	mcpPutRegistry(t, objects, "docs", `{"name":"docs","managed":true,"gatewayState":"ready","url":"http://gateway.test/mcp-servers/docs/mcp","transport":"streaminghttp","authorizedWorkers":[],"verification":{"success":true},"probe":{"name":"probe","key":"private-probe"}}`)
	k := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(worker).Build()
	gateway := &assetGateway{}
	h := &gatewayAssets{gateway: gateway, resources: NewResourceHandler(k, "default", nil, "", nil).WithOSS(objects)}
	bound := assetRequest(t, h, "mcps", `{"action":"bind","name":"docs","worker":"a"}`)
	if bound.Code != 200 || !strings.Contains(bound.Body.String(), `"success":true`) {
		t.Fatal(bound.Body.String())
	}
	record, err := h.readMCP(ctx, "docs")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := grants.NewFile(dir).List(ctx, subject)
	if err != nil || len(snapshot.Grants) != 1 || !snapshot.Allows(send) {
		t.Fatal("MCP bind modified credential grants", snapshot, err)
	}

	// Simulate an independently confirmed decision with UID and audit data.
	approval := grants.Grant{Relation: grants.MCPInvoke(subject, "docs", "worker-alias"), GrantedBy: "@admin:test", GrantedAt: time.Now().UTC()}
	mcp, ok := confirmedMCPGrant("docs", record, worker, approval)
	if !ok {
		t.Fatal("confirmed managed MCP binding not recognized")
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ddl, err := os.ReadFile("testdata/authorization_grants.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatal(err)
	}
	insert := func(scope string, g grants.Grant) {
		t.Helper()
		_, err := db.ExecContext(ctx, `INSERT INTO authorization_grants
   (scope_id,subject_kind,subject_id,action,resource_kind,resource_id,target_kind,target_id,granted_by,granted_at)
   VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, scope, g.Subject.Kind, g.Subject.ID, g.Action, g.Resource.Kind, g.Resource.ID, g.Target.Kind, g.Target.ID, g.GrantedBy, g.GrantedAt.Format(time.RFC3339Nano))
		if err != nil {
			t.Fatal(err)
		}
	}
	load := func(scope string) grants.Snapshot {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT action,resource_kind,resource_id,target_kind,target_id,granted_by,granted_at
   FROM authorization_grants WHERE scope_id=? AND subject_kind=? AND subject_id=?`, scope, subject.Kind, subject.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out grants.Snapshot
		for rows.Next() {
			var g grants.Grant
			g.Subject = subject
			var at string
			if err := rows.Scan(&g.Action, &g.Resource.Kind, &g.Resource.ID, &g.Target.Kind, &g.Target.ID, &g.GrantedBy, &at); err != nil {
				t.Fatal(err)
			}
			g.GrantedAt, err = time.Parse(time.RFC3339Nano, at)
			if err != nil {
				t.Fatal(err)
			}
			out.Grants = append(out.Grants, g)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for range 2 {
		insert("one", snapshot.Grants[0])
		insert("one", mcp)
	}
	insert("two", mcp)
	one, two := load("one"), load("two")
	if len(one.Grants) != 2 || !one.Allows(send) || !one.Allows(mcp.Relation) ||
		len(two.Grants) != 1 || two.Grants[0] != approval || two.Allows(send) {
		t.Fatal("scope or action mismatch", one, two)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM authorization_grants WHERE scope_id=? AND subject_kind=? AND subject_id=? AND action=? AND resource_kind=? AND resource_id=? AND target_kind=? AND target_id=?`,
		"one", subject.Kind, subject.ID, mcp.Action, mcp.Resource.Kind, mcp.Resource.ID, mcp.Target.Kind, mcp.Target.ID); err != nil {
		t.Fatal(err)
	}
	if one = load("one"); len(one.Grants) != 1 || one.Grants[0] != snapshot.Grants[0] || !load("two").Allows(mcp.Relation) {
		t.Fatal("revoke crossed scope or action")
	}

	gateway.fail = "DELETE /v1/mcpServer/consumers"
	assetRequest(t, h, "mcps", `{"action":"unbind","name":"docs","worker":"a"}`)
	pending, err := h.readMCP(ctx, "docs")
	if err != nil || !contains(pending.PendingRemovalWorkers, "a") {
		t.Fatal("expected pending revocation", err)
	}
	if _, ok := confirmedMCPGrant("docs", pending, worker, approval); ok {
		t.Fatal("imported pending revocation")
	}
	after, err := file.List(ctx, subject)
	if err != nil || after.Version != snapshot.Version {
		t.Fatal("migration rehearsal changed credential file", err)
	}
}

func TestAuthorizationMigrationRequiresEvidence(t *testing.T) {
	worker := mcpTestWorker("a", "", "docs")
	worker.UID = "uid-a"
	m := &managedMCP{Name: "docs", Managed: true, AuthorizedWorkers: []string{"a"}}
	evidence := grants.Grant{Relation: grants.MCPInvoke(grants.Worker("uid-a"), "docs", "worker-a"), GrantedBy: "@admin:test", GrantedAt: time.Now().UTC()}
	if _, ok := confirmedMCPGrant("docs", m, worker, evidence); !ok {
		t.Fatal("legacy Consumer fallback")
	}
	for _, change := range []string{"unconfirmed", "no-actor", "no-time", "recreated", "wrong-server", "alias", "unmanaged", "spec-only", "credential"} {
		t.Run(change, func(t *testing.T) {
			record, w, g := *m, worker.DeepCopy(), evidence
			switch change {
			case "unconfirmed":
				g = grants.Grant{}
			case "no-actor":
				g.GrantedBy = ""
			case "no-time":
				g.GrantedAt = time.Time{}
			case "recreated":
				w.UID = "uid-new"
			case "wrong-server":
				record.Name = "other"
			case "alias":
				w.Spec.WorkerName = "new"
			case "unmanaged":
				record.Managed = false
			case "spec-only":
				record.AuthorizedWorkers = nil
			case "credential":
				g.Relation = grants.CredentialSend(g.Subject, "KEY", "docs.example")
			}
			if _, ok := confirmedMCPGrant("docs", &record, w, g); ok {
				t.Fatal("imported unverified assignment")
			}
		})
	}
}

// confirmedMCPGrant is a pure migration check, never a runtime permission
// decision. The legacy registry records names, not UIDs or approval events.
// The caller must supply independently verified evidence for this exact
// scope and binding. Finding a current Worker with the same name is insufficient.
func confirmedMCPGrant(server string, record *managedMCP, worker *v1beta1.Worker, evidence grants.Grant) (grants.Grant, bool) {
	if record == nil || !record.Managed || record.Name != server || !assetName.MatchString(server) ||
		worker == nil || worker.Name == "" || worker.UID == "" || !worker.DeletionTimestamp.IsZero() ||
		!slices.Contains(record.AuthorizedWorkers, worker.Name) || slices.Contains(record.PendingRemovalWorkers, worker.Name) {
		return grants.Grant{}, false
	}
	consumer := record.WorkerConsumers[worker.Name]
	if consumer == "" {
		// Match the existing applyMCP fallback, including its alias behavior.
		consumer = "worker-" + worker.Name
	}
	want := grants.MCPInvoke(grants.Worker(string(worker.UID)), server, consumer)
	if consumer != "worker-"+worker.Spec.EffectiveWorkerName(worker.Name) ||
		evidence.Relation != want || evidence.GrantedBy == "" || evidence.GrantedAt.IsZero() {
		return grants.Grant{}, false
	}
	return grants.Grant{Relation: want, GrantedBy: evidence.GrantedBy, GrantedAt: evidence.GrantedAt}, true
}
