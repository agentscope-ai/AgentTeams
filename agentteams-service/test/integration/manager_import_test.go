//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

// TestManagerImport covers the R2-1 Manager projection: raw CR storage,
// stable manager_uid across updates, idempotent replay, and tombstone
// hide/restore semantics.
func TestManagerImport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.res.ExecContext(ctx, "DELETE FROM managers"); err != nil {
		t.Fatalf("cleanup managers: %v", err)
	}

	doc := json.RawMessage(`{"metadata":{"name":"manager","uid":"crd-m"},"spec":{"model":"m1","runtime":"qwenpaw"},"status":{"phase":"Running"}}`)
	res, err := h.store.ImportManagers(ctx, []json.RawMessage{doc})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res.Created != 1 || res.Updated != 0 || res.Unchanged != 0 {
		t.Fatalf("first import = %+v", res)
	}
	var uid string
	if err := h.res.QueryRowContext(ctx, "SELECT manager_uid FROM managers WHERE name = ?", "manager").Scan(&uid); err != nil {
		t.Fatalf("read manager uid: %v", err)
	}
	if len(uid) != 26 {
		t.Fatalf("manager_uid = %q, want 26-char ULID", uid)
	}
	rec, err := h.store.GetManager(ctx, "manager")
	if err != nil || rec.Name != "manager" || rec.ManagerUID != uid {
		t.Fatalf("get manager = %+v err=%v", rec, err)
	}
	list, err := h.store.ListManagers(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "manager" {
		t.Fatalf("list managers = %+v err=%v", list, err)
	}

	res, err = h.store.ImportManagers(ctx, []json.RawMessage{doc})
	if err != nil || res.Unchanged != 1 || res.Created != 0 {
		t.Fatalf("replay = %+v err=%v", res, err)
	}

	doc2 := json.RawMessage(`{"metadata":{"name":"manager","uid":"crd-m"},"spec":{"model":"m2","runtime":"qwenpaw"},"status":{"phase":"Running"}}`)
	res, err = h.store.ImportManagers(ctx, []json.RawMessage{doc2})
	if err != nil || res.Updated != 1 {
		t.Fatalf("update = %+v err=%v", res, err)
	}
	var uidAfter, body, deleted string
	if err := h.res.QueryRowContext(ctx, "SELECT manager_uid, manager_json, COALESCE(deleted_at, '') FROM managers WHERE name = ?", "manager").Scan(&uidAfter, &body, &deleted); err != nil {
		t.Fatalf("read updated manager: %v", err)
	}
	if uidAfter != uid || deleted != "" || !strings.Contains(body, `"m2"`) {
		t.Fatalf("updated row uid=%s deleted=%q body=%s", uidAfter, deleted, body)
	}

	if err := h.store.MarkManagerDeleted(ctx, "manager"); err != nil {
		t.Fatalf("mark deleted: %v", err)
	}
	if err := h.res.QueryRowContext(ctx, "SELECT COALESCE(deleted_at, '') FROM managers WHERE name = ?", "manager").Scan(&deleted); err != nil {
		t.Fatalf("read tombstone: %v", err)
	}
	if deleted == "" {
		t.Fatal("manager tombstone was not written")
	}
	var count int
	if err := h.res.QueryRowContext(ctx, "SELECT COUNT(*) FROM managers WHERE name = ? AND deleted_at IS NULL", "manager").Scan(&count); err != nil {
		t.Fatalf("count active: %v", err)
	}
	if count != 0 {
		t.Fatalf("active managers = %d, want 0", count)
	}
	if _, err := h.store.GetManager(ctx, "manager"); err == nil {
		t.Fatal("GetManager returned a tombstoned manager")
	}

	recreated := json.RawMessage(`{"metadata":{"name":"manager","uid":"crd-m2"},"spec":{"model":"m3","soul":"keep-me"},"status":{}}`)
	res, err = h.store.ImportManagers(ctx, []json.RawMessage{recreated})
	if err != nil || res.Updated != 1 {
		t.Fatalf("restore = %+v err=%v", res, err)
	}
	if err := h.res.QueryRowContext(ctx, "SELECT COALESCE(deleted_at, '') FROM managers WHERE name = ?", "manager").Scan(&deleted); err != nil {
		t.Fatalf("read restored: %v", err)
	}
	if deleted != "" {
		t.Fatalf("restored manager deleted_at = %q", deleted)
	}

	if err := h.store.UpsertManagerFromResponse(ctx, resources.ManagerResponse{
		Name:         "manager",
		Model:        "m4",
		Runtime:      "qwenpaw",
		ApprovalMode: "ask",
		Phase:        "Running",
		State:        "Running",
		Env:          map[string]string{"FOO": "bar"},
	}); err != nil {
		t.Fatalf("upsert manager from response: %v", err)
	}
	rec, err = h.store.GetManager(ctx, "manager")
	if err != nil {
		t.Fatalf("get proxy-upserted manager: %v", err)
	}
	var proxyDoc struct {
		Spec struct {
			Model        string            `json:"model"`
			ApprovalMode string            `json:"approvalMode"`
			Soul         string            `json:"soul"`
			Env          map[string]string `json:"env"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(rec.Document, &proxyDoc); err != nil {
		t.Fatalf("decode proxy-upserted manager: %v", err)
	}
	if proxyDoc.Spec.Model != "m4" || proxyDoc.Spec.ApprovalMode != "ask" || proxyDoc.Spec.Soul != "keep-me" || proxyDoc.Spec.Env["FOO"] != "bar" {
		t.Fatalf("proxy-upserted manager doc = %+v", proxyDoc.Spec)
	}

	if err := h.store.MarkManagerDeleted(ctx, "manager"); err != nil {
		t.Fatalf("mark proxy-deleted manager: %v", err)
	}
	if err := h.store.UpsertManagerFromResponse(ctx, resources.ManagerResponse{
		Name:  "manager",
		Model: "m5",
	}); err != nil {
		t.Fatalf("restore manager from response: %v", err)
	}
	rec, err = h.store.GetManager(ctx, "manager")
	if err != nil || !strings.Contains(string(rec.Document), `"m5"`) {
		t.Fatalf("restored manager = %+v err=%v", rec, err)
	}

	res, err = h.store.ImportManagers(ctx, []json.RawMessage{json.RawMessage(`{"metadata":{}}`)})
	if err != nil || len(res.Errors) != 1 {
		t.Fatalf("bad item = %+v err=%v", res, err)
	}
}
