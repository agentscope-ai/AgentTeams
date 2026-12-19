package resources

import (
	"context"
	"encoding/json"
	"regexp"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func TestManagerProjectionSkipsStaleServiceGeneration(t *testing.T) {
	store, mock := newMockStore(t)
	uid := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	existing := []byte(`{"metadata":{"name":"default","annotations":{"agentteams.io/provision-generation":"100","agentteams.io/provision-incarnation":"mgr-1"}},"spec":{"model":"service-model"},"status":{"phase":"Running"}}`)
	incoming := json.RawMessage(`{"metadata":{"name":"default","annotations":{"agentteams.io/provision-generation":"50"}},"spec":{"model":"stale-controller-model"},"status":{"phase":"Running"}}`)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT manager_uid, manager_json, deleted_at FROM managers WHERE name = ? FOR UPDATE",
	)).WithArgs("default").WillReturnRows(sqlmock.NewRows([]string{"manager_uid", "manager_json", "deleted_at"}).
		AddRow(uid, existing, nil))
	mock.ExpectCommit()

	result, err := store.ImportManagersForProjection(context.Background(), []json.RawMessage{incoming})
	if err != nil {
		t.Fatalf("ImportManagersForProjection: %v", err)
	}
	if result.Unchanged != 1 || result.Updated != 0 || len(result.Errors) != 0 {
		t.Fatalf("result = %+v, want unchanged=1", result)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
