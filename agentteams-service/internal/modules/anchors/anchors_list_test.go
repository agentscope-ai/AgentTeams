package anchors

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestStoreList backs the memory gateway L1 inventory read path: List reads
// every pc_anchors row ordered by (type, id) and scans it like Get.
func TestStoreList(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	now := time.Unix(1700000000, 0).UTC()
	mock.ExpectQuery(`SELECT anchor_type, anchor_id, pc_scope_id, backend_kind, capabilities_json, created_at, updated_at\s+FROM pc_anchors ORDER BY anchor_type, anchor_id`).
		WillReturnRows(sqlmock.NewRows([]string{"anchor_type", "anchor_id", "pc_scope_id", "backend_kind", "capabilities_json", "created_at", "updated_at"}).
			AddRow("agent", "a1", "scp_a", "powercontext", nil, now, now).
			AddRow("human", "h1", "scp_h", "powercontext", `{"capabilities":[]}`, now, now))
	store := &Store{DB: db}
	rows, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(rows) != 2 || rows[0].Type != Agent || rows[0].PCScopeID != "scp_a" || rows[1].Type != Human || rows[1].Capabilities == "" {
		t.Fatalf("rows = %+v", rows)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
